package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ta-payment-back/internal/audit"
)

const scheduleResubmissionReason = "ตารางเรียนถูกรีเซ็ต กรุณากรอกตารางให้ครบแล้วกดยืนยันเพื่อให้ระบบพิจารณาคำขอ TA ใหม่"

func pendingScheduleResubmission(ctx context.Context, q querier, user, term uuid.UUID) (*uuid.UUID, error) {
	var id uuid.UUID
	err := q.QueryRow(ctx, `SELECT reset_id FROM ta_schedule_resubmissions WHERE user_id=$1 AND term_id=$2 AND submitted_at IS NULL`, user, term).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}
func (s *WorkloadService) ConfirmScheduleResubmission(ctx context.Context, user, term, resetID uuid.UUID) error {
	if term == uuid.Nil || resetID == uuid.Nil {
		return Invalid("กรุณาโหลดตารางเรียนล่าสุดก่อนยืนยัน")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockScheduleChange(ctx, tx, user, term); err != nil {
		return err
	}
	var current uuid.UUID
	var completed bool
	if err = tx.QueryRow(ctx, `SELECT reset_id,submitted_at IS NOT NULL FROM ta_schedule_resubmissions WHERE user_id=$1 AND term_id=$2 FOR UPDATE`, user, term).Scan(&current, &completed); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Conflict("ไม่พบตารางเรียนที่รอยืนยันหลังรีเซ็ต")
		}
		return err
	}
	if current != resetID {
		return Conflict("ตารางเรียนถูกรีเซ็ตอีกครั้ง กรุณาโหลดข้อมูลล่าสุด")
	}
	// A retry acknowledges an already submitted timetable; it must not
	// recalculate approvals after work has subsequently progressed.
	if completed {
		return nil
	}
	if !completed {
		if why, e := scheduleLockedReason(ctx, tx, user, term); e != nil {
			return e
		} else if why != "" {
			return Conflict(why)
		}
		var hasRows bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_class_schedules WHERE user_id=$1 AND term_id=$2)`, user, term).Scan(&hasRows); err != nil {
			return err
		}
		if !hasRows {
			return Invalid("กรุณากรอกตารางเรียนให้ครบก่อนกดยืนยัน")
		}
		if _, err = tx.Exec(ctx, `UPDATE ta_schedule_resubmissions SET submitted_at=clock_timestamp() WHERE user_id=$1 AND term_id=$2`, user, term); err != nil {
			return err
		}
		if err = s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "ta_schedule.resubmitted", Entity: "user", EntityID: user.String(), After: map[string]any{"term_id": term, "reset_id": resetID}}); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if s.requests != nil {
		return s.requests.ReevaluateForTA(ctx, user, term)
	}
	return nil
}
