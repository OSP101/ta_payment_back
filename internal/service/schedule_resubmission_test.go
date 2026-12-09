package service

import (
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"strings"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/testutil"
	"testing"
	"time"
)

func TestScheduleResubmission_ResetWithdrawsApprovalUntilExplicitConfirmation(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(1, "09:00", "12:00")
	in := f.createInput()
	in.Assignments[0].Workload.CheckWorkHrs = 1
	r, err := f.Req.Create(f.ctx, f.LecturerID, in)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity) VALUES(gen_random_uuid(),$1,CURRENT_DATE,'13:00','14:00',1,'lab')`, f.assignmentID(r.ID))
	s := &WorkloadService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}
	if err = s.ResetTAData(f.ctx, f.StaffID, f.TAID, ResetTADataInput{Schedule: true, TermID: f.TermID, Reason: "incorrect timetable"}); err != nil {
		t.Fatal(err)
	}
	if f.status(r.ID) != "submitted" {
		t.Fatal("approval survived reset")
	}
	state, reason := f.assignmentState(r.ID)
	if state != "active" || reason != nil {
		t.Fatalf("stale verdict %s %v", state, reason)
	}
	access, err := s.ScheduleChangeAccess(f.ctx, f.TAID, f.TermID)
	if err != nil || !access.NeedsResubmission || access.ResubmissionID == nil {
		t.Fatalf("missing reset marker: %+v %v", access, err)
	}
	id := *access.ResubmissionID
	if err = s.ConfirmScheduleResubmission(f.ctx, f.TAID, f.TermID, id); err == nil {
		t.Fatal("empty timetable confirmed")
	}
	if err = f.Req.ReevaluateForTA(f.ctx, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	if f.status(r.ID) != "submitted" {
		t.Fatal("empty timetable reapproved")
	}
	if err = f.Svc.Submit(f.ctx, f.TAID, f.assignmentID(r.ID)); err == nil {
		t.Fatal("draft submitted while waiting")
	}
	if err = s.SaveOwnClasses(f.ctx, f.TAID, f.TermID, []ClassBlock{{CourseCode: "NEW101", CourseName: "REG", DayOfWeek: 3, StartTime: "09:00", EndTime: "12:00"}}, true); err != nil {
		t.Fatal(err)
	}
	if f.status(r.ID) != "submitted" {
		t.Fatal("autosave reapproved a partial timetable")
	}
	if _, err = f.Req.SweepPendingRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(r.ID) != "submitted" {
		t.Fatal("periodic sweep bypassed confirmation")
	}
	if err = s.ConfirmScheduleResubmission(f.ctx, f.TAID, f.TermID, id); err != nil {
		t.Fatal(err)
	}
	if f.status(r.ID) != "approved" {
		t.Fatalf("confirmed request=%s", f.status(r.ID))
	}
	if err = s.ConfirmScheduleResubmission(f.ctx, f.TAID, f.TermID, id); err != nil {
		t.Fatal("retry", err)
	}
	var drafts int
	if err = f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM work_logs WHERE assignment_id=$1 AND status='draft'`, f.assignmentID(r.ID)).Scan(&drafts); err != nil || drafts != 1 {
		t.Fatal("draft history changed", err)
	}
}
func TestScheduleResubmission_LegacyRecoveryReopensAppointedTAWithoutDeletingHistory(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(1, "09:00", "12:00")
	in := f.createInput()
	in.Assignments[0].Workload.CheckWorkHrs = 1
	r, err := f.Req.Create(f.ctx, f.LecturerID, in)
	if err != nil {
		t.Fatal(err)
	}
	f.addAppointmentOrder()
	// Reproduce the pre-upgrade reset: rows vanished but approval was retained.
	f.exec(`DELETE FROM ta_class_schedules WHERE user_id=$1 AND term_id=$2`, f.TAID, f.TermID)
	f.exec(`INSERT INTO audit_logs(actor_id,action,entity,entity_id,"after") VALUES($1,'ta_data.reset','user',$2,jsonb_build_object('schedule',true,'term_id',$3::text))`, f.StaffID, f.TAID.String(), f.TermID.String())
	sql, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "0178_schedule_resubmission.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	recovery := string(sql)[strings.Index(string(sql), "-- Recover legacy"):]
	f.exec(recovery)
	if f.status(r.ID) != "submitted" {
		t.Fatal("legacy approval not withdrawn")
	}
	courses, e := (&TeachingService{pool: f.Pool}).ListForTA(f.ctx, f.TAID, &f.TermID)
	if e != nil || len(courses) != 0 {
		t.Fatalf("pending courses still active: %v %v", courses, e)
	}
	waiting, e := f.Req.ListPendingForTA(f.ctx, f.TAID)
	if e != nil || len(waiting) != 1 || !waiting[0].RequiresResubmission || !waiting[0].WaitingOnMe {
		t.Fatalf("pending card: %+v %v", waiting, e)
	}

	s := &WorkloadService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}
	access, err := s.ScheduleChangeAccess(f.ctx, f.TAID, f.TermID)
	if err != nil || !access.AppointmentIssued || !access.NeedsResubmission || access.CanRequest {
		t.Fatalf("access=%+v %v", access, err)
	}
	if why, err := s.OwnScheduleLockedReason(f.ctx, f.TAID, f.TermID); err != nil || why != "" {
		t.Fatal("appointed student cannot refill", why, err)
	}
	if f.attendanceHrs(r.ID) != 2 {
		t.Fatal("declared workload not restored for reevaluation")
	}
	if err = s.SaveOwnClasses(f.ctx, f.TAID, f.TermID, []ClassBlock{{CourseCode: "NEW101", DayOfWeek: 3, StartTime: "09:00", EndTime: "12:00"}}, true); err != nil {
		t.Fatal(err)
	}
	if f.status(r.ID) != "submitted" {
		t.Fatal("refill autosave bypassed confirmation")
	}
	if err = s.ConfirmScheduleResubmission(f.ctx, f.TAID, f.TermID, *access.ResubmissionID); err != nil {
		t.Fatal(err)
	}
	if f.status(r.ID) != "approved" {
		t.Fatal("refill did not reapprove")
	}
	var n int
	if err = f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM appointment_order_items WHERE ta_id=$1`, f.TAID).Scan(&n); err != nil || n != 1 {
		t.Fatal("order history changed")
	}
	if why, err := s.OwnScheduleLockedReason(f.ctx, f.TAID, f.TermID); err != nil || why == "" {
		t.Fatal("appointment lock did not resume", why, err)
	}
}
func TestScheduleResubmission_ProgressedResetIsAtomicAndStaleConfirmationFails(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(3, "09:00", "12:00")
	r, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	s := &WorkloadService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}
	if err = s.ResetTAData(f.ctx, f.StaffID, f.TAID, ResetTADataInput{Schedule: true, TermID: f.TermID, Reason: "reset"}); err != nil {
		t.Fatal(err)
	}
	a, _ := s.ScheduleChangeAccess(f.ctx, f.TAID, f.TermID)
	if err = s.ConfirmScheduleResubmission(f.ctx, f.TAID, f.TermID, uuid.New()); err == nil {
		t.Fatal("wrong reset id accepted")
	}
	if err = s.SaveOwnClasses(f.ctx, f.TAID, f.TermID, []ClassBlock{{CourseCode: "NEW101", DayOfWeek: 3, StartTime: "09:00", EndTime: "12:00"}}, true); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfirmScheduleResubmission(f.ctx, f.TAID, f.TermID, *a.ResubmissionID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status,submitted_at) VALUES(gen_random_uuid(),$1,CURRENT_DATE,'13:00','14:00',1,'lab','submitted',now())`, f.assignmentID(r.ID))
	f.exec(`UPDATE section_schedules SET day_of_week=3 WHERE section_id=$1 AND kind='lecture'`, f.SectionID)
	if err = s.ConfirmScheduleResubmission(f.ctx, f.TAID, f.TermID, *a.ResubmissionID); err != nil {
		t.Fatal(err)
	}
	if state, _ := f.assignmentState(r.ID); state != "active" {
		t.Fatal("confirmation retry changed a progressed verdict")
	}
	if err = s.ResetTAData(f.ctx, f.StaffID, f.TAID, ResetTADataInput{Schedule: true, TermID: f.TermID, Reason: "reset again"}); err == nil {
		t.Fatal("reset after submission")
	}
	if f.status(r.ID) != "approved" {
		t.Fatal("failed reset changed approval")
	}
	rows, err := s.ListClasses(f.ctx, f.TAID, f.TermID)
	if err != nil || len(rows) != 1 {
		t.Fatal("failed reset lost classes", err)
	}
}

func TestScheduleResubmission_ResetSerializesAPreviouslyStartedSubmission(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(3, "09:00", "12:00")
	r, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity) VALUES(gen_random_uuid(),$1,CURRENT_DATE,'13:00','14:00',1,'lab')`, f.assignmentID(r.ID))
	tx, err := f.Pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = lockScheduleChange(f.ctx, tx, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `DELETE FROM ta_class_schedules WHERE user_id=$1 AND term_id=$2`, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `SELECT ta_wait_for_replacement_schedule($1,$2,$3,'reset')`, f.TAID, f.TermID, f.StaffID); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, e := f.Pool.Exec(f.ctx, `UPDATE work_logs SET status='submitted',submitted_at=now() WHERE assignment_id=$1`, f.assignmentID(r.ID))
		result <- e
	}()
	select {
	case e := <-result:
		t.Fatalf("submission bypassed reset lock %v", e)
	case <-time.After(100 * time.Millisecond):
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-result:
		if e == nil {
			t.Fatal("old submission proceeded after reset")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("submission did not finish")
	}
	if f.status(r.ID) != "submitted" {
		t.Fatal("request not awaiting schedule")
	}
}
func TestScheduleResubmission_LegacyPeerProgressPreventsSharedRequestWithdrawal(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(3, "09:00", "12:00")
	r, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	peer := f.insertUser("ta", "peer")
	assignment := uuid.New()
	f.exec(`INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level) VALUES($1,$2,$3,$4,'undergrad')`, assignment, r.ID, f.SectionID, peer)
	f.exec(`INSERT INTO ta_workload_forms(assignment_id,lab_hrs) VALUES($1,2)`, assignment)
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status,submitted_at) VALUES(gen_random_uuid(),$1,CURRENT_DATE,'13:00','14:00',1,'lab','submitted',now())`, assignment)
	s := &WorkloadService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}
	if err = s.ResetTAData(f.ctx, f.StaffID, f.TAID, ResetTADataInput{Schedule: true, TermID: f.TermID, Reason: "reset"}); err == nil {
		t.Fatal("shared request with submitted peer was reset")
	}
	if f.status(r.ID) != "approved" {
		t.Fatal("shared approval changed")
	}
	rows, err := s.ListClasses(f.ctx, f.TAID, f.TermID)
	if err != nil || len(rows) != 1 {
		t.Fatal("failed reset removed timetable")
	}
}
