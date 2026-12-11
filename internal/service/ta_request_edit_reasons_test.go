package service

import (
	"slices"
	"testing"
)

func TestRequestEditReasons_DraftAndTermSubmission(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	svc := taReqSvcFor(f)
	check := func(want []string) {
		t.Helper()
		d, err := svc.Detail(f.ctx, f.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := svc.ListForLecturer(f.ctx, f.LecturerID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("rows: %+v", rows)
		}
		for _, r := range []TARequestSummary{d.TARequestSummary, rows[0]} {
			if !slices.Equal(r.EditBlockReasons, want) {
				t.Fatalf("reasons=%v, want=%v", r.EditBlockReasons, want)
			}
			if r.CanStaffEdit != (len(want) == 0) {
				t.Fatalf("editable=%v, reasons=%v", r.CanStaffEdit, r.EditBlockReasons)
			}
		}
	}
	check(nil)
	f.exec(`INSERT INTO work_logs(assignment_id,work_date,start_time,end_time,hours,activity,status) VALUES($1,'2026-06-10','09:00','10:00',1,'lecture','draft')`, f.AssignmentID)
	check([]string{"draft_worklogs"})
	f.exec(`UPDATE work_logs SET status='submitted',submitted_at=now() WHERE assignment_id=$1`, f.AssignmentID)
	check([]string{"worklogs", "timetable_progress"})
	// The term milestone persists after work logs are removed.
	f.exec(`DELETE FROM work_logs WHERE assignment_id=$1`, f.AssignmentID)
	check([]string{"timetable_progress"})
}

func TestRequestEditReasons_PaymentRecords(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	svc := taReqSvcFor(f)
	f.exec(`INSERT INTO grad_lump_ledger(teaching_course_id,ta_id,year_month,baht,lump_basis) VALUES($1,$2,'2026-06',100,100)`, f.CourseID, f.TAID)
	f.exec(`INSERT INTO submission_periods(id,term_id,year_month,starts_on,due_date,label) VALUES(gen_random_uuid(),$1,'2026-06','2026-06-01','2026-07-01','test')`, f.TermID)
	f.exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status) SELECT gen_random_uuid(),id,$2,$3,'exported' FROM submission_periods WHERE term_id=$1`, f.TermID, f.TAID, f.CourseID)
	d, err := svc.Detail(f.ctx, f.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if d.CanStaffEdit || !slices.Equal(d.EditBlockReasons, []string{"lump_payment", "exported"}) {
		t.Fatalf("payment lock: %+v", d.TARequestSummary)
	}
}
