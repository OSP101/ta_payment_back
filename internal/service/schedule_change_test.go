package service

import (
	"github.com/google/uuid"
	"strings"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/support"
	"testing"
	"time"
)

func changeFixture(t *testing.T) (*requestFixture, *WorkloadService, uuid.UUID) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(1, "09:00", "12:00")
	in := f.createInput()
	in.Assignments[0].Workload.CheckWorkHrs = 1
	res, err := f.Req.Create(f.ctx, f.LecturerID, in)
	if err != nil {
		t.Fatal(err)
	}
	f.addAppointmentOrder()
	f.exec(`INSERT INTO support_agents(user_id,granted_by) VALUES($1,$1)`, f.StaffID)
	return f, &WorkloadService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}, res.ID
}
func changeInput(t *testing.T, f *requestFixture, s *WorkloadService, action string) ScheduleChangeInput {
	t.Helper()
	blocks, err := s.ListClasses(f.ctx, f.TAID, f.TermID)
	if err != nil {
		t.Fatal(err)
	}
	in := ScheduleChangeInput{ClientID: uuid.New(), TermID: f.TermID, CourseCode: "OWN101", Action: action, Reason: "กรอกวันเรียนผิด แนบตาราง REG ฉบับปัจจุบัน"}
	if action == "edit" {
		in.Proposed = blocks
		in.Proposed[0].DayOfWeek = 3
	}
	return in
}
func changeEvidence() support.Attachment {
	return support.Attachment{ID: uuid.New(), Filename: "reg.pdf", MIME: "application/pdf", Size: 100, Key: "support/test-reg.pdf"}
}
func TestScheduleChange_ApprovedAtomicallyRestoresHoursAndNotifies(t *testing.T) {
	f, s, req := changeFixture(t)
	in := changeInput(t, f, s, "edit")
	r, used, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil || !used {
		t.Fatalf("create: %v", err)
	}
	if state, _ := f.assignmentState(req); state != "trimmed" {
		t.Fatal("submission changed timetable")
	}
	retry, reused, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil || reused || retry.ID != r.ID {
		t.Fatalf("retry: %v", err)
	}
	if err = s.DecideScheduleChange(f.ctx, f.LecturerID, r.TicketID, "approved", ""); err == nil {
		t.Fatal("lecturer approved request")
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err != nil {
		t.Fatal(err)
	}
	if state, _ := f.assignmentState(req); state != "active" {
		t.Fatalf("state=%s", state)
	}
	if h := f.attendanceHrs(req); h != 2 {
		t.Fatalf("hours=%v", h)
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err == nil {
		t.Fatal("double decision")
	}
	rows, err := s.ListScheduleChanges(f.ctx, f.TAID, f.TermID)
	if err != nil || len(rows) != 1 || rows[0].Status != "approved" {
		t.Fatalf("history=%v %v", rows, err)
	}
	var notices int
	if err = f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM notifications WHERE link=$1`, "/support/tickets/"+r.TicketID.String()).Scan(&notices); err != nil || notices < 2 {
		t.Fatalf("notifications=%d %v", notices, err)
	}
	if err = f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM appointment_order_items WHERE ta_id=$1`, f.TAID).Scan(&notices); err != nil || notices != 1 {
		t.Fatal("appointment history changed")
	}
}
func TestScheduleChange_DeletionRejectionAndEvidenceProtected(t *testing.T) {
	f, s, _ := changeFixture(t)
	in := changeInput(t, f, s, "delete")
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "rejected", ""); err == nil {
		t.Fatal("rejection without reason")
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "rejected", "หลักฐานไม่ตรงกับรายวิชา"); err != nil {
		t.Fatal(err)
	}
	blocks, _ := s.ListClasses(f.ctx, f.TAID, f.TermID)
	if len(blocks) != 1 {
		t.Fatal("rejection changed schedule")
	}
	sup := support.New(f.Pool)
	messages, err := sup.Messages(f.ctx, f.TAID, r.TicketID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sup.Mutate(f.ctx, f.TAID, r.TicketID, messages.Messages[0].ID, "withdraw", "", "", messages.Messages[0].Revision); err == nil {
		t.Fatal("evidence withdrawn")
	}
	in.ClientID = uuid.New()
	r, _, err = s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err != nil {
		t.Fatal(err)
	}
	blocks, _ = s.ListClasses(f.ctx, f.TAID, f.TermID)
	if len(blocks) != 0 {
		t.Fatal("course not removed")
	}
	if err = f.Svc.assertOwnClassScheduleFilled(f.ctx, f.TAID, f.TermID); err != nil {
		t.Fatalf("approved empty timetable is still missing: %v", err)
	}
	if err = f.Req.checkTASchedule(f.ctx, f.Pool, f.TAID, f.TermID, "TA"); err != nil {
		t.Fatal(err)
	}

}
func TestScheduleChange_CurrentCourseAppointmentAndStaffPathRequired(t *testing.T) {
	f, s, _ := changeFixture(t)
	in := changeInput(t, f, s, "delete")
	in.CourseCode = "NOTINREG"
	if _, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64)); err == nil {
		t.Fatal("arbitrary course accepted")
	}
	in.CourseCode = "OWN101"
	bad := changeEvidence()
	bad.MIME = "image/png"
	if _, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, bad, strings.Repeat("a", 64)); err == nil {
		t.Fatal("non-PDF accepted")
	}
	if err := s.ReplaceClassesForTA(f.ctx, f.StaffID, f.TAID, f.TermID, nil); err == nil {
		t.Fatal("staff bypassed request")
	}
	if err := s.ResetTAData(f.ctx, f.StaffID, f.TAID, ResetTADataInput{Schedule: true, TermID: f.TermID, Reason: "reset"}); err == nil {
		t.Fatal("reset bypassed request")
	}
	f.exec(`DELETE FROM appointment_order_items WHERE ta_id=$1`, f.TAID)
	if _, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64)); err == nil {
		t.Fatal("request before appointment")
	}
}
func TestScheduleChange_ProgressLocksSubmissionDecisionAndWithdrawal(t *testing.T) {
	f, s, req := changeFixture(t)
	in := changeInput(t, f, s, "delete")
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status,submitted_at) VALUES(gen_random_uuid(),$1,CURRENT_DATE,'13:00','14:00',1,'lab','submitted',now())`, f.assignmentID(req))
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err == nil {
		t.Fatal("approved after submission")
	}
	if err = s.DecideScheduleChange(f.ctx, f.TAID, r.TicketID, "cancelled", ""); err == nil {
		t.Fatal("withdrawn after submission")
	}
	in.ClientID = uuid.New()
	if _, _, err = s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64)); err == nil {
		t.Fatal("created after submission")
	}
	if _, err = f.Pool.Exec(f.ctx, `DELETE FROM ta_class_schedules WHERE user_id=$1`, f.TAID); err == nil {
		t.Fatal("database progress guard bypassed")
	}
	f.exec(`DELETE FROM work_logs WHERE assignment_id=$1`, f.assignmentID(req))
	if err = s.DecideScheduleChange(f.ctx, f.TAID, r.TicketID, "cancelled", ""); err == nil {
		t.Fatal("deleting sent logs unlocked correction history")
	}
	if err = f.Req.UpdateAssignmentWorkload(f.ctx, f.StaffID, f.assignmentID(req), WorkloadInput{CheckWorkHrs: 1}); err == nil {
		t.Fatal("deleted logs unlocked workload edit")
	}
	if err = f.Req.CancelOnBehalf(f.ctx, f.StaffID, req); err == nil {
		t.Fatal("deleted logs unlocked cancellation")
	}
	detail, e := f.Req.Detail(f.ctx, req)
	if e != nil || detail.CanStaffEdit || detail.CanCancel {
		t.Fatalf("progressed request controls: %v %v", detail, e)
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "rejected", "มีการส่งเวลาแล้ว"); err != nil {
		t.Fatal(err)
	}
}
func TestScheduleChange_StaleRequestAndTransactionRollback(t *testing.T) {
	f, s, _ := changeFixture(t)
	in := changeInput(t, f, s, "delete")
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE ta_class_schedules SET note='updated' WHERE user_id=$1`, f.TAID)
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err == nil {
		t.Fatal("stale request accepted")
	}
	f.exec(`UPDATE ta_class_schedules SET note=NULL WHERE user_id=$1`, f.TAID)
	f.exec(`CREATE FUNCTION reject_change_message() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test rollback'; END $$`)
	f.exec(`CREATE TRIGGER reject_change_message BEFORE INSERT ON support_messages FOR EACH ROW EXECUTE FUNCTION reject_change_message()`)
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err == nil {
		t.Fatal("decision without outcome message")
	}
	blocks, _ := s.ListClasses(f.ctx, f.TAID, f.TermID)
	if len(blocks) != 1 {
		t.Fatal("failed decision changed timetable")
	}
	got, err := s.ScheduleChangeForTicket(f.ctx, f.TAID, r.TicketID)
	if err != nil || got.Status != "pending" {
		t.Fatal("failed decision changed status")
	}
}
func TestScheduleChange_SubmissionRaceIsSerialized(t *testing.T) {
	f, s, req := changeFixture(t)
	in := changeInput(t, f, s, "delete")
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity) VALUES(gen_random_uuid(),$1,CURRENT_DATE,'13:00','14:00',1,'lab')`, f.assignmentID(req))
	tx, err := f.Pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, `UPDATE work_logs SET status='submitted',submitted_at=now() WHERE assignment_id=$1`, f.assignmentID(req)); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", "") }()
	select {
	case err := <-result:
		t.Fatalf("decision bypassed submission lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-result:
		if err == nil {
			t.Fatal("approval raced past submission")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("decision did not finish")
	}
}

func TestScheduleChange_MissingEvidenceBlocksApproval(t *testing.T) {
	f, s, _ := changeFixture(t)
	in := changeInput(t, f, s, "delete")
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE support_attachments SET deleted_at=now() WHERE id=$1`, r.EvidenceID)
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err == nil {
		t.Fatal("approved without evidence")
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "rejected", "หลักฐานไม่พร้อมใช้งาน"); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleChange_ProposedRowsCannotChangeIdentity(t *testing.T) {
	original := []ClassBlock{{ID: "own-row", CourseCode: "OWN101", CourseName: "Original course", DayOfWeek: 1, StartTime: "09:00:00", EndTime: "12:00:00"}}
	for name, block := range map[string]ClassBlock{
		"another row":    {ID: "other-row", CourseCode: "OWN101", DayOfWeek: 3, StartTime: "09:00", EndTime: "12:00"},
		"another course": {ID: "own-row", CourseCode: "OTHER101", DayOfWeek: 3, StartTime: "09:00", EndTime: "12:00"},
		"WBA bypass":     {ID: "own-row", CourseCode: "OWN101", DayOfWeek: 3, StartTime: "09:00", EndTime: "12:00", IsWBA: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := proposedChange(original, ScheduleChangeInput{Action: "edit", Proposed: []ClassBlock{block}}); err == nil {
				t.Fatal("identity changed")
			}
		})
	}
	requested := original[0]
	requested.DayOfWeek = 3
	requested.CourseName = "tampered"
	requested.Note = "tampered"
	result, err := proposedChange(original, ScheduleChangeInput{Action: "edit", Proposed: []ClassBlock{requested}})
	if err != nil || result[0].CourseName != "Original course" || result[0].Note != "" {
		t.Fatalf("identity metadata changed: %v %v", result, err)
	}
}
