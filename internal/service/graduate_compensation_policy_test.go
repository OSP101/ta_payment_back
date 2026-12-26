package service

import (
	"fmt"
	"math"
	"testing"
	"time"
)

func TestGraduateSpecialMonthlyRateToTerm(t *testing.T) {
	for _, c := range []struct {
		monthly   float64
		months    int
		cap, want float64
	}{
		{4000, 4, 12000, 12000}, {4000, 2, 12000, 8000}, {4000, 4, 0, 16000},
		{4000, 0, 12000, 0}, {0, 4, 12000, 0}, {3333.33, 3, 12000, 9999.99},
	} {
		if got := graduateSpecialTermAmount(c.monthly, c.months, c.cap); math.Abs(got-c.want) > 0.001 {
			t.Fatalf("%+v got %.2f", c, got)
		}
	}
}

func TestGraduateSpecialMonthCapRedistributesSkewedWeights(t *testing.T) {
	weights := map[string]float64{"2026-06": 1000, "2026-07": 1, "2026-08": 1, "2026-09": 1}
	split := placeMonthlyLump(12000, 4000, weights)
	var total float64
	for _, v := range split {
		if v > 4000 || v < 0 {
			t.Fatal(split)
		}
		total += v
	}
	if math.Abs(total-12000) > 0.001 {
		t.Fatal(split, total)
	}
	if split["2026-06"] != 4000 {
		t.Fatal(split)
	}
}

func TestGraduateSpecialAllowanceUsesCourseMonths(t *testing.T) {
	f := newFixture(t, fixtureOpts{TermMonths: 2})
	f.exec(`UPDATE pay_rates SET graduate_special_lumpsum=4000,grad_special_term_cap=12000,term_months=4`)
	got, err := gradLumpInForce(f.ctx, f.Pool, f.CourseID)
	if err != nil || got != 8000 {
		t.Fatalf("got %v %v, want 8000", got, err)
	}
}

func TestGraduateHelpingTeachUsesFullWindowAndSharedWeeklyBudget(t *testing.T) {
	f := newFixture(t, fixtureOpts{Level: "phd", Workload: workloadHours{HelpTeach: 4, Grade: 2, Prep: 4}})
	rows := attendanceRows(t, f)
	for _, r := range rows {
		if r.Hours != 3 {
			t.Fatalf("lecture %.2f, want actual 3 hours", r.Hours)
		}
	}
	all, err := f.Svc.List(f.ctx, f.TAID, f.AssignmentID, false)
	if err != nil {
		t.Fatal(err)
	}
	weeks := map[string]float64{}
	for _, r := range all {
		if r.Activity == "lecture" || r.Activity == "lab" {
			d, e := time.Parse("2006-01-02", r.WorkDate)
			if e != nil {
				t.Fatal(e)
			}
			weeks[weekStart(d).Format("2006-01-02")] += r.Hours
		}
	}
	for wk, h := range weeks {
		if h > 4.001 {
			t.Fatalf("%s %.2f exceeds 4", wk, h)
		}
	}
}

func TestGraduateSpecialCorrectedExportsAndFrozenMonths(t *testing.T) {
	f := newFixture(t, fixtureOpts{Level: "phd", Track: "special", TermStart: "2026-06-01", TermEnd: "2026-10-31", TermMonths: 4})
	f.exec(`UPDATE pay_rates SET graduate_special_lumpsum=4000,grad_special_term_cap=12000`)
	f.exec(`UPDATE teaching_courses SET num_students_regular=1000,num_students_special=1000 WHERE id=$1`, f.CourseID)
	f.exec(`DELETE FROM submission_periods WHERE term_id=$1`, f.TermID)
	for _, ym := range []string{"2569-06", "2569-07", "2569-08", "2569-09", "2569-10"} {
		f.exec(`INSERT INTO submission_periods(id,term_id,year_month,due_date,label,starts_on) VALUES(gen_random_uuid(),$1,$2,'2026-12-31','test','2026-06-01')`, f.TermID, ym)
	}
	s := exportSvcFor(f)
	nominal, err := gradLumpInForce(f.ctx, f.Pool, f.CourseID)
	if err != nil {
		t.Fatal(err)
	}
	if nominal != 12000 {
		t.Fatalf("term allowance %.2f, want 12000", nominal)
	}
	split, err := s.gradLumpByMonth(f.ctx, f.CourseID, f.TAID, nominal, true)
	if err != nil {
		t.Fatal(err)
	}
	if sumMonths(split, nil) != 12000 {
		t.Fatal(split)
	}
	for _, v := range split {
		if v > 4000 {
			t.Fatal(split)
		}
	}
	var exported float64
	for _, ym := range []string{"2026-06", "2026-07", "2026-08", "2026-09", "2026-10"} {
		got, err := s.buildExportRows(f.ctx, f.CourseID, []string{ym})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range got.records {
			if r.taID == f.TAID {
				exported += r.paySpecial
			}
		}
	}
	if math.Abs(exported-12000) > 0.001 {
		t.Fatalf("export slices %.2f, want 12000", exported)
	}
	// An issued month's exact value and whole-term basis are immutable even if
	// staff later edits the monthly rate. No historical payment is rewritten.
	f.exec(`INSERT INTO grad_lump_ledger(teaching_course_id,ta_id,year_month,baht,lump_basis) VALUES($1,$2,'2026-06',$3,12000)`, f.CourseID, f.TAID, split["2026-06"])
	f.exec(`UPDATE pay_rates SET graduate_special_lumpsum=5000,grad_special_term_cap=20000`)
	after, basis, err := s.gradLumpSplit(f.ctx, f.Pool, f.CourseID, f.TAID, 20000, true)
	if err != nil {
		t.Fatal(err)
	}
	if basis != 12000 || after["2026-06"] != split["2026-06"] || sumMonths(after, nil) != 12000 {
		t.Fatalf("frozen payment changed: %.2f %v", basis, after)
	}
}

func TestGraduateRegularPrepAndOtherArePricedAsApprovedHours(t *testing.T) {
	f := newFixture(t, fixtureOpts{Level: "phd"})
	f.exec(`UPDATE pay_rates SET graduate_regular_hourly=50`)
	for i, activity := range []string{"lecture", "prep", "other"} {
		start := fmt.Sprintf("%02d:00", 8+2*i)
		end := fmt.Sprintf("%02d:00", 10+2*i)
		f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status) VALUES(gen_random_uuid(),$1,$2::date,$3,$4,2,$5,'approved')`, f.AssignmentID, day(10), start, end, activity)
	}
	costs, err := exportSvcFor(f).claimCostByTASlot(f.ctx, f.CourseID, PayRate{GraduateRegularHourly: 50}, mergedSittingsCTE)
	if err != nil {
		t.Fatal(err)
	}
	var amount float64
	for _, c := range costs {
		amount += c.Baht
	}
	if amount != 300 {
		t.Fatalf("approved lecture+prep+other = %.2f, want 300", amount)
	}
}
