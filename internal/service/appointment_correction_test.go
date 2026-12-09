package service

import (
	"ta-payment-back/internal/audit"
	"testing"
)

func TestAppointmentCorrection_StaffScheduleRestoresHoursAndHistory(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(1, "09:00", "12:00")
	res, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := f.assignmentState(res.ID); state != "trimmed" {
		t.Fatalf("state = %s", state)
	}
	f.addAppointmentOrder()
	svc := &WorkloadService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}
	blocks := []ClassBlock{{CourseCode: "OWN101", DayOfWeek: 3, StartTime: "09:00", EndTime: "12:00"}}
	if err := svc.SaveOwnClasses(f.ctx, f.TAID, f.TermID, blocks, true); err == nil {
		t.Fatal("appointed TA changed own schedule")
	}
	if reason, err := svc.OwnScheduleLockedReason(f.ctx, f.TAID, f.TermID); err != nil || reason == "" {
		t.Fatalf("missing self-service notice: %q %v", reason, err)
	}
	if err := svc.ReplaceClassesForTA(f.ctx, f.StaffID, f.TAID, f.TermID, blocks); err != nil {
		t.Fatal(err)
	}
	if state, reason := f.assignmentState(res.ID); state != "active" {
		t.Fatalf("state=%s reason=%v", state, reason)
	}
	if h := f.attendanceHrs(res.ID); h != 2 {
		t.Fatalf("restored attendance=%v", h)
	}
	var n int
	if err := f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM appointment_order_items WHERE ta_id=$1`, f.TAID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("order history changed: %d %v", n, err)
	}
	// A later staff correction must also trim again, then reset must restore.
	if err := svc.ReplaceClassesForTA(f.ctx, f.StaffID, f.TAID, f.TermID, []ClassBlock{{CourseCode: "OWN101", DayOfWeek: 1, StartTime: "09:00", EndTime: "12:00"}}); err != nil {
		t.Fatal(err)
	}
	if state, _ := f.assignmentState(res.ID); state != "trimmed" {
		t.Fatalf("new clash state=%s", state)
	}
	if err := svc.ResetTAData(f.ctx, f.StaffID, f.TAID, ResetTADataInput{Schedule: true, TermID: f.TermID, Reason: "correct timetable"}); err != nil {
		t.Fatal(err)
	}
	if state, _ := f.assignmentState(res.ID); state != "active" {
		t.Fatalf("reset left stale state=%s", state)
	}
}

func TestAppointmentCorrection_StaffCanAddSections(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addClassFor(f.TAID)
	res, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	f.addAppointmentOrder()
	second := f.addSection("02", 3)
	in := AddSectionsInput{TAID: f.TAID, Sections: []SectionWorkload{{SectionID: second, Workload: WorkloadInput{AttendanceHrs: 1}}}}
	if _, err := f.Req.AddSections(f.ctx, f.LecturerID, res.ID, in); err == nil {
		t.Fatal("lecturer extended an issued request")
	}
	if _, err := f.Req.AddSectionsOnBehalf(f.ctx, f.StaffID, res.ID, in); err != nil {
		t.Fatal(err)
	}
}

func TestAppointmentCorrection_PartialFixRestoresAvailableKind(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(1, "08:00", "17:00")
	in := f.createInput()
	in.Assignments[0].Workload.CheckWorkHrs = 1
	res, err := f.Req.Create(f.ctx, f.LecturerID, in)
	if err != nil {
		t.Fatal(err)
	}
	f.addAppointmentOrder()
	svc := &WorkloadService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}
	if err := svc.ReplaceClassesForTA(f.ctx, f.StaffID, f.TAID, f.TermID, []ClassBlock{{CourseCode: "OWN101", DayOfWeek: 1, StartTime: "09:00", EndTime: "12:00"}}); err != nil {
		t.Fatal(err)
	}
	var lec, lab float64
	if err := f.Pool.QueryRow(f.ctx, `SELECT w.attendance_hrs,w.lab_hrs FROM ta_workload_forms w JOIN ta_request_assignments a ON a.id=w.assignment_id WHERE a.request_id=$1`, res.ID).Scan(&lec, &lab); err != nil {
		t.Fatal(err)
	}
	if lec != 0 || lab != 2 {
		t.Fatalf("partial fix lecture=%v lab=%v", lec, lab)
	}
}

func TestAppointmentCorrection_ExportedWorkloadRemainsLocked(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	f.addAppointmentOrder()
	period := insertDashPeriod(t, f.Pool, f.TermID, "2569-06")
	insertDashPeriodStatus(t, f.Pool, period, f.TAID, f.CourseID, "exported")
	svc := &TARequestService{pool: f.Pool, aud: audit.New(f.Pool)}
	if err := svc.UpdateAssignmentWorkload(f.ctx, f.StaffID, f.AssignmentID, WorkloadInput{CheckWorkHrs: 1}); err == nil {
		t.Fatal("exported workload changed")
	}
}
