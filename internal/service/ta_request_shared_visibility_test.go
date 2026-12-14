package service

import "testing"

func TestListForLecturer_SharedCourseRequestsAndCurrentMembership(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	co := f.insertUser("lecturer", "co-teacher")
	outsider := f.insertUser("lecturer", "outsider")
	f.exec(`INSERT INTO teaching_lecturers(teaching_course_id,lecturer_id,is_primary) VALUES($1,$2,false)`, f.CourseID, co)
	res, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}

	shared, err := f.Req.ListForLecturer(f.ctx, co)
	if err != nil {
		t.Fatal(err)
	}
	if len(shared) != 1 || shared[0].ID != res.ID || shared[0].LecturerID != f.LecturerID || shared[0].LecturerName == "" {
		t.Fatalf("co-teacher must see the same request and its filer: %+v", shared)
	}
	if shared[0].CanCancel {
		t.Fatal("co-teacher must not be offered cancellation of another filer's request")
	}
	detail, err := f.Req.Detail(f.ctx, res.ID)
	if err != nil || detail.LecturerID != f.LecturerID {
		t.Fatalf("detail must identify the original filer: %+v, %v", detail, err)
	}
	staffRows, err := f.Req.ListAll(f.ctx)
	if err != nil || len(staffRows) != 1 || staffRows[0].ID != res.ID {
		t.Fatalf("staff must see the same request: %+v, %v", staffRows, err)
	}
	owned, err := f.Req.ListForLecturer(f.ctx, f.LecturerID)
	if err != nil {
		t.Fatal(err)
	}
	if len(owned) != 1 || !owned[0].CanCancel {
		t.Fatalf("filer's cancellation eligibility was lost: %+v", owned)
	}
	other, err := f.Req.ListForLecturer(f.ctx, outsider)
	if err != nil || len(other) != 0 {
		t.Fatalf("outsider must not see requests: %+v, %v", other, err)
	}
	f.exec(`DELETE FROM teaching_lecturers WHERE teaching_course_id=$1 AND lecturer_id=$2`, f.CourseID, f.LecturerID)
	removed, err := f.Req.ListForLecturer(f.ctx, f.LecturerID)
	if err != nil || len(removed) != 0 {
		t.Fatalf("removed filer must not retain visibility: %+v, %v", removed, err)
	}
}
