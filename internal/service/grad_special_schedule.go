package service

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// grad_special_schedule.go estimates how a grad-special TA's flat term lump
// (pay_rates.graduate_special_lumpsum, a monthly per-person rate) should
// be split across the term's calendar months.
//
// Per the 2026 staff meeting: grad-special TAs no longer log their own hours
// at all — the system computes their pay automatically. Asked what monthly
// split to use, the answer was "การคาดการภาคปกติ" — estimate it from the
// REGULAR track's own class schedule for the same course, since that's the
// only objective signal available once the TA isn't reporting anything
// themselves. A course taught mostly in December should show most of the
// special-track TA's money landing in December too, matching how the
// college's own example document (หลักฐาน-พิเศษ) splits one course's lump
// unevenly across its months (300 + 1,290 + 1,290, not a flat third each).

// gradSpecialMonthShares returns, for teaching course tcID, what fraction of
// the flat term lump belongs to each calendar month ("YYYY-MM"), weighted by
// the REGULAR-track section(s)' real scheduled class hours falling in that
// month (excluding full-day holidays and the midterm/final exam windows —
// those are not teaching days). Weights sum to 1.0 across every month that
// has any scheduled regular-track hours.
//
// Returns (nil, nil) when the course has no regular-track schedule to weight
// by (e.g. not filled in yet) — callers should fall back to an even split
// across the term's months in that case rather than fail outright.
func gradSpecialMonthHours(ctx context.Context, pool *pgxpool.Pool, tcID uuid.UUID) (map[string]float64, error) {
	// The shared course-window definition. No dates at all → nothing to weight
	// by, same as "no schedule": the caller splits evenly.
	var startP, endP *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT `+CourseStartSQL("tc")+`, `+CourseEndSQL("tc")+`
		FROM teaching_courses tc
		WHERE tc.id = $1`, tcID).Scan(&startP, &endP); err != nil {
		return nil, err
	}
	if startP == nil || endP == nil || endP.Before(*startP) {
		return nil, nil
	}
	start, end := *startP, *endP

	var midStart, midEnd, finStart, finEnd *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT at.midterm_starts_on, at.midterm_ends_on, at.final_starts_on, at.final_ends_on
		FROM teaching_courses tc JOIN academic_terms at ON at.id = tc.term_id
		WHERE tc.id = $1`, tcID).Scan(&midStart, &midEnd, &finStart, &finEnd); err != nil {
		return nil, err
	}
	inWindow := func(d time.Time, s, e *time.Time) bool {
		return s != nil && e != nil && !d.Before(*s) && !d.After(*e)
	}

	holRows, err := pool.Query(ctx, `
		SELECT TO_CHAR(holiday_date,'YYYY-MM-DD')
		FROM public_holidays
		WHERE holiday_date BETWEEN $1::date AND $2::date
		  AND (start_time IS NULL OR end_time IS NULL)`, // full-day closures only
		start.Format("2006-01-02"), end.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	fullDayHoliday := map[string]bool{}
	for holRows.Next() {
		var d string
		if err := holRows.Scan(&d); err != nil {
			holRows.Close()
			return nil, err
		}
		fullDayHoliday[d] = true
	}
	holRows.Close()
	if err := holRows.Err(); err != nil {
		return nil, err
	}

	type weeklySlot struct {
		day   int
		hours float64
	}
	schRows, err := pool.Query(ctx, `
		SELECT ss.day_of_week, EXTRACT(EPOCH FROM (ss.end_time - ss.start_time)) / 3600
		FROM section_schedules ss
		JOIN sections sec ON sec.id = ss.section_id
		WHERE sec.teaching_course_id = $1 AND sec.track = 'regular'`, tcID)
	if err != nil {
		return nil, err
	}
	var slots []weeklySlot
	for schRows.Next() {
		var sl weeklySlot
		if err := schRows.Scan(&sl.day, &sl.hours); err != nil {
			schRows.Close()
			return nil, err
		}
		slots = append(slots, sl)
	}
	schRows.Close()
	if err := schRows.Err(); err != nil {
		return nil, err
	}
	if len(slots) == 0 {
		return nil, nil
	}

	byMonth := map[string]float64{}
	var total float64
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		ds := d.Format("2006-01-02")
		if fullDayHoliday[ds] {
			continue
		}
		if inWindow(d, midStart, midEnd) || inWindow(d, finStart, finEnd) {
			continue
		}
		weekday := int(d.Weekday())
		for _, sl := range slots {
			if sl.day != weekday {
				continue
			}
			ym := d.Format("2006-01")
			byMonth[ym] += sl.hours
			total += sl.hours
		}
	}
	if total <= 0 {
		return nil, nil
	}
	return byMonth, nil
}

func gradSpecialMonthShares(ctx context.Context, pool *pgxpool.Pool, tcID uuid.UUID) (map[string]float64, error) {
	hours, err := gradSpecialMonthHours(ctx, pool, tcID)
	if err != nil {
		return nil, err
	}
	var total float64
	for _, h := range hours {
		total += h
	}
	if total <= 0 {
		return nil, nil
	}
	for ym, h := range hours {
		hours[ym] = h / total
	}
	return hours, nil
}

// gradLumpByMonth places ONE graduate-special TA's flat term lump on the
// term's months (11/09/2026 rule): in proportion to the hours that TA logged
// on the course's special-track section(s) in each month. The lump is a
// whole-term figure but it is paid monthly, and the college wants each month
// to carry the share of the term that was actually worked in it. This split
// does not depend on the lecturer's settlement mode — it is not a shortfall
// being placed, it is a fixed sum being dated.
//
// approvedOnly selects which logs count: the documents and the settled
// figures read approved work only; the forecast reads everything not
// rejected, the same way the rest of the settlement does.
//
// A TA with no qualifying hours yet falls back to the course's regular-track
// schedule estimate (gradSpecialMonthShares, the 2026 meeting rule), and a
// course with no schedule to an even split over its term months — so the lump
// always lands somewhere and the slices always sum back to it.
//
// Each month's figure is a whole baht; what the rounding strands goes to the
// earliest month, exactly as spreadOverMonths does for hourly pay.
func (s *ExportService) gradLumpByMonth(
	ctx context.Context, courseID, taID uuid.UUID, lump float64, approvedOnly bool,
) (map[string]float64, error) {
	// Inside a claim pack: every document reads the one split the pack is
	// frozen with (see GradLumpSnapshot). The forecast (approvedOnly=false)
	// is not a document and always computes live.
	if snap := gradLumpSnapshotFrom(ctx, courseID); snap != nil && approvedOnly {
		return snap.splitFor(ctx, s, taID)
	}
	out, _, err := s.gradLumpSplit(ctx, s.pool, courseID, taID, lump, approvedOnly)
	return out, err
}

// gradLumpSplit is gradLumpByMonth plus the whole-term lump it actually split
// (the frozen basis once anything is frozen). q reads the ledger, so the freeze
// can see it inside its own transaction.
//
// Months already in grad_lump_ledger keep the figure their claim document
// carried; only the rest of the lump is placed, over the months not frozen yet.
func (s *ExportService) gradLumpSplit(
	ctx context.Context, q ledgerQuerier, courseID, taID uuid.UUID, lump float64, approvedOnly bool,
) (map[string]float64, float64, error) {
	frozen, err := loadFrozenGradLump(ctx, q, courseID, taID)
	if err != nil {
		return nil, 0, err
	}
	if frozen.any() {
		lump = frozen.basis
	} else {
		allocations, err := s.gradLumpAllocations(ctx, courseID, lump)
		if err != nil {
			return nil, 0, err
		}
		if amount, ok := allocations[taID]; ok {
			lump = amount
		}
	}
	if lump <= 0 {
		return map[string]float64{}, lump, nil
	}
	remaining := lump - frozen.total
	if remaining < 0 {
		// Unreachable while the basis is locked with the first freeze; kept so
		// a hand-edited ledger reads as "nothing left", never a negative month.
		remaining = 0
	}
	weights, err := s.gradLumpMonthWeights(ctx, courseID, taID, approvedOnly)
	if err != nil {
		return nil, 0, err
	}
	open := withoutFrozen(weights, frozen)
	if len(open) == 0 && remaining > 0 {
		// Everything with weight is already frozen: what is left goes evenly
		// over the term's remaining months rather than being dropped.
		all, err := s.CourseTermMonths(ctx, courseID)
		if err != nil {
			return nil, 0, err
		}
		even := map[string]float64{}
		for _, m := range all {
			even[m.YearMonth] = 1
		}
		open = withoutFrozen(even, frozen)
	}
	var monthly float64
	if err := q.QueryRow(ctx, `SELECT graduate_special_lumpsum FROM `+payRatesInForce).Scan(&monthly); err != nil {
		return nil, 0, err
	}
	out := placeMonthlyLump(remaining, monthly, open)
	if sumMonths(out, nil)+0.005 < remaining {
		return nil, 0, Conflict("จำนวนเดือนที่เบิกได้ไม่พอจัดสรรยอดเหมาจ่ายภายใต้เพดานรายเดือน กรุณาตรวจสอบภาคเรียนและเอกสารเดิม")
	}
	for ym, v := range frozen.months {
		out[ym] = v
	}
	return out, lump, nil
}

// gradLumpMonthWeights is shared by the documents and the TA's pre-budget
// comparison. It changes neither the allocated lump nor its frozen payments.
func (s *ExportService) gradLumpMonthWeights(ctx context.Context, courseID, taID uuid.UUID, approvedOnly bool) (map[string]float64, error) {
	status := "w.status = 'approved'"
	if !approvedOnly {
		status = "w.status <> 'rejected'"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT to_char(w.work_date, 'YYYY-MM'), SUM(w.hours)
		FROM work_logs w
		JOIN ta_request_assignments a ON a.id = w.assignment_id
		JOIN sections sec ON sec.id = a.section_id
		WHERE sec.teaching_course_id = $1 AND sec.track = 'special' AND a.ta_id = $2
		  AND `+status+`
		GROUP BY 1`, courseID, taID)
	if err != nil {
		return nil, err
	}
	weights := map[string]float64{}
	for rows.Next() {
		var ym string
		var hrs float64
		if err := rows.Scan(&ym, &hrs); err != nil {
			rows.Close()
			return nil, err
		}
		if hrs > 0 {
			weights[ym] = hrs
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Actual approved hours replace the estimate only for that month. Months
	// without logs retain their planned hours: no log never forfeits a lump,
	// and one early log must not pull the entire term's money into that month.
	planned, err := gradSpecialMonthHours(ctx, s.pool, courseID)
	if err != nil {
		return nil, err
	}
	all, err := s.CourseTermMonths(ctx, courseID)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		cal, e := courseCalendarMonths(ctx, s.pool, courseID)
		if e != nil {
			return nil, e
		}
		for _, ym := range cal {
			all = append(all, TermMonth{YearMonth: ym})
		}
	}

	var termID uuid.UUID
	if err = s.pool.QueryRow(ctx, `SELECT term_id FROM teaching_courses WHERE id=$1`, courseID).Scan(&termID); err != nil {
		return nil, err
	}
	legacy, err := s.LegacyPayoutMonths(ctx, termID)
	if err != nil {
		return nil, err
	}
	historical := len(all) > 0
	for _, m := range all {
		if !legacy[m.YearMonth] {
			historical = false
		}
	}
	if historical {
		if len(weights) == 0 {
			weights = planned
		}
		if len(weights) == 0 {
			weights = monthlyLumpWeights(all, nil, nil)
		}
	} else {
		weights = monthlyLumpWeights(all, weights, planned)
	}
	return weights, nil
}

// placeLump divides a lump over months by weight, whole baht each, remainder
// to the earliest month.
func placeLump(lump float64, weights map[string]float64) map[string]float64 {
	out := map[string]float64{}
	months := make([]string, 0, len(weights))
	var total float64
	for ym, w := range weights {
		if w > 0 {
			months = append(months, ym)
			total += w
		}
	}
	if len(months) == 0 || total <= 0 {
		return out
	}
	sort.Strings(months)
	placed := 0.0
	for _, ym := range months {
		out[ym] = math.Floor(lump * weights[ym] / total)
		placed += out[ym]
	}
	out[months[0]] += round2(lump - placed)
	return out
}

// sumMonths totals a per-month allocation over a selection; an empty
// selection means the whole thing.
func sumMonths(byMonth map[string]float64, months []string) float64 {
	if len(months) == 0 {
		var t float64
		for _, v := range byMonth {
			t += v
		}
		return t
	}
	var t float64
	for _, ym := range months {
		t += byMonth[ym]
	}
	return t
}

// monthlyLumpWeights fills every claim month, even when nobody submitted a
// log. Actual hours and estimates use the SAME unit (hours, not fractions).
func monthlyLumpWeights(all []TermMonth, actual, planned map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for _, m := range all {
		w := actual[m.YearMonth]
		if w <= 0 {
			w = planned[m.YearMonth]
		}
		if w <= 0 {
			w = 1
		}
		out[m.YearMonth] = w
	}
	return out
}

// placeMonthlyLump retains the calendar weighting but caps every unissued month
// at the monthly rate. Excess weight spills to the remaining months. Issued
// months are added unchanged by gradLumpSplit.
func placeMonthlyLump(amount, monthly float64, weights map[string]float64) map[string]float64 {
	out := map[string]float64{}
	open := map[string]float64{}
	for ym, w := range weights {
		if w > 0 {
			open[ym] = w
		}
	}
	if monthly <= 0 {
		return out
	}
	for amount > 0.005 && len(open) > 0 {
		proposal := placeLump(amount, open)
		capped := false
		for ym, v := range proposal {
			if v > monthly {
				out[ym] = monthly
				amount = round2(amount - monthly)
				delete(open, ym)
				capped = true
			}
		}
		if !capped {
			for ym, v := range proposal {
				out[ym] = v
			}
			break
		}
	}
	return out
}
