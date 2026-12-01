package service

import (
	"testing"

	"github.com/google/uuid"
)

func TestBulkCountsConfirmedBudgetReduction(t *testing.T) {
	f := newFixture(t, fixtureOpts{}) // An approved TA already uses the old budget.
	svc := newTeachingSvc(t, f)
	f.exec(`UPDATE teaching_courses SET code = 'CP321003' WHERE id = $1`, f.CourseID)
	f.exec(`UPDATE pay_rates SET ug_lecture_hours_per_credit = 1, ug_lab_hours_per_credit = 1,
		baseline_students_lecture = 60, baseline_students_lab = 30, ug_workload_rate_regular = 300`)
	before := courseBudget(t, f)
	rows := []BulkCountRow{{Code: "CP321003", Regular: intp(10)}}
	check := func(confirm, dry bool, want string) {
		t.Helper()
		got, err := svc.BulkSetNumStudents(f.ctx, f.StaffID, f.TermID, rows, confirm, false, dry)
		if err != nil || len(got) != 1 || got[0].Status != want {
			t.Fatalf("confirm=%v dry=%v: %+v, %v; want %s", confirm, dry, got, err, want)
		}
	}
	// Excel's unconfirmed preview/save continue to hold the change back.
	check(false, true, "confirm")
	check(false, false, "confirm")
	// REG's acknowledged preview must agree with save, without changing data.
	check(true, true, "update")
	if got := courseBudget(t, f); got != before {
		t.Fatalf("preview/refused save changed budget: %v -> %v", before, got)
	}
	check(true, false, "update")
	if got := courseBudget(t, f); got >= before || got <= 0 {
		t.Fatalf("confirmed reduction: %v -> %v", before, got)
	}
	var total, sections int
	if err := f.Pool.QueryRow(f.ctx, `SELECT num_students_regular,
		(SELECT COALESCE(SUM(num_students), 0) FROM sections WHERE teaching_course_id = tc.id AND track = 'regular')
		FROM teaching_courses tc WHERE id = $1`, f.CourseID).Scan(&total, &sections); err != nil {
		t.Fatal(err)
	}
	if total != 10 || sections != 10 {
		t.Fatalf("course=%d sections=%d; want 10", total, sections)
	}
}

func TestBulkCountsConfirmationKeepsIndependentGuards(t *testing.T) {
	for _, guard := range []string{"zero", "exported_course", "exported_month"} {
		t.Run(guard, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{})
			svc := newTeachingSvc(t, f)
			f.exec(`UPDATE teaching_courses SET code = 'CP321003' WHERE id = $1`, f.CourseID)
			count, want := 10, "locked"
			switch guard {
			case "zero":
				count, want = 0, "zero"
			case "exported_course":
				f.exec(`UPDATE teaching_courses SET exported_at = now() WHERE id = $1`, f.CourseID)
			case "exported_month":
				period := uuid.New()
				f.clearPeriods()
				f.exec(`INSERT INTO submission_periods (id, term_id, year_month, starts_on, due_date, label)
					VALUES ($1, $2, $3, $4::date, $5::date, 'เดือนทดสอบ')`, period, f.TermID, "2569-"+currentMonthMM(), day(1), openDueDate())
				f.exec(`INSERT INTO submission_period_status (id, submission_period_id, ta_id, teaching_course_id, status)
					VALUES (gen_random_uuid(), $1, $2, $3, 'exported')`, period, f.TAID, f.CourseID)
			}
			for _, dry := range []bool{true, false} {
				got, err := svc.BulkSetNumStudents(f.ctx, f.StaffID, f.TermID,
					[]BulkCountRow{{Code: "CP321003", Regular: &count}}, true, false, dry)
				if err != nil || len(got) != 1 || got[0].Status != want {
					t.Fatalf("dry=%v: %+v, %v; want %s", dry, got, err, want)
				}
			}
			var total int
			if err := f.Pool.QueryRow(f.ctx, `SELECT num_students_regular FROM teaching_courses WHERE id=$1`, f.CourseID).Scan(&total); err != nil {
				t.Fatal(err)
			}
			if total != 40 {
				t.Fatalf("guarded course changed to %d", total)
			}
		})
	}
}
