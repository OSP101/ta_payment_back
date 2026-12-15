package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Use the same current-document gate for request decisions and appointment
// orders, including accounts whose profile was approved independently.
func approvedTADocumentsSQL(user string) string {
	return `EXISTS (SELECT 1 FROM ta_profiles readiness_profile WHERE readiness_profile.user_id = ` + user + ` AND readiness_profile.status = 'approved')
 AND NOT EXISTS (SELECT 1 FROM unnest(ta_required_doc_kinds(` + user + `)) required(kind)
 WHERE NOT EXISTS (SELECT 1 FROM ta_documents readiness_doc WHERE readiness_doc.user_id = ` + user + `
 AND readiness_doc.kind = required.kind AND readiness_doc.superseded_at IS NULL AND readiness_doc.status = 'approved'))`
}

func readyTAScheduleSQL(user, term string) string {
	return `((NOT (` + requiresClassScheduleSQL(user) + `) AND NOT EXISTS (SELECT 1 FROM ta_schedule_resubmissions z WHERE z.user_id=` + user + ` AND z.term_id=` + term + ` AND z.submitted_at IS NULL)) OR ta_has_class_schedule(` + user + `,` + term + `))`
}

// Missing prerequisites defer a decision; they do not reject the request or
// release its reserved quota. Both checks are reported independently.
func pendingTAReadiness(ctx context.Context, tx pgx.Tx, req, term uuid.UUID) ([]DecisionCheck, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT u.id, u.first_name || ' ' || u.last_name,
 (`+approvedTADocumentsSQL("u.id")+`), (`+readyTAScheduleSQL("u.id", "$2")+`)
 FROM ta_request_assignments a JOIN users u ON u.id=a.ta_id
 WHERE a.request_id=$1 AND a.state <> 'dropped' ORDER BY u.id`, req, term)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var checks []DecisionCheck
	for rows.Next() {
		var id uuid.UUID
		var name string
		var docs, schedule bool
		if err := rows.Scan(&id, &name, &docs, &schedule); err != nil {
			return nil, err
		}
		if !schedule {
			checks = append(checks, DecisionCheck{Rule: "schedule", TAName: name, Message: fmt.Sprintf("รอตารางเรียนของ %s ระบบจะพิจารณาเมื่อเอกสารผ่านอนุมัติครบและตารางเรียนเรียบร้อย", name)})
		}
		if !docs {
			checks = append(checks, DecisionCheck{Rule: "docs", TAName: name, Message: fmt.Sprintf("รอเอกสารของ %s ผ่านการอนุมัติจากเจ้าหน้าที่ครบทุกประเภทก่อนพิจารณาคำขอ TA", name)})
		}
	}
	return checks, rows.Err()
}

func savePendingReadiness(ctx context.Context, tx pgx.Tx, req uuid.UUID, checks []DecisionCheck) error {
	data, err := json.Marshal(checks)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE ta_requests SET decision_checks=$1::jsonb, updated_at=clock_timestamp() WHERE id=$2 AND decision_checks IS DISTINCT FROM $1::jsonb`, data, req)
	return err
}

// Review commits first. Failure here is retried by SweepPendingRequests;
// approving a file must not be reported as failed after it has committed.
func (s *DocsService) reevaluatePendingRequests(ctx context.Context, user uuid.UUID) {
	if s.requests == nil {
		return
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT tc.term_id FROM ta_requests r JOIN ta_request_assignments a ON a.request_id=r.id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE a.ta_id=$1 AND r.status='submitted'`, user)
	if err != nil {
		logReadinessRetry(user, err)
		return
	}
	var terms []uuid.UUID
	for rows.Next() {
		var term uuid.UUID
		if err = rows.Scan(&term); err != nil {
			break
		}
		terms = append(terms, term)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		logReadinessRetry(user, err)
		return
	}
	for _, term := range terms {
		if err = s.requests.ReevaluateForTA(ctx, user, term); err != nil {
			logReadinessRetry(user, err)
		}
	}
}

func logReadinessRetry(user uuid.UUID, err error) {
	log.Printf("TA %s: pending document decision will retry in sweep: %v", user, err)
}
