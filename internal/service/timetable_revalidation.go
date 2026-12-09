package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"ta-payment-back/internal/audit"
)

// Rejections preserve the original rows, timestamps and before-image. Locked
// finance rows are evidence for staff review; their settled figures never move.
func (s *TARequestService) reviewTimetableWorklogsTx(ctx context.Context, tx pgx.Tx, reqID uuid.UUID) (int, error) {
	rows, err := tx.Query(ctx, `SELECT w.id,to_jsonb(w),w.status::text,a.ta_id,r.teaching_course_id,tc.code,to_char(w.work_date,'YYYY-MM-DD'),to_char(w.start_time,'HH24:MI'),to_char(w.end_time,'HH24:MI'),
 ta_worklog_timetable_violation(w.assignment_id,w.work_date,w.start_time,w.end_time,w.activity),`+worklogMonthBlockedSQL("w", false)+`
 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id
 WHERE r.id=$1 ORDER BY w.id FOR UPDATE OF w`, reqID)
	if err != nil {
		return 0, err
	}
	type item struct {
		id, ta, course        uuid.UUID
		before                []byte
		status, reason        string
		code, day, start, end string
		locked                bool
	}
	var all []item
	for rows.Next() {
		var x item
		if err = rows.Scan(&x.id, &x.before, &x.status, &x.ta, &x.course, &x.code, &x.day, &x.start, &x.end, &x.reason, &x.locked); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, x)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	changed := 0
	for _, x := range all {
		if x.reason == "" {
			tag, e := tx.Exec(ctx, `UPDATE ta_worklog_timetable_reviews SET resolved_at=clock_timestamp(),last_checked_at=clock_timestamp() WHERE worklog_id=$1 AND resolved_at IS NULL`, x.id)
			if e != nil {
				return changed, e
			}
			if tag.RowsAffected() > 0 {
				changed++
				if err = s.aud.LogTx(ctx, tx, audit.Entry{Action: "worklog.timetable_cleared", Entity: "work_log", EntityID: x.id.String(), After: map[string]any{"resolved": true}}); err != nil {
					return changed, err
				}
			}
			continue
		}
		tag, e := tx.Exec(ctx, `INSERT INTO ta_worklog_timetable_reviews(worklog_id,reason,finance_locked) VALUES($1,$2,$3)
 ON CONFLICT(worklog_id) DO UPDATE SET reason=EXCLUDED.reason,finance_locked=EXCLUDED.finance_locked,last_checked_at=clock_timestamp(),resolved_at=NULL
 WHERE ta_worklog_timetable_reviews.resolved_at IS NOT NULL OR ta_worklog_timetable_reviews.reason IS DISTINCT FROM EXCLUDED.reason OR ta_worklog_timetable_reviews.finance_locked IS DISTINCT FROM EXCLUDED.finance_locked`, x.id, x.reason, x.locked)
		if e != nil {
			return changed, e
		}
		fresh := tag.RowsAffected() > 0
		returned := !x.locked && (x.status == "submitted" || x.status == "approved")
		if returned {
			if _, err = tx.Exec(ctx, `UPDATE work_logs SET status='rejected',reject_reason=$2,rejected_by_role='staff' WHERE id=$1`, x.id, x.reason); err != nil {
				return changed, err
			}
		}
		if !fresh && !returned {
			continue
		}
		changed++
		event := "worklog.timetable_invalid"
		if returned {
			event = "worklog.timetable_returned"
		}
		if x.locked {
			event = "worklog.timetable_finance_review"
		}
		if err = s.aud.LogTx(ctx, tx, audit.Entry{Action: event, Entity: "work_log", EntityID: x.id.String(), Before: json.RawMessage(x.before), After: map[string]any{"reason": x.reason, "finance_locked": x.locked, "returned": returned}, Note: x.reason}); err != nil {
			return changed, err
		}
		title := "ตรวจตารางเรียนใหม่: บันทึกเวลาที่ผิดเงื่อนไข"
		body := fmt.Sprintf("%s วันที่ %s %s–%s: %s", x.code, thaiLongDateISO(x.day), x.start, x.end, x.reason)
		if returned {
			body += " ระบบตีกลับรายการนี้แล้ว กรุณาแก้ไขก่อนส่งใหม่"
		}
		if x.locked {
			body += " เอกสารเบิกจ่ายถูกส่งออกแล้ว ให้เจ้าหน้าที่ตรวจสอบเอกสารเดิมก่อนดำเนินการ"
		}
		if _, err = tx.Exec(ctx, `INSERT INTO notifications(id,user_id,channel,title,body,link) SELECT gen_random_uuid(),user_id,'in_app',$2,$3,CASE WHEN user_id=$1 THEN $4 WHEN EXISTS(SELECT 1 FROM support_agents sa WHERE sa.user_id=q.user_id) THEN '/staff/payouts/'||($5::uuid)::text ELSE '/lecturer/courses/'||($5::uuid)::text||'/request' END FROM (SELECT $1::uuid AS user_id UNION SELECT lecturer_id FROM teaching_lecturers WHERE teaching_course_id=$5 UNION SELECT user_id FROM support_agents WHERE $6) q`, x.ta, title, body, "/ta/courses/"+x.course.String()+"/worklog", x.course, x.locked); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// Revision is read BEFORE work begins and acknowledged only on success. A save
// racing the check therefore remains queued, even if it lands between requests.
func (s *TARequestService) SweepTimetableRevalidations(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT q.ta_id,q.term_id,q.revision FROM ta_timetable_revalidations q WHERE q.checked_revision<q.revision AND NOT EXISTS(SELECT 1 FROM ta_schedule_resubmissions z WHERE z.user_id=q.ta_id AND z.term_id=q.term_id AND z.submitted_at IS NULL) ORDER BY q.changed_at LIMIT 200`)
	if err != nil {
		return 0, err
	}
	type job struct {
		ta, term uuid.UUID
		revision int64
	}
	var all []job
	for rows.Next() {
		var j job
		if err = rows.Scan(&j.ta, &j.term, &j.revision); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, j)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	done := 0
	var failures []error
	for _, j := range all {
		if err = s.ReevaluateForTA(ctx, j.ta, j.term); err != nil {
			failures = append(failures, fmt.Errorf("timetable %s/%s: %w", j.ta, j.term, err))
			continue
		}
		if _, err = s.pool.Exec(ctx, `UPDATE ta_timetable_revalidations SET checked_revision=GREATEST(checked_revision,$3),checked_at=clock_timestamp() WHERE ta_id=$1 AND term_id=$2`, j.ta, j.term, j.revision); err != nil {
			failures = append(failures, err)
			continue
		}
		done++
	}
	return done, errors.Join(failures...)
}

func lockRelatedTimetables(ctx context.Context, tx pgx.Tx, ta, term uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT x::text||'/'||$2::text FROM (SELECT $1::uuid AS x UNION SELECT peer.ta_id FROM ta_request_assignments peer WHERE peer.request_id IN (SELECT a.request_id FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE a.ta_id=$1 AND tc.term_id=$2)) q ORDER BY 1`, ta, term)
	if err != nil {
		return err
	}
	var keys []string
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, key := range keys {
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,177))`, key); err != nil {
			return err
		}
	}
	return nil
}

func lockWorklogTimetables(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT a.ta_id::text||'/'||tc.term_id::text FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE a.id=ANY($1) ORDER BY 1`, ids)
	if err != nil {
		return err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err = rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,177))`, k); err != nil {
			return err
		}
	}
	return nil
}
