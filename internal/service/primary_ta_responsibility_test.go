package service

import (
	"errors"
	"github.com/google/uuid"
	"strings"
	"testing"
)

func TestPrimaryTAResponsibility_CoTeacherReadsButCannotDecide(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	co := f.insertUser("lecturer", "co-teacher")
	f.exec(`INSERT INTO teaching_lecturers(teaching_course_id,lecturer_id,is_primary) VALUES($1,$2,false)`, f.CourseID, co)
	id := f.mustUpsert(f.entry(day(10), "09:00", "11:00", 2))
	f.exec(`UPDATE work_logs SET status='submitted',submitted_at=now() WHERE assignment_id=$1`, f.AssignmentID)
	if err := f.Svc.assertCanView(f.ctx, co, f.AssignmentID, false); err != nil {
		t.Fatal(err)
	}
	for label, run := range map[string]func() error{
		"approve": func() error { return f.Svc.Approve(f.ctx, co, f.AssignmentID, "", false) },
		"batch":   func() error { return f.Svc.ApproveMany(f.ctx, co, []uuid.UUID{f.AssignmentID}, "", false) },
		"reject": func() error {
			return f.Svc.Reject(f.ctx, co, f.AssignmentID, "ตรวจสอบก่อนส่งกลับรายการนี้", "", false)
		},
		"cut": func() error {
			return f.Svc.LecturerCut(f.ctx, co, false, id, "ตรวจสอบและตัดรายการนี้ออก")
		},
		"delete": func() error { return f.Svc.StaffDelete(f.ctx, co, false, id) },
	} {
		if err := run(); err == nil || (!errors.Is(err, ErrForbidden) && userErrStatus(err) != 403) {
			t.Fatalf("%s: want forbidden, got %v", label, err)
		}
	}
	if err := f.Svc.Approve(f.ctx, f.LecturerID, f.AssignmentID, "", false); err != nil {
		t.Fatal(err)
	}
	if history, err := f.Svc.ListApprovalHistory(f.ctx, co, f.CourseID); err != nil || len(history) != 1 {
		t.Fatalf("co-teacher history: %+v %v", history, err)
	}
}

func TestPrimaryTAResponsibility_TransferAndOverrideReason(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	co := f.insertUser("lecturer", "new-primary")
	svc := newTeachingSvc(t, f)
	ids := []uuid.UUID{f.LecturerID, co}
	if err := svc.ReplaceLecturers(f.ctx, f.StaffID, f.CourseID, ids, co); err == nil {
		t.Fatal("primary transfer without reason accepted")
	}
	if err := svc.ReplaceLecturers(f.ctx, f.StaffID, f.CourseID, ids, co, "มอบหมายผู้รับผิดชอบหลักคนใหม่"); err != nil {
		t.Fatal(err)
	}
	var note string
	if err := f.Pool.QueryRow(f.ctx, `SELECT note FROM audit_logs WHERE action='teaching_course.lecturers.replace' AND entity_id=$1 ORDER BY id DESC LIMIT 1`, f.CourseID.String()).Scan(&note); err != nil || note == "" {
		t.Fatalf("transfer reason not audited: %q %v", note, err)
	}
	f.mustUpsert(f.entry(day(10), "09:00", "11:00", 2))
	f.exec(`UPDATE work_logs SET status='submitted',submitted_at=now() WHERE assignment_id=$1`, f.AssignmentID)
	if err := f.Svc.Approve(f.ctx, f.LecturerID, f.AssignmentID, "", false); err == nil {
		t.Fatal("old primary still approves")
	}
	if err := f.Svc.Approve(f.ctx, f.StaffID, f.AssignmentID, "", true); err == nil {
		t.Fatal("staff override without reason accepted")
	}
	const reason = "ตรวจเอกสารและอนุมัติแทนอาจารย์หลัก"
	if err := f.Svc.ApproveMany(f.ctx, f.StaffID, []uuid.UUID{f.AssignmentID}, "", true, reason); err != nil {
		t.Fatal(err)
	}
	entries, err := f.Svc.ListApprovalHistory(f.ctx, co, f.CourseID)
	if err != nil || len(entries) != 1 || entries[0].Reason != reason {
		t.Fatalf("override reason missing from history: %+v %v", entries, err)
	}
}

func TestPrimaryTAResponsibility_NewPrimaryManagesExistingRequest(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	co := f.insertUser("lecturer", "co")
	f.exec(`INSERT INTO teaching_lecturers(teaching_course_id,lecturer_id,is_primary) VALUES($1,$2,false)`, f.CourseID, co)
	if _, err := f.Req.Create(f.ctx, co, f.createInput()); err == nil || (!errors.Is(err, ErrForbidden) && userErrStatus(err) != 403) {
		t.Fatalf("co-teacher create: %v", err)
	}
	if _, err := f.Req.CreateOnBehalf(f.ctx, f.StaffID, co, f.createInput()); err == nil {
		t.Fatal("staff filed a new request for a co-teacher instead of the primary")
	}
	res, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE teaching_lecturers SET is_primary=(lecturer_id=$2) WHERE teaching_course_id=$1`, f.CourseID, co)
	if _, err := f.Req.EditInput(f.ctx, f.LecturerID, res.ID); err == nil {
		t.Fatal("old primary still edits")
	}
	if _, err := f.Req.EditInput(f.ctx, co, res.ID); err != nil {
		t.Fatalf("new primary cannot inspect edit input: %v", err)
	}
	rows, err := f.Req.ListForLecturer(f.ctx, co)
	if err != nil || len(rows) != 1 || !rows[0].CanCancel {
		t.Fatalf("new primary list: %+v %v", rows, err)
	}
	if err := f.Req.Cancel(f.ctx, co, res.ID); err != nil {
		t.Fatalf("new primary cannot cancel former filer's request: %v", err)
	}
}

func TestREGPrimaryLecturerMustBeSelectedAndAudited(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	svc := newTeachingSvc(t, f)
	other := f.insertUser("lecturer", "co")
	body := buildREGXlsx(t, regReviewRows())
	preview, err := svc.PreviewREGReview(f.ctx, f.StaffID, f.TermID, "shared.xlsx", body, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := preview.Review
	for i := range r.Courses {
		r.Courses[i].LecturerIDs = []uuid.UUID{f.LecturerID, other}
	}
	checked, err := svc.PreviewREGReview(f.ctx, f.StaffID, f.TermID, "shared.xlsx", body, r)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, issue := range checked.Review.Issues {
		if issue.Kind == "primary_lecturer" && issue.Severity == "error" {
			found = true
		}
	}
	if !found || checked.Review.Ready {
		t.Fatal("multiple lecturers silently chose a primary")
	}
	r = checked.Review
	r.Courses[0].PrimaryLecturerID = other
	checked, err = svc.PreviewREGReview(f.ctx, f.StaffID, f.TermID, "shared.xlsx", body, r)
	if err != nil {
		t.Fatal(err)
	}
	for _, issue := range checked.Review.Issues {
		if strings.Contains(issue.Kind, "primary_lecturer") && issue.Severity == "error" {
			t.Fatalf("explicit primary rejected: %+v", issue)
		}
	}
	r = checked.Review
	for i := range r.Courses[0].Sections {
		r.Courses[0].Sections[i].Curriculum = "OTHER"
	}
	for _, issue := range r.Issues {
		if issue.Severity == "warning" {
			r.Acknowledged = append(r.Acknowledged, issue.ID)
		}
	}
	r.Confirmed = true
	checked, err = svc.PreviewREGReview(f.ctx, f.StaffID, f.TermID, "shared.xlsx", body, r)
	if err != nil {
		t.Fatal(err)
	}
	// Correcting curriculum can change issue fingerprints; acknowledge the new facts.
	for _, issue := range checked.Review.Issues {
		if issue.Severity == "warning" {
			checked.Review.Acknowledged = append(checked.Review.Acknowledged, issue.ID)
		}
	}
	checked.Review.Confirmed = true
	checked, err = svc.PreviewREGReview(f.ctx, f.StaffID, f.TermID, "shared.xlsx", body, checked.Review)
	if err != nil || !checked.Review.Ready {
		t.Fatalf("review not ready: %+v %v", checked, err)
	}
	checked.Review.Confirmed = true
	result, err := svc.CommitREGReview(f.ctx, f.StaffID, f.TermID, "shared.xlsx", body, checked.Review)
	if err != nil {
		t.Fatal(err)
	}
	var primary uuid.UUID
	if err := f.Pool.QueryRow(f.ctx, `SELECT lecturer_id FROM teaching_lecturers WHERE teaching_course_id=$1 AND is_primary`, result.CreatedIDs[0]).Scan(&primary); err != nil || primary != other {
		t.Fatalf("selected primary not persisted: %s %v", primary, err)
	}
	before := regValidationHash(checked.Review, f.TermID)
	checked.Review.Courses[0].PrimaryLecturerID = f.LecturerID
	if before == regValidationHash(checked.Review, f.TermID) {
		t.Fatal("changing primary did not invalidate confirmation")
	}
}

func TestREGPrimaryLecturerFollowsSingleLecturerRosterCorrection(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	svc := newTeachingSvc(t, f)
	previous := f.insertUser("lecturer", "previous")
	body := buildREGXlsx(t, regReviewRows())
	p, err := svc.PreviewREGReview(f.ctx, f.StaffID, f.TermID, "corrected.xlsx", body, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Staff correct a previously selected lead's account, leaving one teacher.
	p.Review.Courses[0].LecturerIDs = []uuid.UUID{f.LecturerID}
	p.Review.Courses[0].PrimaryLecturerID = previous
	p, err = svc.PreviewREGReview(f.ctx, f.StaffID, f.TermID, "corrected.xlsx", body, p.Review)
	if err != nil {
		t.Fatal(err)
	}
	if p.Review.Courses[0].PrimaryLecturerID != f.LecturerID {
		t.Fatal("the corrected single-teacher roster retained its removed lead")
	}
	for _, issue := range p.Review.Issues {
		if issue.Kind == "primary_lecturer" && issue.Severity == "error" {
			t.Fatalf("single-teacher correction left an invisible primary error: %+v", issue)
		}
	}
}
