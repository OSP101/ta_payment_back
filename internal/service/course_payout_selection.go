package service

import (
	"context"
	"github.com/google/uuid"
)

// CoursePayoutSelection keeps preview and issuance on the same course/month.
// Historical fiscal documents retain their original multi-month scope.
type CoursePayoutSelection struct {
	Months       []string
	PeriodClosed bool
	Archived     bool
}

func (s *ExportService) CoursePayoutSelection(ctx context.Context, course uuid.UUID, requested []string) (*CoursePayoutSelection, error) {
	months, err := s.ResolveCourseMonths(ctx, course, requested)
	if err != nil {
		return nil, err
	}
	var term uuid.UUID
	if err = s.pool.QueryRow(ctx, `SELECT term_id FROM teaching_courses WHERE id=$1`, course).Scan(&term); err != nil {
		return nil, err
	}
	legacy, err := s.LegacyPayoutMonths(ctx, term)
	if err != nil {
		return nil, err
	}
	old := len(months) > 0
	for _, month := range months {
		old = old && legacy[month]
	}
	if !old && (len(requested) != 1 || len(months) != 1) {
		return nil, Invalid("กรุณาเลือกเดือนที่จะเบิกหนึ่งเดือน")
	}
	out := &CoursePayoutSelection{Months: months, PeriodClosed: old}
	if !old {
		out.PeriodClosed, err = s.MonthlyPayoutClosed(ctx, term, months[0])
		if err != nil {
			return nil, err
		}
	}
	archive, err := s.archivedForSlice(ctx, course, months)
	if err != nil {
		return nil, err
	}
	out.Archived = archive != nil
	return out, nil
}
