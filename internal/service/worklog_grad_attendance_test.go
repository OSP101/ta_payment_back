package service

import (
	"math"
	"testing"
)

// Graduate helping-teach uses the actual timetable duration, bounded by the
// declared combined lecture/lab weekly hours. The 2569 form distinguishes
// helping-teach from attendance duties; undergrads retain attendance_hrs.

// twoHourLectureFixture builds an assignment whose lecture period runs longer
// than the attendance duty, at the given level.
func twoHourLectureFixture(t *testing.T, level string) *fixture {
	t.Helper()
	if level == "undergrad" {
		return newFixture(t, fixtureOpts{
			Workload: workloadHours{Attendance: 2, Lab: 3, CheckWork: 4, UGOther: 2},
		})
	}
	f := newFixture(t, fixtureOpts{
		Level:    level,
		Workload: workloadHours{HelpTeach: 3, Grade: 2, Other: 1, Prep: 2},
	})
	f.exec(`UPDATE section_schedules SET end_time = start_time + interval '2 hours' WHERE section_id=$1 AND kind='lecture'`, f.SectionID)
	return f
}

// attendanceRows returns the generated เช็คชื่อ rows.
func attendanceRows(t *testing.T, f *fixture) []WorkLog {
	t.Helper()
	if _, err := f.Svc.Generate(f.ctx, f.TAID, f.AssignmentID); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	rows, err := f.Svc.List(f.ctx, f.TAID, f.AssignmentID, false)
	if err != nil {
		t.Fatal(err)
	}
	var out []WorkLog
	for _, r := range rows {
		if r.Activity == "lecture" {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		t.Fatal("no เช็คชื่อ rows were generated at all")
	}
	return out
}

func TestAttendanceDuty_GraduateUsesActualPeriod(t *testing.T) {
	f := twoHourLectureFixture(t, "phd")
	for _, r := range attendanceRows(t, f) {
		if math.Abs(r.Hours-2) > 0.01 {
			t.Fatalf("graduate teaching %.1f hours, want actual 2", r.Hours)
		}
	}
}

// An undergrad keeps its own declared length, and the flat rule must NOT reach
// it. The college has real courses on both sides — SC362004 bills one hour of a
// two-hour lecture, SC363101 declares and bills the whole period — so imposing
// one hour everywhere would underpay the second against a form somebody signed.
// See TestGenerate_FullAttendanceKeepsTheWholeLecture, which is that course.
func TestAttendanceDuty_UndergradKeepsItsDeclaredLength(t *testing.T) {
	f := twoHourLectureFixture(t, "undergrad") // declares attendance_hrs = 2
	for _, r := range attendanceRows(t, f) {
		if math.Abs(r.Hours-2) > 0.01 {
			t.Fatalf("เช็คชื่อ on %s billed %.1f hrs, want the declared 2 — the flat "+
				"graduate rule has leaked onto an undergrad course whose signed "+
				"form says otherwise", r.WorkDate, r.Hours)
		}
	}
}

// Graduate generated time stays inside the actual two-hour period.
func TestAttendanceDuty_TrimKeepsTheRowInsideItsPeriod(t *testing.T) {
	f := twoHourLectureFixture(t, "phd")
	for _, r := range attendanceRows(t, f) {
		sm, ok1 := parseHM(r.StartTime)
		em, ok2 := parseHM(r.EndTime)
		if !ok1 || !ok2 {
			t.Fatalf("unparseable window %s-%s", r.StartTime, r.EndTime)
		}
		if em-sm != 120 {
			t.Errorf("%s %s-%s spans %d minutes, want 120", r.WorkDate, r.StartTime, r.EndTime, em-sm)
		}
	}
}

// A period no longer than the duty is left alone rather than stretched.
func TestAttendanceDuty_ShorterPeriodIsNotPaddedOut(t *testing.T) {
	f := twoHourLectureFixture(t, "phd")
	// Squeeze the lecture to a single hour: the trim must not touch it.
	f.exec(`UPDATE section_schedules SET end_time = start_time + interval '1 hour'
	         WHERE section_id = $1 AND kind = 'lecture'`, f.SectionID)
	for _, r := range attendanceRows(t, f) {
		if math.Abs(r.Hours-1) > 0.01 {
			t.Errorf("a one-hour lecture produced a %.1f-hour เช็คชื่อ row on %s",
				r.Hours, r.WorkDate)
		}
	}
}
