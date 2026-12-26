package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/timeutil"
)

type TARequestService struct {
	pool   *pgxpool.Pool
	aud    *audit.Auditor
	budget *BudgetService
	notify *NotifyService
}

// querier is the read subset both *pgxpool.Pool and pgx.Tx satisfy. All
// eligibility helpers accept it so they can run inside an auto-decide tx (to
// see advisory locks) or on the pool (for read-only projections such as
// Detail's per-assignment warning banner).
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// DecisionCheck is one line of the "การตรวจสอบของระบบ" checklist that the
// staff accordion renders. Rows are appended in a deterministic order per TA;
// callers should not mutate this list post-decision.
type DecisionCheck struct {
	Rule   string `json:"rule"`
	TAName string `json:"ta,omitempty"`
	Passed bool   `json:"passed"`
	// Warning marks a failing check as informational-only: staff still sees
	// it in the checklist, and reject_reason still lists it, but the overall
	// verdict is not flipped to 'rejected' just because of it. Used for
	// docs-not-approved so the lecturer can submit and staff can follow up.
	Warning bool   `json:"warning,omitempty"`
	Message string `json:"message"`
}

// CreateResult is what Create returns to the handler: 'approved' or
// 'rejected', or 'submitted' while the TA's timetable is still missing.
//
// A submission files one request per TA (0149), so Create fills Requests with
// every TA's own result; the top-level fields are the first TA's, which keeps
// a single-TA submission reading as it always did.
type CreateResult struct {
	ID           uuid.UUID       `json:"id"`
	Status       string          `json:"status"`
	Checks       []DecisionCheck `json:"decision_checks"`
	RejectReason string          `json:"reject_reason,omitempty"`
	BatchID      *uuid.UUID      `json:"batch_id,omitempty"`
	TAID         *uuid.UUID      `json:"ta_id,omitempty"`
	TAName       string          `json:"ta_name,omitempty"`
	Requests     []CreateResult  `json:"requests,omitempty"`
}

// WorkloadInput's Hrs fields carry validate:"gte=0,lte=99" mirroring
// validateWorkloadFields below — each is stored as NUMERIC(4,2), so >99 is
// already rejected there; the tag just catches it before the DB round trip.
// Desc fields have no DB length limit (TEXT columns) but are free text a TA
// types, so max=500 bounds them to something sane.
type WorkloadInput struct {
	HelpTeachHrs  float64 `json:"help_teach_hrs" validate:"gte=0,lte=99"`
	HelpTeachDesc string  `json:"help_teach_desc" validate:"omitempty,max=500"`
	PrepHrs       float64 `json:"prep_hrs" validate:"gte=0,lte=99"`
	PrepDesc      string  `json:"prep_desc" validate:"omitempty,max=500"`
	GradeHrs      float64 `json:"grade_hrs" validate:"gte=0,lte=99"`
	GradeDesc     string  `json:"grade_desc" validate:"omitempty,max=500"`
	OtherHrs      float64 `json:"other_hrs" validate:"gte=0,lte=99"`
	OtherDesc     string  `json:"other_desc" validate:"omitempty,max=500"`
	CheckWorkHrs  float64 `json:"check_work_hrs" validate:"gte=0,lte=99"`
	AttendanceHrs float64 `json:"attendance_hrs" validate:"gte=0,lte=99"`
	UGOtherHrs    float64 `json:"ug_other_hrs" validate:"gte=0,lte=99"`
	UGOtherDesc   string  `json:"ug_other_desc" validate:"omitempty,max=500"`
	LabHrs        float64 `json:"lab_hrs" validate:"gte=0,lte=99"`
	// Support for a lab section done OUTSIDE the slot — prep, materials,
	// marking lab sheets. Mutually exclusive with LabHrs: a TA either runs the
	// session or supports it, never both for the same group.
	LabOtherHrs  float64 `json:"lab_other_hrs" validate:"gte=0,lte=99"`
	LabOtherDesc string  `json:"lab_other_desc" validate:"omitempty,max=500"`
}

type CreateTARequestInput struct {
	TeachingCourseID uuid.UUID `json:"teaching_course_id" validate:"required"`
	// oneof mirrors the exact check in Create below (lecture/lab/both).
	ReimburseScope string `json:"reimburse_scope" validate:"required,oneof=lecture lab both"`
	// Counts has no length floor in Create — a request can reference sections
	// purely through Assignments — so only its elements are validated (dive).
	Counts []struct {
		SectionID      uuid.UUID `json:"section_id" validate:"required"`
		UndergradCount int       `json:"undergrad_count" validate:"gte=0"`
		GraduateCount  int       `json:"graduate_count" validate:"gte=0"`
	} `json:"counts" validate:"omitempty,dive"`
	// required: Create rejects an empty Assignments list outright.
	Assignments []AssignmentInput `json:"assignments" validate:"required,dive"`
}

// AssignmentInput is one TA's placement within a request. Named rather than
// anonymous so callers and tests can build one without restating the whole
// shape — the previous inline struct had to be copied verbatim everywhere and
// broke at every field addition.
type AssignmentInput struct {
	// SectionIDs lists every section this TA is assigned to within the
	// request. Each becomes its own ta_request_assignments row so worklog can
	// attribute time to the specific section taught.
	SectionIDs []uuid.UUID `json:"section_ids" validate:"required,dive,required"`
	TAID       uuid.UUID   `json:"ta_id" validate:"required"`
	// Level is only a fallback: validateTA prefers the TA's own on-file study
	// level and only falls back to this value when the DB has none. Left
	// omittable for that reason; when present it must still be one of the
	// three levels the resolved value is checked against.
	Level string `json:"level" validate:"omitempty,oneof=undergrad master phd"`
	// Workload is the fallback declaration applied to every section that has
	// no entry in SectionWorkloads. Kept so a client that declares one figure
	// for the whole assignment keeps working.
	Workload WorkloadInput `json:"workload"`
	// SectionWorkloads carries the per-section hours the lecturers asked for:
	// each group gets its own figure, bounded by the course's weekly contact
	// hours for that kind — the numbers in the 3(3-0-6) notation. Optional:
	// resolveSectionWorkloads falls back to Workload above for any section
	// missing here.
	SectionWorkloads []SectionWorkload `json:"section_workloads" validate:"omitempty,dive"`
}

// SectionWorkload is one section's slice of a TA's declared weekly workload.
type SectionWorkload struct {
	SectionID uuid.UUID     `json:"section_id" validate:"required"`
	Workload  WorkloadInput `json:"workload"`
}

// Create runs input integrity checks upfront and then auto-decides the
// request atomically inside a single tx. Structural failures (unknown TA,
// wrong section, negative workload, etc.) return an error and never persist a
// row. Missing approved documents or timetables leave the request submitted;
// other business-rule failures persist as a rejected row so staff can display
// the checklist that produced the verdict.
func (s *TARequestService) Create(ctx context.Context, lecturerID uuid.UUID, in CreateTARequestInput) (*CreateResult, error) {
	return s.create(ctx, lecturerID, lecturerID, in)
}

// CreateOnBehalf files a request for lecturerID, sent by an officer (actor)
// for a lecturer who does not do it themselves (03/10/2026). Every rule is the
// lecturer's own — the request is THEIR request, judged against THEIR course —
// only the audit actor and ta_requests.submitted_by say who pressed send, and
// the lecturer is told it was filed for them.
func (s *TARequestService) CreateOnBehalf(ctx context.Context, actor, lecturerID uuid.UUID, in CreateTARequestInput) (*CreateResult, error) {
	teaches, err := lecturerOwnsCourse(ctx, s.pool, lecturerID, in.TeachingCourseID)
	if err != nil {
		return nil, err
	}
	if !teaches {
		return nil, Invalid("อาจารย์ที่เลือกไม่ได้เป็นผู้สอนของรายวิชานี้")
	}
	if err := assertPrimaryTAManager(ctx, s.pool, lecturerID, in.TeachingCourseID); err != nil {
		return nil, err
	}
	res, err := s.create(ctx, actor, lecturerID, in)
	if err != nil {
		return nil, err
	}
	s.notifyFiledOnBehalf(ctx, actor, lecturerID, in.TeachingCourseID, "ส่งคำขอผู้ช่วยสอน")
	return res, nil
}

func (s *TARequestService) create(ctx context.Context, actor, lecturerID uuid.UUID, in CreateTARequestInput) (*CreateResult, error) {
	return s.createOrEdit(ctx, actor, lecturerID, in, uuid.Nil)
}

// EditInput returns the primary lecturer's course request in the form's input shape,
// including requests filed by a former primary.
func (s *TARequestService) EditInput(ctx context.Context, actor, reqID uuid.UUID) (*CreateTARequestInput, error) {
	return s.editInput(ctx, actor, reqID, false)
}

// EditInputOnBehalf is for staff/admin handlers after role authorization.
func (s *TARequestService) EditInputOnBehalf(ctx context.Context, actor, reqID uuid.UUID) (*CreateTARequestInput, error) {
	return s.editInput(ctx, actor, reqID, true)
}

func (s *TARequestService) editInput(ctx context.Context, actor, reqID uuid.UUID, privileged bool) (*CreateTARequestInput, error) {
	var in CreateTARequestInput
	var owner uuid.UUID
	if err := s.pool.QueryRow(ctx, `SELECT lecturer_id, teaching_course_id, reimburse_scope::text FROM ta_requests WHERE id=$1`, reqID).Scan(&owner, &in.TeachingCourseID, &in.ReimburseScope); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, NotFound("ไม่พบคำขอนี้")
		}
		return nil, err
	}
	if !privileged {
		if err := assertPrimaryTAManager(ctx, s.pool, actor, in.TeachingCourseID); err != nil {
			return nil, err
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT a.ta_id, a.level::text, array_agg(a.section_id ORDER BY a.section_id), jsonb_agg(jsonb_build_object('section_id',a.section_id,'workload',COALESCE(to_jsonb(w),'{}'::jsonb)) ORDER BY a.section_id) FROM ta_request_assignments a LEFT JOIN ta_workload_forms w ON w.assignment_id=a.id WHERE a.request_id=$1 GROUP BY a.ta_id,a.level`, reqID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a AssignmentInput
		var raw []byte
		if err := rows.Scan(&a.TAID, &a.Level, &a.SectionIDs, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &a.SectionWorkloads); err != nil {
			return nil, err
		}
		in.Assignments = append(in.Assignments, a)
	}
	return &in, rows.Err()
}

// Edit validates a replacement with the same rules as Create. The old request
// remains intact if validation fails; cancellation and replacement commit together.
func (s *TARequestService) Edit(ctx context.Context, actor, reqID uuid.UUID, in CreateTARequestInput) (*CreateResult, error) {
	return s.createOrEdit(ctx, actor, actor, in, reqID)
}

// EditOnBehalf preserves the request's lecturer and records the officer as
// the actor. Callers must authorize staff/admin before using this entry point.
func (s *TARequestService) EditOnBehalf(ctx context.Context, actor, reqID uuid.UUID, in CreateTARequestInput) (*CreateResult, error) {
	var lecturerID uuid.UUID
	if err := s.pool.QueryRow(ctx, `SELECT lecturer_id FROM ta_requests WHERE id=$1`, reqID).Scan(&lecturerID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, NotFound("ไม่พบคำขอนี้")
		}
		return nil, err
	}
	res, err := s.createOrEdit(ctx, actor, lecturerID, in, reqID)
	if err != nil {
		return nil, err
	}
	s.notifyFiledOnBehalf(ctx, actor, lecturerID, in.TeachingCourseID, "แก้ไขคำขอผู้ช่วยสอน")
	return res, nil
}

func (s *TARequestService) createOrEdit(ctx context.Context, actor, lecturerID uuid.UUID, in CreateTARequestInput, editID uuid.UUID) (*CreateResult, error) {
	if editID != uuid.Nil {
		var owner, course uuid.UUID
		var people int
		if err := s.pool.QueryRow(ctx, `SELECT lecturer_id, teaching_course_id, (SELECT COUNT(DISTINCT ta_id) FROM ta_request_assignments WHERE request_id=$1) FROM ta_requests WHERE id=$1`, editID).Scan(&owner, &course, &people); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, NotFound("ไม่พบคำขอนี้")
			}
			return nil, err
		}
		if owner != lecturerID && actor != lecturerID {
			return nil, Forbidden("คุณไม่ใช่เจ้าของคำขอนี้")
		}
		if course != in.TeachingCourseID {
			return nil, Invalid("เปลี่ยนรายวิชาของคำขอไม่ได้")
		}
		if len(in.Assignments) != 1 || people != 1 {
			return nil, Invalid("แก้ไขได้เฉพาะคำขอรายบุคคล ครั้งละหนึ่งรายชื่อ TA")
		}
	}

	if in.TeachingCourseID == uuid.Nil {
		return nil, ErrInvalidInput
	}
	if in.ReimburseScope != "lecture" && in.ReimburseScope != "lab" && in.ReimburseScope != "both" {
		return nil, errors.New("ประเภทการเบิกไม่ถูกต้อง")
	}
	if len(in.Assignments) == 0 {
		return nil, errors.New("ต้องระบุรายชื่อ TA อย่างน้อย 1 คน")
	}

	privileged, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return nil, err
	}
	if !privileged {
		if err := assertPrimaryTAManager(ctx, s.pool, actor, in.TeachingCourseID); err != nil {
			return nil, err
		}
	}
	// The lecturer must actually teach this course.
	var teaches bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM teaching_lecturers WHERE teaching_course_id = $1 AND lecturer_id = $2)
	`, in.TeachingCourseID, lecturerID).Scan(&teaches); err != nil {
		return nil, err
	}
	if !teaches {
		if actor != lecturerID {
			return nil, Invalid("อาจารย์ที่เลือกไม่ได้เป็นผู้สอนของรายวิชานี้")
		}
		return nil, errors.New("คุณไม่ได้เป็นผู้สอนของรายวิชานี้")
	}

	var termID uuid.UUID
	if err := s.pool.QueryRow(ctx, `
		SELECT tc.term_id FROM teaching_courses tc WHERE tc.id = $1
	`, in.TeachingCourseID).Scan(&termID); err != nil {
		return nil, errors.New("ไม่พบรายวิชาที่เลือก")
	}

	// Window gate: staff open the term for requests by setting a ช่วงรับคำขอ.
	// A term with no window, or one whose window has not opened yet, takes no
	// requests — a request sent before staff set the term up runs ahead of the
	// submission periods and the appointment order, and its hours later had
	// nowhere to be exported (2569/2, 03/10/2026). Past the closing date a
	// request is still accepted, marked late, as before.
	if err := assertRequestWindowOpened(ctx, s.pool, termID); err != nil {
		return nil, err
	}

	// WBA gate: a course whose section(s) still have no class schedule (the
	// registrar file said "will be arranged") cannot accept a TA request —
	// downstream worklog validation, budget math, and time-clock checks all
	// read the timetable. The lecturer/staff must fill the schedule first.
	var missingSchedule bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM sections sx
			WHERE sx.teaching_course_id = $1
			  AND (sx.reg_pending_schedule OR NOT EXISTS(SELECT 1 FROM section_schedules ss WHERE ss.section_id = sx.id)))
	`, in.TeachingCourseID).Scan(&missingSchedule); err != nil {
		return nil, err
	}
	if missingSchedule {
		return nil, Invalid("รายวิชานี้ยังไม่ระบุเวลาเรียน (WBA) กรุณากรอกตารางเรียนของทุก section ให้ครบก่อน จึงจะส่งคำขอ TA ได้")
	}

	// Capture which window admitted this request so window deletion can honour
	// the "in use" guard (M3).
	//
	// There is NO "closed" state: a request after the closing date is never
	// blocked (per the lecturers' request — deadlines inform, they don't gate).
	// Past the opening gate above, the window decides ONE thing: on-time vs
	// late. Late requests carry `is_late` so staff (and the lecturer) know the
	// payout will be delayed.
	var windowID *uuid.UUID
	var isLate bool
	err = s.pool.QueryRow(ctx, `
		SELECT w.id, (NOW() > w.closes_at) AS is_late
		FROM ta_request_windows w
		WHERE w.term_id = $1
		ORDER BY w.closes_at DESC LIMIT 1
	`, termID).Scan(&windowID, &isLate)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	// Guard against the same TA being listed twice within one request. The UI
	// prevents this today, but the API is public and mistakes upstream would
	// otherwise leak into workload/audit rows.
	seen := map[uuid.UUID]struct{}{}
	for _, a := range in.Assignments {
		if _, dup := seen[a.TAID]; dup {
			return nil, fmt.Errorf("มี %s ปรากฏซ้ำในคำขอเดียวกัน", s.taName(ctx, a.TAID))
		}
		seen[a.TAID] = struct{}{}
	}

	// Guard against a TA who already has an ACTIVE request on this same course
	// from an earlier round. autoDecide's own "duplicate" rule (below, inside
	// the tx) already catches this and auto-rejects the whole request — but
	// only after every row is written and the transaction runs, so from the
	// lecturer's side it read as "the system let me send it" followed by a
	// confusing rejected row cluttering their history (10/08/2026 feedback).
	// Failing here instead means the attempt is refused immediately, with no
	// rows ever written — same predicate, faster and clearer. The autoDecide
	// check stays in place as a safety net for a race between two submissions
	// that both pass this check before either commits.
	for _, a := range in.Assignments {
		var alreadyActive bool
		if err := s.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM ta_request_assignments a2
				JOIN ta_requests r2 ON r2.id = a2.request_id
				WHERE a2.ta_id = $1 AND r2.teaching_course_id = $2
				  AND r2.status IN ('submitted', 'approved') AND r2.id <> $3
				  AND a2.state <> 'dropped'
			)`, a.TAID, in.TeachingCourseID, editID).Scan(&alreadyActive); err != nil {
			return nil, err
		}
		if alreadyActive {
			// Not "cancel the old one first": Cancel refuses most of these
			// cases (hours logged, order issued). The working path is the
			// request form itself — picking this TA again adds sections to
			// the existing request (AddSections).
			return nil, Conflict(fmt.Sprintf(
				"%s มีคำขอ TA ของวิชานี้ที่ยังดำเนินการอยู่แล้ว (จากรอบก่อนหน้า) ไม่สามารถส่งคำขอซ้ำได้ "+
					"หากต้องการให้ช่วยสอนเพิ่ม ให้เลือกชื่อ TA คนนี้ในฟอร์มขอ TA อีกครั้ง แล้วเพิ่ม section เข้าไปในคำขอเดิม",
				s.taName(ctx, a.TAID)))
		}
	}

	// All referenced sections must belong to this course.
	sectionIDs := map[uuid.UUID]struct{}{}
	for _, c := range in.Counts {
		sectionIDs[c.SectionID] = struct{}{}
		if c.UndergradCount < 0 || c.GraduateCount < 0 {
			return nil, errors.New("จำนวน TA ต้องไม่ติดลบ")
		}
	}
	for _, a := range in.Assignments {
		if len(a.SectionIDs) == 0 {
			return nil, errors.New("ต้องเลือก section อย่างน้อย 1 กลุ่มให้ TA แต่ละคน")
		}
		seenSec := map[uuid.UUID]struct{}{}
		for _, sid := range a.SectionIDs {
			if _, dup := seenSec[sid]; dup {
				return nil, errors.New("มี section ซ้ำกันในรายการของ TA คนเดียว")
			}
			seenSec[sid] = struct{}{}
			sectionIDs[sid] = struct{}{}
		}
	}
	for secID := range sectionIDs {
		var ok bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM sections WHERE id = $1 AND teaching_course_id = $2)`,
			secID, in.TeachingCourseID).Scan(&ok); err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("พบ section ที่ไม่ได้อยู่ในรายวิชานี้")
		}
	}

	// Per-TA integrity validation only. Business rules (docs, schedule, cap,
	// time conflicts, workload totals) are evaluated by autoDecide below and
	// materialise as ✓/✗ checklist entries — not blocking errors — so the
	// resulting rejected request stays visible in the staff accordion.
	levels := make([]string, len(in.Assignments))
	// enrollmentIDs[i]/studentIDs[i] snapshot which ta_enrollments period (see
	// migration 0094) was active for this TA at request-creation time — nil
	// when the TA has no enrollment history yet, see validateTA.
	enrollmentIDs := make([]*uuid.UUID, len(in.Assignments))
	studentIDs := make([]*string, len(in.Assignments))
	// perSection[i][sectionID] is the workload row that assignment will carry.
	perSection := make([]map[uuid.UUID]WorkloadInput, len(in.Assignments))
	// coGroup[i][sectionID] groups sections this TA covers simultaneously, so
	// their hours are counted once rather than N times.
	coGroup := make([]map[uuid.UUID]int, len(in.Assignments))

	for i, a := range in.Assignments {
		name, level, enrollmentID, studentID, err := s.validateTA(ctx, a.TAID, a.Level)
		if err != nil {
			return nil, err
		}
		levels[i] = level
		enrollmentIDs[i] = enrollmentID
		studentIDs[i] = studentID

		perSection[i] = resolveSectionWorkloads(a.SectionIDs, a.Workload, a.SectionWorkloads)
		coGroup[i], err = s.detectCotaughtGroups(ctx, a.SectionIDs)
		if err != nil {
			return nil, err
		}

		// The ceiling per section comes from the timetable, not the credits.
		weekly, err := s.sectionWeeklyHours(ctx, a.SectionIDs)
		if err != nil {
			return nil, err
		}

		for _, secID := range a.SectionIDs {
			w := perSection[i][secID]
			secNo := s.sectionLabel(ctx, secID)
			// Reject impossibly-shaped numeric input before it can overflow the
			// underlying NUMERIC(4,2) column or invalidate the total-hours rule
			// through cancellation. Not a "check" — this is corrupt data.
			if err := validateWorkloadFields(w, name); err != nil {
				return nil, err
			}
			// Each group's hours are bounded by how long that group actually
			// meets. Undergrad only; grad hours follow the 20-hour ceiling rule
			// inside autoDecide.
			if level == "undergrad" {
				if err := validateUndergradSectionCaps(w, name, secNo, weekly[secID]); err != nil {
					return nil, err
				}
			} else {
				if err := validateGradWorkloadCaps(w, name, secNo); err != nil {
					return nil, err
				}
			}
		}

		// ประกาศคุมเป็น "ชม./วัน" แต่ฟอร์มกรอกเป็น "ชม./สัปดาห์" — ตรวจว่าที่กรอก
		// กระจายลงบันทึกเวลาจริงได้โดยไม่ชนเพดานรายวัน (ไม่งั้น auto-generate
		// จะข้ามคาบเงียบ ๆ และ TA เสียชั่วโมงที่ควรได้). Co-taught sections are
		// worked in a single sitting, so their hours count once here too.
		//
		// Undergrad only (2026 meeting correction): the request-submission gate
		// used to also refuse a grad TA whose sections' real timetable exceeded
		// grad_regular_daily_hour_cap (6 ชม./วัน), but graduate students are
		// bound only by the 20 ชม./สัปดาห์ ceiling (checked in autoDecide) —
		// the daily-hour cap belongs to the WORKLOG entry point instead
		// (worklog.go's validateGradRegularClassWindow), not request submission.
		if level == "undergrad" {
			if err := s.enforceDailyHourFeasibility(
				ctx, a.SectionIDs, level, name,
				billableWeeklyTotal(a.SectionIDs, perSection[i], coGroup[i], level),
			); err != nil {
				return nil, err
			}
		}
	}

	// Case 2 of the deferred-decision model is NOT handled here. It used to be:
	// a knowable clash refused the whole submission on the spot. That made the
	// verdict depend on WHEN the TA filed their timetable — file it first and a
	// single clashing lab cost you the entire section; file it after the lecturer
	// submitted and applyClashOutcome trimmed just that session and kept the rest.
	// Same TA, same timetable, two different answers.
	//
	// Create now runs the same applyClashOutcome the deferred path runs (below),
	// so there is one clash rule in the system instead of two. See 3ก, 31/07/2026.
	//
	// One request PER TA (03/10/2026, migration 0149). A submission naming
	// several TAs used to be one request judged as a unit, so one TA failing a
	// rule rejected everyone, and one TA without a timetable kept everyone
	// waiting. Filed apart, every existing per-request rule — the verdict, the
	// wait for a timetable, the clash recheck, cancel — applies to that TA
	// alone. batch_id remembers they were sent together.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockTACourseAuthority(ctx, tx, actor, in.TeachingCourseID, privileged); err != nil {
		return nil, err
	}
	if editID == uuid.Nil {
		if err := assertPrimaryTAManager(ctx, tx, lecturerID, in.TeachingCourseID); err != nil {
			return nil, err
		}
	}
	if err := lockTermRequests(ctx, tx, termID); err != nil {
		return nil, err
	}
	// Reject insufficient special-track hours before replacing or inserting any
	// request, including requests waiting for documents or a timetable.
	for i, a := range in.Assignments {
		if err := validateGraduateSpecialMinimum(ctx, tx, a.SectionIDs, perSection[i], levels[i], s.taName(ctx, a.TAID)); err != nil {
			return nil, err
		}
	}
	batchID := uuid.New()

	// autoDecide takes a per-TA advisory lock, and every request here holds it
	// to the end of this one tx. Take them in TA-id order, as autoDecide does
	// within a request, so two submissions sharing TAs cannot deadlock.
	order := make([]int, len(in.Assignments))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(x, y int) bool {
		return in.Assignments[order[x]].TAID.String() < in.Assignments[order[y]].TAID.String()
	})

	// Reserve the course capacity and every named TA before rechecking. This
	// also covers the deferred branch, which does not call autoDecide yet.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text,149))`, in.TeachingCourseID.String()); err != nil {
		return nil, err
	}
	for _, i := range order {
		ta := in.Assignments[i].TAID
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text,0))`, ta.String()); err != nil {
			return nil, err
		}
	}
	roleIDs := make([]uuid.UUID, 0, len(order))
	for _, i := range order {
		roleIDs = append(roleIDs, in.Assignments[i].TAID)
	}
	if err = lockRoleAccounts(ctx, tx, roleIDs); err != nil {
		return nil, err
	}
	// validateTA ran before this transaction. Recheck live roles after the
	// row locks so a concurrent role change cannot orphan a new assignment.
	for _, ta := range roleIDs {
		var eligible bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id
		 WHERE u.id=$1 AND u.is_active AND u.deleted_at IS NULL AND r.role='ta')`, ta).Scan(&eligible); err != nil {
			return nil, err
		}
		if !eligible {
			return nil, Conflict("บัญชี TA เปลี่ยนสิทธิ์หรือปิดใช้งานแล้ว กรุณาโหลดรายชื่อใหม่")
		}
	}
	if editID != uuid.Nil {
		var owner uuid.UUID
		var status string
		if err := tx.QueryRow(ctx, `SELECT lecturer_id, status::text FROM ta_requests WHERE id=$1 FOR UPDATE`, editID).Scan(&owner, &status); err != nil {
			return nil, err
		}
		if owner != lecturerID && actor != lecturerID {
			return nil, Forbidden("คุณไม่ใช่เจ้าของคำขอนี้")
		}
		if !cancellableStatuses[status] {
			return nil, Conflict("คำขอนี้ไม่อยู่ในสถานะที่แก้ไขได้")
		}
		if err := assertRequestMutable(ctx, tx, editID, actor); err != nil {
			return nil, err
		}
		if err := snapshotRequestCalculation(ctx, tx, editID, actor, "before_request_edit"); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE ta_requests SET status='cancelled', decided_at=NOW(), decided_by=$2, reject_reason='แก้ไขคำขอและส่งข้อมูลฉบับใหม่', updated_at=clock_timestamp() WHERE id=$1`, editID, actor); err != nil {
			return nil, err
		}
	}
	for _, i := range order {
		ta := in.Assignments[i].TAID
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id WHERE a.ta_id=$1 AND r.teaching_course_id=$2 AND r.status IN ('submitted','approved') AND a.state<>'dropped')`, ta, in.TeachingCourseID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, Conflict(s.taName(ctx, ta) + " มีคำขอของวิชานี้อยู่แล้ว กรุณาโหลดรายชื่อปัจจุบันก่อนส่งใหม่ โดยรายการในชุดนี้ยังไม่ถูกบันทึก")
		}
	}

	results := make([]CreateResult, len(in.Assignments))
	notices := make([]map[uuid.UUID][]string, len(in.Assignments))
	for _, i := range order {
		a := in.Assignments[i]
		rid := uuid.New()
		if _, err := tx.Exec(ctx,
			`INSERT INTO ta_requests (id, teaching_course_id, lecturer_id, reimburse_scope, status, submitted_at, window_id, is_late, submitted_by, batch_id, workload_rule_version)
			 VALUES ($1,$2,$3,$4::reimburse_scope,'submitted',NOW(),$5,$6,$7,$8,2)`,
			rid, in.TeachingCourseID, lecturerID, in.ReimburseScope, windowID, isLate, onBehalfOf(actor, lecturerID), batchID); err != nil {
			return nil, err
		}
		// The counts describe this request, so they are this TA's own: one
		// person on each of their sections. The form's per-section totals
		// spanned every TA on the form, which is no longer one request.
		ug, grad := 1, 0
		if levels[i] != "undergrad" {
			ug, grad = 0, 1
		}
		for _, secID := range a.SectionIDs {
			if _, err := tx.Exec(ctx,
				`INSERT INTO ta_request_counts (request_id, section_id, undergrad_count, graduate_count)
				 VALUES ($1,$2,$3,$4)`, rid, secID, ug, grad); err != nil {
				return nil, err
			}
		}
		// Each section becomes its own ta_request_assignments row (so worklog
		// can attribute time per section and the schedule-conflict checks
		// operate per section), and every section carries its OWN workload row
		// (0041). Before that only the first one did, which made the hours mean
		// "all sections combined" and left worklog unable to tell how much time
		// belonged to which group.
		for _, secID := range a.SectionIDs {
			aid := uuid.New()
			group := coGroup[i][secID]
			// A singleton group carries no meaning downstream, so store NULL
			// and reserve non-null for genuinely co-taught sets.
			var groupVal any
			if countInGroup(coGroup[i], group) > 1 {
				groupVal = group
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO ta_request_assignments (id, request_id, section_id, ta_id, level, cotaught_group, enrollment_id, student_id_snapshot)
				 VALUES ($1,$2,$3,$4,$5::study_level,$6,$7,$8)`,
				aid, rid, secID, a.TAID, levels[i], groupVal, enrollmentIDs[i], studentIDs[i]); err != nil {
				return nil, err
			}
			wl := perSection[i][secID]
			if _, err := tx.Exec(ctx, `
				INSERT INTO ta_workload_forms (id, assignment_id, help_teach_hrs, help_teach_desc, prep_hrs, prep_desc,
					grade_hrs, grade_desc, other_hrs, other_desc, check_work_hrs, attendance_hrs, ug_other_hrs, ug_other_desc,
					lab_hrs, lab_other_hrs, lab_other_desc)
				VALUES (gen_random_uuid(), $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
				aid, wl.HelpTeachHrs, wl.HelpTeachDesc, wl.PrepHrs, wl.PrepDesc, wl.GradeHrs, wl.GradeDesc,
				wl.OtherHrs, wl.OtherDesc, wl.CheckWorkHrs, wl.AttendanceHrs, wl.UGOtherHrs, wl.UGOtherDesc,
				wl.LabHrs, wl.LabOtherHrs, wl.LabOtherDesc); err != nil {
				return nil, err
			}
		}

		if err := snapshotRequestCalculation(ctx, tx, rid, actor, "submitted"); err != nil {
			return nil, err
		}

		one := in
		one.Assignments = []AssignmentInput{a}
		one.Counts = nil
		res, n, err := s.decideNew(ctx, tx, actor, rid, termID, one)
		if err != nil {
			return nil, err
		}
		if editID != uuid.Nil && res.Status == "rejected" {
			return nil, Invalid(res.RejectReason)
		}
		if editID != uuid.Nil {
			if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_request.edit", Entity: "ta_request", EntityID: editID.String(), After: map[string]any{"replacement_request_id": rid}}); err != nil {
				return nil, err
			}
		}
		if err := snapshotRequestCalculation(ctx, tx, rid, actor, "initial_decision"); err != nil {
			return nil, err
		}
		taID := a.TAID
		res.BatchID = &batchID
		res.TAID = &taID
		res.TAName = s.taName(ctx, a.TAID)
		results[i] = *res
		notices[i] = n
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if editID != uuid.Nil {
		var replacedPerson bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_request_assignments WHERE request_id=$1 AND ta_id<>$2)`, editID, in.Assignments[0].TAID).Scan(&replacedPerson); err == nil && replacedPerson {
			s.notifyTAsCancelled(ctx, editID)
		}
	}
	for i, r := range results {
		s.notifyClashOutcome(ctx, r.ID, notices[i])
		if r.Status == "submitted" {
			continue // nothing to tell the TA until their timetable arrives
		}
		s.notifyTAsDecision(ctx, r.ID, r.Status, r.RejectReason)
	}
	// The lecturer hears once per submission (ta_request_lecturer_digest.go):
	// now if everyone was decided, otherwise when the rest are or in 24 hours.
	if _, err := s.flushLecturerDigest(ctx, batchID, time.Now()); err != nil {
		log.Printf("ta_request batch %s: lecturer digest: %v", batchID, err)
	}

	// The top level stays the first TA's own result, so a single-TA submission
	// reads exactly as it always did; Requests carries everyone.
	out := results[0]
	out.Requests = results
	return &out, nil
}

// decideNew judges one freshly inserted request inside the submission's tx.
// It leaves the request resting in 'submitted' until its TA has approved documents
// and a ready timetable, and otherwise decides it exactly as tryFinalize does. Notices are
// returned for the caller to send after commit.
func (s *TARequestService) decideNew(ctx context.Context, tx pgx.Tx, actor, rid, termID uuid.UUID, auditIn CreateTARequestInput) (*CreateResult, map[uuid.UUID][]string, error) {
	checksPending, err := pendingTAReadiness(ctx, tx, rid, termID)
	if err != nil {
		return nil, nil, err
	}
	if len(checksPending) > 0 {
		if err := savePendingReadiness(ctx, tx, rid, checksPending); err != nil {
			return nil, nil, err
		}
		if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_request.pending_readiness", Entity: "ta_request", EntityID: rid.String(), After: auditIn}); err != nil {
			return nil, nil, err
		}
		return &CreateResult{ID: rid, Status: "submitted", Checks: checksPending}, nil, nil
	}

	// The TA has a timetable, so the clash verdict is knowable now. Decide it
	// exactly as tryFinalize does: trim the sessions that collide, drop only the
	// sections where nothing workable is left, and keep the rest.
	notices, err := s.applyClashOutcome(ctx, tx, rid)
	if err != nil {
		return nil, nil, err
	}

	checks, passed, err := s.autoDecide(ctx, tx, rid)
	if err != nil {
		return nil, nil, err
	}

	// What was trimmed has to reach the lecturer at the moment they submit —
	// silently handing back a thinner assignment than they asked for is how they
	// end up counting on hours nobody will work. Warning, not a failure: the
	// remaining sessions are still worth approving.
	for taID, lines := range notices {
		checks = append(checks, DecisionCheck{
			Rule:    "clash_trimmed",
			TAName:  s.taName(ctx, taID),
			Passed:  false,
			Warning: true,
			Message: strings.Join(lines, "\n"),
		})
	}

	// Every section dropped leaves nobody to teach. Mirrors tryFinalize.
	var surviving int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM ta_request_assignments WHERE request_id = $1 AND state <> 'dropped'`,
		rid).Scan(&surviving); err != nil {
		return nil, nil, err
	}
	verdict := "rejected"
	var reason string
	switch {
	case surviving == 0:
		reason, err = clashRejectionReason(ctx, tx, rid)
		if err != nil {
			return nil, nil, err
		}
	case passed:
		verdict = "approved"
	default:
		reason = joinRejectMessages(checks)
	}
	checksJSON, err := json.Marshal(checks)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ta_requests SET
		  status          = $1::ta_request_status,
		  decided_at      = NOW(),
		  decided_by      = NULL,
		  reject_reason   = NULLIF($2, ''),
		  decision_checks = $3::jsonb,
		  updated_at      = NOW()
		WHERE id = $4`, verdict, reason, checksJSON, rid); err != nil {
		return nil, nil, err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{
		ActorID:  &actor,
		Action:   "ta_request.auto_decide",
		Entity:   "ta_request",
		EntityID: rid.String(),
		Note:     verdict,
		After:    auditIn,
	}); err != nil {
		return nil, nil, err
	}
	return &CreateResult{ID: rid, Status: verdict, Checks: checks, RejectReason: reason}, notices, nil
}

// joinRejectMessages produces a single-line reject_reason from the failed
// checks. Kept compact (500 chars) so it renders cleanly inside notification
// bodies and legacy admin tables that show reject_reason as a plain string.
func joinRejectMessages(checks []DecisionCheck) string {
	msgs := make([]string, 0, len(checks))
	for _, c := range checks {
		if c.Passed {
			continue
		}
		// Warnings don't cause rejection, so they don't belong in
		// reject_reason (which is shown to lecturers as the rejection cause).
		if c.Warning {
			continue
		}
		msgs = append(msgs, c.Message)
	}
	joined := strings.Join(msgs, " • ")
	if len(joined) > 500 {
		// Byte-slicing a UTF-8 string mid-rune produces invalid bytes and
		// Postgres rejects the INSERT with SQLSTATE 22021 ("invalid byte
		// sequence for encoding UTF8"). Back up to the nearest rune start
		// before truncating so the appended "…" isn't preceded by a dangling
		// continuation byte.
		end := 497
		for end > 0 && !utf8.RuneStart(joined[end]) {
			end--
		}
		joined = joined[:end] + "…"
	}
	return joined
}

// cancellableStatuses is where a lecturer's own request may still be
// withdrawn from. Not 'rejected' (nothing active to withdraw) and not already
// 'cancelled' (idempotent refusal reads clearer than a silent no-op).
var cancellableStatuses = map[string]bool{"submitted": true, "approved": true}

// statusLabelTH names a ta_requests.status value for an error message.
var statusLabelTH = map[string]string{
	"draft": "ฉบับร่าง", "submitted": "รอตัดสิน", "approved": "อนุมัติแล้ว",
	"rejected": "ปฏิเสธ", "cancelled": "ยกเลิกแล้ว",
}

// lockTermRequests serializes request changes with appointment generation.
// Issuing an order rechecks its rendered snapshot under this lock, so an
// intervening edit cannot leave the printed document and ledger disagreeing.
func lockTermRequests(ctx context.Context, tx pgx.Tx, termID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text,175))`, termID.String())
	return err
}

func lockRequestTerm(ctx context.Context, tx pgx.Tx, reqID uuid.UUID) error {
	var termID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT tc.term_id FROM ta_requests r JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE r.id=$1`, reqID).Scan(&termID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("ไม่พบคำขอนี้")
		}
		return err
	}
	return lockTermRequests(ctx, tx, termID)
}

// assertRequestMutable is used inside the transaction holding the request lock.
func assertRequestMutable(ctx context.Context, tx pgx.Tx, reqID, actor uuid.UUID) error {
	var blocked bool
	if err := tx.QueryRow(ctx, `
 WITH r AS (SELECT teaching_course_id FROM ta_requests WHERE id=$1),
 tas AS (SELECT ta_id FROM ta_request_assignments WHERE request_id=$1)
 SELECT EXISTS(SELECT 1 FROM work_logs wl JOIN ta_request_assignments a ON a.id=wl.assignment_id WHERE a.request_id=$1)
 OR (EXISTS(SELECT 1 FROM appointment_order_items i, r WHERE i.teaching_course_id=r.teaching_course_id AND i.ta_id IN (SELECT ta_id FROM tas)) AND NOT EXISTS(SELECT 1 FROM user_roles WHERE user_id=$2 AND role IN ('staff','admin')))
 OR EXISTS(SELECT 1 FROM ta_timetable_progress p JOIN teaching_courses tc ON tc.term_id=p.term_id WHERE tc.id IN(SELECT teaching_course_id FROM r) AND p.ta_id IN(SELECT ta_id FROM tas)) OR EXISTS(SELECT 1 FROM grad_lump_ledger g, r WHERE g.teaching_course_id=r.teaching_course_id AND g.ta_id IN (SELECT ta_id FROM tas))
 OR EXISTS(SELECT 1 FROM submission_period_status st, r WHERE st.teaching_course_id=r.teaching_course_id AND st.ta_id IN (SELECT ta_id FROM tas) AND st.status IN ('exported','finance_sent'))`, reqID, actor).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return Conflict("แก้ไขคำขอไม่ได้ หากออกใบแต่งตั้งแล้วให้อาจารย์ติดต่อเจ้าหน้าที่ และเมื่อมีการส่งเวลาแล้วจะไม่สามารถแก้ไขหรือยกเลิกข้อมูลได้")
	}
	return nil
}

// Cancel withdraws a lecturer's own request while nothing downstream depends
// on it yet — the answer to "แก้ไข/ยกเลิกคำขอที่ส่งไปแล้วได้ไหม" (10/08/2026
// feedback): there is no separate edit path, because editing a request that
// has already been auto-decided means re-running every rule (docs, schedule,
// clashes, quota) from scratch, which is exactly what Create already does.
// Cancel + resubmit reuses that machinery instead of duplicating it.
//
// Allowed from 'submitted' (still resting on a missing timetable — nothing
// has happened yet) or 'approved', but ONLY when no TA has logged any hours
// against it (draft, submitted, or approved work_logs all count): those rows
// are real work already performed, and pulling the request out from under
// them would orphan that record from every downstream query that reads it
// through r.status = 'approved'. That case needs staff, not a self-service
// button.
//
// Reuses the existing 'cancelled' enum value (present since migration 0001,
// never reachable until now — see fixture_test.go's own long-standing
// comment about it) and the decided_at/decided_by/reject_reason columns
// rather than adding schema. decided_by is set to the lecturer themselves,
// distinguishing a self-cancel from a NULL (system auto-decide).
func (s *TARequestService) Cancel(ctx context.Context, lecturerID, reqID uuid.UUID) error {
	return s.cancel(ctx, lecturerID, false, reqID)
}

// CancelOnBehalf withdraws a request for its lecturer, by an officer (see
// CreateOnBehalf). The same refusals apply — hours logged, an order issued, a
// month exported — only the ownership checks are skipped. The lecturer is
// told, and the request says who cancelled it.
func (s *TARequestService) CancelOnBehalf(ctx context.Context, actor, reqID uuid.UUID) error {
	if err := s.cancel(ctx, actor, true, reqID); err != nil {
		return err
	}
	var lecturerID, courseID uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT lecturer_id, teaching_course_id FROM ta_requests WHERE id = $1`, reqID).Scan(&lecturerID, &courseID); err == nil {
		s.notifyFiledOnBehalf(ctx, actor, lecturerID, courseID, "ยกเลิกคำขอผู้ช่วยสอน")
	}
	return nil
}

func (s *TARequestService) cancel(ctx context.Context, actor uuid.UUID, privileged bool, reqID uuid.UUID) error {
	lecturerID := actor
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockRequestTerm(ctx, tx, reqID); err != nil {
		return err
	}

	var owner uuid.UUID
	var status string
	if err := tx.QueryRow(ctx,
		`SELECT lecturer_id, status::text FROM ta_requests WHERE id = $1 FOR UPDATE`, reqID,
	).Scan(&owner, &status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("ไม่พบคำขอนี้")
		}
		return err
	}
	if privileged {
		lecturerID = owner
	}
	// ...and must still teach the course: a lecturer taken off it could
	// otherwise drop the TAs of a course that is no longer theirs.
	var teaches bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM ta_requests r
		  JOIN teaching_lecturers tl ON tl.teaching_course_id = r.teaching_course_id
		  WHERE r.id = $1 AND tl.lecturer_id = $2)`, reqID, lecturerID).Scan(&teaches); err != nil {
		return err
	}
	if !teaches && !privileged {
		return errors.New("คุณไม่ได้เป็นอาจารย์ผู้สอนรายวิชานี้แล้ว จึงยกเลิกคำขอไม่ได้ กรุณาติดต่อเจ้าหน้าที่")
	}
	if !privileged {
		var courseID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT teaching_course_id FROM ta_requests WHERE id=$1`, reqID).Scan(&courseID); err != nil {
			return err
		}
		if err := lockTACourseAuthority(ctx, tx, actor, courseID, false); err != nil {
			return err
		}
	}
	if !cancellableStatuses[status] {
		label := statusLabelTH[status]
		if label == "" {
			label = status
		}
		return fmt.Errorf("ยกเลิกคำขอนี้ไม่ได้ (สถานะปัจจุบัน: %s)", label)
	}

	var hasWorkLogs bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM work_logs wl
			JOIN ta_request_assignments a ON a.id = wl.assignment_id
			WHERE a.request_id = $1
		)`, reqID).Scan(&hasWorkLogs); err != nil {
		return err
	}
	if hasWorkLogs {
		return errors.New(
			"ยกเลิกไม่ได้ เพราะมีการบันทึกเวลาทำงานของ TA ในคำขอนี้แล้ว กรุณาติดต่อเจ้าหน้าที่เพื่อดำเนินการ")
	}

	var progressed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_timetable_progress p JOIN teaching_courses tc ON tc.term_id=p.term_id JOIN ta_requests r ON r.teaching_course_id=tc.id JOIN ta_request_assignments a ON a.request_id=r.id AND a.ta_id=p.ta_id WHERE r.id=$1)`, reqID).Scan(&progressed); err != nil {
		return err
	}
	if progressed {
		return Conflict(scheduleProgressReason)
	}
	// Graduate-special TAs never log hours, so the work_logs test above always
	// passes for them. Anything already issued on paper — an appointment order
	// naming the TA, a frozen lump, or an exported/finance month of the course
	// — means documents finance holds would disagree with a re-issue.
	var issued bool
	if err := tx.QueryRow(ctx, `
		WITH r AS (SELECT teaching_course_id FROM ta_requests WHERE id = $1),
		     tas AS (SELECT ta_id FROM ta_request_assignments WHERE request_id = $1)
		SELECT EXISTS (SELECT 1 FROM appointment_order_items i, r
		                WHERE i.teaching_course_id = r.teaching_course_id
		                  AND i.ta_id IN (SELECT ta_id FROM tas))
		    OR EXISTS (SELECT 1 FROM grad_lump_ledger g, r
		                WHERE g.teaching_course_id = r.teaching_course_id
		                  AND g.ta_id IN (SELECT ta_id FROM tas))
		    OR EXISTS (SELECT 1 FROM submission_period_status st, r
		                WHERE st.teaching_course_id = r.teaching_course_id
		                  AND st.ta_id IN (SELECT ta_id FROM tas)
		                  AND st.status IN ('exported','finance_sent'))`, reqID).Scan(&issued); err != nil {
		return err
	}
	if issued {
		return Conflict("ยกเลิกไม่ได้ เพราะออกคำสั่งแต่งตั้งหรือส่งออกเอกสารเบิกจ่ายของรายวิชานี้แล้ว กรุณาติดต่อเจ้าหน้าที่เพื่อดำเนินการ")
	}

	if _, err := tx.Exec(ctx, `
		UPDATE ta_requests SET
		  status        = 'cancelled',
		  decided_at    = NOW(),
		  decided_by    = $1,
		  reject_reason = $3,
		  updated_at    = NOW()
		WHERE id = $2`, actor, reqID, cancelReason(ctx, s.pool, actor, lecturerID)); err != nil {
		return err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{
		ActorID: &actor, Action: "ta_request.cancel", Entity: "ta_request", EntityID: reqID.String(),
		Note: "สถานะเดิม: " + status,
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// An approved request already told its TAs they were appointed
	// (notifyTAsAppointed). Cancelling it silently left them believing that
	// until the worklog page refused them — tell them now, best-effort.
	if status == "approved" {
		s.notifyTAsCancelled(ctx, reqID)
	}
	return nil
}

// notifyTAsCancelled tells every TA still on a just-cancelled request that the
// appointment is withdrawn. The course code is in the title so two cancelled
// courses do not fold into one unread notice (see notify coalescing).
func (s *TARequestService) notifyTAsCancelled(ctx context.Context, reqID uuid.UUID) {
	if s.notify == nil {
		return
	}
	var courseID uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT teaching_course_id FROM ta_requests WHERE id = $1`, reqID).Scan(&courseID); err != nil {
		return
	}
	code, nameTH := s.courseLabel(ctx, courseID)
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ta_id FROM ta_request_assignments
		 WHERE request_id = $1 AND state <> 'dropped'`, reqID)
	if err != nil {
		return
	}
	var tas []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			tas = append(tas, id)
		}
	}
	rows.Close()
	// Best-effort notice: a read error after partial results just means some
	// TAs miss the notice, never that the cancel itself fails.
	if rows.Err() != nil {
		return
	}
	for _, taID := range tas {
		s.notify.Send(ctx, taID, fmt.Sprintf("ยกเลิกการแต่งตั้งผู้ช่วยสอน %s", code),
			fmt.Sprintf("อาจารย์ผู้สอนรายวิชา %s %s ได้ยกเลิกคำขอผู้ช่วยสอนที่ระบุชื่อท่านแล้ว ท่านจึงไม่ต้องปฏิบัติงานและไม่สามารถบันทึกเวลาปฏิบัติงานของรายวิชานี้ได้", code, nameTH),
			"/ta")
	}
}

// workloadFormColumns is the exact SELECT-column-order both
// ListAssignmentsForTAInCourse and UpdateAssignmentWorkload's before-image
// read use, so the two can never drift apart.
// The *_desc columns are nullable (older rows, and this fixture family, may
// never have set them) but WorkloadInput's Desc fields are plain strings —
// COALESCE to ” the same way every numeric column here already is
// elsewhere in this file (see loadAssignmentContext, declaredDutyHours),
// otherwise a NULL fails the scan outright.
const workloadFormColumns = `COALESCE(help_teach_hrs,0), COALESCE(help_teach_desc,''),
	COALESCE(prep_hrs,0), COALESCE(prep_desc,''), COALESCE(grade_hrs,0), COALESCE(grade_desc,''),
	COALESCE(other_hrs,0), COALESCE(other_desc,''), COALESCE(check_work_hrs,0), COALESCE(attendance_hrs,0),
	COALESCE(ug_other_hrs,0), COALESCE(ug_other_desc,''), COALESCE(lab_hrs,0), COALESCE(lab_other_hrs,0),
	COALESCE(lab_other_desc,'')`

func scanWorkloadForm(row pgx.Row) (WorkloadInput, error) {
	var w WorkloadInput
	err := row.Scan(
		&w.HelpTeachHrs, &w.HelpTeachDesc, &w.PrepHrs, &w.PrepDesc, &w.GradeHrs, &w.GradeDesc,
		&w.OtherHrs, &w.OtherDesc, &w.CheckWorkHrs, &w.AttendanceHrs, &w.UGOtherHrs, &w.UGOtherDesc,
		&w.LabHrs, &w.LabOtherHrs, &w.LabOtherDesc)
	return w, err
}

// AssignmentWorkloadSummary is one assignment's current declared workload,
// for the staff/admin correction UI — see UpdateAssignmentWorkload.
type AssignmentWorkloadSummary struct {
	AssignmentID uuid.UUID     `json:"assignment_id"`
	SectionNo    string        `json:"section_no"`
	Level        string        `json:"level"`
	Workload     WorkloadInput `json:"workload"`
}

// ListAssignmentsForTAInCourse returns every assignment a TA holds within one
// teaching course, with its current declared workload — the staff-facing
// counterpart to TeachingService.ListAssignmentsForTA (teaching.go), which is
// scoped to the CALLING TA and so cannot be reused here: staff needs to look
// up an arbitrary TA's assignments to correct them (see
// UpdateAssignmentWorkload for why that correction path didn't exist before).
func (s *TARequestService) ListAssignmentsForTAInCourse(ctx context.Context, taID, tcID uuid.UUID) ([]AssignmentWorkloadSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, sec.sec_no, a.level::text, `+workloadFormColumns+`
		FROM ta_request_assignments a
		JOIN sections sec ON sec.id = a.section_id
		JOIN ta_requests r ON r.id = a.request_id
		LEFT JOIN ta_workload_forms wf ON wf.assignment_id = a.id
		WHERE a.ta_id = $1 AND sec.teaching_course_id = $2
		  AND r.status IN ('approved','submitted')
		ORDER BY sec.sec_no`, taID, tcID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssignmentWorkloadSummary{}
	for rows.Next() {
		var s2 AssignmentWorkloadSummary
		w, err := scanWorkloadFormWithHeader(rows, &s2)
		if err != nil {
			return nil, err
		}
		s2.Workload = w
		out = append(out, s2)
	}
	return out, rows.Err()
}

// scanWorkloadFormWithHeader scans one row shaped like
// ListAssignmentsForTAInCourse's query (id, sec_no, level, then the
// workload columns) into s2's header fields and returns the workload part.
func scanWorkloadFormWithHeader(rows pgx.Rows, s2 *AssignmentWorkloadSummary) (WorkloadInput, error) {
	var w WorkloadInput
	err := rows.Scan(&s2.AssignmentID, &s2.SectionNo, &s2.Level,
		&w.HelpTeachHrs, &w.HelpTeachDesc, &w.PrepHrs, &w.PrepDesc, &w.GradeHrs, &w.GradeDesc,
		&w.OtherHrs, &w.OtherDesc, &w.CheckWorkHrs, &w.AttendanceHrs, &w.UGOtherHrs, &w.UGOtherDesc,
		&w.LabHrs, &w.LabOtherHrs, &w.LabOtherDesc)
	return w, err
}

// UpdateAssignmentWorkload lets staff/admin correct a workload declaration
// after the request has already been created. Before this, Cancel's own
// error message ("...กรุณาติดต่อเจ้าหน้าที่เพื่อดำเนินการ") pointed at a tool
// that didn't exist — ta_workload_forms was written once at Create and never
// again, so a wrong declared value (the same failure shape as CP363205,
// fixed 2026-09-07) had no correction path at all, only a dead end.
//
// Reuses the EXACT validation Create uses (validateWorkloadFields,
// validateUndergradSectionCaps / validateGradWorkloadCaps) so a correction
// can never introduce a value Create itself would have refused. Existing
// work_logs are untouched — this only changes what a FUTURE Generate run or
// approval recheck reads; already-approved historical rows stay as they are,
// matching this project's append-only-history handling elsewhere (see the
// enrollment-history and audit-trail work).
func (s *TARequestService) UpdateAssignmentWorkload(ctx context.Context, actor, assignmentID uuid.UUID, in WorkloadInput) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var parent uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT request_id FROM ta_request_assignments WHERE id=$1`, assignmentID).Scan(&parent); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("ไม่พบ assignment นี้")
		}
		return err
	}
	if err := lockRequestTerm(ctx, tx, parent); err != nil {
		return err
	}

	var taID, sectionID, reqID uuid.UUID
	var level string
	// Lock the parent first, matching decisions and section additions. This also
	// serializes snapshots when different sections are edited concurrently.
	if err := tx.QueryRow(ctx, `
		SELECT a.ta_id, a.section_id, a.level::text, a.request_id
		FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id
		WHERE a.id=$1 FOR UPDATE OF r`,
		assignmentID).Scan(&taID, &sectionID, &level, &reqID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("ไม่พบ assignment นี้")
		}
		return err
	}
	var term uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT tc.term_id FROM ta_requests r JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE r.id=$1`, reqID).Scan(&term); err != nil {
		return err
	}
	if why, err := scheduleLockedReason(ctx, tx, taID, term); err != nil {
		return err
	} else if why != "" {
		return Conflict(why)
	}
	var exported bool
	if err := tx.QueryRow(ctx, `SELECT
      EXISTS(SELECT 1 FROM submission_period_status st JOIN ta_requests r ON r.teaching_course_id=st.teaching_course_id WHERE r.id=$1 AND st.ta_id=$2 AND st.status IN ('exported','finance_sent'))
      OR EXISTS(SELECT 1 FROM grad_lump_ledger g JOIN ta_requests r ON r.teaching_course_id=g.teaching_course_id WHERE r.id=$1 AND g.ta_id=$2)`, reqID, taID).Scan(&exported); err != nil {
		return err
	}
	if exported {
		return Conflict("ส่งออกเอกสารเบิกจ่ายของ TA คนนี้แล้ว ไม่สามารถแก้ไขภาระงานได้")
	}
	if err := snapshotRequestCalculation(ctx, tx, reqID, actor, "before_workload_edit"); err != nil {
		return err
	}
	name := s.taName(ctx, taID)
	secNo := s.sectionLabel(ctx, sectionID)

	if err := validateWorkloadFields(in, name); err != nil {
		return err
	}
	if level == "undergrad" {
		weekly, err := s.sectionWeeklyHours(ctx, []uuid.UUID{sectionID})
		if err != nil {
			return err
		}
		if err := validateUndergradSectionCaps(in, name, secNo, weekly[sectionID]); err != nil {
			return err
		}
		if err := s.checkInClassDuties(ctx, tx, taID, sectionID, in, name, secNo); err != nil {
			return err
		}
	} else {
		if err := validateGradWorkloadCaps(in, name, secNo); err != nil {
			return err
		}
	}

	if err := checkExcludedSessionWorkload(ctx, tx, assignmentID, taID, sectionID, in); err != nil {
		return err
	}

	before, err := scanWorkloadForm(tx.QueryRow(ctx,
		`SELECT `+workloadFormColumns+` FROM ta_workload_forms WHERE assignment_id = $1`, assignmentID))
	hadBefore := true
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		hadBefore = false
	}

	if hadBefore {
		if _, err := tx.Exec(ctx, `
			UPDATE ta_workload_forms SET
			  help_teach_hrs=$2, help_teach_desc=$3, prep_hrs=$4, prep_desc=$5,
			  grade_hrs=$6, grade_desc=$7, other_hrs=$8, other_desc=$9,
			  check_work_hrs=$10, attendance_hrs=$11, ug_other_hrs=$12, ug_other_desc=$13,
			  lab_hrs=$14, lab_other_hrs=$15, lab_other_desc=$16
			WHERE assignment_id=$1`,
			assignmentID, in.HelpTeachHrs, in.HelpTeachDesc, in.PrepHrs, in.PrepDesc,
			in.GradeHrs, in.GradeDesc, in.OtherHrs, in.OtherDesc,
			in.CheckWorkHrs, in.AttendanceHrs, in.UGOtherHrs, in.UGOtherDesc,
			in.LabHrs, in.LabOtherHrs, in.LabOtherDesc); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ta_workload_forms (id, assignment_id, help_teach_hrs, help_teach_desc, prep_hrs, prep_desc,
				grade_hrs, grade_desc, other_hrs, other_desc, check_work_hrs, attendance_hrs, ug_other_hrs, ug_other_desc,
				lab_hrs, lab_other_hrs, lab_other_desc)
			VALUES (gen_random_uuid(), $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
			assignmentID, in.HelpTeachHrs, in.HelpTeachDesc, in.PrepHrs, in.PrepDesc, in.GradeHrs, in.GradeDesc,
			in.OtherHrs, in.OtherDesc, in.CheckWorkHrs, in.AttendanceHrs, in.UGOtherHrs, in.UGOtherDesc,
			in.LabHrs, in.LabOtherHrs, in.LabOtherDesc); err != nil {
			return err
		}
	}

	if err := validateEditedGraduateWorkload(ctx, tx, reqID, taID, level, name); err != nil {
		return err
	}

	// An explicit staff correction becomes the new restoration baseline.
	if _, err := tx.Exec(ctx, `UPDATE ta_request_assignments SET pre_clash=pre_clash || jsonb_build_object('attendance_hrs',$2::numeric,'lab_hrs',$3::numeric) WHERE id=$1 AND pre_clash IS NOT NULL`, assignmentID, in.AttendanceHrs, in.LabHrs); err != nil {
		return err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{
		ActorID: &actor, Action: "ta_request.update_workload", Entity: "ta_request_assignment",
		EntityID: assignmentID.String(), Before: before, After: in,
		Note: fmt.Sprintf("%s (Sec %s)", name, secNo),
	}); err != nil {
		return err
	}
	if err := snapshotRequestCalculation(ctx, tx, reqID, actor, "workload_edited"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE ta_requests SET updated_at=clock_timestamp() WHERE id=$1`, reqID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// notifyDecision fans out approval / rejection notifications. Best-effort:
// failures here must not roll back the decision itself.
func (s *TARequestService) notifyDecision(ctx context.Context, reqID uuid.UUID, verdict, reason string) {
	s.notifyLecturerDecision(ctx, reqID, verdict, reason)
	s.notifyTAsDecision(ctx, reqID, verdict, reason)
}

// requestTANames names the TAs on a request — one person since 0149, several
// on older rows — for notices that must say whose verdict this is.
func (s *TARequestService) requestTANames(ctx context.Context, reqID uuid.UUID) string {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT u.first_name || ' ' || u.last_name AS name
		FROM ta_request_assignments a JOIN users u ON u.id = a.ta_id
		WHERE a.request_id = $1 ORDER BY name`, reqID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			names = append(names, n)
		}
	}
	if rows.Err() != nil {
		return ""
	}
	return strings.Join(names, ", ")
}

// notifyLecturerDecision tells the lecturer one request's verdict. The TA is
// in the title: a course now holds one request per TA, and unread notices
// fold by (title, link), so without the name a second TA's verdict would
// overwrite the first.
//
// A request filed with others (batch_id) is not told here: its verdict waits
// for the submission's one notice, which this sends if it is now due.
func (s *TARequestService) notifyLecturerDecision(ctx context.Context, reqID uuid.UUID, verdict, reason string) {
	if s.notify == nil {
		return
	}
	if s.lecturerAwaitsDigest(ctx, reqID) {
		s.flushLecturerDigestFor(ctx, reqID)
		return
	}
	var courseID, lecturerID uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT teaching_course_id, lecturer_id FROM ta_requests WHERE id = $1`, reqID).Scan(&courseID, &lecturerID); err != nil {
		return
	}
	code, nameTH := s.courseLabel(ctx, courseID)
	ta := s.requestTANames(ctx, reqID)
	if verdict == "approved" {
		s.notify.Send(ctx, lecturerID, fmt.Sprintf("คำขอผู้ช่วยสอนได้รับการอนุมัติ %s (%s)", code, ta),
			fmt.Sprintf("ตามที่ท่านได้ยื่นคำขอผู้ช่วยสอนสำหรับรายวิชา %s %s นั้น ระบบได้ตรวจสอบคุณสมบัติและเงื่อนไขแล้ว คำขอแต่งตั้ง %s เป็นผู้ช่วยสอนได้รับการอนุมัติเรียบร้อยแล้ว", code, nameTH, ta), "/lecturer")
		return
	}
	s.notify.Send(ctx, lecturerID, fmt.Sprintf("คำขอผู้ช่วยสอนไม่ผ่านการอนุมัติ %s (%s)", code, ta),
		fmt.Sprintf("ตามที่ท่านได้ยื่นคำขอผู้ช่วยสอนสำหรับรายวิชา %s %s นั้น ระบบได้ตรวจสอบแล้ว คำขอแต่งตั้ง %s เป็นผู้ช่วยสอนไม่ผ่านการอนุมัติ เนื่องจาก %s", code, nameTH, ta, reason), "/lecturer")
}

// notifyTAsDecision tells the TAs on a request its verdict: the appointment
// notice when approved, the reason when not.
func (s *TARequestService) notifyTAsDecision(ctx context.Context, reqID uuid.UUID, verdict, reason string) {
	if s.notify == nil {
		return
	}
	var courseID uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT teaching_course_id FROM ta_requests WHERE id = $1`, reqID).Scan(&courseID); err != nil {
		return
	}
	code, nameTH := s.courseLabel(ctx, courseID)
	if verdict == "approved" {
		s.notifyTAsAppointed(ctx, reqID, courseID, code, nameTH)
		return
	}
	// The named TAs deserve to hear the outcome too — previously only the
	// lecturer was told and a rejected TA never learned.
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT a.ta_id FROM ta_request_assignments a WHERE a.request_id = $1`, reqID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var taID uuid.UUID
		if err := rows.Scan(&taID); err != nil {
			return
		}
		s.notify.Send(ctx, taID, fmt.Sprintf("คำขอแต่งตั้งผู้ช่วยสอนไม่ผ่านการอนุมัติ %s", code),
			fmt.Sprintf("คำขอผู้ช่วยสอนรายวิชา %s %s ซึ่งระบุชื่อท่านเป็นผู้ช่วยสอน ไม่ผ่านการอนุมัติ เนื่องจาก %s", code, nameTH, reason), "/ta")
	}
	if err := rows.Err(); err != nil {
		log.Printf("notifyTAsDecision rows %s: %v", reqID, err)
	}
}

// validateWorkloadFields rejects negative or absurd hour components. Each field
// is stored as NUMERIC(4,2), so the hard ceiling is < 100.
func validateWorkloadFields(w WorkloadInput, name string) error {
	fields := []float64{
		w.HelpTeachHrs, w.PrepHrs, w.GradeHrs, w.OtherHrs,
		w.CheckWorkHrs, w.AttendanceHrs, w.UGOtherHrs, w.LabHrs, w.LabOtherHrs,
	}
	for _, v := range fields {
		if v < 0 {
			return fmt.Errorf("ภาระงานของ %s มีค่าติดลบ", name)
		}
		if v > 99 {
			return fmt.Errorf("ภาระงานของ %s มีค่าเกินกว่าที่กำหนด (สูงสุด 99 ชม.)", name)
		}
	}
	return nil
}

// sectionTotalMultiplier bounds the SUM of one side's declared hours against the
// group's real teaching time. Attendance happens inside the session; grading and
// other work happen outside it, so the total legitimately exceeds the class
// hours — but not without limit.
const sectionTotalMultiplier = 3

// sectionWeekly is one section's actual weekly contact time, split by kind.
type sectionWeekly struct{ Lecture, Lab float64 }

// sectionWeeklyHours reads how long each section ACTUALLY meets per week, from
// the timetable rather than from the credit notation.
//
// The two disagree in practice. A course carrying 1 credit-hour of lab can meet
// for 3 real hours, and the ceiling that matters to a TA is the one they are
// standing in the room for. Deriving it from teaching_courses.lecture_hrs /
// lab_hrs — the 3(2-2-5) figures — capped that TA at 1 hour for a 3-hour job.
//
// Callers reach here only after the WBA gate above, so every section is
// guaranteed to have at least one row; a kind with no sessions is legitimately
// zero and blocks that kind's fields.
func (s *TARequestService) sectionWeeklyHours(ctx context.Context, sectionIDs []uuid.UUID) (map[uuid.UUID]sectionWeekly, error) {
	out := map[uuid.UUID]sectionWeekly{}
	if len(sectionIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT section_id, kind,
		       SUM(EXTRACT(EPOCH FROM (end_time - start_time)) / 3600)
		FROM section_schedules
		WHERE section_id = ANY($1)
		GROUP BY section_id, kind`, sectionIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var kind string
		var hrs float64
		if err := rows.Scan(&id, &kind, &hrs); err != nil {
			return nil, err
		}
		w := out[id]
		switch kind {
		case "lecture":
			w.Lecture = hrs
		case "lab":
			w.Lab = hrs
		}
		out[id] = w
	}
	return out, rows.Err()
}

// validateUndergradSectionCaps bounds ONE section's declared weekly hours by
// how long that section actually meets each week, per kind.
//
// The bound is per section, not per assignment: the lecturers asked to declare
// hours "ต่อกลุ่มเรียน (section)", and a TA cannot spend more time on a group
// than that group actually meets. Before per-section declarations existed this
// function multiplied the ceiling by the number of sections, because one
// figure covered them all; that multiplication is now wrong and gone.
//
// A collision with the TA's own class is deliberately NOT judged here. Refusing
// the submission would make the verdict depend on whether the TA filed their
// timetable before or after the lecturer pressed Send — the same order-dependence
// applyClashOutcome was written to remove. The clash is settled there instead, by
// trimming the sessions the TA cannot cover (or dropping the assignment when
// nothing off-slot was declared), and the request form disables the affected duty
// up front using PreviewConflicts.BlockedKinds.
//
// secLabel names the group in the error so a lecturer filling several knows
// which one to fix.
func validateUndergradSectionCaps(w WorkloadInput, name, secLabel string, hrs sectionWeekly) error {
	// ปฏิบัติการ is either-or: a TA either runs the lab session or supports it
	// from outside (prep, marking lab sheets). Declaring both would bill the
	// same lab twice over, and the TA cannot be in two places for one slot.
	if w.LabHrs > 0.001 && w.LabOtherHrs > 0.001 {
		return fmt.Errorf(
			"ภาระงานปฏิบัติการของ %s (Sec %s) เลือกได้อย่างใดอย่างหนึ่ง: 'สอนปฏิบัติการ' หรือ 'อื่น ๆ (ปฏิบัติการ)'",
			name, secLabel)
	}
	checks := []struct {
		v     float64
		cap   float64
		label string
	}{
		{w.CheckWorkHrs, hrs.Lecture, "ช่วยตรวจงาน"},
		{w.AttendanceHrs, hrs.Lecture, "เช็คชื่อ/เก็บใบงาน"},
		{w.UGOtherHrs, hrs.Lecture, "อื่น ๆ (บรรยาย)"},
		{w.LabHrs, hrs.Lab, "ปฏิบัติการ"},
		{w.LabOtherHrs, hrs.Lab, "อื่น ๆ (ปฏิบัติการ)"},
	}
	for _, c := range checks {
		if c.v > c.cap+0.001 {
			if c.cap == 0 {
				return fmt.Errorf(
					"ภาระงาน '%s' ของ %s (Sec %s) กรอกไม่ได้ กลุ่มนี้ไม่มีคาบประเภทนี้ในตารางสอน",
					c.label, name, secLabel)
			}
			return fmt.Errorf(
				"ภาระงาน '%s' ของ %s (Sec %s) เกินชั่วโมงสอนจริงของกลุ่มนี้ (%.2f ชม./สัปดาห์)",
				c.label, name, secLabel, c.cap)
		}
	}
	// Each field alone fitting the class hours is not enough: three lecture-side
	// fields at the ceiling declared three times the group's real teaching time.
	// The total is bounded at sectionTotalMultiplier × the class hours.
	//
	// The multiplier is 3 (raised from 2 on the user's request, 2026-10-03):
	// the work outside the room — grading plus other duties — can add up to
	// more than one extra class-length on top of the in-session attendance.
	totals := []struct {
		v     float64
		hrs   float64
		label string
	}{
		{w.CheckWorkHrs + w.AttendanceHrs + w.UGOtherHrs, hrs.Lecture, "บรรยาย"},
		{w.LabHrs + w.LabOtherHrs, hrs.Lab, "ปฏิบัติการ"},
	}
	for _, t := range totals {
		limit := t.hrs * sectionTotalMultiplier
		if t.hrs > 0 && t.v > limit+0.001 {
			return fmt.Errorf(
				"ภาระงาน%sรวมของ %s (Sec %s) อยู่ที่ %.2f ชม./สัปดาห์ เกินเพดานรวม %.2f ชม. "+
					"(%.0f เท่าของชั่วโมงสอนจริง %.2f ชม.)",
				t.label, name, secLabel, t.v, limit, float64(sectionTotalMultiplier), t.hrs)
		}
	}
	return nil
}

// gradWeeklyHourCap applies to master and doctoral TA declarations on both tracks.
const gradWeeklyHourCap = 20

// gradReviewHourCap is the permanent, system-wide ceiling on a graduate TA's
// ตรวจการบ้าน (grade_hrs) duty — confirmed with the office (2026-09-11):
// grad TAs should only ever be able to log homework-checking through the
// worklog system, mirroring undergrad's simplicity, and never more than this
// per week regardless of what a lecturer might try to declare.
const gradReviewHourCap = 2.0

// checkInClassDuties refuses an in-class duty declared on a session kind whose
// EVERY meeting collides with the TA's own class: เช็คชื่อ (attendance_hrs)
// against the lectures, สอนปฏิบัติการ (lab_hrs) against the labs.
//
// Used by the staff correction path only. Create does NOT refuse on it: that
// would make the verdict depend on whether the TA filed their timetable before
// or after the lecturer pressed Send (see applyClashOutcome, 3ก). There the same
// rule is applied by zeroing the hours instead — stripBlockedInClassHours — which
// runs identically in both orders. A correction happens after the verdict, when
// the timetable is already known, so refusing it carries no order-dependence.
//
// Only a FULL collision refuses — a partial one leaves workable sessions (see
// kindClash.fullyBlocked). Off-slot duties (ตรวจงาน, อื่น ๆ) are never refused.
func (s *TARequestService) checkInClassDuties(ctx context.Context, q rowQuerier, taID, sectionID uuid.UUID, w WorkloadInput, name, secLabel string) error {
	byKind, err := sectionClashByKind(ctx, q, taID, sectionID)
	if err != nil {
		return err
	}
	return validateInClassDuties(w, byKind, name, secLabel)
}

// validateInClassDuties is the pure half of checkInClassDuties.
func validateInClassDuties(w WorkloadInput, byKind kindClash, name, secLabel string) error {
	if w.AttendanceHrs > 0.001 && byKind.fullyBlocked("lecture") {
		return fmt.Errorf(
			"คาบบรรยายทุกคาบของ Sec %s ตรงกับตารางเรียนของ %s จึงระบุชั่วโมง 'เช็คชื่อ / เก็บใบงาน' ไม่ได้",
			secLabel, name)
	}
	if w.LabHrs > 0.001 && byKind.fullyBlocked("lab") {
		return fmt.Errorf(
			"คาบปฏิบัติการทุกคาบของ Sec %s ตรงกับตารางเรียนของ %s จึงระบุชั่วโมง 'สอนปฏิบัติการ' ไม่ได้",
			secLabel, name)
	}
	return nil
}

// validateGradWorkloadCaps caps graduate grading at gradReviewHourCap.
// Preparation and other duties have separate declared weekly budgets in the
// worklog system; the combined graduate workload ceiling is validated elsewhere.
func validateGradWorkloadCaps(w WorkloadInput, name, secLabel string) error {
	if w.GradeHrs > gradReviewHourCap+0.001 {
		return fmt.Errorf(
			"ภาระงาน 'ตรวจการบ้าน' ของ %s (Sec %s) อยู่ที่ %.2f ชม./สัปดาห์ เกินเพดาน %.1f ชม./สัปดาห์ สำหรับ TA บัณฑิตศึกษา",
			name, secLabel, w.GradeHrs, gradReviewHourCap)
	}
	return nil
}

// resolveSectionWorkloads maps every assigned section to the hours it should
// carry. A section named in SectionWorkloads uses its own figure; anything left
// over falls back to the assignment-wide Workload, which is how older clients
// (and the request tests) declare one figure for the whole assignment.
func resolveSectionWorkloads(sectionIDs []uuid.UUID, fallback WorkloadInput, per []SectionWorkload) map[uuid.UUID]WorkloadInput {
	byID := make(map[uuid.UUID]WorkloadInput, len(sectionIDs))
	for _, sw := range per {
		byID[sw.SectionID] = sw.Workload
	}
	out := make(map[uuid.UUID]WorkloadInput, len(sectionIDs))
	for _, id := range sectionIDs {
		if w, ok := byID[id]; ok {
			out[id] = w
			continue
		}
		out[id] = fallback
	}
	return out
}

// detectCotaughtGroups partitions the sections a TA covers into groups that
// meet at the same time, so their hours are billed once.
//
// The meeting was explicit that co-teaching is the normal case at CP KKU (sec
// 01–02 ภาคปกติ plus sec 03 โครงการพิเศษ in one room, one TA) and that such a
// TA "เบิกได้แค่ก้อนเดียว". The system already knows every section's timetable,
// so it derives the grouping instead of asking the lecturer to declare it —
// one less thing to get wrong, and it cannot drift from the real schedule.
//
// Sections with no timetable rows form their own singleton groups.
func (s *TARequestService) detectCotaughtGroups(ctx context.Context, sectionIDs []uuid.UUID) (map[uuid.UUID]int, error) {
	groups := make(map[uuid.UUID]int, len(sectionIDs))
	next := 0
	for _, id := range sectionIDs {
		if _, done := groups[id]; done {
			continue
		}
		next++
		groups[id] = next
		// Anything overlapping this section joins its group. Overlap is
		// transitive enough in practice (co-taught sections share one slot),
		// and a wrong grouping can only ever under-count, never over-bill.
		for _, other := range sectionIDs {
			if other == id {
				continue
			}
			if _, done := groups[other]; done {
				continue
			}
			var overlaps bool
			if err := s.pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM section_schedules a
					JOIN section_schedules b ON b.section_id = $2
					WHERE a.section_id = $1
					  AND a.day_of_week = b.day_of_week
					  AND a.start_time < b.end_time
					  AND b.start_time < a.end_time)`, id, other).Scan(&overlaps); err != nil {
				return nil, err
			}
			if overlaps {
				groups[other] = next
			}
		}
	}
	return groups, nil
}

// countInGroup returns how many sections share the given co-taught group.
func countInGroup(groups map[uuid.UUID]int, group int) int {
	n := 0
	for _, g := range groups {
		if g == group {
			n++
		}
	}
	return n
}

// billableWeeklyTotal sums a TA's declared hours across their sections, counting
// each co-taught group once. Used for payable-time feasibility and legacy
// eligibility only. New eligibility totals include every section.
func billableWeeklyTotal(sectionIDs []uuid.UUID, per map[uuid.UUID]WorkloadInput, groups map[uuid.UUID]int, level string) float64 {
	seen := map[int]bool{}
	var total float64
	for _, id := range sectionIDs {
		g := groups[id]
		if g != 0 && seen[g] {
			continue
		}
		seen[g] = true
		total += weeklyWorkloadTotal(per[id], level)
	}
	return total
}

// weeklyWorkloadTotal sums the fields that actually apply to this TA's level —
// undergrad and grad use two disjoint sets of columns on the same form.
func weeklyWorkloadTotal(w WorkloadInput, level string) float64 {
	if level == "master" || level == "phd" {
		return w.HelpTeachHrs + w.PrepHrs + w.GradeHrs + w.OtherHrs
	}
	return w.CheckWorkHrs + w.AttendanceHrs + w.UGOtherHrs + w.LabHrs + w.LabOtherHrs
}

var thaiDayNames = [7]string{"อาทิตย์", "จันทร์", "อังคาร", "พุธ", "พฤหัสบดี", "ศุกร์", "เสาร์"}

// จำนวนวันทำการต่อสัปดาห์ที่ใช้เป็นฐานแปลง "เพดาน ชม./วัน" → "เพดาน ชม./สัปดาห์".
// งานนอกคาบ (ตรวจงาน/อื่น ๆ) ลงวันไหนก็ได้ จึงไม่ผูกกับวันที่มีคาบเรียน แต่ต้อง
// มีเพดานไม่งั้นภาระงานที่กรอกจะกระจายลงบันทึกเวลาจริงไม่ได้.
const workingDaysPerWeek = 5

// enforceDailyHourFeasibility bounds the declared WEEKLY workload. A section's
// complete timetable is not a TA's daily work: the TA may cover only part of a
// session or perform grading outside class. Actual daily caps belong to worklog
// validation, not to the request's selection of sections.
func (s *TARequestService) enforceDailyHourFeasibility(
	ctx context.Context, sectionIDs []uuid.UUID, level, name string, declaredWeekly float64,
) error {
	if len(sectionIDs) == 0 {
		return nil
	}
	// Without pay_rates there are no caps to enforce, and the query below would
	// return no rows — indistinguishable from "this course has no timetable".
	// Silently approving in that state is the wrong way to be wrong: the caps
	// are the announcement, and a request waved through without them cannot be
	// unwound once the TA has worked the hours. Refuse and say why.
	var haveRates bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM `+payRatesInForce+`)`).Scan(&haveRates); err != nil {
		return err
	}
	if !haveRates {
		return Invalid("ยังไม่ได้ตั้งอัตราค่าตอบแทนในระบบ ตรวจเพดานชั่วโมงตามประกาศไม่ได้ จึงยังส่งคำขอไม่ได้")
	}

	var minCap float64
	if err := s.pool.QueryRow(ctx, `
  SELECT COALESCE(MIN(CASE
    WHEN $2 AND sec.track='regular' THEN pay_rates.grad_regular_daily_hour_cap
    WHEN $2 THEN 24
    WHEN sec.track='special' THEN pay_rates.ug_special_daily_hour_cap
    ELSE pay_rates.ug_regular_daily_hour_cap END),0)
  FROM sections sec CROSS JOIN `+payRatesInForce+` WHERE sec.id=ANY($1)`,
		sectionIDs, level == "master" || level == "phd").Scan(&minCap); err != nil {
		return err
	}
	if minCap <= 0 {
		return nil
	}
	weeklyCap := minCap * workingDaysPerWeek
	if declaredWeekly > weeklyCap+0.01 {
		return Invalid(fmt.Sprintf(
			"ภาระงานของ %s รวม %.2f ชม./สัปดาห์ เกินที่จะลงบันทึกเวลาได้จริง "+
				"เพดาน %.1f ชม./วัน × %d วันทำการ = %.1f ชม./สัปดาห์",
			name, declaredWeekly, minCap, workingDaysPerWeek, weeklyCap))
	}
	return nil
}

// validateTA checks the user is an active TA and returns their display name,
// authoritative study level (DB wins over client input), and the enrollment
// period (see migration 0094, ta_enrollments) their new assignment should be
// attributed to — enrollmentID/studentID snapshot onto ta_request_assignments
// (see the INSERT in Create) so a later level change does not retroactively
// change which student_id an already-created assignment is attributed to.
func (s *TARequestService) validateTA(ctx context.Context, taID uuid.UUID, clientLevel string) (name, level string, enrollmentID *uuid.UUID, studentID *string, err error) {
	var first, last string
	var dbLevel *string
	var isActive, hasRole, hasAnyEnrollment bool
	err = s.pool.QueryRow(ctx, `
		SELECT u.first_name, u.last_name, u.study_level::text, u.is_active AND u.deleted_at IS NULL,
		       EXISTS (SELECT 1 FROM user_roles r WHERE r.user_id = u.id AND r.role = 'ta'),
		       e.id, e.student_id,
		       EXISTS (SELECT 1 FROM ta_enrollments e2 WHERE e2.user_id = u.id)
		FROM users u
		LEFT JOIN ta_enrollments e ON e.user_id = u.id AND e.ended_at IS NULL
		WHERE u.id = $1
	`, taID).Scan(&first, &last, &dbLevel, &isActive, &hasRole, &enrollmentID, &studentID, &hasAnyEnrollment)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", nil, nil, errors.New("ไม่พบบัญชี TA ที่เลือก")
		}
		return "", "", nil, nil, err
	}
	name = first + " " + last
	if !isActive {
		return "", "", nil, nil, fmt.Errorf("บัญชีของ %s ถูกปิดใช้งาน", name)
	}
	if !hasRole {
		return "", "", nil, nil, fmt.Errorf("%s ไม่ได้มีสิทธิ์เป็น TA ในระบบ", name)
	}
	// A TA with at least one enrollment period must be assigned under their
	// CURRENTLY ACTIVE one. Zero rows (pre-0094 account, or a new TA who
	// hasn't finished onboarding yet) is fine and falls through with
	// enrollmentID/studentID nil — the assignment just gets no snapshot, same
	// as before this table existed. A TA whose enrollment(s) are all CLOSED
	// (every RecordTransition pairs a close with an open, in one transaction)
	// means something is wrong, so this is a hard error rather than a silent
	// fallback to live users.student_id.
	if enrollmentID == nil && hasAnyEnrollment {
		return "", "", nil, nil, fmt.Errorf("%s ไม่มีข้อมูลการศึกษาที่ใช้งานอยู่ในขณะนี้ กรุณาติดต่อเจ้าหน้าที่", name)
	}
	level = clientLevel
	if dbLevel != nil && *dbLevel != "" {
		level = *dbLevel
	}
	if level != "undergrad" && level != "master" && level != "phd" {
		return "", "", nil, nil, fmt.Errorf("ยังไม่ได้ระบุระดับการศึกษาของ %s", name)
	}
	return name, level, enrollmentID, studentID, nil
}

func (s *TARequestService) taName(ctx context.Context, taID uuid.UUID) string {
	if name := personName(ctx, s.pool, taID); name != "" {
		return name
	}
	return "ผู้ช่วยสอน"
}

// SectionConflict is one section's preview verdict for a specific TA.
type SectionConflict struct {
	SectionID uuid.UUID `json:"section_id"`
	Messages  []string  `json:"messages"`
	// BlockedKinds names the session kinds ("lecture" / "lab") whose every
	// meeting collides with an own class or another TA course. The form disables only the
	// matching in-class duty — เช็คชื่อ for lecture, สอนปฏิบัติการ for lab —
	// and leaves grading and other work available, because those are done
	// outside the session.
	//
	// A section may appear in the result with an empty BlockedKinds: a partial
	// collision is worth warning about but costs the TA nothing.
	BlockedKinds []string `json:"blocked_kinds"`
	// CrossConflict identifies cross-course collisions. It is informational:
	// only those meetings are excluded, while other meetings remain selectable.
	CrossConflict  bool               `json:"cross_conflict"`
	AvailableHours map[string]float64 `json:"available_hours,omitempty"`
}

// PreviewConflicts checks the given TA against every section of the given
// teaching course and returns the sections that conflict (own class schedule
// or already-approved TA duties elsewhere). Only sections with at least one
// conflict appear in the result — an empty slice means the TA can safely be
// assigned to any section of this course.
//
// This mirrors the checks that autoDecide performs at submit time, so the
// lecturer sees the same verdict inline while picking sections instead of
// discovering it only after clicking Send.
func (s *TARequestService) PreviewConflicts(ctx context.Context, taID, teachingCourseID uuid.UUID) ([]SectionConflict, error) {
	name := s.taName(ctx, taID)

	rows, err := s.pool.Query(ctx,
		`SELECT id FROM sections WHERE teaching_course_id = $1`, teachingCourseID)
	if err != nil {
		return nil, err
	}
	var secIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		secIDs = append(secIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]SectionConflict, 0, len(secIDs))
	for _, sid := range secIDs {
		var msgs []string
		var cross bool
		if err := s.checkOwnClassConflict(ctx, s.pool, taID, sid, name); err != nil {
			msgs = append(msgs, err.Error())
		}
		crossClashes, err := crossSessionClashes(ctx, s.pool, taID, sid, uuid.Nil)
		if err != nil {
			return nil, err
		}
		cross = len(crossClashes) > 0
		// Stable output keeps warnings and tests readable across reloads.
		ids := make([]string, 0, len(crossClashes))
		for id := range crossClashes {
			ids = append(ids, id.String())
		}
		sort.Strings(ids)
		for _, id := range ids {
			msgs = append(msgs, crossClashes[uuid.MustParse(id)]...)
		}
		byKind, availableHours, err := sectionAvailabilityByKind(ctx, s.pool, taID, sid, crossClashes)
		if err != nil {
			return nil, err
		}
		var blocked []string
		for _, k := range []string{"lecture", "lab"} {
			if byKind.fullyBlocked(k) {
				blocked = append(blocked, k)
			}
		}
		if len(msgs) > 0 || len(blocked) > 0 {
			out = append(out, SectionConflict{
				SectionID: sid, Messages: msgs, BlockedKinds: blocked, CrossConflict: cross, AvailableHours: availableHours,
			})
		}
	}
	return out, nil
}

// checkTAEligibility enforces requirement 1: documents approved by staff and a
// class schedule recorded for the term (a WBA/year-4 row counts).
// checkTAEligibility enforces requirement 1 (docs + schedule). Called both
// inside the auto-decide tx (q = tx) and from Detail's read-only warnings
// path (q = pool).
func (s *TARequestService) checkTAEligibility(ctx context.Context, q querier, taID, termID uuid.UUID, name string) error {
	if err := s.checkTADocs(ctx, q, taID, name); err != nil {
		return err
	}
	return s.checkTASchedule(ctx, q, taID, termID, name)
}

// checkTADocs verifies the profile is staff-approved AND the three mandatory
// documents each have a current approved row. Split out from checkTAEligibility
// so autoDecide can evaluate docs and schedule INDEPENDENTLY — a docs failure
// must not mask (or fake a pass on) the schedule gate.
func (s *TARequestService) checkTADocs(ctx context.Context, q querier, taID uuid.UUID, name string) error {
	var profileStatus *string
	if err := q.QueryRow(ctx,
		`SELECT status::text FROM ta_profiles WHERE user_id = $1`, taID).Scan(&profileStatus); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if profileStatus == nil || *profileStatus != "approved" {
		return fmt.Errorf("%s ยังไม่ผ่านการอนุมัติเอกสารจากเจ้าหน้าที่", name)
	}
	// The required documents (three, or four for a foreign TA — see
	// ta_required_doc_kinds) must each exist as a current (not superseded) row
	// with status='approved'. A profile can be approved independently of the
	// documents, so this gate must be checked explicitly (rule C6).
	var complete bool
	if err := q.QueryRow(ctx, `
		SELECT COUNT(DISTINCT kind) = cardinality(ta_required_doc_kinds($1)) FROM ta_documents
		WHERE user_id = $1 AND superseded_at IS NULL AND status = 'approved'
		  AND kind = ANY(ta_required_doc_kinds($1))`,
		taID).Scan(&complete); err != nil {
		return err
	}
	if !complete {
		kinds, err := requiredDocKindsOf(ctx, q, taID)
		if err != nil {
			return err
		}
		return fmt.Errorf("%s ยังมีเอกสารบังคับที่ไม่ครบหรือยังไม่ผ่านการอนุมัติ (%s)", name, kindShortList(kinds))
	}
	return nil
}

// checkTASchedule verifies the TA recorded a class schedule for the term (a
// WBA/year-4 row counts). Master’s and doctoral students are exempt.
// Evaluated independently of docs.
func (s *TARequestService) checkTASchedule(ctx context.Context, q querier, taID, termID uuid.UUID, name string) error {
	var hasSchedule bool
	if err := q.QueryRow(ctx,
		`SELECT NOT (`+requiresClassScheduleSQL("$1")+`) OR ta_has_class_schedule($1,$2)`,
		taID, termID).Scan(&hasSchedule); err != nil {
		return err
	}
	if !hasSchedule {
		return fmt.Errorf("%s ยังไม่ได้บันทึกตารางเรียนของภาคการศึกษานี้", name)
	}
	return nil
}

// sectionLabel names a section for an error message. Moved here from
// ta_request_decide.go when assertNoKnownClash was removed — its only remaining
// caller is the workload-cap validator above.
func (s *TARequestService) sectionLabel(ctx context.Context, sectionID uuid.UUID) string {
	var secNo string
	if err := s.pool.QueryRow(ctx,
		`SELECT sec_no FROM sections WHERE id = $1`, sectionID).Scan(&secNo); err != nil {
		return "—"
	}
	return secNo
}

func (s *TARequestService) checkOwnClassConflict(ctx context.Context, q querier, taID, sectionID uuid.UUID, name string) error {
	var conflicts int
	err := q.QueryRow(ctx, `
		SELECT COUNT(*) FROM section_schedules ss
		JOIN sections sec ON sec.id = ss.section_id
		JOIN teaching_courses tc ON tc.id = sec.teaching_course_id
		JOIN ta_class_schedules cs ON cs.user_id = $1 AND cs.term_id = tc.term_id AND NOT cs.is_wba AND `+requiresClassScheduleSQL("cs.user_id")+`
		WHERE ss.section_id = $2
		  -- Lab periods only. A lab puts the TA in a room with students at a
		  -- fixed hour, so it cannot share a slot with their own class; lecture
		  -- duty does not, and blocking on it ruled out TAs who were perfectly
		  -- able to do the job (31/07/2026 change).
		  AND `+BlockingSessionSQL("ss")+`
		  AND ss.day_of_week = cs.day_of_week
		  AND ss.start_time < cs.end_time
		  AND ss.end_time > cs.start_time`,
		taID, sectionID).Scan(&conflicts)
	if err != nil {
		return err
	}
	if conflicts > 0 {
		return fmt.Errorf("คาบปฏิบัติการของ section นี้ทับซ้อนกับตารางเรียนของ %s", name)
	}
	return nil
}

func (s *TARequestService) checkCrossRequestConflict(ctx context.Context, q querier, taID, sectionID, termID, courseID, excludeRequestID uuid.UUID, statuses []string, name string) error {
	var conflicts int
	err := q.QueryRow(ctx, `
		SELECT COUNT(*) FROM section_schedules ss
		JOIN ta_request_assignments oa ON oa.ta_id = $1
		JOIN ta_requests orq ON orq.id = oa.request_id
			AND orq.status::text = ANY($5)
			AND orq.teaching_course_id <> $4
			AND orq.id <> $6
		JOIN teaching_courses otc ON otc.id = orq.teaching_course_id AND otc.term_id = $3
		JOIN ta_assignment_schedules oss ON oss.assignment_id = oa.id
		WHERE ss.section_id = $2
		  AND oa.state <> 'dropped'
		  AND oss.day_of_week = ss.day_of_week
		  AND oss.start_time < ss.end_time
		  AND ss.start_time < oss.end_time`,
		taID, sectionID, termID, courseID, statuses, excludeRequestID).Scan(&conflicts)
	if err != nil {
		return err
	}
	if conflicts > 0 {
		return fmt.Errorf("เวลาสอนของ section นี้ทับซ้อนกับวิชาอื่นที่ %s เป็นผู้ช่วยสอนอยู่", name)
	}
	return nil
}

// defaultMaxCoursesPerTerm is the ประกาศ figure, used only when pay_rates has
// no version in force or holds a non-positive value.
const defaultMaxCoursesPerTerm = 3

// maxCoursesPerTerm is the per-term cap on how many courses one TA may hold,
// as staff set it in ตั้งค่า (pay_rates.max_courses_per_student, the version in
// force today). Every place that enforces or displays the cap reads it here —
// it used to be a hard-coded 3 in four places while the settings field was
// stored and ignored.
func maxCoursesPerTerm(ctx context.Context, q querier) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT max_courses_per_student FROM `+payRatesInForce).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && n <= 0) {
		return defaultMaxCoursesPerTerm, nil
	}
	return n, err
}

// TACandidate is one selectable TA for the request form, carrying how many
// courses they are already approved for this term so the UI can hide/flag those
// at the cap.
type TACandidate struct {
	ID                  uuid.UUID `json:"id"`
	FirstName           string    `json:"first_name"`
	LastName            string    `json:"last_name"`
	Email               string    `json:"email"`
	StudentID           string    `json:"student_id"`
	StudyLevel          string    `json:"study_level"`
	ApprovedCourseCount int       `json:"approved_course_count"` // other courses this term (excl. this one)
	AtQuota             bool      `json:"at_quota"`              // adding THIS course would exceed the cap
	CourseCap           int       `json:"course_cap"`            // the per-term cap AtQuota was judged against
	AlreadyInCourse     bool      `json:"already_in_course"`     // already an approved TA of THIS course
	// HasSchedule reports whether this TA has filed a class timetable for the
	// term. False means the request can still be submitted, but the verdict
	// waits for the timetable and any clashing session will be dropped — the
	// form shows that warning before the lecturer commits.
	HasSchedule bool `json:"has_schedule"`
	// When AlreadyInCourse: the live request the TA is on (newest if several)
	// and every section of this course they already cover. The form uses them
	// to add sections to that request (AddSections) instead of refusing the TA.
	ExistingWorkloadRuleVersion int         `json:"existing_workload_rule_version,omitempty"`
	ExistingRequestID           *uuid.UUID  `json:"existing_request_id,omitempty"`
	HeldSectionIDs              []uuid.UUID `json:"held_section_ids,omitempty"`
}

// Candidates lists every TA with their approved-course count in the given
// course's term (excluding this course), flagging those who have already hit
// the per-term cap. Used by the request form to keep full TAs unselectable.
// CandidateFilter bounds search before calculating quota and timetable details.
// IDs is a separate lookup for restoring selections, independent of search pages.
type CandidateFilter struct {
	Search string
	IDs    []uuid.UUID
	Limit  int
	Offset int
}

func (s *TARequestService) Candidates(ctx context.Context, tcID uuid.UUID, filters ...CandidateFilter) ([]TACandidate, error) {
	var f CandidateFilter
	if len(filters) > 0 {
		f = filters[0]
	}
	if f.Limit < 0 || f.Limit > 101 || f.Offset < 0 || len(f.IDs) > 100 {
		return nil, Invalid("invalid candidate search limits")
	}
	search := strings.TrimSpace(f.Search)
	// Search text is literal: '%' and '_' in an email/name are not wildcards.
	pattern := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(search) + "%"

	var termID uuid.UUID
	if err := s.pool.QueryRow(ctx, `SELECT term_id FROM teaching_courses WHERE id=$1`, tcID).Scan(&termID); err != nil {
		return nil, err
	}
	courseCap, err := maxCoursesPerTerm(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
        WITH matching_users AS MATERIALIZED (
          SELECT u.* FROM users u
          WHERE EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id=u.id AND ur.role='ta')
            AND ($3 = '' OR u.email ILIKE $4 OR u.first_name ILIKE $4
              OR u.last_name ILIKE $4 OR (u.first_name || ' ' || u.last_name) ILIKE $4
              OR COALESCE(u.student_id,'') ILIKE $4)
            AND (COALESCE(cardinality($5::uuid[]),0)=0 OR u.id=ANY($5::uuid[]))
          ORDER BY u.first_name, u.last_name, u.id
          LIMIT NULLIF($6::int,0) OFFSET $7
        )
		SELECT u.id, COALESCE(u.first_name,''), COALESCE(u.last_name,''), u.email,
		       COALESCE(u.student_id,''), COALESCE(u.study_level, 'undergrad'),
		       COALESCE((
		         SELECT COUNT(DISTINCT r.teaching_course_id)
		         FROM ta_request_assignments a
		         JOIN ta_requests r ON r.id = a.request_id
		         JOIN teaching_courses tc ON tc.id = r.teaching_course_id
		         WHERE a.ta_id = u.id AND tc.term_id = $2
		           AND r.status IN ('submitted', 'approved')
		           AND a.state <> 'dropped'
		           AND r.teaching_course_id <> $1), 0),
		       EXISTS (
		         SELECT 1 FROM ta_request_assignments a
		         JOIN ta_requests r ON r.id = a.request_id
		         WHERE a.ta_id = u.id AND r.teaching_course_id = $1
		           AND r.status IN ('submitted', 'approved')
		           AND a.state <> 'dropped'),
		       NOT (`+requiresClassScheduleSQL("u.id")+`) OR ta_has_class_schedule(u.id,$2)
		FROM matching_users u
		ORDER BY u.first_name, u.last_name, u.id`, tcID, termID, search, pattern, f.IDs, f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TACandidate{}
	for rows.Next() {
		var c TACandidate
		if err := rows.Scan(&c.ID, &c.FirstName, &c.LastName, &c.Email, &c.StudentID, &c.StudyLevel,
			&c.ApprovedCourseCount, &c.AlreadyInCourse, &c.HasSchedule); err != nil {
			return nil, err
		}
		c.CourseCap = courseCap
		c.AtQuota = c.ApprovedCourseCount >= courseCap
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	idx := map[uuid.UUID]int{}
	for i := range out {
		if out[i].AlreadyInCourse {
			idx[out[i].ID] = i
		}
	}
	if len(idx) == 0 {
		return out, nil
	}
	heldIDs := make([]uuid.UUID, 0, len(idx))
	for id := range idx {
		heldIDs = append(heldIDs, id)
	}
	held, err := s.pool.Query(ctx, `
		SELECT a.ta_id, a.section_id, r.id, r.workload_rule_version
		FROM ta_request_assignments a
		JOIN ta_requests r ON r.id = a.request_id
		WHERE r.teaching_course_id = $1
		  AND r.status IN ('submitted', 'approved')
		  AND a.state <> 'dropped'
		AND a.ta_id = ANY($2::uuid[])
		ORDER BY r.submitted_at`, tcID, heldIDs)
	if err != nil {
		return nil, err
	}
	defer held.Close()
	for held.Next() {
		var taID, secID, reqID uuid.UUID
		var ruleVersion int
		if err := held.Scan(&taID, &secID, &reqID, &ruleVersion); err != nil {
			return nil, err
		}
		i, ok := idx[taID]
		if !ok {
			continue
		}
		out[i].HeldSectionIDs = append(out[i].HeldSectionIDs, secID)
		out[i].ExistingWorkloadRuleVersion = ruleVersion
		out[i].ExistingRequestID = &reqID // ordered by submitted_at: newest wins
	}
	return out, held.Err()
}

// reservedCourseCount counts distinct courses (other than courseID) in the term
// that this TA's quota is currently committed to.
//
// The meeting changed what "committed" means: putting a name on a request
// BOOKS the slot, whether or not the request has been judged yet. Otherwise a
// TA sitting in three pending requests looks free to a fourth lecturer, and
// all four approve at once.
//
// Two exclusions release the booking again:
//   - a request that ends up 'rejected' or 'cancelled' never counted;
//   - an assignment dropped because every session clashed with the TA's own
//     timetable frees that course, exactly as the meeting asked ("กรณีสอนวิชานั้น
//     ไม่ได้เลย … ก็ให้คืนโควต้า").
func (s *TARequestService) reservedCourseCount(ctx context.Context, q querier, taID, termID, courseID uuid.UUID) (int, error) {
	var count int
	err := q.QueryRow(ctx, `
		SELECT COUNT(DISTINCT r.teaching_course_id) FROM ta_request_assignments a
		JOIN ta_requests r ON r.id = a.request_id
		JOIN teaching_courses tc ON tc.id = r.teaching_course_id
		WHERE a.ta_id = $1 AND tc.term_id = $2
		  AND r.status IN ('submitted', 'approved')
		  AND a.state <> 'dropped'
		  AND r.teaching_course_id <> $3`,
		taID, termID, courseID).Scan(&count)
	return count, err
}

// autoDecide runs every business rule for the given request inside tx and
// returns the per-rule checklist plus the overall verdict. It never mutates
// state — the caller composes the UPDATE that flips status.
//
// Concurrency: obtains a per-TA advisory lock (sorted by TA UUID to avoid
// deadlocks) so two racing lecturers submitting for the same TA can't both
// slip past the 3-course cap.
func (s *TARequestService) autoDecide(ctx context.Context, tx pgx.Tx, reqID uuid.UUID) ([]DecisionCheck, bool, error) {
	var courseID uuid.UUID
	var workloadRuleVersion int
	if err := tx.QueryRow(ctx,
		`SELECT teaching_course_id, workload_rule_version FROM ta_requests WHERE id = $1 FOR UPDATE`, reqID).Scan(&courseID, &workloadRuleVersion); err != nil {
		return nil, false, err
	}
	var termID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT term_id FROM teaching_courses WHERE id = $1`, courseID).Scan(&termID); err != nil {
		return nil, false, err
	}

	type taRow struct {
		id    uuid.UUID
		name  string
		level string
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT a.ta_id, u.first_name || ' ' || u.last_name, a.level::text
		FROM ta_request_assignments a JOIN users u ON u.id = a.ta_id
		WHERE a.request_id = $1`, reqID)
	if err != nil {
		return nil, false, err
	}
	var tas []taRow
	for rows.Next() {
		var t taRow
		if err := rows.Scan(&t.id, &t.name, &t.level); err != nil {
			rows.Close()
			return nil, false, err
		}
		tas = append(tas, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	sort.Slice(tas, func(i, j int) bool { return tas[i].id.String() < tas[j].id.String() })

	type asgRow struct {
		taID, secID uuid.UUID
		name        string
		level       string
		track       string
		wl          WorkloadInput
		// coGroup is non-zero when this section is taught in the same sitting
		// as others in the request. Their hours are the SAME hours, so the
		// weekly total must count the group once.
		coGroup int
	}
	arows, err := tx.Query(ctx, `
		SELECT a.ta_id, a.section_id, u.first_name || ' ' || u.last_name, a.level::text, sec.track::text,
		       COALESCE(w.help_teach_hrs,0), COALESCE(w.prep_hrs,0),
		       COALESCE(w.grade_hrs,0),      COALESCE(w.other_hrs,0),
		       COALESCE(w.check_work_hrs,0), COALESCE(w.attendance_hrs,0),
		       COALESCE(w.ug_other_hrs,0),   COALESCE(w.lab_hrs,0),
		       COALESCE(w.lab_other_hrs,0),
		       COALESCE(a.cotaught_group, 0)
		FROM ta_request_assignments a
		JOIN users u ON u.id = a.ta_id
		JOIN sections sec ON sec.id = a.section_id
		LEFT JOIN ta_workload_forms w ON w.assignment_id = a.id
		WHERE a.request_id = $1
		ORDER BY a.ta_id, a.section_id`, reqID)
	if err != nil {
		return nil, false, err
	}
	var asgs []asgRow
	taSections := map[uuid.UUID][]uuid.UUID{}
	for arows.Next() {
		var a asgRow
		if err := arows.Scan(&a.taID, &a.secID, &a.name, &a.level, &a.track,
			&a.wl.HelpTeachHrs, &a.wl.PrepHrs, &a.wl.GradeHrs, &a.wl.OtherHrs,
			&a.wl.CheckWorkHrs, &a.wl.AttendanceHrs, &a.wl.UGOtherHrs, &a.wl.LabHrs,
			&a.wl.LabOtherHrs,
			&a.coGroup); err != nil {
			arows.Close()
			return nil, false, err
		}
		asgs = append(asgs, a)
		taSections[a.taID] = append(taSections[a.taID], a.secID)
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return nil, false, err
	}

	checks := make([]DecisionCheck, 0, 8*len(tas))
	add := func(rule, ta, msgOK, msgFail string, ok bool) {
		msg := msgOK
		if !ok {
			msg = msgFail
		}
		checks = append(checks, DecisionCheck{Rule: rule, TAName: ta, Passed: ok, Message: msg})
	}
	// addWarn records a failing check that surfaces to staff but does not
	// flip the verdict to rejected. Used for docs-not-approved so lecturers
	// can still submit while staff follows up with the TA.
	addWarn := func(rule, ta, msgOK, msgFail string, ok bool) {
		msg := msgOK
		if !ok {
			msg = msgFail
		}
		checks = append(checks, DecisionCheck{Rule: rule, TAName: ta, Passed: ok, Warning: !ok, Message: msg})
	}

	// Section belongs to course — catches upstream data corruption (client
	// bypassing Create's integrity check).
	for _, a := range asgs {
		var ok bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM sections WHERE id = $1 AND teaching_course_id = $2)`,
			a.secID, courseID).Scan(&ok); err != nil {
			return nil, false, err
		}
		if !ok {
			add("section", a.name, "", "section ที่มอบหมายไม่อยู่ในรายวิชานี้", false)
		}
	}

	// Per-TA rules (docs, schedule, duplicate, cap, workload total).
	for _, t := range tas {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, t.id); err != nil {
			return nil, false, err
		}

		// Docs and schedule are evaluated INDEPENDENTLY so a docs failure can no
		// longer fake a schedule pass (previously the helper short-circuited on
		// docs, marking schedule green even for a TA with no schedule at all, and
		// the request auto-approved because docs was only a warning). Docs is a
		// blocking prerequisite, just like the timetable.
		if err := s.checkTADocs(ctx, tx, t.id, t.name); err != nil {
			add("docs", t.name, "", err.Error(), false)
		} else {
			add("docs", t.name, fmt.Sprintf("%s เอกสารครบและได้รับการอนุมัติ", t.name), "", true)
		}
		if t.level != "master" && t.level != "phd" {
			if err := s.checkTASchedule(ctx, tx, t.id, termID, t.name); err != nil {
				add("schedule", t.name, "", err.Error(), false)
			} else {
				add("schedule", t.name, fmt.Sprintf("%s บันทึกตารางเรียนของภาคเรียนแล้ว", t.name), "", true)
			}
		}

		var dupSameCourse bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM ta_request_assignments a
				JOIN ta_requests r ON r.id = a.request_id
				WHERE r.teaching_course_id = $1
				  AND r.id <> $2
				  AND r.status IN ('submitted', 'approved')
				  AND a.state <> 'dropped'
				  AND a.ta_id = $3
			)`, courseID, reqID, t.id).Scan(&dupSameCourse); err != nil {
			return nil, false, err
		}
		add("duplicate", t.name,
			fmt.Sprintf("%s ไม่ซ้ำในวิชานี้", t.name),
			fmt.Sprintf("%s อยู่ในคำขออื่นของวิชานี้แล้ว", t.name),
			!dupSameCourse)

		count, err := s.reservedCourseCount(ctx, tx, t.id, termID, courseID)
		if err != nil {
			return nil, false, err
		}
		courseCap, err := maxCoursesPerTerm(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		add("cap", t.name,
			fmt.Sprintf("%s เป็นผู้ช่วยสอนอยู่ %d วิชา (ยังไม่เกินขีดจำกัด %d วิชา)", t.name, count, courseCap),
			fmt.Sprintf("%s เป็นผู้ช่วยสอนครบ %d วิชาในภาคการศึกษานี้แล้ว", t.name, courseCap),
			count < courseCap)

		// Workload total range.
		var totOK bool
		var totMsg string
		// New requests sum every declared section for eligibility. Legacy
		// requests keep their original rule on every subsequent recheck.
		countedGroups := map[int]bool{}
		countOnce := func(a asgRow) bool {
			if workloadRuleVersion >= 2 || a.coGroup == 0 {
				return true
			}
			if countedGroups[a.coGroup] {
				return false
			}
			countedGroups[a.coGroup] = true
			return true
		}
		if t.level == "master" || t.level == "phd" {
			var specialHours float64
			hasSpecial := false
			for _, a := range asgs {
				if a.taID == t.id && a.track == "special" {
					hasSpecial = true
					specialHours += weeklyWorkloadTotal(a.wl, t.level)
				}
			}
			if hasSpecial {
				err := graduateSpecialMinimum(true, specialHours, t.name)
				msg := fmt.Sprintf("%s ภาระงานภาคพิเศษรวม %.2f ชม./สัปดาห์ (อย่างน้อย 10 สำหรับเหมาจ่ายรายเดือน)", t.name, specialHours)
				if err != nil {
					msg = err.Error()
				}
				checks = append(checks, DecisionCheck{Rule: "graduate_special_workload", TAName: t.name, Passed: err == nil, Message: msg})
			}
			// Sum this TA's grad hours across all sections in this request.
			var tot float64
			for _, a := range asgs {
				if a.taID != t.id || !countOnce(a) {
					continue
				}
				tot += a.wl.HelpTeachHrs + a.wl.PrepHrs + a.wl.GradeHrs + a.wl.OtherHrs
			}
			totOK = tot <= gradWeeklyHourCap
			if totOK {
				totMsg = fmt.Sprintf("%s ภาระงานรวม %.2f ชม./สัปดาห์ (ไม่เกิน 20)", t.name, tot)
			} else {
				totMsg = fmt.Sprintf("%s ภาระงาน %.2f ชม./สัปดาห์ เกิน 20 ชม./สัปดาห์ ตามระเบียบบัณฑิตศึกษา", t.name, tot)
			}
		} else {
			var tot float64
			for _, a := range asgs {
				if a.taID != t.id || !countOnce(a) {
					continue
				}
				tot += a.wl.CheckWorkHrs + a.wl.AttendanceHrs + a.wl.UGOtherHrs + a.wl.LabHrs + a.wl.LabOtherHrs
			}
			totOK = tot > 0
			if totOK {
				totMsg = fmt.Sprintf("%s ระบุภาระงาน %.2f ชม./สัปดาห์", t.name, tot)
			} else {
				totMsg = fmt.Sprintf("%s ยังไม่ได้ระบุภาระงาน", t.name)
			}
		}
		checks = append(checks, DecisionCheck{Rule: "workload", TAName: t.name, Passed: totOK, Message: totMsg})
	}

	// Per-(TA, section) time-conflict rules.
	for _, a := range asgs {
		// Informational only since 0041. A clash with the TA's OWN timetable no
		// longer sinks the request: applyClashOutcome has already marked the
		// affected assignment 'trimmed' or 'dropped', which is the outcome the
		// lecturers asked for ("ทับแค่บางคาบก็สอนได้บางคาบ"). Rejecting here as
		// well would throw away the sections that are still perfectly workable.
		//
		// Cross-course overlaps also remove only the colliding meetings.
		// applyCrossSessionOutcome persists those exclusions before this check.
		if a.level != "master" && a.level != "phd" {
			if err := s.checkOwnClassConflict(ctx, tx, a.taID, a.secID, a.name); err != nil {
				addWarn("own_conflict", a.name, "", err.Error(), false)
			} else {
				add("own_conflict", a.name, fmt.Sprintf("%s เวลาสอนไม่ทับซ้อนกับตารางเรียนของตัวเอง", a.name), "", true)
			}
		}
		if err := s.checkCrossRequestConflict(ctx, tx, a.taID, a.secID, termID, courseID, reqID, []string{"approved"}, a.name); err != nil {
			addWarn("cross_conflict", a.name, "", "ตัดเฉพาะคาบที่ชนกับวิชาอื่นแล้ว คาบที่ไม่ชนและงานนอกคาบยังขอได้", false)
		} else {
			add("cross_conflict", a.name, fmt.Sprintf("%s เวลาสอนไม่ทับซ้อนกับวิชาอื่นที่เป็นผู้ช่วยสอนอยู่", a.name), "", true)
		}
	}

	// Sections within this request that overlap in time for the same TA are
	// almost always intentional at CP KKU: one course is taught to several
	// sections simultaneously (e.g. sec 01–02 ภาคปกติ + sec 03 โครงการพิเศษ
	// meeting in the same slot), and one TA covers them together. Every section
	// in a request belongs to the SAME teaching_course, so a same-slot overlap
	// here is co-teaching, not a real double-booking. Surface it as a Warning
	// (staff-visible) instead of auto-rejecting. Genuine cross-course clashes
	// are still caught by cross_conflict above.
	for taID, secs := range taSections {
		if len(secs) < 2 {
			continue
		}
		var clash int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM section_schedules a
			JOIN section_schedules b ON b.section_id = ANY($1) AND b.section_id <> a.section_id
			WHERE a.section_id = ANY($1)
			  AND a.day_of_week = b.day_of_week
			  AND a.start_time < b.end_time AND b.start_time < a.end_time`, secs).Scan(&clash); err != nil {
			return nil, false, err
		}
		name := "TA"
		for _, t := range tas {
			if t.id == taID {
				name = t.name
				break
			}
		}
		addWarn("intra_conflict", name,
			fmt.Sprintf("%s section ในคำขอเดียวกันไม่ทับซ้อน", name),
			fmt.Sprintf("%s คุมหลาย section ที่สอนพร้อมกัน (เวลาทับซ้อน) อนุญาตสำหรับวิชาที่สอนรวมกัน", name),
			clash == 0)
	}

	passed := true
	for _, c := range checks {
		if !c.Passed && !c.Warning {
			passed = false
			break
		}
	}
	return checks, passed, nil
}

// The startup sweep that used to force-decide every 'submitted' row lived
// here. Under the deferred-decision model (0041) 'submitted' is a legitimate
// resting state — the request is waiting for a TA's timetable — so blindly
// deciding those rows would defeat the whole mechanism. Its replacement,
// SweepPendingRequests in ta_request_decide.go, only finalises requests whose
// TAs have all filed timetables.

func (s *TARequestService) courseLabel(ctx context.Context, courseID uuid.UUID) (code, nameTH string) {
	_ = s.pool.QueryRow(ctx, `
		SELECT tc.code, tc.name_th FROM teaching_courses tc
		WHERE tc.id = $1`,
		courseID).Scan(&code, &nameTH)
	return code, nameTH
}

type TARequestSummary struct {
	LecturerID       uuid.UUID       `json:"lecturer_id"`
	ID               uuid.UUID       `json:"id"`
	Code             string          `json:"course_code"`
	NameTH           string          `json:"course_name"`
	Status           string          `json:"status"`
	SubmittedAt      *time.Time      `json:"submitted_at,omitempty"`
	DecidedAt        *time.Time      `json:"decided_at,omitempty"`
	DecidedBy        *uuid.UUID      `json:"decided_by,omitempty"`
	RejectReason     *string         `json:"reject_reason,omitempty"`
	TeachingCourseID uuid.UUID       `json:"teaching_course_id"`
	LecturerName     string          `json:"lecturer_name"`
	TACount          int             `json:"ta_count"`
	TermID           uuid.UUID       `json:"term_id"`
	AcademicYear     int             `json:"academic_year"`
	Semester         int             `json:"semester"`
	IsLate           bool            `json:"is_late"`
	DecisionChecks   []DecisionCheck `json:"decision_checks"`
	// TrimmedCount / DroppedCount summarise the deferred decision's per-section
	// outcome. An approved request can still contain sections the TA cannot
	// fully work, and the summary row is where the lecturer looks first — a
	// green "อนุมัติแล้ว" with no other signal would hide that entirely.
	TrimmedCount int `json:"trimmed_count"`
	DroppedCount int `json:"dropped_count"`
	// CanCancel is the server's own verdict on whether Cancel would currently
	// succeed for this row — status is submitted/approved AND no work_logs
	// exist yet. Computed here rather than left for the client to infer, so
	// the button's enabled state can never drift from what Cancel itself
	// checks (the same reasoning ExportPreview.CanExport already follows).
	CanCancel bool `json:"can_cancel"`
	// EditBlockReasons explains downstream locks to staff, including draft work logs.
	EditBlockReasons []string `json:"edit_block_reasons"`
	// CanStaffEdit permits replacement only before work or payout records exist.
	CanStaffEdit      bool `json:"can_staff_edit"`
	AppointmentIssued bool `json:"appointment_issued"`
	// SubmittedByName is the officer who filed the request for the lecturer;
	// empty when the lecturer sent it themselves.
	SubmittedByName string `json:"submitted_by_name,omitempty"`
	// TANames names who the request is for — one TA since 0149, so the lists
	// can say whose verdict each row is. BatchID ties the requests of one
	// submission together; nil on rows filed before it existed.
	TANames string     `json:"ta_names"`
	BatchID *uuid.UUID `json:"batch_id,omitempty"`
}

// requestEditBlockReasonsSQL shares the same downstream scope as CanStaffEdit.
// Draft work logs count too; describe their actual status without implying submission.
const requestEditBlockReasonsSQL = `ARRAY_REMOVE(ARRAY[
 CASE WHEN EXISTS (SELECT 1 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id WHERE a.request_id=r.id) THEN
   CASE WHEN EXISTS (SELECT 1 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id WHERE a.request_id=r.id AND w.status<>'draft') THEN 'worklogs' ELSE 'draft_worklogs' END END,
 CASE WHEN EXISTS (SELECT 1 FROM ta_timetable_progress p JOIN ta_request_assignments a ON a.ta_id=p.ta_id WHERE a.request_id=r.id AND p.term_id=tc.term_id) THEN 'timetable_progress' END,
 CASE WHEN EXISTS (SELECT 1 FROM grad_lump_ledger g JOIN ta_request_assignments a ON a.ta_id=g.ta_id WHERE a.request_id=r.id AND g.teaching_course_id=tc.id) THEN 'lump_payment' END,
 CASE WHEN EXISTS (SELECT 1 FROM submission_period_status st JOIN ta_request_assignments a ON a.ta_id=st.ta_id WHERE a.request_id=r.id AND st.teaching_course_id=tc.id AND st.status IN ('exported','finance_sent')) THEN 'exported' END
]::text[],NULL)`

const requestSummarySelect = `
	SELECT r.id, tc.code, tc.name_th, r.status::text, r.submitted_at, r.decided_at, r.decided_by, r.reject_reason, r.teaching_course_id,
	       u.first_name || ' ' || u.last_name,
	       (SELECT COUNT(DISTINCT a.ta_id) FROM ta_request_assignments a WHERE a.request_id = r.id),
	       tc.term_id, at.academic_year, at.semester, r.is_late, r.decision_checks,
	       (SELECT COUNT(*) FROM ta_request_assignments a WHERE a.request_id = r.id AND a.state = 'trimmed'),
	       (SELECT COUNT(*) FROM ta_request_assignments a WHERE a.request_id = r.id AND a.state = 'dropped'),
	       r.status::text IN ('submitted','approved') AND NOT EXISTS (
	           SELECT 1 FROM work_logs wl
	           JOIN ta_request_assignments a ON a.id = wl.assignment_id
	           WHERE a.request_id = r.id)
 AND NOT EXISTS (SELECT 1 FROM appointment_order_items i JOIN ta_request_assignments a ON a.ta_id=i.ta_id WHERE a.request_id=r.id AND i.teaching_course_id=r.teaching_course_id)
 AND NOT EXISTS (SELECT 1 FROM ta_timetable_progress p JOIN ta_request_assignments a ON a.ta_id=p.ta_id JOIN teaching_courses tc2 ON tc2.term_id=p.term_id WHERE a.request_id=r.id AND tc2.id=r.teaching_course_id) AND NOT EXISTS (SELECT 1 FROM grad_lump_ledger g JOIN ta_request_assignments a ON a.ta_id=g.ta_id WHERE a.request_id=r.id AND g.teaching_course_id=r.teaching_course_id)
 AND NOT EXISTS (SELECT 1 FROM submission_period_status st JOIN ta_request_assignments a ON a.ta_id=st.ta_id WHERE a.request_id=r.id AND st.teaching_course_id=r.teaching_course_id AND st.status IN ('exported','finance_sent')),
 r.status::text IN ('submitted','approved')
 AND NOT EXISTS (SELECT 1 FROM work_logs wl JOIN ta_request_assignments a ON a.id=wl.assignment_id WHERE a.request_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM ta_timetable_progress p JOIN ta_request_assignments a ON a.ta_id=p.ta_id JOIN teaching_courses tc2 ON tc2.term_id=p.term_id WHERE a.request_id=r.id AND tc2.id=r.teaching_course_id) AND NOT EXISTS (SELECT 1 FROM grad_lump_ledger g JOIN ta_request_assignments a ON a.ta_id=g.ta_id WHERE a.request_id=r.id AND g.teaching_course_id=r.teaching_course_id)
 AND NOT EXISTS (SELECT 1 FROM submission_period_status st JOIN ta_request_assignments a ON a.ta_id=st.ta_id WHERE a.request_id=r.id AND st.teaching_course_id=r.teaching_course_id AND st.status IN ('exported','finance_sent')),
 EXISTS (SELECT 1 FROM appointment_order_items i JOIN ta_request_assignments a ON a.ta_id=i.ta_id WHERE a.request_id=r.id AND i.teaching_course_id=r.teaching_course_id),
	       COALESCE((SELECT sb.first_name || ' ' || sb.last_name FROM users sb WHERE sb.id = r.submitted_by), ''),
	       COALESCE((SELECT string_agg(DISTINCT tu.first_name || ' ' || tu.last_name, ', ')
	                 FROM ta_request_assignments ta JOIN users tu ON tu.id = ta.ta_id
	                 WHERE ta.request_id = r.id), ''),
	       r.batch_id, r.lecturer_id, ` + requestEditBlockReasonsSQL + `
	FROM ta_requests r
	JOIN teaching_courses tc ON tc.id = r.teaching_course_id
	JOIN academic_terms at ON at.id = tc.term_id
	JOIN users u ON u.id = r.lecturer_id`

func scanRequestSummaries(rows pgx.Rows) ([]TARequestSummary, error) {
	defer rows.Close()
	out := []TARequestSummary{}
	for rows.Next() {
		var t TARequestSummary
		var checksRaw []byte
		if err := rows.Scan(&t.ID, &t.Code, &t.NameTH, &t.Status, &t.SubmittedAt, &t.DecidedAt, &t.DecidedBy, &t.RejectReason, &t.TeachingCourseID, &t.LecturerName, &t.TACount, &t.TermID, &t.AcademicYear, &t.Semester, &t.IsLate, &checksRaw, &t.TrimmedCount, &t.DroppedCount, &t.CanCancel, &t.CanStaffEdit, &t.AppointmentIssued, &t.SubmittedByName, &t.TANames, &t.BatchID, &t.LecturerID, &t.EditBlockReasons); err != nil {
			return nil, err
		}
		if len(checksRaw) > 0 {
			_ = json.Unmarshal(checksRaw, &t.DecisionChecks)
		}
		if t.DecisionChecks == nil {
			t.DecisionChecks = []DecisionCheck{}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListForLecturer shows the course's shared requests to every current teacher.
// Only the current primary is offered edit/cancel actions, including requests
// filed by a former primary. Co-teachers share the read-only list.
func (s *TARequestService) ListForLecturer(ctx context.Context, lecturerID uuid.UUID) ([]TARequestSummary, error) {
	rows, err := s.pool.Query(ctx,
		requestSummarySelect+` WHERE EXISTS (
   SELECT 1 FROM teaching_lecturers tl
   WHERE tl.teaching_course_id = r.teaching_course_id AND tl.lecturer_id = $1
  ) ORDER BY COALESCE(r.submitted_at, r.created_at) DESC`, lecturerID)
	if err != nil {
		return nil, err
	}
	out, err := scanRequestSummaries(rows)
	if err != nil {
		return nil, err
	}
	primaryRows, err := s.pool.Query(ctx, `SELECT teaching_course_id FROM teaching_lecturers t WHERE lecturer_id=$1 AND is_primary AND (SELECT count(*) FROM teaching_lecturers p WHERE p.teaching_course_id=t.teaching_course_id AND p.is_primary)=1`, lecturerID)
	if err != nil {
		return nil, err
	}
	defer primaryRows.Close()
	primary := map[uuid.UUID]bool{}
	for primaryRows.Next() {
		var id uuid.UUID
		if err := primaryRows.Scan(&id); err != nil {
			return nil, err
		}
		primary[id] = true
	}
	if err := primaryRows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].CanCancel = out[i].CanCancel && primary[out[i].TeachingCourseID]
	}

	return out, nil
}

func (s *TARequestService) ListPending(ctx context.Context) ([]TARequestSummary, error) {
	rows, err := s.pool.Query(ctx,
		requestSummarySelect+` WHERE r.status = 'submitted' ORDER BY r.submitted_at`)
	if err != nil {
		return nil, err
	}
	return scanRequestSummaries(rows)
}

// ListAll returns every request across every lecturer. Intended for the staff
// approvals dashboard so decided requests remain visible as history rather than
// disappearing from view once acted on.
func (s *TARequestService) ListAll(ctx context.Context) ([]TARequestSummary, error) {
	rows, err := s.pool.Query(ctx,
		requestSummarySelect+` ORDER BY COALESCE(r.submitted_at, r.created_at) DESC`)
	if err != nil {
		return nil, err
	}
	return scanRequestSummaries(rows)
}

// ---------------------------------------------------------------------------
// Detail (staff review view)
// ---------------------------------------------------------------------------

type TARequestAssignmentDetail struct {
	SectionNo           string         `json:"section_no"`
	TAID                uuid.UUID      `json:"ta_id"`
	TAName              string         `json:"ta_name"`
	Email               string         `json:"email"`
	StudentID           *string        `json:"student_id,omitempty"`
	Level               string         `json:"level"`
	TotalHrs            float64        `json:"total_hrs"`
	Workload            *WorkloadInput `json:"workload"`
	ProfileStatus       string         `json:"profile_status"`
	HasSchedule         bool           `json:"has_schedule"`
	ApprovedCourseCount int            `json:"approved_course_count"`
	CourseCap           int            `json:"course_cap"` // per-term cap from ตั้งค่า, see maxCoursesPerTerm
	Warnings            []string       `json:"warnings"`
	// State and StateReason expose the per-section outcome of the deferred
	// decision: 'active', 'trimmed' (some sessions clash with the TA's own
	// timetable) or 'dropped' (all of them do). Without surfacing these the
	// lecturer would see an approved request and never learn that some
	// sessions are unworkable — the TA would discover it only when the work
	// log refused the entry.
	State       string  `json:"state"`
	StateReason *string `json:"state_reason,omitempty"`
}

type TARequestCountDetail struct {
	SectionNo      string `json:"section_no"`
	UndergradCount int    `json:"undergrad_count"`
	GraduateCount  int    `json:"graduate_count"`
}

type TARequestDetail struct {
	TARequestSummary
	ReimburseScope string                      `json:"reimburse_scope"`
	Counts         []TARequestCountDetail      `json:"counts"`
	Assignments    []TARequestAssignmentDetail `json:"assignments"`
}

func (s *TARequestService) Detail(ctx context.Context, reqID uuid.UUID) (*TARequestDetail, error) {
	var d TARequestDetail
	var checksRaw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT r.id, tc.code, tc.name_th, r.status::text, r.submitted_at, r.decided_at, r.decided_by, r.reject_reason, r.teaching_course_id,
		       u.first_name || ' ' || u.last_name,
		       (SELECT COUNT(DISTINCT a.ta_id) FROM ta_request_assignments a WHERE a.request_id = r.id),
		       tc.term_id, at.academic_year, at.semester,
		       r.decision_checks, r.reimburse_scope::text,
		       -- The summary fields the list fills (requestSummarySelect). Detail
		       -- embeds TARequestSummary, so leaving them out served is_late,
		       -- trimmed/dropped counts and can_cancel as zero values — a late
		       -- request read as on time (UAT DEF-009).
		       r.is_late,
		       (SELECT COUNT(*) FROM ta_request_assignments a WHERE a.request_id = r.id AND a.state = 'trimmed'),
		       (SELECT COUNT(*) FROM ta_request_assignments a WHERE a.request_id = r.id AND a.state = 'dropped'),
		       r.status::text IN ('submitted','approved') AND NOT EXISTS (
		           SELECT 1 FROM work_logs wl
		           JOIN ta_request_assignments a ON a.id = wl.assignment_id
		           WHERE a.request_id = r.id)
 AND NOT EXISTS (SELECT 1 FROM appointment_order_items i JOIN ta_request_assignments a ON a.ta_id=i.ta_id WHERE a.request_id=r.id AND i.teaching_course_id=r.teaching_course_id)
 AND NOT EXISTS (SELECT 1 FROM ta_timetable_progress p JOIN ta_request_assignments a ON a.ta_id=p.ta_id JOIN teaching_courses tc2 ON tc2.term_id=p.term_id WHERE a.request_id=r.id AND tc2.id=r.teaching_course_id) AND NOT EXISTS (SELECT 1 FROM grad_lump_ledger g JOIN ta_request_assignments a ON a.ta_id=g.ta_id WHERE a.request_id=r.id AND g.teaching_course_id=r.teaching_course_id)
 AND NOT EXISTS (SELECT 1 FROM submission_period_status st JOIN ta_request_assignments a ON a.ta_id=st.ta_id WHERE a.request_id=r.id AND st.teaching_course_id=r.teaching_course_id AND st.status IN ('exported','finance_sent')),
 r.status::text IN ('submitted','approved')
 AND NOT EXISTS (SELECT 1 FROM work_logs wl JOIN ta_request_assignments a ON a.id=wl.assignment_id WHERE a.request_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM ta_timetable_progress p JOIN ta_request_assignments a ON a.ta_id=p.ta_id JOIN teaching_courses tc2 ON tc2.term_id=p.term_id WHERE a.request_id=r.id AND tc2.id=r.teaching_course_id) AND NOT EXISTS (SELECT 1 FROM grad_lump_ledger g JOIN ta_request_assignments a ON a.ta_id=g.ta_id WHERE a.request_id=r.id AND g.teaching_course_id=r.teaching_course_id)
 AND NOT EXISTS (SELECT 1 FROM submission_period_status st JOIN ta_request_assignments a ON a.ta_id=st.ta_id WHERE a.request_id=r.id AND st.teaching_course_id=r.teaching_course_id AND st.status IN ('exported','finance_sent')),
 EXISTS (SELECT 1 FROM appointment_order_items i JOIN ta_request_assignments a ON a.ta_id=i.ta_id WHERE a.request_id=r.id AND i.teaching_course_id=r.teaching_course_id),
		       COALESCE((SELECT sb.first_name || ' ' || sb.last_name FROM users sb WHERE sb.id = r.submitted_by), ''),
		       COALESCE((SELECT string_agg(DISTINCT tu.first_name || ' ' || tu.last_name, ', ')
		                 FROM ta_request_assignments ta JOIN users tu ON tu.id = ta.ta_id
		                 WHERE ta.request_id = r.id), ''),
		       r.batch_id, r.lecturer_id, `+requestEditBlockReasonsSQL+`
		FROM ta_requests r
		JOIN teaching_courses tc ON tc.id = r.teaching_course_id
		JOIN academic_terms at ON at.id = tc.term_id
		JOIN users u ON u.id = r.lecturer_id
		WHERE r.id = $1`, reqID).Scan(
		&d.ID, &d.Code, &d.NameTH, &d.Status, &d.SubmittedAt, &d.DecidedAt, &d.DecidedBy, &d.RejectReason,
		&d.TeachingCourseID, &d.LecturerName, &d.TACount,
		&d.TermID, &d.AcademicYear, &d.Semester,
		&checksRaw, &d.ReimburseScope,
		&d.IsLate, &d.TrimmedCount, &d.DroppedCount, &d.CanCancel, &d.CanStaffEdit, &d.AppointmentIssued, &d.SubmittedByName, &d.TANames, &d.BatchID, &d.LecturerID, &d.EditBlockReasons)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, NotFound("ไม่พบคำขอนี้")
		}
		return nil, err
	}
	if len(checksRaw) > 0 {
		_ = json.Unmarshal(checksRaw, &d.DecisionChecks)
	}
	if d.DecisionChecks == nil {
		d.DecisionChecks = []DecisionCheck{}
	}

	var termID uuid.UUID
	if err := s.pool.QueryRow(ctx, `SELECT term_id FROM teaching_courses WHERE id = $1`, d.TeachingCourseID).Scan(&termID); err != nil {
		return nil, err
	}

	crows, err := s.pool.Query(ctx, `
		SELECT sec.sec_no, c.undergrad_count, c.graduate_count
		FROM ta_request_counts c JOIN sections sec ON sec.id = c.section_id
		WHERE c.request_id = $1 ORDER BY sec.sec_no`, reqID)
	if err != nil {
		return nil, err
	}
	for crows.Next() {
		var c TARequestCountDetail
		if err := crows.Scan(&c.SectionNo, &c.UndergradCount, &c.GraduateCount); err != nil {
			crows.Close()
			return nil, err
		}
		d.Counts = append(d.Counts, c)
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return nil, err
	}

	arows, err := s.pool.Query(ctx, `
		SELECT sec.sec_no, a.ta_id, u.first_name || ' ' || u.last_name, u.email, u.student_id, a.level::text,
		       COALESCE(w.help_teach_hrs,0)+COALESCE(w.prep_hrs,0)+COALESCE(w.grade_hrs,0)+COALESCE(w.other_hrs,0)
		       +COALESCE(w.check_work_hrs,0)+COALESCE(w.attendance_hrs,0)+COALESCE(w.ug_other_hrs,0)+COALESCE(w.lab_hrs,0)
		       +COALESCE(w.lab_other_hrs,0),
		       COALESCE(p.status::text, 'pending'),
		       NOT (`+requiresClassScheduleSQL("a.ta_id")+`) OR ta_has_class_schedule(a.ta_id,$2),
		       a.section_id, a.state::text, a.state_reason, to_jsonb(w)
		FROM ta_request_assignments a
		JOIN sections sec ON sec.id = a.section_id
		JOIN users u ON u.id = a.ta_id
		LEFT JOIN ta_workload_forms w ON w.assignment_id = a.id
		LEFT JOIN ta_profiles p ON p.user_id = a.ta_id
		WHERE a.request_id = $1 ORDER BY sec.sec_no, u.first_name`, reqID, termID)
	if err != nil {
		return nil, err
	}
	type pendingCheck struct {
		idx   int
		taID  uuid.UUID
		secID uuid.UUID
	}
	var checks []pendingCheck
	for arows.Next() {
		var a TARequestAssignmentDetail
		var workloadRaw []byte
		var secID uuid.UUID
		if err := arows.Scan(&a.SectionNo, &a.TAID, &a.TAName, &a.Email, &a.StudentID, &a.Level, &a.TotalHrs,
			&a.ProfileStatus, &a.HasSchedule, &secID, &a.State, &a.StateReason, &workloadRaw); err != nil {
			arows.Close()
			return nil, err
		}
		if len(workloadRaw) > 0 {
			if err := json.Unmarshal(workloadRaw, &a.Workload); err != nil {
				arows.Close()
				return nil, err
			}
		}
		a.Warnings = []string{}
		d.Assignments = append(d.Assignments, a)
		checks = append(checks, pendingCheck{idx: len(d.Assignments) - 1, taID: a.TAID, secID: secID})
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return nil, err
	}

	courseCap, err := maxCoursesPerTerm(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	for _, c := range checks {
		a := &d.Assignments[c.idx]
		count, err := s.reservedCourseCount(ctx, s.pool, c.taID, termID, d.TeachingCourseID)
		if err != nil {
			return nil, err
		}
		a.ApprovedCourseCount = count
		a.CourseCap = courseCap
		if a.ProfileStatus != "approved" {
			a.Warnings = append(a.Warnings, "เอกสารยังไม่ผ่านการอนุมัติ")
		}
		if !a.HasSchedule {
			a.Warnings = append(a.Warnings, "ยังไม่ได้บันทึกตารางเรียนของภาคการศึกษานี้")
		}
		if count >= courseCap {
			a.Warnings = append(a.Warnings, fmt.Sprintf("เป็นผู้ช่วยสอนครบ %d วิชาในภาคการศึกษานี้แล้ว อนุมัติเพิ่มไม่ได้", courseCap))
		}
		if err := s.checkOwnClassConflict(ctx, s.pool, c.taID, c.secID, a.TAName); err != nil {
			a.Warnings = append(a.Warnings, "เวลาสอนทับซ้อนกับตารางเรียนของ TA")
		}
		var excludedReasons *string
		if err := s.pool.QueryRow(ctx, `SELECT string_agg(e.reason,E'\n' ORDER BY e.schedule_id)
          FROM ta_assignment_session_exclusions e JOIN ta_request_assignments x ON x.id=e.assignment_id
          WHERE x.request_id=$1 AND x.ta_id=$2 AND x.section_id=$3`, reqID, c.taID, c.secID).Scan(&excludedReasons); err != nil {
			return nil, err
		}
		if excludedReasons != nil {
			a.Warnings = append(a.Warnings, *excludedReasons)
		}
	}
	return &d, nil
}

// onBehalfOf is the ta_requests.submitted_by value: the officer when someone
// other than the lecturer sent it, NULL when the lecturer sent it themselves.
func onBehalfOf(actor, lecturerID uuid.UUID) *uuid.UUID {
	if actor == lecturerID {
		return nil
	}
	return &actor
}

// cancelReason is the text the request keeps for why it was withdrawn — and,
// when an officer did it, who.
func cancelReason(ctx context.Context, q querier, actor, lecturerID uuid.UUID) string {
	if actor == lecturerID {
		return "ยกเลิกโดยอาจารย์ผู้สอน"
	}
	return "ยกเลิกโดยเจ้าหน้าที่ " + personName(ctx, q, actor) + " แทนอาจารย์ผู้สอน"
}

// notifyFiledOnBehalf tells the lecturer that an officer filed something on
// their course for them — they own the request and must not discover it only
// in the list. Course code and officer in the title, so two such notices do
// not fold into one (notify coalescing).
func (s *TARequestService) notifyFiledOnBehalf(ctx context.Context, actor, lecturerID, courseID uuid.UUID, what string) {
	if s.notify == nil || actor == lecturerID {
		return
	}
	code, name := s.courseLabel(ctx, courseID)
	officer := personName(ctx, s.pool, actor)
	title := fmt.Sprintf("เจ้าหน้าที่%sแทนท่าน รายวิชา %s", what, code)
	body := fmt.Sprintf("%s ได้%sรายวิชา %s %s แทนท่าน ท่านตรวจสอบรายละเอียดได้ที่หน้าคำขอผู้ช่วยสอนของรายวิชา", officer, what, code, name)
	if text, ok := filedOnBehalfText[what]; ok {
		title = fmt.Sprintf(text[0], code)
		body = fmt.Sprintf(text[1], officer, code, name)
	}
	s.notify.Send(ctx, lecturerID, title, body,
		"/lecturer/courses/"+courseID.String()+"/request")
}

// filedOnBehalfText is the title and body format of notifyFiledOnBehalf, one
// complete sentence per action so the English catalog can match it whole.
var filedOnBehalfText = map[string][2]string{
	"ส่งคำขอผู้ช่วยสอน": {
		"เจ้าหน้าที่ส่งคำขอผู้ช่วยสอนแทนท่าน รายวิชา %s",
		"%s ได้ส่งคำขอผู้ช่วยสอนรายวิชา %s %s แทนท่าน ท่านตรวจสอบรายละเอียดได้ที่หน้าคำขอผู้ช่วยสอนของรายวิชา",
	},
	"ยกเลิกคำขอผู้ช่วยสอน": {
		"เจ้าหน้าที่ยกเลิกคำขอผู้ช่วยสอนแทนท่าน รายวิชา %s",
		"%s ได้ยกเลิกคำขอผู้ช่วยสอนรายวิชา %s %s แทนท่าน ท่านตรวจสอบรายละเอียดได้ที่หน้าคำขอผู้ช่วยสอนของรายวิชา",
	},
	"เพิ่ม section ในคำขอผู้ช่วยสอน": {
		"เจ้าหน้าที่เพิ่ม section ในคำขอผู้ช่วยสอนแทนท่าน รายวิชา %s",
		"%s ได้เพิ่ม section ในคำขอผู้ช่วยสอนรายวิชา %s %s แทนท่าน ท่านตรวจสอบรายละเอียดได้ที่หน้าคำขอผู้ช่วยสอนของรายวิชา",
	},
}

// assertRequestWindowOpened refuses a new TA request for a term staff have not
// opened: no ช่วงรับคำขอ at all, or every window still in the future.
func assertRequestWindowOpened(ctx context.Context, pool *pgxpool.Pool, termID uuid.UUID) error {
	var opensAt *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT MIN(opens_at) FROM ta_request_windows WHERE term_id = $1`, termID).Scan(&opensAt); err != nil {
		return err
	}
	if opensAt == nil {
		return Invalid("ยังส่งคำขอ TA ไม่ได้ เจ้าหน้าที่ยังไม่ได้กำหนดช่วงรับคำขอของภาคเรียนนี้")
	}
	if time.Now().Before(*opensAt) {
		d := opensAt.In(timeutil.Bangkok)
		return Invalid(fmt.Sprintf("ยังส่งคำขอ TA ไม่ได้ ช่วงรับคำขอของภาคเรียนนี้เริ่ม %s เวลา %02d:%02d น.",
			thaiDate(*opensAt), d.Hour(), d.Minute()))
	}
	return nil
}

// Windows
type Window struct {
	// ID is intentionally untagged: UpsertWindow treats uuid.Nil as "create
	// new" (isNew := in.ID == uuid.Nil), so a missing/zero id is the normal
	// shape for a create call, not an error.
	ID uuid.UUID `json:"id"`
	// TermID/OpensAt/ClosesAt are all NOT NULL columns (migration 0001).
	TermID   uuid.UUID `json:"term_id" validate:"required"`
	OpensAt  time.Time `json:"opens_at" validate:"required"`
	ClosesAt time.Time `json:"closes_at" validate:"required"`
	IsOpen   bool      `json:"is_open"`
	Note     *string   `json:"note,omitempty" validate:"omitempty,max=500"`
	// NotifyLecturers turns on the automatic e-mails (window opened, deadline
	// near) — see ta_request_notice.go. A pointer so an older client that does
	// not know the field cannot switch it off by omission: nil means "on" for
	// a new window and "leave as it is" for an existing one.
	NotifyLecturers *bool `json:"notify_lecturers"`
	// Read-only: how many lecturers each notice has reached so far.
	OpenSent    int `json:"open_sent"`
	ClosingSent int `json:"closing_sent"`
}

func (s *TARequestService) UpsertWindow(ctx context.Context, actor uuid.UUID, in Window) (*Window, error) {
	if err := validateRequestWindowRange(in.OpensAt, in.ClosesAt); err != nil {
		return nil, err
	}
	isNew := in.ID == uuid.Nil
	if isNew {
		in.ID = uuid.New()
	}
	if err := writeAudited(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "ta_window.upsert", Entity: "ta_window", EntityID: in.ID.String(), After: in},
		func(tx pgx.Tx) error {
			if isNew {
				notify := true
				if in.NotifyLecturers != nil {
					notify = *in.NotifyLecturers
				}
				in.NotifyLecturers = &notify
				_, err := tx.Exec(ctx,
					`INSERT INTO ta_request_windows (id, term_id, opens_at, closes_at, is_open, note, notify_lecturers)
					 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
					in.ID, in.TermID, in.OpensAt, in.ClosesAt, in.IsOpen, in.Note, notify)
				return err
			}
			err := tx.QueryRow(ctx,
				`UPDATE ta_request_windows
				    SET opens_at=$2, closes_at=$3, is_open=$4, note=$5,
				        notify_lecturers=COALESCE($6, notify_lecturers)
				  WHERE id=$1
				  RETURNING notify_lecturers`,
				in.ID, in.OpensAt, in.ClosesAt, in.IsOpen, in.Note, in.NotifyLecturers).Scan(&in.NotifyLecturers)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}); err != nil {
		return nil, err
	}
	return &in, nil
}

func (s *TARequestService) ListWindows(ctx context.Context, termID *uuid.UUID) ([]Window, error) {
	q := `SELECT id, term_id, opens_at, closes_at, is_open, note, notify_lecturers,
	             (SELECT COUNT(*) FROM ta_window_notices n WHERE n.window_id = w.id AND n.kind = 'open'),
	             (SELECT COUNT(*) FROM ta_window_notices n WHERE n.window_id = w.id AND n.kind = 'closing')
	        FROM ta_request_windows w`
	args := []any{}
	if termID != nil {
		q += ` WHERE term_id = $1`
		args = append(args, *termID)
	}
	q += ` ORDER BY opens_at DESC`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Window{}
	for rows.Next() {
		var w Window
		if err := rows.Scan(&w.ID, &w.TermID, &w.OpensAt, &w.ClosesAt, &w.IsOpen, &w.Note,
			&w.NotifyLecturers, &w.OpenSent, &w.ClosingSent); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *TARequestService) DeleteWindow(ctx context.Context, actor, id uuid.UUID) error {
	// Refuse if any live TA request was filed under this window; deleting it
	// would break audit/traceability.
	var used int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM ta_requests WHERE window_id = $1`, id).Scan(&used); err != nil {
		return err
	}
	if used > 0 {
		return errors.New("ช่วงเวลานี้ถูกอ้างอิงจากคำขอ TA แล้ว ไม่สามารถลบได้ (แนะนำให้ปิดชั่วคราวแทน)")
	}
	return writeAudited(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "ta_window.delete", Entity: "ta_window", EntityID: id.String()},
		func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `DELETE FROM ta_request_windows WHERE id = $1`, id)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errors.New("ไม่พบช่วงเวลารับสมัครนี้")
			}
			return nil
		})
}

// EnsureAssignmentTAActive refuses a staff/lecturer work-log write on behalf
// of a TA whose account has been deactivated. The row is resolved from logID
// when editing (the stored assignment is authoritative, as in StaffUpsert),
// else from assignmentID. A deactivated TA cannot log in to see or dispute
// hours entered in their name, and is no longer on the appointment order, so
// nothing new may be paid against them. Lives here rather than in
// WorkLogService.StaffUpsert only because that file had a different owner
// when this was added; the handler calls it before StaffUpsert.
func (s *TARequestService) EnsureAssignmentTAActive(ctx context.Context, logID, assignmentID uuid.UUID) error {
	var active bool
	var err error
	if logID != uuid.Nil {
		err = s.pool.QueryRow(ctx, `
			SELECT u.is_active FROM work_logs wl
			JOIN ta_request_assignments a ON a.id = wl.assignment_id
			JOIN users u ON u.id = a.ta_id
			WHERE wl.id = $1`, logID).Scan(&active)
	} else {
		err = s.pool.QueryRow(ctx, `
			SELECT u.is_active FROM ta_request_assignments a
			JOIN users u ON u.id = a.ta_id
			WHERE a.id = $1`, assignmentID).Scan(&active)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// Let StaffUpsert give its own "not found" answer.
		return nil
	}
	if err != nil {
		return err
	}
	if !active {
		return Conflict("บันทึกเวลาแทน TA คนนี้ไม่ได้ เนื่องจากบัญชีผู้ใช้ของ TA ถูกปิดใช้งานแล้ว")
	}
	return nil
}

// Lock a legacy multi-TA request in the same order as a new submission, before
// any assignment changes. Timetable finalisers and section additions share it.
func lockRequestTAs(ctx context.Context, tx pgx.Tx, reqID uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ta_id::text FROM ta_request_assignments WHERE request_id=$1 ORDER BY ta_id::text`, reqID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text,0))`, id); err != nil {
			return err
		}
	}
	return nil
}
