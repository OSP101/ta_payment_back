package service

import (
	"context"
	"github.com/google/uuid"
	"testing"
)

func TestClassSchedulePolicy_Levels(t *testing.T) {
	for _, level := range []string{"undergrad", "master", "phd"} {
		t.Run(level, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{Level: level, NoOwnClassSchedule: true})
			f.exec(`UPDATE users SET study_level=$2 WHERE id=$1`, f.TAID, level)
			ctx := context.Background()
			required := level == "undergrad"
			svc := &TARequestService{pool: f.Pool}
			if err := svc.checkTASchedule(ctx, f.Pool, f.TAID, f.TermID, "TA"); (err != nil) != required {
				t.Fatalf("request schedule gate: %v", err)
			}
			if err := f.Svc.assertOwnClassScheduleFilled(ctx, f.TAID, f.TermID); (err != nil) != required {
				t.Fatalf("worklog schedule gate: %v", err)
			}
			missing, err := tasMissingSchedule(ctx, f.Pool, f.RequestID, f.TermID)
			if err != nil {
				t.Fatal(err)
			}
			if (len(missing) > 0) != required {
				t.Fatalf("missing: %v", missing)
			}
			// A stored schedule must not silently reintroduce the graduate constraint.
			f.exec(`INSERT INTO ta_class_schedules(id,user_id,term_id,day_of_week,start_time,end_time,is_wba) VALUES($1,$2,$3,1,'09:00','12:00',false)`, uuid.New(), f.TAID, f.TermID)
			f.exec(`DELETE FROM section_schedules WHERE section_id=$1`, f.SectionID)
			f.exec(`INSERT INTO section_schedules(section_id,kind,day_of_week,start_time,end_time) VALUES($1,'lab',1,'09:00','12:00')`, f.SectionID)
			blocks, err := loadOwnClassBlocks(ctx, f.Pool, f.TAID, f.TermID)
			if err != nil {
				t.Fatal(err)
			}
			if (len(blocks) > 0) != required {
				t.Fatalf("own class blocks: %v", blocks)
			}
			total, clashes, err := sectionClash(ctx, f.Pool, f.TAID, f.SectionID)
			if err != nil {
				t.Fatal(err)
			}
			if total != 1 || (clashes > 0) != required {
				t.Fatalf("section clash: %d/%d", clashes, total)
			}
			kinds, hours, err := sectionAvailabilityByKind(ctx, f.Pool, f.TAID, f.SectionID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if kinds.fullyBlocked("lab") != required {
				t.Fatalf("availability: %v %v", kinds, hours)
			}
			byKind, err := sectionClashByKind(ctx, f.Pool, f.TAID, f.SectionID)
			if err != nil {
				t.Fatal(err)
			}
			if byKind.fullyBlocked("lab") != required {
				t.Fatalf("clash by kind: %v", byKind)
			}
			if err := svc.checkOwnClassConflict(ctx, f.Pool, f.TAID, f.SectionID, "TA"); (err != nil) != required {
				t.Fatalf("own conflict: %v", err)
			}
			details, err := sectionClashDetails(ctx, f.Pool, f.TAID, f.SectionID)
			if err != nil {
				t.Fatal(err)
			}
			if (len(details) > 0) != required {
				t.Fatalf("details: %v", details)
			}
			tx, err := f.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			checks, _, err := svc.autoDecide(ctx, tx, f.RequestID)
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, check := range checks {
				seen[check.Rule] = true
			}
			for _, rule := range []string{"schedule", "own_conflict"} {
				if seen[rule] != required {
					t.Errorf("rule %s present=%v, required=%v", rule, seen[rule], required)
				}
			}
		})
	}
}

func TestClassSchedulePolicy_GraduateRequestApprovesWithoutTimetable(t *testing.T) {
	for _, level := range []string{"master", "phd"} {
		for _, stored := range []bool{false, true} {
			name := level
			if stored {
				name += "_stored_clash"
			}
			t.Run(name, func(t *testing.T) {
				rf := newRequestFixture(t, fixtureOpts{Level: level})
				rf.exec(`UPDATE users SET study_level=$2 WHERE id=$1`, rf.TAID, level)
				if stored {
					rf.addTAClass(1, "08:00", "18:00")
				}
				in := rf.createInput()
				in.Assignments[0].Level = level
				in.Assignments[0].Workload = WorkloadInput{HelpTeachHrs: 2, PrepHrs: 1, OtherHrs: 1}
				result, err := rf.Req.Create(rf.ctx, rf.LecturerID, in)
				if err != nil {
					t.Fatal(err)
				}
				if result.Status != "approved" {
					t.Fatalf("want approved, got %s: %+v", result.Status, result.Checks)
				}
				for _, check := range result.Checks {
					if check.Rule == "schedule" || check.Rule == "own_conflict" {
						t.Fatalf("graduate schedule check: %+v", check)
					}
				}
				state, reason := rf.assignmentState(result.ID)
				if state != "active" {
					t.Fatalf("graduate assignment should stay active, got %s: %v", state, reason)
				}
			})
		}
	}
}
