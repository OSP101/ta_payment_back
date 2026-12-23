package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ResolveMonthlyPayoutMonth never interprets an empty selection as the term.
func (s *ExportService) ResolveMonthlyPayoutMonth(ctx context.Context, term uuid.UUID, months []string) (string, error) {
	if len(months) != 1 {
		return "", Invalid("กรุณาเลือกเดือนที่จะเบิกหนึ่งเดือน")
	}
	date, err := time.Parse("2006-01", months[0])
	if err != nil || date.Format("2006-01") != months[0] {
		return "", Invalid("รูปแบบเดือนไม่ถูกต้อง")
	}
	all, err := s.TermMonths(ctx, term)
	if err != nil {
		return "", err
	}
	for _, m := range all {
		if m.YearMonth == months[0] {
			return months[0], nil
		}
	}
	return "", Invalid("เดือนไม่อยู่ในภาคเรียนนี้")
}

type MonthlyPayoutReadiness struct {
	YearMonth    string          `json:"year_month"`
	Ready        bool            `json:"ready"`
	PeriodClosed bool            `json:"period_closed"`
	Reprint      bool            `json:"reprint"`
	Legacy       bool            `json:"legacy"`
	CourseCount  int             `json:"course_count"`
	Blockers     []ExportBlocker `json:"blockers"`
}

// A read-only explanation of the SAME selected-month gates used by issue.
func (s *ExportService) MonthlyPayoutReadiness(ctx context.Context, term uuid.UUID, months []string) (*MonthlyPayoutReadiness, error) {
	ym, err := s.ResolveMonthlyPayoutMonth(ctx, term, months)
	if err != nil {
		return nil, err
	}
	out := &MonthlyPayoutReadiness{YearMonth: ym, Blockers: []ExportBlocker{}}
	legacy, err := s.LegacyPayoutMonths(ctx, term)
	if err != nil {
		return nil, err
	}
	out.Legacy = legacy[ym]
	if out.Legacy {
		return out, nil
	}
	var at time.Time
	var courses []uuid.UUID
	err = s.pool.QueryRow(ctx, `SELECT generated_at,course_ids FROM monthly_payout_batches WHERE term_id=$1 AND year_month=$2 ORDER BY version DESC LIMIT 1`, term, ym).Scan(&at, &courses)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	if err == nil {
		current, e := s.MonthlyArchiveCurrent(ctx, ym, at, courses)
		if e != nil {
			return nil, e
		}
		if current {
			out.Ready = true
			out.Reprint = true
			out.CourseCount = len(courses)
			return out, nil
		}
	}
	out.PeriodClosed, err = s.MonthlyPayoutClosed(ctx, term, ym)
	if err != nil {
		return nil, err
	}
	ids, err := s.PayoutMonthCourses(ctx, term, ym)
	if err != nil {
		return nil, err
	}
	out.CourseCount = len(ids)
	seen := map[string]bool{}
	add := func(b ExportBlocker) {
		key := fmt.Sprintf("%s/%s/%s/%v", b.Kind, b.CourseCode, b.TAName, b.Months)
		if !seen[key] {
			out.Blockers = append(out.Blockers, b)
			seen[key] = true
		}
	}
	for _, id := range ids {
		archived, e := s.archivedForSlice(ctx, id, months)
		if e != nil {
			return nil, e
		}
		if archived != nil && archived.FileAvailable {
			continue
		}
		var code string
		if err = s.pool.QueryRow(ctx, `SELECT code FROM teaching_courses WHERE id=$1`, id).Scan(&code); err != nil {
			return nil, err
		}
		blockers, e := s.CourseExportBlockers(ctx, id, months)
		if e != nil {
			return nil, e
		}
		for _, b := range blockers {
			b.CourseCode = code
			add(b)
		}
		zero, entered, e := studentCountState(ctx, s.pool, id)
		if e != nil {
			return nil, e
		}
		if zero {
			issue := "วิชานี้ไม่มีนักศึกษาลงทะเบียน"
			if !entered {
				issue = "ยังไม่ได้กรอกจำนวนนักศึกษา"
			}
			add(ExportBlocker{Kind: "student_count", CourseCode: code, Issue: issue})
		}
	}
	// Include submitted work on courses that have no approved claim yet, but
	// never inspect another month's pending work.
	for _, level := range []string{"undergrad", "graduate"} {
		bs, e := s.TermExportBlockers(ctx, term, months, level)
		if e != nil {
			return nil, e
		}
		for _, b := range bs {
			if b.Kind != "not_exported" {
				add(b)
			}
		}
	}
	out.Ready = out.PeriodClosed && out.CourseCount > 0 && len(out.Blockers) == 0
	return out, nil
}

type MonthlyPayoutBatch struct {
	ID              uuid.UUID  `json:"id"`
	YearMonth       string     `json:"year_month"`
	Version         int        `json:"version"`
	FileName        string     `json:"file_name"`
	CourseCount     int        `json:"course_count"`
	TotalBaht       float64    `json:"total_baht"`
	GeneratedBy     *uuid.UUID `json:"generated_by"`
	GeneratedByName string     `json:"generated_by_name"`
	GeneratedAt     time.Time  `json:"generated_at"`
	Downloadable    bool       `json:"downloadable"`
}
type MonthlyPayoutEvent struct {
	ID        int64      `json:"id"`
	At        time.Time  `json:"at"`
	ActorID   *uuid.UUID `json:"actor_id"`
	ActorName string     `json:"actor_name"`
	Action    string     `json:"action"`
	Version   int        `json:"version"`
	Formats   string     `json:"formats"`
}
type MonthlyPayoutHistory struct {
	Batches []MonthlyPayoutBatch `json:"batches"`
	Events  []MonthlyPayoutEvent `json:"events"`
	HasMore bool                 `json:"has_more"`
}

// Return only document activity for the requested term/month. No storage
// keys, IPs, sessions, or the unrestricted audit payload cross this boundary.
func (s *ExportService) MonthlyPayoutHistory(ctx context.Context, term uuid.UUID, ym string, offset int) (*MonthlyPayoutHistory, error) {
	if offset < 0 || offset > 100000 {
		return nil, Invalid("หน้าประวัติไม่ถูกต้อง")
	}
	if d, e := time.Parse("2006-01", ym); e != nil || d.Format("2006-01") != ym {
		return nil, Invalid("รูปแบบเดือนไม่ถูกต้อง")
	}
	var exists bool
	if e := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM academic_terms WHERE id=$1)`, term).Scan(&exists); e != nil {
		return nil, e
	}
	if !exists {
		return nil, ErrNotFound
	}
	out := &MonthlyPayoutHistory{Batches: []MonthlyPayoutBatch{}, Events: []MonthlyPayoutEvent{}}
	rows, err := s.pool.Query(ctx, `SELECT b.id,b.year_month,b.version,b.file_name,cardinality(b.course_ids),b.total_baht,b.generated_by,
 COALESCE(NULLIF((SELECT a.after->>'actor_name' FROM audit_logs a WHERE a.entity='academic_term' AND a.entity_id=$1::uuid::text AND a.action='export.month' AND a.after->>'month'=$2 AND a.after->>'version'=b.version::text ORDER BY a.at DESC,a.id DESC LIMIT 1),''),NULLIF(trim(u.first_name||' '||u.last_name),''),'ไม่ทราบชื่อผู้กระทำ'),b.generated_at,b.file_path<>''
 FROM monthly_payout_batches b LEFT JOIN users u ON u.id=b.generated_by
 WHERE b.term_id=$1 AND b.year_month=$2 ORDER BY b.version DESC,b.id LIMIT 51 OFFSET $3`, term, ym, offset)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var b MonthlyPayoutBatch
		if err = rows.Scan(&b.ID, &b.YearMonth, &b.Version, &b.FileName, &b.CourseCount, &b.TotalBaht, &b.GeneratedBy, &b.GeneratedByName, &b.GeneratedAt, &b.Downloadable); err != nil {
			rows.Close()
			return nil, err
		}
		out.Batches = append(out.Batches, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(out.Batches) > 50 {
		out.HasMore = true
		out.Batches = out.Batches[:50]
	}
	rows, err = s.pool.Query(ctx, `SELECT a.id,a.at,a.actor_id,COALESCE(NULLIF(a.after->>'actor_name',''),NULLIF(trim(u.first_name||' '||u.last_name),''),'ไม่ทราบชื่อผู้กระทำ'),a.action,
 CASE WHEN a.after->>'version' ~ '^[0-9]{1,9}$' THEN (a.after->>'version')::int ELSE 0 END,COALESCE(a.after->>'formats','')
 FROM audit_logs a LEFT JOIN users u ON u.id=a.actor_id
 WHERE a.entity='academic_term' AND a.entity_id=$1 AND a.after->>'month'=$2
 AND a.action IN ('export.month','export.month_revision','export.month_reprint')
 ORDER BY a.at DESC,a.id DESC LIMIT 51 OFFSET $3`, term.String(), ym, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e MonthlyPayoutEvent
		if err = rows.Scan(&e.ID, &e.At, &e.ActorID, &e.ActorName, &e.Action, &e.Version, &e.Formats); err != nil {
			return nil, err
		}
		out.Events = append(out.Events, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(out.Events) > 50 {
		out.HasMore = true
		out.Events = out.Events[:50]
	}
	return out, nil
}
