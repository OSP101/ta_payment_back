package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// authz.go centralises object-level access checks that must hold at the service
// layer. Route-level RBAC only proves "this user has role X"; it does not prove
// "this lecturer owns this course" or "this TA owns this assignment". Those
// object-level checks live here so every mutating path can enforce them
// consistently and IDOR bugs cannot creep back in per-endpoint.

// lecturerOwnsCourse reports whether actor teaches the given teaching course.
// LecturerOwnsCourse is the exported form for handlers that must gate a read
// before calling into a service method that has no actor of its own.
func (s *TeachingService) LecturerOwnsCourse(ctx context.Context, actor, tcID uuid.UUID) (bool, error) {
	return lecturerOwnsCourse(ctx, s.pool, actor, tcID)
}

func lecturerOwnsCourse(ctx context.Context, pool *pgxpool.Pool, actor, tcID uuid.UUID) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM teaching_lecturers WHERE teaching_course_id = $1 AND lecturer_id = $2)`,
		tcID, actor).Scan(&ok)
	return ok, err
}

// Teaching membership grants read access. TA decisions belong to exactly one
// primary lecturer; malformed or unassigned rosters fail closed.
func primaryLecturerOwnsCourse(ctx context.Context, q querier, actor, tcID uuid.UUID) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT COUNT(*)=1 AND COALESCE(bool_or(lecturer_id=$2),false)
		FROM teaching_lecturers WHERE teaching_course_id=$1 AND is_primary`, tcID, actor).Scan(&ok)
	return ok, err
}

func (s *TeachingService) CanManageTA(ctx context.Context, actor, tcID uuid.UUID) (bool, error) {
	privileged, err := isPrivileged(ctx, s.pool, actor)
	if err != nil || privileged {
		return privileged, err
	}
	return primaryLecturerOwnsCourse(ctx, s.pool, actor, tcID)
}

func assertPrimaryTAManager(ctx context.Context, q querier, actor, tcID uuid.UUID) error {
	ok, err := primaryLecturerOwnsCourse(ctx, q, actor, tcID)
	if err != nil {
		return err
	}
	if !ok {
		return Forbidden("เฉพาะอาจารย์ผู้รับผิดชอบหลักเท่านั้นที่จัดการคำขอ TA และอนุมัติบันทึกเวลาได้ กรุณาติดต่อเจ้าหน้าที่หากต้องเปลี่ยนผู้รับผิดชอบ")
	}
	return nil
}

// Hold the roster's parent lock through a decision. A staff transfer takes
// FOR UPDATE on this row, so an old primary cannot approve after that transfer
// commits merely because their HTTP request passed its first check earlier.
func lockTACourseAuthority(ctx context.Context, tx pgx.Tx, actor, tcID uuid.UUID, privileged bool) error {
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM teaching_courses WHERE id=$1 FOR SHARE`, tcID).Scan(&id); err != nil {
		return err
	}
	if !privileged {
		return assertPrimaryTAManager(ctx, tx, actor, tcID)
	}
	return nil
}

// taHasApprovedAssignment reports whether the TA holds at least one approved
// assignment in the teaching course. The monthly submission workflow uses this
// to refuse status rows for arbitrary (TA × course) pairs.
func taHasApprovedAssignment(ctx context.Context, pool *pgxpool.Pool, taID, tcID uuid.UUID) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM ta_request_assignments a
			JOIN sections sec ON sec.id = a.section_id
			JOIN ta_requests r ON r.id = a.request_id AND r.status = 'approved'
			WHERE a.ta_id = $1 AND sec.teaching_course_id = $2)`,
		taID, tcID).Scan(&ok)
	return ok, err
}

// courseLecturerIDs returns every lecturer assigned to the teaching course —
// the notification fan-out target for submit/sign events.
func courseLecturerIDs(ctx context.Context, pool *pgxpool.Pool, tcID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := pool.Query(ctx,
		`SELECT lecturer_id FROM teaching_lecturers WHERE teaching_course_id = $1`, tcID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// hasRole reports whether the actor holds any of the given role codes.
func hasRole(ctx context.Context, pool *pgxpool.Pool, actor uuid.UUID, roles ...string) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM user_roles WHERE user_id = $1 AND role::text = ANY($2))`,
		actor, roles).Scan(&ok)
	return ok, err
}

// isPrivileged reports whether the actor is an admin or staff member — the two
// roles allowed to manage any course regardless of ownership.
func isPrivileged(ctx context.Context, pool *pgxpool.Pool, actor uuid.UUID) (bool, error) {
	return hasRole(ctx, pool, actor, "admin", "staff")
}

// assertCourseManager allows the action when the actor is privileged
// (admin/staff) or teaches the course. Returns ErrForbidden otherwise.
func assertCourseManager(ctx context.Context, pool *pgxpool.Pool, actor, tcID uuid.UUID) error {
	_, err := courseAccess(ctx, pool, actor, tcID)
	return err
}

// Makeups (วันชดเชย) are the course's own call: lecturer, staff or admin
// through assertCourseManager. TAs used to file, waive and delete them too;
// the faculty decided on 27/09/2026 that makeup dates come from TDBM and the
// course, never from a TA (who could otherwise declare an ordinary day
// cancelled and bill a Saturday sitting). A TA's path is RemindLecturer.

// courseAccess is assertCourseManager plus the answer to "which kind of
// manager". Both may act on the course, but not equally: admin/staff have full
// control, while an owning lecturer is restricted to the narrow set of edits
// described in teaching.go (they cannot add, rename or delete a section, and
// may fill in a missing timetable only once). Callers that enforce those limits
// need the distinction; the rest use assertCourseManager.
//
// Returns ErrForbidden for anyone who is neither.
func courseAccess(ctx context.Context, pool *pgxpool.Pool, actor, tcID uuid.UUID) (privileged bool, err error) {
	priv, err := isPrivileged(ctx, pool, actor)
	if err != nil {
		return false, err
	}
	if priv {
		return true, nil
	}
	owns, err := lecturerOwnsCourse(ctx, pool, actor, tcID)
	if err != nil {
		return false, err
	}
	if !owns {
		return false, ErrForbidden
	}
	return false, nil
}

// assignmentContext resolves the parent teaching course, section, request
// status and the owning TA for a work-log assignment. SectionID is required by
// the worklog validator to look up makeup schedules. ReimburseScope gates
// which activity types the worklog Generate/Upsert flow may create — the
// frontend already restricts the picker, but the server needs the same rule
// so a stale tab or scripted client can't POST an unauthorized activity.
//
// The Allow* flags are the finer-grained "what did the lecturer actually
// declare this TA doing" gate, derived from ta_workload_forms:
//   - undergrad: attendance_hrs → lecture, lab_hrs → lab,
//     check_work_hrs → review, ug_other_hrs → other
//   - grad (master/phd): help_teach_hrs → lecture+lab, grade_hrs → review.
//     other_hrs → other, prep_hrs → prep, each with its own weekly cap.
//
// If no workload form exists yet (older data or partial setup) all flags
// default to true so existing flows don't break — the scope gate above is
// still enforced.
type assignmentContext struct {
	AssignmentID     uuid.UUID
	TeachingCourseID uuid.UUID
	SectionID        uuid.UUID
	TAID             uuid.UUID
	RequestStatus    string
	ReimburseScope   string
	Level            string
	Track            string
	AllowLecture     bool
	AllowLab         bool
	AllowReview      bool
	AllowOther       bool
	AllowPrep        bool
	// Weekly hour caps per activity, derived from the workload form. Same
	// mapping as TAAssignment (undergrad: attendance/lab/check_work/ug_other;
	// grad: help_teach shared for lecture+lab, grade, other+prep). Zero when
	// HasWorkloadForm=false — callers must gate on HasWorkloadForm before
	// enforcing.
	WeeklyCapLecture       float64
	WeeklyCapLab           float64
	WeeklyCapReview        float64
	WeeklyCapOther         float64
	WeeklyCapPrep          float64
	WeeklyLectureLabShared bool
	HasWorkloadForm        bool
	// WeeklyTotalHours is the sum of the declared weekly workload hours. Times
	// weeks-in-term it yields the TERM ceiling that bounds total logged hours.
	// Zero when HasWorkloadForm=false.
	WeeklyTotalHours float64
	// AttendanceDutyHrs is how long the เช็คชื่อ duty runs inside ONE lecture
	// period — a duration, not a weekly budget.
	//
	// Undergrad: the workload form's attendance_hrs, which the lecturer states
	// per course and the college's signed forms follow — SC363101 declares the
	// full period and its claim form bills the whole window, while SC362004
	// declares one hour of a two-hour lecture and bills only that hour.
	//
	// Graduate: a flat one hour. That form has no attendance field at all
	// (help_teach_hrs is a combined lecture+lab ceiling — a budget, and using it
	// as a duration would bill the lab's hours as attendance), so the length is
	// the system's to set.
	AttendanceDutyHrs float64
}

func loadAssignmentContext(ctx context.Context, pool *pgxpool.Pool, assignmentID uuid.UUID) (*assignmentContext, error) {
	ac := assignmentContext{AssignmentID: assignmentID}
	// LEFT JOIN ta_workload_forms so an assignment without a workload row
	// still returns; COALESCE ensures NULL numeric fields don't blow up the
	// comparison and get treated as "no hours declared" (which then falls
	// back to "allow all" below).
	var (
		help, prep, grade, other        float64
		attendance, check, ugOther, lab float64
		labOther                        float64
		hasForm                         bool
	)
	err := pool.QueryRow(ctx, `
		SELECT sec.teaching_course_id, sec.id, a.ta_id, r.status::text,
		       r.reimburse_scope::text, a.level::text, sec.track::text,
		       COALESCE(wf.help_teach_hrs, 0),
		       COALESCE(wf.prep_hrs, 0),
		       COALESCE(wf.grade_hrs, 0),
		       COALESCE(wf.other_hrs, 0),
		       COALESCE(wf.attendance_hrs, 0),
		       COALESCE(wf.check_work_hrs, 0),
		       COALESCE(wf.ug_other_hrs, 0),
		       COALESCE(wf.lab_hrs, 0),
		       COALESCE(wf.lab_other_hrs, 0),
		       (wf.id IS NOT NULL)
		FROM ta_request_assignments a
		JOIN sections sec ON sec.id = a.section_id
		JOIN ta_requests r ON r.id = a.request_id
		LEFT JOIN ta_workload_forms wf ON wf.assignment_id = a.id
		WHERE a.id = $1`, assignmentID).Scan(
		&ac.TeachingCourseID, &ac.SectionID, &ac.TAID, &ac.RequestStatus,
		&ac.ReimburseScope, &ac.Level, &ac.Track,
		&help, &prep, &grade, &other,
		&attendance, &check, &ugOther, &lab,
		&labOther,
		&hasForm,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	// No workload row → conservative default (don't lock the TA out of any
	// activity type). Once the lecturer fills in the form, the flags kick in.
	ac.HasWorkloadForm = hasForm
	if !hasForm {
		ac.AllowLecture, ac.AllowLab, ac.AllowReview, ac.AllowOther = true, true, true, true
		return &ac, nil
	}
	if ac.Level == "undergrad" {
		ac.AllowLecture = attendance > 0
		ac.AllowLab = lab > 0
		ac.AllowReview = check > 0
		// Undergrad "อื่นๆ" comes in two flavours that share activity='other'
		// and are told apart by parent_kind: ug_other_hrs sits beside the
		// lecture, lab_other_hrs beside the lab. Either one authorizes the
		// activity, and the weekly cap is their sum because the cap is checked
		// per activity, not per parent_kind. prep_hrs is grad-only.
		ac.AllowOther = ugOther > 0 || labOther > 0
		ac.WeeklyCapLecture = attendance
		ac.AttendanceDutyHrs = attendance
		ac.WeeklyCapLab = lab
		ac.WeeklyCapReview = check
		ac.WeeklyCapOther = ugOther + labOther
		ac.WeeklyLectureLabShared = false
		ac.WeeklyTotalHours = attendance + lab + check + ugOther + labOther
	} else { // master / phd → grad workload fields
		// help_teach = ช่วยสอน covers both lecture and lab sessions
		// depending on section schedule, so authorize both when > 0.
		ac.AllowLecture = help > 0
		ac.AllowLab = help > 0
		ac.AllowReview = grade > 0
		ac.AllowOther = other > 0
		ac.AllowPrep = prep > 0
		// help_teach is a combined cap: lecture + lab weekly total must stay
		// under it (not each independently). WeeklyLectureLabShared=true tells
		// enforcement to sum the two activities before comparing.
		ac.WeeklyCapLecture = help
		ac.WeeklyCapLab = help
		ac.AttendanceDutyHrs = attendanceDutyHours
		ac.WeeklyCapReview = grade
		ac.WeeklyCapOther = other
		ac.WeeklyCapPrep = prep
		ac.WeeklyLectureLabShared = true
		ac.WeeklyTotalHours = help + grade + other + prep
	}
	return &ac, nil
}

// assertActiveLecturers is the single rule for who may be written into
// teaching_lecturers: every id must be an existing, active account holding the
// lecturer role.
//
// A teaching_lecturers row is authority, not a label — it is what
// lecturerOwnsCourse reads to grant access to a course's worklogs and budget.
// TA decisions additionally require its unique primary lecturer. The three
// writers of this table used to disagree: ReplaceLecturers checked, Create and
// the course-code merge trusted the client's list as given. One helper keeps a
// fourth writer from quietly disagreeing again.
func assertActiveLecturers(ctx context.Context, q querier, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	if tx, ok := q.(pgx.Tx); ok {
		if err := lockRoleAccounts(ctx, tx, ids); err != nil {
			return err
		}
	}
	distinct := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		distinct[id] = struct{}{}
	}
	var valid int
	if err := q.QueryRow(ctx,
		`SELECT COUNT(*) FROM users u
		  WHERE u.id = ANY($1) AND u.is_active AND u.deleted_at IS NULL
		    AND EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id = u.id AND ur.role::text = 'lecturer')`,
		ids).Scan(&valid); err != nil {
		return err
	}
	if valid != len(distinct) {
		return Invalid("รายชื่อมีบัญชีที่ไม่ใช่อาจารย์ที่ใช้งานอยู่ปะปนอยู่")
	}
	return nil
}

// Only the designated approver receives a request to approve pending hours.
func coursePrimaryLecturerIDs(ctx context.Context, pool *pgxpool.Pool, tcID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := pool.Query(ctx, `SELECT lecturer_id FROM teaching_lecturers WHERE teaching_course_id=$1 AND is_primary AND (SELECT count(*) FROM teaching_lecturers WHERE teaching_course_id=$1 AND is_primary)=1`, tcID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
