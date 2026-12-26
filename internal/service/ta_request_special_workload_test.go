package service

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestGraduateSpecialWorkload_MixedAndMultipleSections(t *testing.T) {
	for _, level := range []string{"master", "phd"} {
		for _, tc := range []struct {
			name                        string
			regular, special1, special2 float64
			ok                          bool
		}{
			{"regular14_special6", 14, 6, 0, false},
			{"regular10_special10", 10, 10, 0, true},
			{"two_special4_plus6", 0, 4, 6, true},
			{"two_special4_plus5", 0, 4, 5, false},
		} {
			t.Run(level+"/"+tc.name, func(t *testing.T) {
				rf := newRequestFixture(t, fixtureOpts{Level: level})
				rf.exec(`UPDATE users SET study_level=$2::study_level WHERE id=$1`, rf.TAID, level)
				rf.addTAClass(0, "07:00", "08:00")
				sec := rf.addSection("02", 1)
				rf.exec(`UPDATE sections SET track='special' WHERE id=$1`, sec)
				per := []SectionWorkload{{SectionID: sec, Workload: WorkloadInput{HelpTeachHrs: tc.special1}}}
				if tc.regular > 0 {
					per = append(per, SectionWorkload{SectionID: rf.SectionID, Workload: WorkloadInput{HelpTeachHrs: tc.regular}})
				}
				if tc.special2 > 0 {
					rf.exec(`UPDATE sections SET track='special' WHERE id=$1`, rf.SectionID)
					per = append(per, SectionWorkload{SectionID: rf.SectionID, Workload: WorkloadInput{HelpTeachHrs: tc.special2}})
				}
				res, err := rf.Req.Create(rf.ctx, rf.LecturerID, rf.inputFor(per, level))
				if !tc.ok {
					if err == nil {
						t.Fatal("insufficient special hours accepted")
					}
					if e, ok := err.(*UserError); !ok || e.Status != 400 {
						t.Fatalf("want API 400, got %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if res.Status != "approved" {
					t.Fatalf("valid request: %+v", res)
				}
			})
		}
	}
}

func TestGraduateSpecialWorkload_EditAndSectionUpdateRollback(t *testing.T) {
	rf := newRequestFixture(t, fixtureOpts{Level: "master"})
	rf.exec(`UPDATE users SET study_level='master' WHERE id=$1`, rf.TAID)
	rf.exec(`UPDATE sections SET track='special' WHERE id=$1`, rf.SectionID)
	rf.addTAClass(0, "07:00", "08:00")
	input := func(h float64) CreateTARequestInput {
		return rf.inputFor([]SectionWorkload{{SectionID: rf.SectionID, Workload: WorkloadInput{HelpTeachHrs: h}}}, "master")
	}
	res, err := rf.Req.Create(rf.ctx, rf.LecturerID, input(10))
	if err != nil {
		t.Fatal(err)
	}
	var aid uuid.UUID
	if err := rf.Pool.QueryRow(rf.ctx, `SELECT id FROM ta_request_assignments WHERE request_id=$1`, res.ID).Scan(&aid); err != nil {
		t.Fatal(err)
	}
	var snapshots int
	if err := rf.Pool.QueryRow(rf.ctx, `SELECT count(*) FROM ta_request_calculation_snapshots WHERE request_id=$1`, res.ID).Scan(&snapshots); err != nil {
		t.Fatal(err)
	}
	for _, h := range []float64{6, 20.01} {
		if err := rf.Req.UpdateAssignmentWorkload(rf.ctx, rf.LecturerID, aid, WorkloadInput{HelpTeachHrs: h}); err == nil {
			t.Fatalf("edit %.2f accepted", h)
		}
	}
	if _, err := rf.Req.Edit(rf.ctx, rf.LecturerID, res.ID, input(6)); err == nil {
		t.Fatal("replacement bypassed floor")
	}
	var hours float64
	var after int
	if err := rf.Pool.QueryRow(rf.ctx, `SELECT help_teach_hrs FROM ta_workload_forms WHERE assignment_id=$1`, aid).Scan(&hours); err != nil {
		t.Fatal(err)
	}
	if err := rf.Pool.QueryRow(rf.ctx, `SELECT count(*) FROM ta_request_calculation_snapshots WHERE request_id=$1`, res.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if hours != 10 || after != snapshots || rf.status(res.ID) != "approved" {
		t.Fatalf("failed edits changed state: hours=%v snapshots=%d/%d", hours, after, snapshots)
	}
	if err := rf.Req.UpdateAssignmentWorkload(rf.ctx, rf.LecturerID, aid, WorkloadInput{HelpTeachHrs: 20}); err != nil {
		t.Fatal(err)
	}
}

func TestGraduateSpecialWorkload_AddSectionsAndRecheck(t *testing.T) {
	rf := newRequestFixture(t, fixtureOpts{Level: "master"})
	rf.exec(`UPDATE users SET study_level='master' WHERE id=$1`, rf.TAID)
	rf.addTAClass(0, "07:00", "08:00")
	res, err := rf.Req.Create(rf.ctx, rf.LecturerID, rf.inputFor([]SectionWorkload{{SectionID: rf.SectionID, Workload: WorkloadInput{HelpTeachHrs: 10}}}, "master"))
	if err != nil {
		t.Fatal(err)
	}
	sec := rf.addSection("02", 2)
	rf.exec(`UPDATE sections SET track='special' WHERE id=$1`, sec)
	if _, err := rf.addSecs(res.ID, SectionWorkload{SectionID: sec, Workload: WorkloadInput{HelpTeachHrs: 6}}); err == nil || !strings.Contains(err.Error(), "10 ชม.") {
		t.Fatalf("add bypassed minimum: %v", err)
	}
	if n := rf.countAssignments(res.ID); n != 1 {
		t.Fatalf("failed add persisted: %d", n)
	}
	if _, err := rf.addSecs(res.ID, SectionWorkload{SectionID: sec, Workload: WorkloadInput{HelpTeachHrs: 10}}); err != nil {
		t.Fatal(err)
	}
	// Model legacy stored declarations: the decision must not approve six
	// special hours just because regular hours bring the total to twenty.
	rf.exec(`UPDATE ta_workload_forms SET help_teach_hrs=CASE WHEN assignment_id IN (SELECT id FROM ta_request_assignments WHERE request_id=$1 AND section_id=$2) THEN 6 ELSE 14 END WHERE assignment_id IN (SELECT id FROM ta_request_assignments WHERE request_id=$1)`, res.ID, sec)
	tx, err := rf.Pool.Begin(rf.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(rf.ctx)
	checks, _, err := rf.Req.autoDecide(rf.ctx, tx, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if c.Rule == "graduate_special_workload" {
			if c.Passed || !strings.Contains(c.Message, "6.00") {
				t.Fatalf("wrong check: %+v", c)
			}
			return
		}
	}
	t.Fatal("missing special-track decision check")
}

func TestGraduateSpecialWorkload_DeferredAndUndergraduate(t *testing.T) {
	for _, level := range []string{"master", "undergrad"} {
		t.Run(level, func(t *testing.T) {
			rf := newRequestFixture(t, fixtureOpts{Level: level})
			rf.exec(`UPDATE users SET study_level=$2::study_level WHERE id=$1`, rf.TAID, level)
			rf.exec(`UPDATE sections SET track='special' WHERE id=$1`, rf.SectionID)
			w := WorkloadInput{HelpTeachHrs: 6}
			if level == "undergrad" {
				w = WorkloadInput{AttendanceHrs: 2}
			}
			_, err := rf.Req.Create(rf.ctx, rf.LecturerID, rf.inputFor([]SectionWorkload{{SectionID: rf.SectionID, Workload: w}}, level))
			if level == "master" {
				if err == nil {
					t.Fatal("missing timetable bypassed minimum")
				}
			} else if err != nil {
				t.Fatalf("undergraduate should not have special minimum: %v", err)
			}
		})
	}
}
