package service

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func compensationFixture(t *testing.T, options fixtureOpts) (*fixture, *ExportService) {
	t.Helper()
	options.TermStart, options.TermEnd = "2026-06-01", "2026-10-31"
	f := newFixture(t, options)
	f.clearPeriods()
	f.addSubmissionPeriod("06", "2099-12-31", "", false)
	f.addSubmissionPeriod("07", "2099-12-31", "", false)
	return f, exportSvcFor(f)
}

func compensationLog(f *fixture, assignment uuid.UUID, date, status string, hours float64) {
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status)
	 VALUES(gen_random_uuid(),$1,$2::date,'09:00',('09:00'::time+make_interval(secs=>$3*3600))::time,$3,'review',$4::worklog_status)`, assignment, date, hours, status)
}

func compensationAssignment(f *fixture, ta, section uuid.UUID, level string) uuid.UUID {
	a := uuid.New()
	f.exec(`INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level) VALUES($1,$2,$3,$4,$5::study_level)`, a, f.RequestID, section, ta, level)
	f.exec(`INSERT INTO ta_workload_forms(id,assignment_id,attendance_hrs,lab_hrs,check_work_hrs,ug_other_hrs,help_teach_hrs,prep_hrs,grade_hrs,other_hrs)
	 VALUES(gen_random_uuid(),$1,20,20,20,20,20,20,20,20)`, a)
	return a
}

func compensationCap(f *fixture, cap float64) {
	f.exec(`UPDATE academic_terms SET course_budget_cap_baht=$2 WHERE id=$1`, f.TermID, cap)
}

func expectCompensation(t *testing.T, got *TACompensationAmounts, earned, paid, short float64) {
	t.Helper()
	if got == nil || math.Abs(got.EarnedBaht-earned) > .005 || math.Abs(got.ClaimableBaht-paid) > .005 || math.Abs(got.ShortfallBaht-short) > .005 {
		t.Fatalf("amounts=%+v want earned %.2f paid %.2f short %.2f", got, earned, paid, short)
	}
}

func compareCompensationToClaim(t *testing.T, f *fixture, s *ExportService, got *TACompensation) {
	t.Helper()
	comp, err := s.buildExportRows(f.ctx, f.CourseID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range comp.records {
		if r.taID == f.TAID {
			if got.Committed == nil || math.Abs(got.Committed.ClaimableBaht-r.actualPaid) > .005 {
				t.Fatalf("TA notice %+v differs from claim %.2f", got.Committed, r.actualPaid)
			}
			return
		}
	}
	if got.Committed.ClaimableBaht != 0 {
		t.Fatal("notice reports money missing from claim")
	}
}

func TestMyCompensation_FullPartialZeroAndDocumentParity(t *testing.T) {
	for _, mode := range []SettlementMode{SettleChronological, SettleSpread} {
		for _, cap := range []float64{1000, 125, 100} {
			t.Run(string(mode)+"/"+strconv.FormatFloat(cap, 'f', 2, 64), func(t *testing.T) {
				f, s := compensationFixture(t, fixtureOpts{})
				compensationCap(f, cap)
				f.exec(`UPDATE teaching_courses SET settlement_mode=$2 WHERE id=$1`, f.CourseID, string(mode))
				compensationLog(f, f.AssignmentID, "2026-06-10", "approved", 2)
				compensationLog(f, f.AssignmentID, "2026-07-10", "approved", 1)
				got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
				if err != nil {
					t.Fatal(err)
				}
				paid := math.Min(150, cap)
				expectCompensation(t, got.Committed, 150, paid, 150-paid)
				expectCompensation(t, got.Forecast, 150, paid, 150-paid)
				if got.HasPending || len(got.Months) != 2 {
					t.Fatalf("unexpected scope %+v", got)
				}
				if mode == SettleChronological && cap == 100 {
					expectCompensation(t, got.Months[1].Forecast, 50, 0, 50)
				}
				compareCompensationToClaim(t, f, s, got)
			})
		}
	}
}

func TestMyCompensation_ForecastRejectsDiscardedWorkAndKeepsApprovedSeparate(t *testing.T) {
	f, s := compensationFixture(t, fixtureOpts{})
	compensationCap(f, 100)
	compensationLog(f, f.AssignmentID, "2026-06-10", "approved", 1)
	compensationLog(f, f.AssignmentID, "2026-07-10", "draft", 2)
	compensationLog(f, f.AssignmentID, "2026-07-11", "rejected", 4)
	got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	expectCompensation(t, got.Committed, 50, 50, 0)
	expectCompensation(t, got.Forecast, 150, 100, 50)
	if !got.HasPending {
		t.Fatal("pending projection is not labeled")
	}
	f.exec(`UPDATE submission_periods SET is_closed=true WHERE term_id=$1 AND right(year_month,2)='07'`, f.TermID)
	got, err = s.MyCompensation(f.ctx, f.TAID, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	expectCompensation(t, got.Forecast, 50, 50, 0)
}

func TestMyCompensation_OnlyOwnAmountsAndProportionalRounding(t *testing.T) {
	f, s := compensationFixture(t, fixtureOpts{})
	compensationCap(f, 101)
	other := f.insertUser("ta", "PRIVATE_OTHER_TA")
	asg := compensationAssignment(f, other, f.SectionID, "undergrad")
	compensationLog(f, f.AssignmentID, "2026-06-10", "approved", 2)
	compensationLog(f, asg, "2026-06-10", "approved", 2)
	got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	expectCompensation(t, got.Committed, 100, 50, 50)
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), other.String()) || strings.Contains(string(encoded), "PRIVATE_OTHER_TA") {
		t.Fatal("other TA information escaped personal endpoint")
	}
	compareCompensationToClaim(t, f, s, got)
}

func TestMyCompensation_OtherTrackShortfallDoesNotWarnUnaffectedTA(t *testing.T) {
	f, s := compensationFixture(t, fixtureOpts{})
	compensationCap(f, 100)
	f.exec(`UPDATE teaching_courses SET num_students_regular=40,num_students_special=40,num_students=80 WHERE id=$1`, f.CourseID)
	sec := f.insertSection("special")
	other := f.insertUser("ta", "other-special")
	asg := compensationAssignment(f, other, sec, "undergrad")
	compensationLog(f, f.AssignmentID, "2026-06-10", "approved", 1)
	compensationLog(f, asg, "2026-06-10", "approved", 4)
	settled, err := s.SettleCourse(f.ctx, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	if !settled.OverBudget {
		t.Fatal("fixture needs a course-wide shortfall")
	}
	got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	expectCompensation(t, got.Committed, 50, 50, 0)
	expectCompensation(t, got.Forecast, 50, 50, 0)
}

func TestMyCompensation_MixedTracksNameOnlyOwnUnpaidTrack(t *testing.T) {
	f, s := compensationFixture(t, fixtureOpts{})
	compensationCap(f, 100)
	f.exec(`UPDATE teaching_courses SET num_students_regular=40,num_students_special=40,num_students=80 WHERE id=$1`, f.CourseID)
	sec := f.insertSection("special")
	asg := compensationAssignment(f, f.TAID, sec, "undergrad")
	compensationLog(f, f.AssignmentID, "2026-07-10", "approved", 1)
	compensationLog(f, asg, "2026-06-10", "approved", 1)
	compensationLog(f, asg, "2026-07-11", "approved", 1)
	got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Months) != 2 {
		t.Fatalf("months %+v", got.Months)
	}
	expectCompensation(t, got.Months[1].Forecast, 100, 50, 50)
	if len(got.Months[1].UnpaidTracks) != 1 || got.Months[1].UnpaidTracks[0] != "special" {
		t.Fatalf("unpaid tracks %+v", got.Months[1].UnpaidTracks)
	}
	compareCompensationToClaim(t, f, s, got)
}

func TestMyCompensation_FrozenMonthSurvivesRateAndBudgetChanges(t *testing.T) {
	f, s := compensationFixture(t, fixtureOpts{})
	compensationCap(f, 100)
	compensationLog(f, f.AssignmentID, "2026-06-10", "approved", 2)
	compensationLog(f, f.AssignmentID, "2026-07-10", "draft", 2)
	f.exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status,exported_at)
	 SELECT gen_random_uuid(),id,$2,$3,'exported',NOW() FROM submission_periods WHERE term_id=$1 AND right(year_month,2)='06'`, f.TermID, f.TAID, f.CourseID)
	f.exec(`INSERT INTO export_month_ledger(teaching_course_id,ta_id,year_month,track,earned_baht,paid_baht)
	 VALUES($1,$2,'2026-06','regular',100,60)`, f.CourseID, f.TAID)
	f.exec(`UPDATE pay_rates SET undergrad_regular=1000`)
	compensationCap(f, 2000)
	got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Months[0].Finalized {
		t.Fatal("issued month lost its document label")
	}
	expectCompensation(t, got.Months[0].Committed, 100, 60, 40)
	expectCompensation(t, got.Months[0].Forecast, 100, 60, 40)
}

func TestMyCompensation_LegacyStatementNeverInventsAnIndividualAmount(t *testing.T) {
	f, s := compensationFixture(t, fixtureOpts{})
	compensationLog(f, f.AssignmentID, "2026-06-10", "approved", 1)
	f.exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status,exported_at)
	 SELECT gen_random_uuid(),id,$2,$3,'exported',NOW() FROM submission_periods WHERE term_id=$1 AND right(year_month,2)='06'`, f.TermID, f.TAID, f.CourseID)
	got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Committed != nil || got.Forecast != nil || got.UnavailableReason != "legacy_statement" {
		t.Fatalf("legacy output must not imply an exact payment: %+v", got)
	}
}

func TestMyCompensation_GraduateLumpCountedOnceAndMatchesClaim(t *testing.T) {
	for _, cap := range []float64{20000, 7000, 0.01} {
		t.Run(strconv.FormatFloat(cap, 'f', 2, 64), func(t *testing.T) {
			f, s := compensationFixture(t, fixtureOpts{Track: "special", Level: "master"})
			f.exec(`UPDATE teaching_courses SET num_students_regular=0,num_students_special=40,num_students=40 WHERE id=$1`, f.CourseID)
			compensationCap(f, cap)
			secondSection := uuid.New()
			f.exec(`INSERT INTO sections(id,teaching_course_id,sec_no,track) VALUES($1,$2,'02','special')`, secondSection, f.CourseID)
			compensationAssignment(f, f.TAID, secondSection, "master")
			if cap == 0.01 {
				other := f.insertUser("ta", "other-grad")
				compensationAssignment(f, other, f.SectionID, "master")
			}
			got, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID)
			if err != nil {
				t.Fatal(err)
			}
			paid := math.Min(12000, cap)
			if cap == 0.01 {
				paid = 0
			}
			expectCompensation(t, got.Committed, 12000, paid, 12000-paid)
			expectCompensation(t, got.Forecast, 12000, paid, 12000-paid)
			compareCompensationToClaim(t, f, s, got)
		})
	}
}

func TestMyCompensation_AccessRequiresOwnApprovedActiveAssignment(t *testing.T) {
	f, s := compensationFixture(t, fixtureOpts{})
	for _, actor := range []uuid.UUID{uuid.New(), f.LecturerID, f.StaffID, f.insertUser("ta", "unassigned")} {
		if _, err := s.MyCompensation(f.ctx, actor, f.CourseID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("actor %s: %v", actor, err)
		}
	}
	for _, query := range []string{`UPDATE ta_request_assignments SET state='dropped' WHERE id=$1`, `UPDATE ta_requests SET status='submitted' WHERE id=$1`, `UPDATE users SET is_active=false WHERE id=$1`} {
		f.exec(`UPDATE ta_request_assignments SET state='active' WHERE id=$1`, f.AssignmentID)
		f.exec(`UPDATE ta_requests SET status='approved' WHERE id=$1`, f.RequestID)
		f.exec(`UPDATE users SET is_active=true WHERE id=$1`, f.TAID)
		id := f.AssignmentID
		if strings.Contains(query, "ta_requests") {
			id = f.RequestID
		}
		if strings.Contains(query, "users") {
			id = f.TAID
		}
		f.exec(query, id)
		if _, err := s.MyCompensation(f.ctx, f.TAID, f.CourseID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("inactive assignment: %v", err)
		}
	}
}
