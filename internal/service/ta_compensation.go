package service

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
)

type TACompensationAmounts struct {
	EarnedBaht    float64 `json:"earned_baht"`
	ClaimableBaht float64 `json:"claimable_baht"`
	ShortfallBaht float64 `json:"shortfall_baht"`
}

type TACompensationMonth struct {
	YearMonth    string                 `json:"year_month"`
	Committed    *TACompensationAmounts `json:"committed"`
	Forecast     *TACompensationAmounts `json:"forecast"`
	Status       string                 `json:"status"`
	Finalized    bool                   `json:"finalized"`
	UnpaidTracks []string               `json:"unpaid_tracks,omitempty"`
}

// Only the caller's amounts cross this boundary: no names, identifiers or
// compensation figures of the other assistants sharing the course budget.
type TACompensation struct {
	CourseID          uuid.UUID              `json:"teaching_course_id"`
	Committed         *TACompensationAmounts `json:"committed"`
	Forecast          *TACompensationAmounts `json:"forecast"`
	Months            []TACompensationMonth  `json:"months"`
	HasPending        bool                   `json:"has_pending"`
	UnavailableReason string                 `json:"unavailable_reason,omitempty"`
	CalculatedAt      string                 `json:"calculated_at"`
}

func compensationAmounts(earned, claimable float64) TACompensationAmounts {
	earned, claimable = round2(earned), round2(claimable)
	return TACompensationAmounts{EarnedBaht: earned, ClaimableBaht: claimable, ShortfallBaht: round2(math.Max(0, earned-claimable))}
}

func ownHourlyCompensation(course *CourseSettlement, ta uuid.UUID) map[frozenKey]TACompensationAmounts {
	out := map[frozenKey]TACompensationAmounts{}
	for _, track := range []TrackSettlement{course.Regular, course.Special} {
		for _, p := range track.People {
			if p.TAID != ta || p.LumpBaht > 0 {
				continue
			}
			for _, m := range p.Months {
				k := frozenKey{ta: ta, ym: m.YearMonth, track: track.Track}
				v := out[k]
				out[k] = compensationAmounts(v.EarnedBaht+m.Baht, v.ClaimableBaht+m.PaidBaht)
			}
		}
	}
	return out
}

func (s *ExportService) ownLumpCompensation(ctx context.Context, courseID, ta uuid.UUID, approvedOnly bool) (map[string]TACompensationAmounts, error) {
	out := map[string]TACompensationAmounts{}
	var holder bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_request_assignments a
	 JOIN ta_requests r ON r.id=a.request_id AND r.status='approved'
	 JOIN sections sec ON sec.id=a.section_id
	 WHERE sec.teaching_course_id=$1 AND a.ta_id=$2 AND a.state<>'dropped'
	 AND sec.track='special' AND a.level::text IN ('master','phd'))`, courseID, ta).Scan(&holder); err != nil {
		return nil, err
	}
	if !holder {
		return out, nil
	}
	nominal, err := gradLumpInForce(ctx, s.pool, courseID)
	if err != nil {
		return nil, err
	}
	// Claimable money comes directly from the same split every document uses.
	paid, err := s.gradLumpByMonth(ctx, courseID, ta, nominal, approvedOnly)
	if err != nil {
		return nil, err
	}
	frozen, err := loadFrozenGradLump(ctx, s.pool, courseID, ta)
	if err != nil {
		return nil, err
	}
	if frozen.any() {
		nominal = frozen.basis
	}
	weights, err := s.gradLumpMonthWeights(ctx, courseID, ta, approvedOnly)
	if err != nil {
		return nil, err
	}
	// Compare the pre-budget rate only on open months. An issued document
	// never acquires a different historical rate after a settings change.
	var monthly float64
	if err := s.pool.QueryRow(ctx, `SELECT graduate_special_lumpsum FROM `+payRatesInForce).Scan(&monthly); err != nil {
		return nil, err
	}
	earned := placeMonthlyLump(math.Max(0, nominal-frozen.total), monthly, withoutFrozen(weights, frozen))
	for ym, amount := range frozen.months {
		earned[ym] = amount
	}
	for ym, amount := range earned {
		out[ym] = compensationAmounts(amount, paid[ym])
	}
	for ym, amount := range paid {
		if _, ok := out[ym]; !ok {
			out[ym] = compensationAmounts(amount, amount)
		}
	}
	return out, nil
}

func (s *ExportService) MyCompensation(ctx context.Context, ta, courseID uuid.UUID) (*TACompensation, error) {
	var allowed bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN user_roles ur ON ur.user_id=u.id AND ur.role='ta'
	 JOIN ta_request_assignments a ON a.ta_id=u.id AND a.state<>'dropped'
	 JOIN ta_requests r ON r.id=a.request_id AND r.status='approved'
	 JOIN sections sec ON sec.id=a.section_id
	 WHERE u.id=$1 AND u.is_active AND u.deleted_at IS NULL AND sec.teaching_course_id=$2)`, ta, courseID).Scan(&allowed); err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrForbidden
	}
	committed, err := s.SettleCourse(ctx, courseID)
	if err != nil {
		return nil, err
	}
	forecast, err := s.ForecastCourse(ctx, courseID)
	if err != nil {
		return nil, err
	}
	actual, planned := ownHourlyCompensation(committed, ta), ownHourlyCompensation(forecast, ta)
	frozen, err := loadFrozenMonths(ctx, s.pool, courseID)
	if err != nil {
		return nil, err
	}
	// The source ledger wins, including frozen cells with no current slot.
	for key, v := range frozen {
		if key.ta != ta {
			continue
		}
		actual[key] = compensationAmounts(v.earned, v.paid)
		planned[key] = actual[key]
	}
	statuses := map[string]string{}
	rows, err := s.pool.Query(ctx, `SELECT sp.year_month,st.status FROM submission_period_status st
	 JOIN submission_periods sp ON sp.id=st.submission_period_id
	 WHERE st.ta_id=$1 AND st.teaching_course_id=$2`, ta, courseID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ym, status string
		if err = rows.Scan(&ym, &status); err != nil {
			rows.Close()
			return nil, err
		}
		ym, err = gregorianYearMonth(ym)
		if err != nil {
			rows.Close()
			return nil, err
		}
		statuses[ym] = status
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	months := map[string]*TACompensationMonth{}
	get := func(ym string) *TACompensationMonth {
		if months[ym] == nil {
			status := statuses[ym]
			if status == "" {
				status = "pending"
			}
			months[ym] = &TACompensationMonth{YearMonth: ym, Status: status, Finalized: status == "exported" || status == "finance_sent", Committed: &TACompensationAmounts{}, Forecast: &TACompensationAmounts{}}
		}
		return months[ym]
	}
	missingStatement := false
	for _, source := range []struct {
		amounts  map[frozenKey]TACompensationAmounts
		forecast bool
	}{{actual, false}, {planned, true}} {
		for key, v := range source.amounts {
			m := get(key.ym)
			if m.Finalized && v.EarnedBaht > 0 {
				if _, ok := frozen[key]; !ok {
					missingStatement = true
				}
			}
			dest := m.Committed
			if source.forecast {
				dest = m.Forecast
				if v.EarnedBaht > 0 && v.ClaimableBaht == 0 {
					m.UnpaidTracks = append(m.UnpaidTracks, key.track)
				}
			}
			*dest = compensationAmounts(dest.EarnedBaht+v.EarnedBaht, dest.ClaimableBaht+v.ClaimableBaht)
		}
	}
	for _, source := range []struct {
		approved bool
		forecast bool
	}{{true, false}, {false, true}} {
		lumps, e := s.ownLumpCompensation(ctx, courseID, ta, source.approved)
		if e != nil {
			return nil, e
		}
		for ym, v := range lumps {
			m := get(ym)
			dest := m.Committed
			if source.forecast {
				dest = m.Forecast
				if v.EarnedBaht > 0 && v.ClaimableBaht == 0 {
					found := false
					for _, track := range m.UnpaidTracks {
						found = found || track == "special"
					}
					if !found {
						m.UnpaidTracks = append(m.UnpaidTracks, "special")
					}
				}
			}
			*dest = compensationAmounts(dest.EarnedBaht+v.EarnedBaht, dest.ClaimableBaht+v.ClaimableBaht)
		}
	}
	frozenLump, err := loadFrozenGradLump(ctx, s.pool, courseID, ta)
	if err != nil {
		return nil, err
	}
	for ym, status := range statuses {
		if status != "exported" && status != "finance_sent" {
			continue
		}
		known := false
		for key := range frozen {
			known = known || (key.ta == ta && key.ym == ym)
		}
		_, hasLump := frozenLump.months[ym]
		if !known && !hasLump {
			missingStatement = true
			get(ym)
		}
	}
	out := &TACompensation{CourseID: courseID, Committed: &TACompensationAmounts{}, Forecast: &TACompensationAmounts{}, Months: []TACompensationMonth{}, CalculatedAt: time.Now().UTC().Format(time.RFC3339)}
	for _, m := range months {
		if m.Committed.EarnedBaht == 0 && m.Forecast.EarnedBaht == 0 && m.Committed.ClaimableBaht == 0 && m.Forecast.ClaimableBaht == 0 {
			continue
		}
		*out.Committed = compensationAmounts(out.Committed.EarnedBaht+m.Committed.EarnedBaht, out.Committed.ClaimableBaht+m.Committed.ClaimableBaht)
		*out.Forecast = compensationAmounts(out.Forecast.EarnedBaht+m.Forecast.EarnedBaht, out.Forecast.ClaimableBaht+m.Forecast.ClaimableBaht)
		out.HasPending = out.HasPending || m.Committed.EarnedBaht != m.Forecast.EarnedBaht || m.Committed.ClaimableBaht != m.Forecast.ClaimableBaht
		out.Months = append(out.Months, *m)
	}
	sort.Slice(out.Months, func(i, j int) bool { return out.Months[i].YearMonth < out.Months[j].YearMonth })
	if missingStatement {
		out.Committed, out.Forecast = nil, nil
		out.UnavailableReason = "legacy_statement"
		// Do not present a recomputation as a historical per-person statement.
		for i := range out.Months {
			if out.Months[i].Finalized {
				out.Months[i].Committed, out.Months[i].Forecast = nil, nil
			}
		}
	}
	return out, nil
}
