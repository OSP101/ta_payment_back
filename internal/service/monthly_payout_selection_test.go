package service

import (
	"bytes"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"
)

func TestMonthlySelection_DoesNotWaitForOtherMonthOrItsProfiles(t *testing.T) {
	f := newFixture(t, fixtureOpts{TermStart: "2026-06-01", TermEnd: "2026-07-31"})
	payoutReady(f)
	f.addAppointmentOrder()
	f.clearPeriods()
	june, july := uuid.New(), uuid.New()
	f.exec(`INSERT INTO submission_periods(id,term_id,year_month,label,starts_on,due_date,is_closed) VALUES($1,$3,'2569-06','มิถุนายน 2569','2026-06-01','2026-06-30',true),($2,$3,'2569-07','กรกฎาคม 2569','2026-07-01','2099-07-31',false)`, june, july, f.TermID)
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status) VALUES(gen_random_uuid(),$1,'2026-06-10','09:00','11:00',2,'review','approved'),(gen_random_uuid(),$1,'2026-07-10','09:00','12:00',3,'review','submitted')`, f.AssignmentID)
	f.exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status) VALUES(gen_random_uuid(),$1,$2,$3,'staff_reviewed')`, june, f.TAID, f.CourseID)
	other := f.insertUser("ta", "july-only")
	assignment := uuid.New()
	f.exec(`INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level) VALUES($1,$2,$3,$4,'undergrad')`, assignment, f.RequestID, f.SectionID, other)
	f.exec(`INSERT INTO ta_workload_forms(id,assignment_id,check_work_hrs) VALUES(gen_random_uuid(),$1,20)`, assignment)
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status) VALUES(gen_random_uuid(),$1,'2026-07-11','09:00','13:00',4,'review','approved')`, assignment)
	s := exportSvcFor(f)
	preview, e := s.CoursePreview(f.ctx, f.CourseID, []string{"2026-06"})
	if e != nil {
		t.Fatal(e)
	}
	if !preview.CanExport || len(preview.Rows) != 1 || preview.Rows[0].TAID != f.TAID.String() || preview.Rows[0].HoursTotal != 2 {
		t.Fatalf("June preview carries other months: %+v", preview)
	}
	juneReady, e := s.MonthlyPayoutReadiness(f.ctx, f.TermID, []string{"2026-06"})
	if e != nil {
		t.Fatal(e)
	}
	if !juneReady.Ready {
		t.Fatalf("June blocked by July: %+v", juneReady)
	}
	julyReady, e := s.MonthlyPayoutReadiness(f.ctx, f.TermID, []string{"2026-07"})
	if e != nil {
		t.Fatal(e)
	}
	if julyReady.Ready || julyReady.PeriodClosed || len(julyReady.Blockers) == 0 {
		t.Fatalf("unfinished July ready: %+v", julyReady)
	}
	pack, e := s.BuildCourseZipPack(f.ctx, f.CourseID, []string{"2026-06"})
	if e != nil {
		t.Fatal(e)
	}
	entries := formatEntries(t, pack.Body)
	found := false
	for name, body := range entries {
		if strings.HasSuffix(name, "-เบิกจ่าย.xlsx") {
			found = true
			book, e := excelize.OpenReader(bytes.NewReader(body))
			if e != nil {
				t.Fatal(e)
			}
			for _, sheet := range book.GetSheetList() {
				rows, _ := book.GetRows(sheet)
				for _, row := range rows {
					for _, v := range row {
						if strings.Contains(v, "july-only") || strings.Contains(v, "กรกฎาคม") {
							t.Fatalf("July leaked into June document: %s", v)
						}
					}
				}
			}
			book.Close()
		}
	}
	if !found {
		t.Fatal("June claim document missing")
	}
	f.exec(`UPDATE ta_profiles SET status='submitted' WHERE user_id=$1`, f.TAID)
	bad, e := s.MonthlyPayoutReadiness(f.ctx, f.TermID, []string{"2026-06"})
	if e != nil {
		t.Fatal(e)
	}
	if bad.Ready {
		t.Fatal("selected month missing profile accepted")
	}
	// Now July can be issued even while June is unreviewed. Selection does not
	// impose a chronological all-month review requirement.
	payoutReady(f)
	payoutReadyFor(f, other)
	f.addAppointmentOrderFor(other)
	f.exec(`UPDATE work_logs SET status='approved' WHERE to_char(work_date,'YYYY-MM')='2026-07'`)
	f.exec(`UPDATE submission_periods SET is_closed=true WHERE id=$1`, july)
	f.exec(`UPDATE submission_period_status SET status='pending' WHERE submission_period_id=$1`, june)
	for _, ta := range []uuid.UUID{f.TAID, other} {
		f.exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status) VALUES(gen_random_uuid(),$1,$2,$3,'staff_reviewed')`, july, ta, f.CourseID)
	}
	ready, e := s.MonthlyPayoutReadiness(f.ctx, f.TermID, []string{"2026-07"})
	if e != nil {
		t.Fatal(e)
	}
	if !ready.Ready {
		t.Fatalf("July waits on June: %+v", ready)
	}
	if _, e = s.BuildCourseZipPack(f.ctx, f.CourseID, []string{"2026-07"}); e != nil {
		t.Fatal(e)
	}
	for _, bad := range [][]string{nil, {"2026-06", "2026-07"}, {"2026-06", "2026-06"}, {"2026-13"}, {"2026-05"}, {"2026-6"}} {
		if _, e = s.ResolveMonthlyPayoutMonth(f.ctx, f.TermID, bad); e == nil {
			t.Fatalf("invalid selection accepted %v", bad)
		}
	}
}
