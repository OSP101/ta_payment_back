package service

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func addSubmittedTimetableLog(t *testing.T, f *requestFixture, req uuid.UUID, activity, date, start, end, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status,submitted_at,approved_at) VALUES($1,$2,$3::date,$4::time,$5::time,1,$6,$7::worklog_status,now(),CASE WHEN $7='approved' THEN now() ELSE NULL END)`, id, f.assignmentID(req), date, start, end, activity, status)
	return id
}
func logState(t *testing.T, f *requestFixture, id uuid.UUID) string {
	t.Helper()
	var state string
	if err := f.Pool.QueryRow(f.ctx, `SELECT status::text FROM work_logs WHERE id=$1`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestTimetableReview_StaffCorrectionReturnsOnlyInvalidRowsAndBlocksResubmission(t *testing.T) {
	f, s, req := changeFixture(t)
	bad := addSubmittedTimetableLog(t, f, req, "lab", "2026-06-08", "13:00", "14:00", "submitted")
	good := addSubmittedTimetableLog(t, f, req, "review", "2026-06-09", "13:00", "14:00", "submitted")
	access, err := s.ScheduleChangeAccess(f.ctx, f.TAID, f.TermID)
	if err != nil || !access.CanRequest || access.CanCancel {
		t.Fatalf("request vs withdrawal: %+v %v", access, err)
	}
	in := changeInput(t, f, s, "edit")
	in.Proposed[0].DayOfWeek = 1
	in.Proposed[0].StartTime = "13:00"
	in.Proposed[0].EndTime = "16:00"
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DecideScheduleChange(f.ctx, f.TAID, r.TicketID, "cancelled", ""); err == nil {
		t.Fatal("withdrawn after submission")
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err != nil {
		t.Fatal(err)
	}
	if logState(t, f, bad) != "rejected" || logState(t, f, good) != "submitted" {
		t.Fatal("returned the wrong work rows")
	}
	if f.status(req) != "approved" {
		t.Fatal("remaining lecture and off-slot work lost")
	}
	if _, err = f.Pool.Exec(f.ctx, `UPDATE work_logs SET status='submitted' WHERE id=$1`, bad); err == nil {
		t.Fatal("invalid row resubmitted")
	}
	if _, err = f.Pool.Exec(f.ctx, `UPDATE work_logs SET status='approved' WHERE id=$1`, bad); err == nil {
		t.Fatal("invalid row reapproved")
	}
	if _, err = f.Pool.Exec(f.ctx, `DELETE FROM ta_class_schedules WHERE user_id=$1`, f.TAID); err == nil {
		t.Fatal("normal editing bypassed milestone lock")
	}
	var n int
	f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action='worklog.timetable_returned' AND entity_id=$1`, bad.String()).Scan(&n)
	if n != 1 {
		t.Fatalf("return audit=%d", n)
	}
	// A repeat check must preserve the first return and avoid duplicate notices.
	if err = f.Req.ReevaluateForTA(f.ctx, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action='worklog.timetable_returned' AND entity_id=$1`, bad.String()).Scan(&n)
	if n != 1 {
		t.Fatalf("duplicate return audit=%d", n)
	}
}

func TestTimetableReview_LoggedHoursDoNotPreserveAnInvalidAppointment(t *testing.T) {
	f, s, req := changeFixture(t)
	f.exec(`UPDATE ta_workload_forms SET check_work_hrs=0 WHERE assignment_id=$1`, f.assignmentID(req))
	bad := addSubmittedTimetableLog(t, f, req, "lab", "2026-06-08", "13:00", "14:00", "approved")
	in := changeInput(t, f, s, "edit")
	in.Proposed[0].DayOfWeek = 1
	in.Proposed[0].StartTime = "08:00"
	in.Proposed[0].EndTime = "17:00"
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err != nil {
		t.Fatal(err)
	}
	if f.status(req) != "rejected" {
		t.Fatalf("invalid appointment survived: %s", f.status(req))
	}
	if state, _ := f.assignmentState(req); state != "dropped" {
		t.Fatal(state)
	}
	if logState(t, f, bad) != "rejected" {
		t.Fatal("previously approved bad hours were not returned")
	}
	var original bool
	if err = f.Pool.QueryRow(f.ctx, `SELECT approved_at IS NOT NULL AND submitted_at IS NOT NULL FROM work_logs WHERE id=$1`, bad).Scan(&original); err != nil || !original {
		t.Fatal("historical timestamps erased", err)
	}
}

func TestTimetableReview_RunsFullApprovalRulesAndDurableSweep(t *testing.T) {
	f, s, req := changeFixture(t)
	// No clash verdict changes here; workload eligibility must still be rerun.
	f.exec(`UPDATE ta_workload_forms SET attendance_hrs=0,lab_hrs=0,check_work_hrs=0 WHERE assignment_id=$1`, f.assignmentID(req))
	f.exec(`UPDATE ta_request_assignments SET pre_clash=NULL,state='active',state_reason=NULL WHERE id=$1`, f.assignmentID(req))
	if err := f.Req.ReevaluateForTA(f.ctx, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	if f.status(req) != "rejected" {
		t.Fatal("non-clash approval rule skipped")
	}
	f.exec(`UPDATE ta_workload_forms SET check_work_hrs=1 WHERE assignment_id=$1`, f.assignmentID(req))
	if err := f.Req.ReevaluateForTA(f.ctx, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	if f.status(req) != "approved" {
		t.Fatal("corrected auto-rejection not reconsidered")
	}
	// A direct/import writer bypasses the Go save hook but still queues its edit.
	f.addTAClass(1, "13:00", "16:00")
	n, err := f.Req.SweepTimetableRevalidations(f.ctx)
	if err != nil || n != 1 {
		t.Fatalf("sweep %d %v", n, err)
	}
	access, err := s.ScheduleChangeAccess(f.ctx, f.TAID, f.TermID)
	if err != nil || access.NeedsResubmission {
		t.Fatal(err)
	}
	var caught bool
	if err = f.Pool.QueryRow(f.ctx, `SELECT checked_revision=revision FROM ta_timetable_revalidations WHERE ta_id=$1 AND term_id=$2`, f.TAID, f.TermID).Scan(&caught); err != nil || !caught {
		t.Fatal("revision not acknowledged", err)
	}
}

func TestTimetableReview_FinanceHistoryIsHeldForStaffWithoutRewritingPaidRows(t *testing.T) {
	f, s, req := changeFixture(t)
	bad := addSubmittedTimetableLog(t, f, req, "lab", "2026-06-08", "13:00", "14:00", "approved")
	period := insertDashPeriod(t, f.Pool, f.TermID, "2569-06")
	insertDashPeriodStatus(t, f.Pool, period, f.TAID, f.CourseID, "finance_sent")
	in := changeInput(t, f, s, "edit")
	in.Proposed[0].DayOfWeek = 1
	in.Proposed[0].StartTime = "13:00"
	in.Proposed[0].EndTime = "16:00"
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err != nil {
		t.Fatal(err)
	}
	if logState(t, f, bad) != "approved" {
		t.Fatal("finance history was rewritten")
	}
	var ticketStatus string
	if err = f.Pool.QueryRow(f.ctx, `SELECT status FROM support_tickets WHERE id=$1`, r.TicketID).Scan(&ticketStatus); err != nil || ticketStatus != "working" {
		t.Fatal("finance follow-up was closed", ticketStatus, err)
	}
	var held bool
	if err = f.Pool.QueryRow(f.ctx, `SELECT finance_locked AND resolved_at IS NULL FROM ta_worklog_timetable_reviews WHERE worklog_id=$1`, bad).Scan(&held); err != nil || !held {
		t.Fatal("finance issue not recorded", err)
	}
	var status string
	if err = f.Pool.QueryRow(f.ctx, `SELECT status FROM submission_period_status WHERE submission_period_id=$1 AND ta_id=$2 AND teaching_course_id=$3`, period, f.TAID, f.CourseID).Scan(&status); err != nil || status != "finance_sent" {
		t.Fatal("finance ledger changed", err)
	}
	// Only an explicit staff reversal changes the finance state. Reopening the
	// month must remain possible, and schedules are reviewed again afterwards.
	if _, err = f.Req.SweepTimetableRevalidations(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE submission_period_status SET status='exported' WHERE submission_period_id=$1 AND ta_id=$2 AND teaching_course_id=$3`, period, f.TAID, f.CourseID)
	f.exec(`UPDATE submission_period_status SET status='pending' WHERE submission_period_id=$1 AND ta_id=$2 AND teaching_course_id=$3`, period, f.TAID, f.CourseID)
	if n, e := f.Req.SweepTimetableRevalidations(f.ctx); e != nil || n != 1 {
		t.Fatalf("reopened check: %d %v", n, e)
	}
	if logState(t, f, bad) != "rejected" {
		t.Fatal("reopened invalid hours were not returned")
	}
}

func TestTimetableReview_RechecksEveryCourseForTheSameTA(t *testing.T) {
	f, _, first := changeFixture(t)
	course, sec := uuid.New(), uuid.New()
	f.exec(`INSERT INTO teaching_courses(id,term_id,code,name_th,level,credits,lecture_hrs,lab_hrs,self_hrs,num_students,num_students_regular,num_students_special) SELECT $1,term_id,'CPNEW','Second course',level,credits,lecture_hrs,lab_hrs,self_hrs,num_students,num_students_regular,num_students_special FROM teaching_courses WHERE id=$2`, course, f.CourseID)
	f.exec(`INSERT INTO teaching_lecturers(teaching_course_id,lecturer_id,is_primary) VALUES($1,$2,true)`, course, f.LecturerID)
	f.exec(`INSERT INTO sections(id,teaching_course_id,sec_no,track) VALUES($1,$2,'01','regular')`, sec, course)
	f.exec(`INSERT INTO section_schedules(id,section_id,kind,day_of_week,start_time,end_time) SELECT gen_random_uuid(),$1,kind,2,start_time,end_time FROM section_schedules WHERE section_id=$2`, sec, f.SectionID)
	in := f.createInput()
	in.TeachingCourseID = course
	for i := range in.Counts {
		in.Counts[i].SectionID = sec
	}
	in.Assignments[0].SectionIDs = []uuid.UUID{sec}
	second, err := f.Req.Create(f.ctx, f.LecturerID, in)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE ta_class_schedules SET day_of_week=2,start_time='08:00',end_time='17:00' WHERE user_id=$1 AND term_id=$2`, f.TAID, f.TermID)
	if err = f.Req.ReevaluateForTA(f.ctx, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	if f.status(first) != "approved" {
		t.Fatal("unaffected course lost approval")
	}
	if st, _ := f.assignmentState(first); st != "active" {
		t.Fatal("earlier course not recalculated", st)
	}
	if f.status(second.ID) != "rejected" {
		t.Fatal("second named course was not rejected after full timetable clash")
	}
}

func TestTimetableReview_ExportedIssueBlocksFinanceHandoff(t *testing.T) {
	f, s, req := changeFixture(t)
	bad := addSubmittedTimetableLog(t, f, req, "lab", "2026-06-08", "13:00", "14:00", "approved")
	period := insertDashPeriod(t, f.Pool, f.TermID, "2569-06")
	insertDashPeriodStatus(t, f.Pool, period, f.TAID, f.CourseID, "exported")
	in := changeInput(t, f, s, "edit")
	in.Proposed[0].DayOfWeek = 1
	in.Proposed[0].StartTime = "13:00"
	in.Proposed[0].EndTime = "16:00"
	r, _, err := s.CreateScheduleChange(f.ctx, f.TAID, in, changeEvidence(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DecideScheduleChange(f.ctx, f.StaffID, r.TicketID, "approved", ""); err != nil {
		t.Fatal(err)
	}
	if logState(t, f, bad) != "approved" {
		t.Fatal("exported source changed")
	}
	if _, err = f.Pool.Exec(f.ctx, `UPDATE submission_period_status SET status='finance_sent' WHERE submission_period_id=$1 AND ta_id=$2 AND teaching_course_id=$3`, period, f.TAID, f.CourseID); err == nil {
		t.Fatal("invalid exported hours sent to finance")
	}
}

func TestTimetableReview_FailedCheckRemainsQueuedAndRetries(t *testing.T) {
	f, _, req := changeFixture(t)
	f.exec(`UPDATE ta_class_schedules SET day_of_week=3 WHERE user_id=$1`, f.TAID)
	f.exec(`CREATE FUNCTION fail_revalidation_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected request failure';END $$;CREATE TRIGGER fail_revalidation BEFORE UPDATE ON ta_requests FOR EACH ROW EXECUTE FUNCTION fail_revalidation_test()`)
	if n, err := f.Req.SweepTimetableRevalidations(f.ctx); err == nil || n != 0 {
		t.Fatalf("failed request was acknowledged: %d %v", n, err)
	}
	var queued bool
	if err := f.Pool.QueryRow(f.ctx, `SELECT checked_revision<revision FROM ta_timetable_revalidations WHERE ta_id=$1 AND term_id=$2`, f.TAID, f.TermID).Scan(&queued); err != nil || !queued {
		t.Fatal("job lost", err)
	}
	f.exec(`DROP TRIGGER fail_revalidation ON ta_requests;DROP FUNCTION fail_revalidation_test()`)
	if n, err := f.Req.SweepTimetableRevalidations(f.ctx); err != nil || n != 1 {
		t.Fatalf("retry %d %v", n, err)
	}
	if f.status(req) != "approved" {
		t.Fatal("valid request lost approval")
	}
}
