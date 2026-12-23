package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/xuri/excelize/v2"

	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/timeutil"
)

type TeachingCourse struct {
	CanManageTA bool      `json:"can_manage_ta"`
	ID          uuid.UUID `json:"id"`
	TermID      uuid.UUID `json:"term_id"`
	// Course identity — denormalized per-term from the imported registrar file
	// (no central catalog). A course code is unique within a term.
	Code string `json:"code"`
	// AltCodes are the other registrar codes this course is also open under
	// (staff merged them at import — see MergeCourseCode). Always present,
	// usually empty; every screen that names the course prints them after Code.
	AltCodes []string `json:"alt_codes"`
	NameTH   string   `json:"name_th"`
	NameEN   *string  `json:"name_en,omitempty"`
	Level    string   `json:"level"` // "undergrad" | "graduate"
	Credits  int      `json:"credits"`
	// Credit hours — surfaced so the request-form UI can derive its default
	// reimburse_scope (Q&A rule 3): lecture-only → "lecture", lab-only → "lab",
	// both → "both" (user can still override).
	LectureHrs         int     `json:"lecture_hrs"`
	LabHrs             int     `json:"lab_hrs"`
	SelfHrs            int     `json:"self_hrs"`
	Department         *string `json:"department,omitempty"`
	StartsOn           *string `json:"starts_on,omitempty"`
	EndsOn             *string `json:"ends_on,omitempty"`
	NumStudents        int     `json:"num_students"` // aggregate (regular + special)
	NumStudentsRegular int     `json:"num_students_regular"`
	NumStudentsSpecial int     `json:"num_students_special"`
	// *Entered tell "not filled in yet" (UI shows "-") apart from an entered 0
	// (nobody enrolled): true when the count is > 0 or staff saved the track
	// explicitly. Only a track that is not entered triggers the "ยังไม่กรอก"
	// reminder; see migration 0122.
	NumStudentsRegularEntered bool `json:"num_students_regular_entered"`
	NumStudentsSpecialEntered bool `json:"num_students_special_entered"`
	// HasSpecial is true when the course has at least one special-track section
	// (i.e. it runs a special program). When false the "นศ. พิเศษ" count is not
	// applicable — the UI disables that input to prevent stray data entry.
	HasSpecial bool `json:"has_special"`
	// HasMissingSchedule is true when at least one section carries no class
	// schedule — typical of courses the registrar file marks WBA ("will be
	// arranged"). Such a course cannot accept a TA request until the lecturer
	// or staff fills the schedule in; both UIs surface a warning off this flag.
	HasMissingSchedule bool `json:"has_missing_schedule"`
	// UnresolvedMakeups counts class occurrences killed by a public holiday that
	// still have no makeup filed. Each one is a day the TA physically cannot log
	// (the generator skips it) = money the TA loses, so every lecturer surface
	// warns off this number. 0 = nothing to do.
	UnresolvedMakeups int `json:"unresolved_makeups"`
	// List-only aggregates for the staff course table: section counts per
	// track and a pre-joined lecturer name string (primary first).
	NumSectionsRegular int    `json:"num_sections_regular"`
	NumSectionsSpecial int    `json:"num_sections_special"`
	LecturerNames      string `json:"lecturer_names,omitempty"`
	// TARequestState is list-only: where the course stands on asking for a TA,
	// for the staff table's filter. "approved" > "submitted" > "draft" (a
	// lecturer saved a draft but never sent it) > "none". Same "alive request"
	// rule the dashboard's งบรวม uses (submitted or approved).
	TARequestState string `json:"ta_request_state,omitempty"`
	// ExportedAt is set the first time staff builds the export zip for this
	// course. Once set, section list and per-section student counts are
	// frozen — the export file is considered the source of truth.
	ExportedAt *string   `json:"exported_at,omitempty"`
	Sections   []Section `json:"sections,omitempty"`
	Lecturers  []struct {
		ID        uuid.UUID `json:"id"`
		FirstName string    `json:"first_name"`
		LastName  string    `json:"last_name"`
		IsPrimary bool      `json:"is_primary"`
	} `json:"lecturers,omitempty"`
}

type Section struct {
	REGReservedFor     string    `json:"reg_reserved_for"`
	REGPendingSchedule bool      `json:"reg_pending_schedule"`
	REGPendingReason   string    `json:"reg_pending_reason"`
	ID                 uuid.UUID `json:"id"`
	TeachingCourseID   uuid.UUID `json:"teaching_course_id"`
	SecNo              string    `json:"sec_no"`
	Track              string    `json:"track"`
	Room               *string   `json:"room,omitempty"`
	NumStudents        int       `json:"num_students"`
	// Programme group served (CS/IT/GIS/AI/CY, OTHER = another faculty),
	// derived from the import file's ReservedFor; nil = not yet known.
	Curriculum *string `json:"curriculum,omitempty"`
	// CourseCode is the registrar code the section was opened under when it is
	// not the course's own — set only on sections merged in from an alternate
	// code (their sec_no is already prefixed with it, e.g. "SC313302-01").
	CourseCode *string `json:"course_code,omitempty"`
	// Set when a lecturer filled in a missing timetable — they get one such
	// write per section and the UI uses this to explain why the row is now
	// read-only to them. See ReplaceSectionSchedules.
	ScheduleSetByLecturerAt *string           `json:"schedule_set_by_lecturer_at,omitempty"`
	Schedules               []SectionSchedule `json:"schedules,omitempty"`
	Exams                   []ExamSchedule    `json:"exams,omitempty"`
	Makeups                 []MakeupSchedule  `json:"makeups,omitempty"`
	Reviews                 []LectureReview   `json:"reviews,omitempty"`
}

type SectionSchedule struct {
	ID        uuid.UUID `json:"id"`
	Kind      string    `json:"kind"`
	DayOfWeek int       `json:"day_of_week"`
	StartTime string    `json:"start_time"`
	EndTime   string    `json:"end_time"`
	Room      *string   `json:"room,omitempty"`
}

type ExamSchedule struct {
	ID        uuid.UUID `json:"id"`
	Kind      string    `json:"kind"`
	ExamDate  string    `json:"exam_date"`
	StartTime *string   `json:"start_time,omitempty"`
	EndTime   *string   `json:"end_time,omitempty"`
	Room      *string   `json:"room,omitempty"`
}

type MakeupSchedule struct {
	ID           uuid.UUID `json:"id"`
	OriginalDate string    `json:"original_date" validate:"required"`
	MakeupDate   string    `json:"makeup_date" validate:"required"`
	// Kind is the period this makeup replaces: "lecture" or "lab". Required —
	// a section that teaches both on the cancelled day needs two independent
	// makeups, at different times, and a day-level makeup could express only one
	// of them while silently claiming to cover the other.
	Kind string `json:"kind" validate:"oneof=lecture lab"`
	// StartTime/EndTime are left untagged: format ("HH:MM") and start<end are
	// checked by parseHM in AddMakeup, which also has to allow both nil
	// (whole-day makeup).
	StartTime *string `json:"start_time,omitempty"`
	EndTime   *string `json:"end_time,omitempty"`
	Note      *string `json:"note,omitempty" validate:"omitempty,max=200"`
}

type LectureReview struct {
	ID         uuid.UUID `json:"id"`
	ReviewDate string    `json:"review_date" validate:"required"`
	// StartTime/EndTime are left untagged: format ("HH:MM") and start<end are
	// checked by parseHM in AddReviewDate, which also has to allow both nil.
	StartTime *string `json:"start_time,omitempty"`
	EndTime   *string `json:"end_time,omitempty"`
	Hours     float64 `json:"hours" validate:"gt=0,lte=12"`
	Note      *string `json:"note,omitempty" validate:"omitempty,max=200"`
}

type TeachingService struct {
	pool   *pgxpool.Pool
	aud    *audit.Auditor
	notify *NotifyService
	// fontDir carries the Sarabun TTFs the timetable-form PDF needs. Empty
	// means "no PDF" rather than a broken one — same convention as ExportService.
	fontDir string
	// tdbm re-matches TDBM extra-teachings rows against courses/sections
	// immediately after one changes (see Create, AddSection, CommitImport) —
	// without this, a course added AFTER TDBM data was already synced sits
	// unmatched until the next sync sweep (up to an hour away). Wired by
	// Container after TDBM exists (see container.go); nil-checked at every
	// call site because tests construct TeachingService without it.
	tdbm *TDBMService
	// requests sends the TA-request window notices (ta_request_notice.go). A
	// lecturer attached to a course while a window is live gets the "requests
	// are open" mail — which lists all their courses — instead of the plainer
	// "you were added to X". Wired by Container; nil in tests.
	requests *TARequestService
}

// Create a teaching course with sections + schedules in one transaction.
// Course identity is supplied inline (no central catalog): the manual
// "add course" form and the Excel import both carry it.
type CreateTeachingCourseInput struct {
	TermID uuid.UUID `json:"term_id" validate:"required"`
	// Code and NameTH are NOT marked required: Create's own logic (teaching.go)
	// rejects an empty Code outright but fills a blank NameTH in from NameEN or
	// Code itself — a struct tag can't express "required unless X", so that
	// fallback stays exactly where it is.
	Code   string  `json:"code" validate:"required"`
	NameTH string  `json:"name_th"`
	NameEN *string `json:"name_en,omitempty"`
	Level  string  `json:"level" validate:"omitempty,oneof=undergrad graduate"`
	// The numeric fields carry no validator tags on purpose: the tag fires
	// first and answers in English ("credits must be ..."). Create checks them
	// with the shared rules in teaching_rules.go, in Thai.
	Credits           int                  `json:"credits"`
	LectureHrs        int                  `json:"lecture_hrs"`
	LabHrs            int                  `json:"lab_hrs"`
	SelfHrs           int                  `json:"self_hrs"`
	StartsOn          *string              `json:"starts_on,omitempty"`
	EndsOn            *string              `json:"ends_on,omitempty"`
	NumStudents       int                  `json:"num_students"`
	LecturerIDs       []uuid.UUID          `json:"lecturer_ids"`
	PrimaryLecturerID uuid.UUID            `json:"primary_lecturer_id"`
	Sections          []CourseSectionInput `json:"sections"`
}

// CourseSectionInput is one section as the manual "add course" form sends it
// — shared by Create and MergeCourseCode, which both turn a typed roster into
// section rows.
type CourseSectionInput struct {
	SecNo       string  `json:"sec_no"`
	Track       string  `json:"track"`
	Room        *string `json:"room,omitempty"`
	NumStudents int     `json:"num_students"`
	// Curriculum is optional and only meaningful for the manual "add course"
	// form — the Excel import path derives it from the registrar's ReservedFor
	// column instead (see curriculumFromReserved). Validated against the same
	// database list as UpdateSection's Curriculum field.
	Curriculum *string           `json:"curriculum,omitempty"`
	Schedules  []SectionSchedule `json:"schedules,omitempty"`
	Exams      []ExamSchedule    `json:"exams,omitempty"`
}

// Sanitize + validate the manually-typed course code. Accepted forms follow
// KKU numbering: legacy = 6 digits ("342233"); current = 2 uppercase letters
// + 6 digits ("CP353201", "SC363001"). Anything else (odd symbols, Thai
// characters, wrong length) is rejected outright so junk codes can't seed
// courses. All whitespace — including internal — is stripped first.
var courseCodeRe = regexp.MustCompile(`^(?:[A-Z]{2}[0-9]{6}|[0-9]{6})$`)

func (s *TeachingService) Create(ctx context.Context, actor uuid.UUID, in CreateTeachingCourseInput) (uuid.UUID, error) {
	// Staff-only, for the same reason the section roster is (see
	// errSectionsAreStaffOnly): a course carries a section list, and that list
	// belongs to the registrar file. There is no ownership check to fall back
	// on here — the course does not exist yet — so this is a plain role gate.
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return uuid.Nil, err
	}
	if !priv {
		return uuid.Nil, Forbidden("การเปิดรายวิชาต้องให้เจ้าหน้าที่ดำเนินการ รายวิชามาจากไฟล์ทะเบียน")
	}
	in.Code = strings.ToUpper(strings.Join(strings.Fields(in.Code), ""))
	in.NameTH = strings.TrimSpace(in.NameTH)
	if in.Code == "" || in.TermID == uuid.Nil {
		return uuid.Nil, ErrInvalidInput
	}
	if err := s.validateCourseCode(ctx, in.Code); err != nil {
		return uuid.Nil, err
	}
	if in.NameTH == "" {
		// English-only policy: the display name falls back to the English name,
		// then the code, so the NOT NULL column is always satisfied.
		if in.NameEN != nil && strings.TrimSpace(*in.NameEN) != "" {
			in.NameTH = strings.TrimSpace(*in.NameEN)
		} else {
			in.NameTH = in.Code
		}
	}
	if in.Level == "" {
		in.Level = "undergrad"
	}
	if in.Level != "undergrad" && in.Level != "graduate" {
		return uuid.Nil, Invalid("ระดับวิชาต้องเป็นปริญญาตรีหรือบัณฑิตศึกษา")
	}
	// The same number rules /info, /num-students, the section editor and the
	// import apply (teaching_rules.go) — Create used to apply none of them.
	if err := validateCourseNumbers(courseNumbers{in.Credits, in.LectureHrs, in.LabHrs, in.SelfHrs}); err != nil {
		return uuid.Nil, err
	}
	if err := validateCourseStudents(in.NumStudents); err != nil {
		return uuid.Nil, err
	}
	if err := validateCourseDates(ctx, s.pool, in.TermID, in.StartsOn, in.EndsOn); err != nil {
		return uuid.Nil, err
	}
	// Credit hours come straight from the input now (no catalog lookup); they
	// gate which schedule kinds a section may carry.
	lecHrs, labHrs := in.LectureHrs, in.LabHrs
	sectionTotal := 0
	for _, sec := range in.Sections {
		if err := validateSectionStudents(sec.NumStudents, "Sec "+sec.SecNo); err != nil {
			return uuid.Nil, err
		}
		sectionTotal += sec.NumStudents
		if err := validateSectionSchedules(sec.Schedules, lecHrs, labHrs); err != nil {
			return uuid.Nil, err
		}
		if sec.Curriculum != nil && *sec.Curriculum != "" {
			if err := s.validateCurriculum(ctx, *sec.Curriculum); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if err := validateCourseStudents(sectionTotal); err != nil {
		return uuid.Nil, err
	}
	// Unique within the term across BOTH code columns: a code that was merged
	// into another course as an alternate must not be opened again on its own.
	if taken, err := codeTakenInTerm(ctx, s.pool, in.TermID, in.Code, uuid.Nil); err != nil {
		return uuid.Nil, err
	} else if taken {
		return uuid.Nil, Conflict(fmt.Sprintf("รหัสวิชา %s มีอยู่แล้วในภาคเรียนนี้", in.Code))
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)
	id := uuid.New()
	_, err = tx.Exec(ctx,
		`INSERT INTO teaching_courses (
			id, term_id, code, name_th, name_en, level,
			credits, lecture_hrs, lab_hrs, self_hrs,
			starts_on, ends_on, num_students, created_by
		 ) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::date,$12::date,$13,$14)`,
		id, in.TermID, in.Code, in.NameTH, in.NameEN, in.Level,
		in.Credits, in.LectureHrs, in.LabHrs, in.SelfHrs,
		nilStr(in.StartsOn), nilStr(in.EndsOn),
		in.NumStudents, actor)
	if err != nil {
		return uuid.Nil, err
	}
	// Auto-add the actor as primary lecturer only on the "lecturer opens their
	// own course" path. When a non-lecturer (staff/admin) opens a course they
	// MUST name the actual teaching lecturer(s) — otherwise the course would be
	// wrongly attributed to the staff account and every downstream lecturer
	// action (approvals, sign-off, notifications) would target the wrong person.
	lecturerIDs := in.LecturerIDs
	if len(lecturerIDs) == 0 {
		isLecturer, lerr := hasRole(ctx, s.pool, actor, "lecturer")
		if lerr != nil {
			return uuid.Nil, lerr
		}
		if !isLecturer {
			return uuid.Nil, Invalid("ต้องระบุอาจารย์ผู้สอนอย่างน้อย 1 คน")
		}
		lecturerIDs = []uuid.UUID{actor}
	}
	if err := assertActiveLecturers(ctx, tx, lecturerIDs); err != nil {
		return uuid.Nil, err
	}
	primaryID := in.PrimaryLecturerID
	if primaryID == uuid.Nil && len(lecturerIDs) == 1 {
		primaryID = lecturerIDs[0]
	}
	foundPrimary := false
	for _, lid := range lecturerIDs {
		foundPrimary = foundPrimary || lid == primaryID
	}
	if !foundPrimary {
		return uuid.Nil, Invalid("กรุณาเลือกอาจารย์ผู้รับผิดชอบหลัก 1 คนจากรายชื่อผู้สอน")
	}
	for _, lid := range lecturerIDs {
		primary := lid == primaryID
		if _, err := tx.Exec(ctx,
			`INSERT INTO teaching_lecturers (teaching_course_id, lecturer_id, is_primary) VALUES ($1,$2,$3)
			 ON CONFLICT DO NOTHING`, id, lid, primary); err != nil {
			return uuid.Nil, err
		}
	}
	// schedule_set_by_lecturer_at stays NULL: only staff reach this method, so
	// a timetable typed in here is staff's, not a lecturer's one-shot write.
	var sumRegular, sumSpecial int
	for _, sec := range in.Sections {
		secID := uuid.New()
		var curriculum *string
		if sec.Curriculum != nil && *sec.Curriculum != "" {
			curriculum = sec.Curriculum
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO sections (id, teaching_course_id, sec_no, track, room, num_students, curriculum)
			 VALUES ($1,$2,$3,$4::section_track,$5,$6,$7)`,
			secID, id, sec.SecNo, sec.Track, sec.Room, sec.NumStudents, curriculum); err != nil {
			return uuid.Nil, err
		}
		if sec.Track == "special" {
			sumSpecial += sec.NumStudents
		} else {
			sumRegular += sec.NumStudents
		}
		for _, sch := range sec.Schedules {
			if _, err := tx.Exec(ctx,
				`INSERT INTO section_schedules (id, section_id, kind, day_of_week, start_time, end_time, room)
				 VALUES ($1,$2,$3,$4,$5::time,$6::time,$7)`,
				uuid.New(), secID, sch.Kind, sch.DayOfWeek, sch.StartTime, sch.EndTime, sch.Room); err != nil {
				return uuid.Nil, err
			}
		}
		for _, e := range sec.Exams {
			if _, err := tx.Exec(ctx,
				`INSERT INTO exam_schedules (id, section_id, kind, exam_date, start_time, end_time, room)
				 VALUES ($1,$2,$3::exam_kind,$4::date,$5,$6,$7)`,
				uuid.New(), secID, e.Kind, e.ExamDate, e.StartTime, e.EndTime, e.Room); err != nil {
				return uuid.Nil, err
			}
		}
	}
	// If any section-level counts were provided, they win over the aggregate
	// in the input body — sections are the source of truth going forward.
	if sumRegular+sumSpecial > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE teaching_courses SET num_students=$1, num_students_regular=$2, num_students_special=$3
			 WHERE id=$4`, sumRegular+sumSpecial, sumRegular, sumSpecial, id); err != nil {
			return uuid.Nil, err
		}
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "teaching_course.create", Entity: "teaching_course", EntityID: id.String(), After: in}); err != nil {
		return uuid.Nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	// A course opened in a term that already has TDBM data synced needs an
	// immediate re-match — see TeachingService.tdbm's doc comment.
	if s.tdbm != nil {
		s.tdbm.ResolveMatchesForTermID(ctx, in.TermID)
	}
	return id, nil
}

// Delete removes a teaching course ONLY when it carries no downstream records —
// i.e. it was opened by mistake. It refuses (with a clear reason) once the
// course has been exported, has any worklog / payout status, has assigned TAs,
// or has any TA request. This protects the payroll + government-document audit
// trail. A clean delete cascades sections/schedules/lecturers via FK. Staff/admin.
func (s *TeachingService) Delete(ctx context.Context, actor, id uuid.UUID) error {
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return err
	}
	if !priv {
		return ErrForbidden
	}
	var (
		found                                                                bool
		exported, hasWL, hasStatus, hasAssign, hasReq, hasCounts, hasHoliday bool
	)
	err = s.pool.QueryRow(ctx, `
		SELECT TRUE,
		       (tc.exported_at IS NOT NULL),
		       EXISTS(SELECT 1 FROM work_logs wl
		                JOIN ta_request_assignments a ON a.id = wl.assignment_id
		                JOIN sections s ON s.id = a.section_id
		               WHERE s.teaching_course_id = tc.id),
		       EXISTS(SELECT 1 FROM submission_period_status st WHERE st.teaching_course_id = tc.id),
		       EXISTS(SELECT 1 FROM ta_request_assignments a
		                JOIN sections s ON s.id = a.section_id
		               WHERE s.teaching_course_id = tc.id),
		       EXISTS(SELECT 1 FROM ta_requests r WHERE r.teaching_course_id = tc.id),
		       EXISTS(SELECT 1 FROM ta_request_counts c
		                JOIN sections s ON s.id = c.section_id
		               WHERE s.teaching_course_id = tc.id),
		       EXISTS(SELECT 1 FROM holiday_remind_log h WHERE h.teaching_course_id = tc.id)
		FROM teaching_courses tc WHERE tc.id = $1`, id).Scan(
		&found, &exported, &hasWL, &hasStatus, &hasAssign, &hasReq, &hasCounts, &hasHoliday)
	if errors.Is(err, pgx.ErrNoRows) {
		return Invalid("ไม่พบรายวิชานี้")
	}
	if err != nil {
		return err
	}
	switch {
	case exported:
		return Conflict("ลบไม่ได้ วิชานี้ถูกส่งออกเอกสารแล้ว")
	case hasWL:
		return Conflict("ลบไม่ได้ วิชานี้มีบันทึกเวลาแล้ว")
	case hasStatus:
		return Conflict("ลบไม่ได้ วิชานี้มีสถานะการเบิกจ่ายแล้ว")
	case hasAssign:
		return Conflict("ลบไม่ได้ วิชานี้มี TA ที่ได้รับมอบหมายแล้ว")
	case hasReq, hasCounts:
		return Conflict("ลบไม่ได้ วิชานี้มีคำขอ TA อยู่")
	case hasHoliday:
		return Conflict("ลบไม่ได้ วิชานี้มีข้อมูลที่เกี่ยวข้องอยู่")
	}
	// The whole row is kept in the before-image: a deleted course took its
	// credits, hours and student counts with it, and those are what every
	// figure on the claim documents was computed from.
	return writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "teaching_course.delete",
			Entity: "teaching_course", EntityID: id.String()},
		"teaching_courses", id,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM teaching_courses WHERE id=$1`, id)
			return err
		})
}

// rematchTDBM re-runs TDBM course/section matching and the makeup auto-fill
// after a write that can change what a TDBM row matches — a code, a section,
// or a timetable. A WBA section the lecturer only times later (03/10/2026)
// left its TDBM makeups unfiled until staff pressed sync. Best-effort: the
// write already succeeded, and the next sync still catches anything missed.
func (s *TeachingService) rematchTDBM(ctx context.Context, tcID uuid.UUID) {
	if s.tdbm != nil {
		s.tdbm.ResolveMatchesForTeachingCourse(ctx, tcID)
	}
}

func (s *TeachingService) Get(ctx context.Context, id uuid.UUID) (*TeachingCourse, error) {
	tc := &TeachingCourse{}
	err := s.pool.QueryRow(ctx,
		// Effective term dates fall back to the parent academic_term when the
		// course itself doesn't override them — the UI (month grouper,
		// auto-generator) treats these as the canonical range for the course.
		`SELECT tc.id, tc.term_id, tc.code, tc.alt_codes, tc.name_th, tc.name_en, tc.level,
		        tc.credits, tc.lecture_hrs, tc.lab_hrs, tc.self_hrs,
		        TO_CHAR(COALESCE(tc.starts_on, at.starts_on), 'YYYY-MM-DD'),
		        TO_CHAR(COALESCE(tc.ends_on,   at.ends_on),   'YYYY-MM-DD'),
		        tc.num_students, tc.num_students_regular, tc.num_students_special,
		        (tc.num_students_regular > 0 OR tc.num_students_regular_entered),
		        (tc.num_students_special > 0 OR tc.num_students_special_entered),
		        TO_CHAR(tc.exported_at,'YYYY-MM-DD"T"HH24:MI:SSTZH:TZM'),
		        -- คาบที่ตรงวันหยุดและยังไม่กำหนดวันชดเชย see UnresolvedMakeupsSQL.
		        `+UnresolvedMakeupsSQL("tc")+`,
		        -- ≥1 section ยังไม่มีตารางเรียน (WBA จากทะเบียน) บล็อกการส่งคำขอ TA.
		        -- List() คำนวณค่านี้อยู่แล้ว; Get() ไม่เคยส่งมา ทำให้หน้าเดียวเปิดวิชา
		        -- เดียวกันแล้วเห็นสถานะไม่ตรงกับหน้ารายการ
		        EXISTS (SELECT 1 FROM sections sx
		                 WHERE sx.teaching_course_id = tc.id
		                   AND (sx.reg_pending_schedule OR NOT EXISTS (SELECT 1 FROM section_schedules sch
		                                    WHERE sch.section_id = sx.id)))
		 FROM teaching_courses tc
		 JOIN academic_terms  at ON at.id = tc.term_id
		 WHERE tc.id = $1`, id).Scan(&tc.ID, &tc.TermID, &tc.Code, &tc.AltCodes, &tc.NameTH, &tc.NameEN, &tc.Level,
		&tc.Credits, &tc.LectureHrs, &tc.LabHrs, &tc.SelfHrs,
		&tc.StartsOn, &tc.EndsOn,
		&tc.NumStudents, &tc.NumStudentsRegular, &tc.NumStudentsSpecial,
		&tc.NumStudentsRegularEntered, &tc.NumStudentsSpecialEntered,
		&tc.ExportedAt, &tc.UnresolvedMakeups, &tc.HasMissingSchedule)
	if err != nil {
		return nil, err
	}
	// Sections
	rows, err := s.pool.Query(ctx,
		`SELECT reg_reserved_for,reg_pending_schedule,reg_pending_reason,id, sec_no, track::text, room, num_students, curriculum, course_code,
		        TO_CHAR(schedule_set_by_lecturer_at,'YYYY-MM-DD"T"HH24:MI:SSTZH:TZM')
		   FROM sections WHERE teaching_course_id=$1 ORDER BY sec_no`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var sec Section
		if err := rows.Scan(&sec.REGReservedFor, &sec.REGPendingSchedule, &sec.REGPendingReason, &sec.ID, &sec.SecNo, &sec.Track, &sec.Room, &sec.NumStudents,
			&sec.Curriculum, &sec.CourseCode, &sec.ScheduleSetByLecturerAt); err != nil {
			rows.Close()
			return nil, err
		}
		sec.TeachingCourseID = id
		tc.Sections = append(tc.Sections, sec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for i := range tc.Sections {
		sid := tc.Sections[i].ID
		schRows, err := s.pool.Query(ctx,
			`SELECT id, kind, day_of_week, start_time::text, end_time::text, room
			 FROM section_schedules WHERE section_id=$1 ORDER BY day_of_week, start_time`, sid)
		if err != nil {
			return nil, err
		}
		for schRows.Next() {
			var sch SectionSchedule
			if err := schRows.Scan(&sch.ID, &sch.Kind, &sch.DayOfWeek, &sch.StartTime, &sch.EndTime, &sch.Room); err != nil {
				schRows.Close()
				return nil, err
			}
			tc.Sections[i].Schedules = append(tc.Sections[i].Schedules, sch)
		}
		if err := schRows.Err(); err != nil {
			schRows.Close()
			return nil, err
		}
		schRows.Close()
		exRows, err := s.pool.Query(ctx,
			`SELECT id, kind::text, TO_CHAR(exam_date,'YYYY-MM-DD'), start_time::text, end_time::text, room
			 FROM exam_schedules WHERE section_id=$1 ORDER BY exam_date`, sid)
		if err != nil {
			return nil, err
		}
		for exRows.Next() {
			var e ExamSchedule
			if err := exRows.Scan(&e.ID, &e.Kind, &e.ExamDate, &e.StartTime, &e.EndTime, &e.Room); err != nil {
				exRows.Close()
				return nil, err
			}
			tc.Sections[i].Exams = append(tc.Sections[i].Exams, e)
		}
		if err := exRows.Err(); err != nil {
			exRows.Close()
			return nil, err
		}
		exRows.Close()
	}
	// WBA detection: a section with no schedule rows blocks TA requests until
	// someone fills the timetable in. Derived here (sections are already
	// loaded) so Get and List agree on the flag.
	for i := range tc.Sections {
		if len(tc.Sections[i].Schedules) == 0 || tc.Sections[i].REGPendingSchedule {
			tc.HasMissingSchedule = true
			break
		}
	}
	// HasSpecial mirrors List's computed column for single-course readers.
	for i := range tc.Sections {
		if tc.Sections[i].Track == "special" {
			tc.HasSpecial = true
			break
		}
	}
	// Lecturers — needed by the course settings page (see ReplaceLecturers) to
	// show who is currently attributed before offering to change it. Until
	// 15/09/2026 this field existed on the struct but Get never populated it,
	// so the settings page had no current list to seed its editor with.
	lecRows, err := s.pool.Query(ctx,
		`SELECT u.id, COALESCE(u.first_name,''), COALESCE(u.last_name,''), tl.is_primary
		   FROM teaching_lecturers tl
		   JOIN users u ON u.id = tl.lecturer_id
		  WHERE tl.teaching_course_id = $1
		  ORDER BY tl.is_primary DESC, u.first_name`, id)
	if err != nil {
		return nil, err
	}
	for lecRows.Next() {
		var l struct {
			ID        uuid.UUID `json:"id"`
			FirstName string    `json:"first_name"`
			LastName  string    `json:"last_name"`
			IsPrimary bool      `json:"is_primary"`
		}
		if err := lecRows.Scan(&l.ID, &l.FirstName, &l.LastName, &l.IsPrimary); err != nil {
			lecRows.Close()
			return nil, err
		}
		tc.Lecturers = append(tc.Lecturers, l)
	}
	if err := lecRows.Err(); err != nil {
		lecRows.Close()
		return nil, err
	}
	lecRows.Close()
	return tc, nil
}

// ClassKindRow is one weekly class slot of a term, flattened to the fields a
// client needs to tell บรรยาย from ปฏิบัติการ. The KKU REG .ics export carries
// NO lecture/lab marker (SUMMARY is just "code (credits) sec"), so the TA's
// schedule import resolves the kind by matching each imported slot against
// this table — which came from the registrar Excel where Lec/Lab IS labelled.
type ClassKindRow struct {
	Code      string `json:"code"`
	SecNo     string `json:"sec_no"`
	Kind      string `json:"kind"` // "lecture" | "lab"
	DayOfWeek int    `json:"day_of_week"`
	StartTime string `json:"start_time"` // "HH:MM"
	EndTime   string `json:"end_time"`   // "HH:MM"
	Room      string `json:"room,omitempty"`
}

// ClassKinds returns every scheduled class slot of a term. Read-only and not
// sensitive (it is the published timetable), so any signed-in user may read it.
func (s *TeachingService) ClassKinds(ctx context.Context, termID uuid.UUID) ([]ClassKindRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT tc.code, sec.sec_no, sch.kind, sch.day_of_week,
		       TO_CHAR(sch.start_time, 'HH24:MI'), TO_CHAR(sch.end_time, 'HH24:MI'),
		       COALESCE(sch.room, '')
		FROM section_schedules sch
		JOIN sections sec ON sec.id = sch.section_id
		JOIN teaching_courses tc ON tc.id = sec.teaching_course_id
		WHERE tc.term_id = $1
		ORDER BY tc.code, sec.sec_no, sch.day_of_week, sch.start_time`, termID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClassKindRow{}
	for rows.Next() {
		var r ClassKindRow
		if err := rows.Scan(&r.Code, &r.SecNo, &r.Kind, &r.DayOfWeek,
			&r.StartTime, &r.EndTime, &r.Room); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *TeachingService) List(ctx context.Context, termID *uuid.UUID, lecturerID *uuid.UUID) ([]TeachingCourse, error) {
	q := `SELECT tc.id, tc.term_id, tc.code, tc.alt_codes, tc.name_th, tc.name_en, tc.level,
	             tc.credits, tc.lecture_hrs, tc.lab_hrs, tc.self_hrs,
	             tc.num_students, tc.num_students_regular, tc.num_students_special,
	             (tc.num_students_regular > 0 OR tc.num_students_regular_entered),
	             (tc.num_students_special > 0 OR tc.num_students_special_entered),
	             EXISTS(SELECT 1 FROM sections sx WHERE sx.teaching_course_id=tc.id AND sx.track='special') AS has_special,
	             EXISTS(SELECT 1 FROM sections sx WHERE sx.teaching_course_id=tc.id
	                    AND (sx.reg_pending_schedule OR NOT EXISTS(SELECT 1 FROM section_schedules ss WHERE ss.section_id=sx.id))) AS has_missing_schedule,
	             (SELECT COUNT(*) FROM sections sx WHERE sx.teaching_course_id=tc.id AND sx.track='regular') AS n_sec_regular,
	             (SELECT COUNT(*) FROM sections sx WHERE sx.teaching_course_id=tc.id AND sx.track='special') AS n_sec_special,
	             -- With the ตำแหน่งทางวิชาการ, matching the payout list and the
	             -- claim documents. Ordered on the bare first_name so the title
	             -- does not turn the list into rank order.
	             COALESCE((SELECT string_agg(
	                                 COALESCE(NULLIF(u.title,''),'') ||
	                                 u.first_name || ' ' || u.last_name, ', '
	                                 ORDER BY tl.is_primary DESC, u.first_name)
	                       FROM teaching_lecturers tl JOIN users u ON u.id = tl.lecturer_id
	                       WHERE tl.teaching_course_id = tc.id), '') AS lecturer_names,
	             -- คาบที่ตรงวันหยุดและยังไม่มีวันชดเชย see UnresolvedMakeupsSQL.
	             -- Previously inlined here with a CURRENT_DATE fallback, which made
	             -- this list disagree with both Get() and the holidays page.
	             ` + UnresolvedMakeupsSQL("tc") + ` AS unresolved_makeups,
	             CASE
	               WHEN EXISTS (SELECT 1 FROM ta_requests r WHERE r.teaching_course_id = tc.id AND r.status = 'approved') THEN 'approved'
	               WHEN EXISTS (SELECT 1 FROM ta_requests r WHERE r.teaching_course_id = tc.id AND r.status = 'submitted') THEN 'submitted'
	               WHEN EXISTS (SELECT 1 FROM ta_request_drafts d WHERE d.teaching_course_id = tc.id) THEN 'draft'
	               ELSE 'none'
	             END AS ta_request_state,
	             TO_CHAR(tc.exported_at,'YYYY-MM-DD"T"HH24:MI:SSTZH:TZM') AS exported_at
	      FROM teaching_courses tc`
	where := []string{}
	args := []any{}
	i := 1
	if termID != nil {
		where = append(where, "tc.term_id=$"+strconv.Itoa(i))
		args = append(args, *termID)
		i++
	}
	if lecturerID != nil {
		where = append(where, "EXISTS (SELECT 1 FROM teaching_lecturers tl WHERE tl.teaching_course_id=tc.id AND tl.lecturer_id=$"+strconv.Itoa(i)+")")
		args = append(args, *lecturerID)
		i++
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY tc.code"
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Zero-length slice (not nil) so empty result sets marshal as `[]` in JSON
	// instead of `null` — SWR + downstream `.length` checks treat the two
	// differently and null crashes the render.
	out := []TeachingCourse{}
	for rows.Next() {
		var tc TeachingCourse
		if err := rows.Scan(&tc.ID, &tc.TermID, &tc.Code, &tc.AltCodes, &tc.NameTH, &tc.NameEN, &tc.Level,
			&tc.Credits, &tc.LectureHrs, &tc.LabHrs, &tc.SelfHrs,
			&tc.NumStudents, &tc.NumStudentsRegular, &tc.NumStudentsSpecial,
			&tc.NumStudentsRegularEntered, &tc.NumStudentsSpecialEntered,
			&tc.HasSpecial, &tc.HasMissingSchedule,
			&tc.NumSectionsRegular, &tc.NumSectionsSpecial, &tc.LecturerNames,
			&tc.UnresolvedMakeups, &tc.TARequestState, &tc.ExportedAt); err != nil {
			return nil, err
		}
		out = append(out, tc)
	}
	return out, rows.Err()
}

// ListForTA returns teaching courses where the given TA is assigned via an
// approved TA request. Optionally filtered by term.
func (s *TeachingService) ListForTA(ctx context.Context, taID uuid.UUID, termID *uuid.UUID) ([]TeachingCourse, error) {
	q := `SELECT DISTINCT tc.id, tc.term_id, tc.code, tc.alt_codes, tc.name_th,
	             tc.num_students, tc.num_students_regular, tc.num_students_special
	      FROM ta_request_assignments a
	      JOIN sections s ON s.id = a.section_id
	      JOIN teaching_courses tc ON tc.id = s.teaching_course_id
	      JOIN ta_requests r ON r.id = a.request_id
	      WHERE a.ta_id = $1 AND r.status = 'approved'`
	args := []any{taID}
	if termID != nil {
		q += " AND tc.term_id = $2"
		args = append(args, *termID)
	}
	q += " ORDER BY tc.code"
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Zero-length slice (not nil) so empty result sets marshal as `[]` in JSON
	// instead of `null` — SWR + downstream `.length` checks treat the two
	// differently and null crashes the render.
	out := []TeachingCourse{}
	for rows.Next() {
		var tc TeachingCourse
		if err := rows.Scan(&tc.ID, &tc.TermID, &tc.Code, &tc.AltCodes, &tc.NameTH,
			&tc.NumStudents, &tc.NumStudentsRegular, &tc.NumStudentsSpecial); err != nil {
			return nil, err
		}
		out = append(out, tc)
	}
	return out, rows.Err()
}

// TAAssignment is one section-level slot the TA holds on an approved TA request.
// Surfaced so the TA-facing course page can resolve the assignment_id needed by
// /assignments/:id/worklog without having to peek at the /ta-requests API.
type TAAssignment struct {
	// Workload preserves the lecturer's declared duties and descriptions for this TA.
	Workload *WorkloadInput `json:"workload"`

	ID               uuid.UUID `json:"id"`
	TeachingCourseID uuid.UUID `json:"teaching_course_id"`
	CourseCode       string    `json:"course_code"`
	CourseName       string    `json:"course_name"`
	SectionID        uuid.UUID `json:"section_id"`
	SecNo            string    `json:"sec_no"`
	Track            string    `json:"track"`
	Level            string    `json:"level"`
	// ReimburseScope is copied from the parent ta_request so the TA-facing
	// worklog UI can restrict the activity dropdown to what the lecturer
	// actually requested — "lecture" | "lab" | "both". Only guides UX; the
	// server-side hour caps stay authoritative.
	ReimburseScope string `json:"reimburse_scope"`
	// HasSchedule tells the UI whether the section has any rows in
	// section_schedules yet. Auto-generation reads that table to produce class
	// occurrences, so an empty schedule silently produces zero rows — the UI
	// blocks the button and tells the TA to ask the lecturer to add class
	// times instead of letting them wonder why nothing happened.
	HasSchedule bool `json:"has_schedule"`
	// Weekly hour caps per activity, derived from ta_workload_forms so the
	// TA-worklog modal can preflight-limit hour entry and the server can
	// reject overages before they hit the approver's queue. Mapping:
	//   undergrad: attendance_hrs → lecture, lab_hrs → lab,
	//              check_work_hrs → review, ug_other_hrs → other
	//   grad:      help_teach_hrs → shared cap for lecture+lab combined,
	//              grade_hrs      → review,
	//              other_hrs+prep_hrs → other (billable prep collapses in)
	// WeeklyCapsSet=false means the lecturer hasn't filled the workload form
	// yet — treat all zeros as "no cap known" and skip enforcement.
	WeeklyCapLecture       float64 `json:"weekly_cap_lecture"`
	WeeklyCapLab           float64 `json:"weekly_cap_lab"`
	WeeklyCapReview        float64 `json:"weekly_cap_review"`
	WeeklyCapOther         float64 `json:"weekly_cap_other"`
	WeeklyCapPrep          float64 `json:"weekly_cap_prep"`
	WeeklyLectureLabShared bool    `json:"weekly_lecture_lab_shared"`
	WeeklyCapsSet          bool    `json:"weekly_caps_set"`
	// TermHourCeiling caps the TOTAL hours loggable for this assignment across
	// the whole term = (sum of declared weekly workload hours) × weeks-in-term.
	// Zero when no workload form is filed (no ceiling enforced).
	TermHourCeiling float64 `json:"term_hour_ceiling"`
	// State is 'active' or 'trimmed'. Dropped rows never reach the TA — they
	// are no longer assisting that section at all — so this is the only place
	// they learn that SOME sessions of a section they DO hold are unavailable
	// because their own class runs at the same time. Without it the work-log
	// screen would simply refuse those entries with no explanation of why.
	State       string  `json:"state"`
	StateReason *string `json:"state_reason,omitempty"`

	// Work-log tallies for THIS assignment. Every action on the worklog screen —
	// add, auto-generate, submit — is scoped to one assignment, so a TA holding
	// several sections of one course has several separate piles of work. These
	// let the UI show each pile's state side by side instead of one at a time
	// behind a dropdown, which is how a section got forgotten unsent.
	//
	// UnsentCount is draft + rejected: exactly what pressing "ส่งอนุมัติ" would
	// send (see WorkLogService.Submit), so the number on the button and the number
	// it acts on cannot disagree.
	UnsentCount int `json:"unsent_count"`
	// SubmittableCount is the part of UnsentCount that pressing the button would
	// actually send — rows whose month is still open (future days included:
	// advance submission is allowed). The difference is stranded: the TA missed
	// the deadline and only staff can move those now. Counted with the same
	// predicate Submit sends by (submittableRowSQL), so the button can never
	// offer to send something the server will refuse.
	SubmittableCount int `json:"submittable_count"`
	// StrandedCount is the forfeited part of UnsentCount: rows whose period has
	// closed. Sent explicitly so the screen does not have to infer it from
	// unsent − submittable.
	StrandedCount int `json:"stranded_count"`
	// MonthsInReview lists the "YYYY-MM" months of this assignment that have
	// entered review — anything submitted or approved. Upsert refuses a NEW row
	// in exactly these, so the screen hides its "+ เพิ่ม" affordance there rather
	// than offering a button the server will reject. Server-derived on purpose: a
	// second copy of the rule in the client is a copy that drifts.
	MonthsInReview []string `json:"months_in_review"`
	// LastSentByMonth ("YYYY-MM" → "YYYY-MM-DD") is the latest submitted or
	// approved day of each month in review, and MakeupDates the section's
	// non-waived makeup days. Together they are Upsert's new-row rule for a
	// month in review: a later day, or a makeup day, may still be added
	// (UAT DEF-004). Server-derived for the same reason as MonthsInReview.
	LastSentByMonth map[string]string `json:"last_sent_by_month"`
	MakeupDates     []string          `json:"makeup_dates"`
	SubmittedCount  int               `json:"submitted_count"`
	ApprovedCount   int               `json:"approved_count"`
	// HoursLogged counts everything not rejected, matching the term-ceiling
	// arithmetic the worklog screen already shows.
	HoursLogged float64 `json:"hours_logged"`
	// HoursByActivity breaks HoursLogged down by activity (lecture/lab/review/
	// makeup/other), same status filter — so the worklog screen's progress bar
	// can be split into coloured segments instead of one solid fill that only
	// says "how much", never "of what". Zero-valued entries are included (not
	// omitted) so a caller can safely index it without a nil check.
	HoursByActivity map[string]float64 `json:"hours_by_activity"`
}

// ListAssignmentsForTA returns every approved TA-request assignment belonging to
// the given TA, optionally narrowed to a single teaching course. One TA can hold
// multiple assignments on the same course (one per section).
func (s *TeachingService) ListAssignmentsForTA(ctx context.Context, taID uuid.UUID, tcID *uuid.UUID) ([]TAAssignment, error) {
	q := `SELECT a.id, tc.id, tc.code, tc.name_th,
	             sec.id, sec.sec_no, sec.track, a.level::text, r.reimburse_scope::text,
	             EXISTS (SELECT 1 FROM section_schedules ss WHERE ss.section_id = sec.id),
	             CASE WHEN a.level::text = 'undergrad' THEN COALESCE(wf.attendance_hrs, 0)
	                  ELSE COALESCE(wf.help_teach_hrs, 0) END,
	             CASE WHEN a.level::text = 'undergrad' THEN COALESCE(wf.lab_hrs, 0)
	                  ELSE COALESCE(wf.help_teach_hrs, 0) END,
	             CASE WHEN a.level::text = 'undergrad' THEN COALESCE(wf.check_work_hrs, 0)
	                  ELSE COALESCE(wf.grade_hrs, 0) END,
	             CASE WHEN a.level::text = 'undergrad' THEN COALESCE(wf.ug_other_hrs, 0) + COALESCE(wf.lab_other_hrs, 0)
	                  ELSE COALESCE(wf.other_hrs, 0) END,
	             CASE WHEN a.level::text = 'undergrad' THEN 0 ELSE COALESCE(wf.prep_hrs, 0) END,
	             (a.level::text != 'undergrad'),
	             (wf.id IS NOT NULL),
	             a.state::text, a.state_reason,
	             (SELECT COUNT(*) FROM work_logs wl
	               WHERE wl.assignment_id = a.id AND wl.status IN ('draft','rejected')),
	             (SELECT COUNT(*) FROM work_logs wl
	               WHERE wl.assignment_id = a.id AND wl.status IN ('draft','rejected')
	                 AND ` + submittableRowSQL("wl") + `),
	             (SELECT COUNT(*) FROM work_logs wl
	               WHERE wl.assignment_id = a.id AND wl.status IN ('draft','rejected')
	                 AND ` + unsubmittableMonthSQL("wl") + `),
	             COALESCE((SELECT ARRAY_AGG(DISTINCT to_char(wl.work_date,'YYYY-MM'))
	               FROM work_logs wl
	               WHERE wl.assignment_id = a.id
	                 AND wl.status IN ('submitted','approved')), '{}'),
	             (SELECT COUNT(*) FROM work_logs wl
	               WHERE wl.assignment_id = a.id AND wl.status = 'submitted'),
	             (SELECT COUNT(*) FROM work_logs wl
	               WHERE wl.assignment_id = a.id AND wl.status = 'approved'),
	             (SELECT COALESCE(SUM(wl.hours), 0) FROM work_logs wl
	               WHERE wl.assignment_id = a.id AND wl.status <> 'rejected'),
	             hb.lec, hb.lab, hb.rev, hb.mk, hb.oth, hb.prep,
	             COALESCE((SELECT jsonb_object_agg(m, d) FROM (
	                 SELECT to_char(wl.work_date,'YYYY-MM') AS m, to_char(MAX(wl.work_date),'YYYY-MM-DD') AS d
	                 FROM work_logs wl
	                 WHERE wl.assignment_id = a.id AND wl.status IN ('submitted','approved')
	                 GROUP BY 1) x), '{}'::jsonb),
	             COALESCE((SELECT ARRAY_AGG(DISTINCT to_char(ms.makeup_date,'YYYY-MM-DD'))
	               FROM makeup_schedules ms
	               WHERE ms.section_id = sec.id AND NOT COALESCE(ms.waived, FALSE)), '{}'),
	             to_jsonb(wf)
	      FROM ta_request_assignments a
	      JOIN sections sec ON sec.id = a.section_id
	      JOIN teaching_courses tc ON tc.id = sec.teaching_course_id
	      JOIN ta_requests r ON r.id = a.request_id
	      LEFT JOIN ta_workload_forms wf ON wf.assignment_id = a.id
	      -- One pass over this assignment's rows for all five activity totals,
	      -- instead of five separate correlated subqueries each re-scanning
	      -- work_logs from scratch.
	      LEFT JOIN LATERAL (
	          SELECT
	              COALESCE(SUM(hours) FILTER (WHERE activity = 'lecture'), 0) AS lec,
	              COALESCE(SUM(hours) FILTER (WHERE activity = 'lab'),     0) AS lab,
	              COALESCE(SUM(hours) FILTER (WHERE activity = 'review'),  0) AS rev,
	              COALESCE(SUM(hours) FILTER (WHERE activity = 'makeup'),  0) AS mk,
	              COALESCE(SUM(hours) FILTER (WHERE activity = 'other'),   0) AS oth,
              COALESCE(SUM(hours) FILTER (WHERE activity = 'prep'), 0) AS prep
	          FROM work_logs wl WHERE wl.assignment_id = a.id AND wl.status <> 'rejected'
	      ) hb ON TRUE
	      -- 'dropped' means every session of that section clashed with the TA's
	      -- own timetable, so they are not assisting it at all. Showing it here
	      -- would offer a work-log target that can never accept an entry.
	      WHERE a.ta_id = $1 AND r.status = 'approved' AND a.state <> 'dropped'`
	args := []any{taID}
	if tcID != nil {
		q += " AND tc.id = $2"
		args = append(args, *tcID)
	}
	q += " ORDER BY tc.code, sec.sec_no"
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TAAssignment{}
	for rows.Next() {
		var a TAAssignment
		var hLec, hLab, hRev, hMk, hOth, hPrep float64
		if err := rows.Scan(&a.ID, &a.TeachingCourseID, &a.CourseCode, &a.CourseName,
			&a.SectionID, &a.SecNo, &a.Track, &a.Level, &a.ReimburseScope, &a.HasSchedule,
			&a.WeeklyCapLecture, &a.WeeklyCapLab, &a.WeeklyCapReview, &a.WeeklyCapOther, &a.WeeklyCapPrep,
			&a.WeeklyLectureLabShared, &a.WeeklyCapsSet, &a.State, &a.StateReason,
			&a.UnsentCount, &a.SubmittableCount, &a.StrandedCount, &a.MonthsInReview, &a.SubmittedCount, &a.ApprovedCount, &a.HoursLogged,
			&hLec, &hLab, &hRev, &hMk, &hOth, &hPrep, &a.LastSentByMonth, &a.MakeupDates, &a.Workload); err != nil {
			return nil, err
		}
		a.HoursByActivity = map[string]float64{
			"lecture": hLec, "lab": hLab, "review": hRev, "makeup": hMk, "other": hOth, "prep": hPrep,
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Term-hour ceiling per row = weekly workload total × weeks-in-term. For
	// grad, help_teach is a shared lecture+lab figure so it must not be counted
	// twice. Term months are cached per course.
	weeksCache := map[uuid.UUID]float64{}
	for i := range out {
		a := &out[i]
		if !a.WeeklyCapsSet {
			continue
		}
		weeklyTotal := a.WeeklyCapReview + a.WeeklyCapOther + a.WeeklyCapPrep
		if a.WeeklyLectureLabShared {
			weeklyTotal += a.WeeklyCapLecture // help covers lecture+lab once
		} else {
			weeklyTotal += a.WeeklyCapLecture + a.WeeklyCapLab
		}
		weeks, ok := weeksCache[a.TeachingCourseID]
		if !ok {
			// Same helper the ENFORCEMENT uses. These were two copies of
			// `months × 4`, so the number shown to the TA and the number the
			// server refuses at could drift apart without anyone noticing.
			weeks = WeeksInTerm(ctx, s.pool, a.TeachingCourseID)
			weeksCache[a.TeachingCourseID] = weeks
		}
		a.TermHourCeiling = weeklyTotal * weeks
	}
	return out, nil
}

// SetTermBudgetCap sets or clears the เพดานงบรายวิชา every course of the term
// shares (migration 0144). nil = ไม่กำหนด (formula only). It moves the budget
// of many courses at once, so each course goes through the same
// guardBudgetChange a headcount edit does: a course with a month already
// exported refuses the whole change (that payout file was priced on the old
// figure), and courses whose approved TAs or hours stand on the old figure
// are listed in a preview that is saved only with confirm.
func (s *TeachingService) SetTermBudgetCap(ctx context.Context, actor, termID uuid.UUID, budgetCap *float64, confirm bool) error {
	if priv, err := isPrivileged(ctx, s.pool, actor); err != nil {
		return err
	} else if !priv {
		return Forbidden("เพดานงบรายวิชาต้องให้เจ้าหน้าที่กำหนด")
	}
	if budgetCap != nil {
		if *budgetCap < 0 || math.IsNaN(*budgetCap) || math.IsInf(*budgetCap, 0) {
			return Invalid("เพดานงบต้องเป็นจำนวนเงินตั้งแต่ 0 บาทขึ้นไป")
		}
		if *budgetCap > 10_000_000 {
			return Invalid("เพดานงบสูงเกินไป กรุณาตรวจสอบจำนวนเงินอีกครั้ง")
		}
		v := math.Round(*budgetCap*100) / 100
		budgetCap = &v
	}
	return writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "academic_term.budget_cap", Entity: "term", EntityID: termID.String()},
		"academic_terms", termID,
		func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT id, code FROM teaching_courses WHERE term_id = $1 ORDER BY code`, termID)
			if err != nil {
				return err
			}
			type course struct {
				id     uuid.UUID
				code   string
				before float64
			}
			var courses []course
			for rows.Next() {
				var c course
				if err := rows.Scan(&c.id, &c.code); err != nil {
					rows.Close()
					return err
				}
				courses = append(courses, c)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for i := range courses {
				if courses[i].before, err = courseFormulaBudget(ctx, tx, courses[i].id); err != nil {
					return err
				}
			}
			tag, err := tx.Exec(ctx, `UPDATE academic_terms SET course_budget_cap_baht = $2 WHERE id = $1`, termID, budgetCap)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
			var needConfirm []string
			for _, c := range courses {
				err := guardBudgetChange(ctx, tx, c.id, c.before, confirm)
				if err == nil {
					continue
				}
				var ue *UserError
				if errors.As(err, &ue) && strings.HasPrefix(ue.Msg, BudgetConfirmPrefix) {
					needConfirm = append(needConfirm, c.code)
					continue
				}
				if errors.As(err, &ue) {
					return Conflict(c.code + ": " + ue.Msg)
				}
				return err
			}
			if len(needConfirm) > 0 {
				return Conflict(fmt.Sprintf(
					"%s เพดานใหม่จะเปลี่ยนงบของ %d วิชาที่มี TA หรือชั่วโมงที่อนุมัติแล้ว (%s) ซึ่งอนุมัติไว้ตามงบเดิม การแก้ไขนี้จะบันทึกเมื่อยืนยันเท่านั้น",
					BudgetConfirmPrefix, len(needConfirm), strings.Join(needConfirm, ", ")))
			}
			return nil
		})
}

// SetNumStudents updates aggregate + per-track counts. Callers may pass -1 for
// a field they don't want to change (current value is kept). confirm
// acknowledges a budget change on a course with approved TAs or hours — see
// guardBudgetChange; without it such a change is refused with a preview.
func (s *TeachingService) SetNumStudents(ctx context.Context, actor, id uuid.UUID, total, regular, special int, confirm bool) error {
	return s.setNumStudents(ctx, actor, id, total, regular, special, confirm, nil)
}

// setNumStudents is SetNumStudents with the registrar's per-section enrolment
// when the caller has it (the REG fetch); see syncSectionCounts.
func (s *TeachingService) setNumStudents(ctx context.Context, actor, id uuid.UUID, total, regular, special int, confirm bool, secCounts []SectionCount) error {
	// Staff-only, like the per-section headcount it aggregates: these numbers
	// come off the registrar file and drive the budget and the TA hour ceiling.
	priv, err := courseAccess(ctx, s.pool, actor, id)
	if err != nil {
		return err
	}
	if !priv {
		return Forbidden("จำนวนนักศึกษาต้องให้เจ้าหน้าที่กรอก ข้อมูลมาจากไฟล์ทะเบียน")
	}
	// Headcount IS the budget ceiling (students × credits × rate). Changing it
	// after a payout file was issued re-priced the settlement of months already
	// on paper — ฿18,000 became ฿180,000 on an exported course — so an exported
	// course keeps the figure it was exported with until an admin unlocks it.
	if err := s.assertNotExported(ctx, nil, id); err != nil {
		return err
	}
	// -1 is the "leave unchanged" sentinel; anything below it is a bad value,
	// not a sentinel. Ceilings are the shared per-course rule
	// (teaching_rules.go), applied below to the merged figures.
	if total < -1 || regular < -1 || special < -1 {
		return Invalid("จำนวนนักศึกษาต้องไม่ติดลบ")
	}
	// Fetch current values so we can preserve untouched fields.
	var curTotal, curRegular, curSpecial int
	if err := s.pool.QueryRow(ctx,
		`SELECT num_students, num_students_regular, num_students_special
		 FROM teaching_courses WHERE id = $1`, id).Scan(&curTotal, &curRegular, &curSpecial); err != nil {
		return err
	}
	// A track sent in the body counts as entered even when it is 0 — that is
	// staff saying "nobody enrolled", not "not filled in yet".
	regularSent, specialSent := regular >= 0, special >= 0
	if regular < 0 {
		regular = curRegular
	}
	if special < 0 {
		special = curSpecial
	}
	// Per-track is source of truth for the aggregate; ignore an explicit total
	// unless neither track was provided.
	if regular != curRegular || special != curSpecial {
		total = regular + special
	} else if total < 0 {
		total = curTotal
	}
	for _, n := range []int{regular, special, total} {
		if err := validateCourseStudents(n); err != nil {
			return err
		}
	}
	// Student counts drive the workload formula, so a change here moves money.
	// The hand-built After is dropped in favour of the column diff, which also
	// carries what the counts WERE.
	return writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "teaching_course.num_students",
			Entity: "teaching_course", EntityID: id.String()},
		"teaching_courses", id,
		func(tx pgx.Tx) error {
			before, err := courseFormulaBudget(ctx, tx, id)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE teaching_courses
				SET num_students = $1,
				    num_students_regular = $2,
				    num_students_special = $3,
				    num_students_regular_entered = num_students_regular_entered OR $5,
				    num_students_special_entered = num_students_special_entered OR $6,
				    updated_at = NOW()
				WHERE id = $4`, total, regular, special, id, regularSent, specialSent); err != nil {
				return err
			}
			if err := syncSectionCounts(ctx, tx, id, regular, special, secCounts); err != nil {
				return err
			}
			return guardBudgetChange(ctx, tx, id, before, confirm)
		})
}

// ReplaceLecturers sets the course's full lecturer list, replacing whatever
// was there before (never "add one" / "remove one" — a partial edit can't
// carry a complete before/after in the audit row, and could silently leave the
// primary flag on nobody). Staff/admin only, unconditionally: lecturers are
// attributed at import or at course-open time (see Create and CommitImport)
// with no edit path afterwards, which was a dead end whenever an import left a
// course unmatched (§3.3), a lecturer left mid-term, or the wrong name got
// picked — the only way out used to be deleting the course, which Delete
// itself refuses once any TA, request or export exists. Added 15/09/2026 for
// TOR §3.2 ข.3.
func (s *TeachingService) ReplaceLecturers(ctx context.Context, actor, tcID uuid.UUID, lecturerIDs []uuid.UUID, primaryID uuid.UUID, reasons ...string) error {
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return err
	}
	if !priv {
		return ErrForbidden
	}
	if len(lecturerIDs) == 0 {
		return Invalid("ต้องระบุอาจารย์ผู้สอนอย่างน้อย 1 คน")
	}
	seen := map[uuid.UUID]bool{}
	primaryInList := false
	for _, id := range lecturerIDs {
		if seen[id] {
			return Invalid("ระบุอาจารย์คนเดียวกันซ้ำ")
		}
		seen[id] = true
		if id == primaryID {
			primaryInList = true
		}
	}
	if !primaryInList {
		return Invalid("อาจารย์ผู้รับผิดชอบหลักต้องอยู่ในรายชื่อที่เลือก")
	}
	// Every id must actually be a lecturer account in good standing — nothing
	// here should let a stray uuid (or a deactivated account) end up attributed
	// to a course.
	if err := assertActiveLecturers(ctx, s.pool, lecturerIDs); err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := assertActiveLecturers(ctx, tx, lecturerIDs); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `SELECT 1 FROM teaching_courses WHERE id = $1 FOR UPDATE`, tcID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}

	before, err := lecturerSnapshot(ctx, tx, tcID)
	if err != nil {
		return err
	}

	reason := ""
	if len(reasons) > 0 {
		reason = strings.TrimSpace(reasons[0])
	}
	var previousPrimary uuid.UUID
	for _, lecturer := range before {
		if lecturer.IsPrimary {
			previousPrimary = lecturer.ID
		}
	}
	if previousPrimary != primaryID && len([]rune(reason)) < 10 {
		return Invalid("กรุณาระบุเหตุผลที่เปลี่ยนอาจารย์ผู้รับผิดชอบหลักอย่างน้อย 10 ตัวอักษร")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM teaching_lecturers WHERE teaching_course_id = $1`, tcID); err != nil {
		return err
	}
	for _, id := range lecturerIDs {
		if _, err := tx.Exec(ctx,
			`INSERT INTO teaching_lecturers (teaching_course_id, lecturer_id, is_primary) VALUES ($1,$2,$3)`,
			tcID, id, id == primaryID); err != nil {
			return err
		}
	}

	after, err := lecturerSnapshot(ctx, tx, tcID)
	if err != nil {
		return err
	}

	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "teaching_course.lecturers.replace",
		Entity: "teaching_course", EntityID: tcID.String(), Before: before, After: after, Note: reason}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	// Notify outside the transaction — best-effort, like every other Send call
	// in this service: a mail failure must not undo a lecturer reassignment
	// that already committed.
	if s.notify != nil {
		var code, name string
		var termID uuid.UUID
		_ = s.pool.QueryRow(ctx, `SELECT code, name_th, term_id FROM teaching_courses WHERE id = $1`, tcID).
			Scan(&code, &name, &termID)
		beforeIDs, afterIDs := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
		for _, l := range before {
			beforeIDs[l.ID] = true
		}
		for _, l := range after {
			afterIDs[l.ID] = true
		}
		link := "/lecturer/courses/" + tcID.String()
		var openNotice []uuid.UUID
		for _, l := range after {
			if beforeIDs[l.ID] {
				continue
			}
			if s.requests != nil && s.requests.PendingOpenNotice(ctx, termID, l.ID) {
				openNotice = append(openNotice, l.ID)
				continue
			}
			s.notify.SendLaidOut(ctx, l.ID, fmt.Sprintf("ท่านได้รับการเพิ่มชื่อเป็นอาจารย์ผู้สอน %s", code),
				fmt.Sprintf("ท่านได้รับการเพิ่มชื่อเป็นอาจารย์ผู้สอนรายวิชา %s %s ในระบบแล้ว", code, name), link, false,
				MailLayout{Guides: lecturerStartGuides})
		}
		if len(openNotice) > 0 {
			if _, err := s.requests.SweepWindowNoticesFor(ctx, openNotice); err != nil {
				log.Printf("teaching: window notice after lecturer bind: %v", err)
			}
		}
		for _, l := range before {
			if !afterIDs[l.ID] {
				s.notify.Send(ctx, l.ID, fmt.Sprintf("ชื่อของท่านถูกนำออกจากอาจารย์ผู้สอน %s", code),
					fmt.Sprintf("ชื่อของท่านได้ถูกนำออกจากรายชื่ออาจารย์ผู้สอนรายวิชา %s %s ในระบบแล้ว", code, name), "/lecturer")
			}
		}
	}
	return nil
}

// lecturerSnapshot reads the current teaching_lecturers roster within tx, for
// the audit before/after and for computing who to notify.
func lecturerSnapshot(ctx context.Context, tx pgx.Tx, tcID uuid.UUID) ([]struct {
	ID        uuid.UUID `json:"id"`
	FirstName string    `json:"first_name"`
	LastName  string    `json:"last_name"`
	IsPrimary bool      `json:"is_primary"`
}, error) {
	rows, err := tx.Query(ctx,
		`SELECT u.id, COALESCE(u.first_name,''), COALESCE(u.last_name,''), tl.is_primary
		   FROM teaching_lecturers tl
		   JOIN users u ON u.id = tl.lecturer_id
		  WHERE tl.teaching_course_id = $1
		  ORDER BY tl.is_primary DESC, u.first_name`, tcID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []struct {
		ID        uuid.UUID `json:"id"`
		FirstName string    `json:"first_name"`
		LastName  string    `json:"last_name"`
		IsPrimary bool      `json:"is_primary"`
	}{}
	for rows.Next() {
		var l struct {
			ID        uuid.UUID `json:"id"`
			FirstName string    `json:"first_name"`
			LastName  string    `json:"last_name"`
			IsPrimary bool      `json:"is_primary"`
		}
		if err := rows.Scan(&l.ID, &l.FirstName, &l.LastName, &l.IsPrimary); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// UpdateSettingsInput overrides the course's own date range, which otherwise
// falls back to the parent academic_term. Course code / name / credits are set
// at import and are not editable at all. Pointer semantics: nil = leave alone;
// an empty string clears the DB column (sets to NULL, i.e. back to the term's
// dates).
type UpdateSettingsInput struct {
	StartsOn *string `json:"starts_on,omitempty"`
	EndsOn   *string `json:"ends_on,omitempty"`
}

func (s *TeachingService) UpdateSettings(ctx context.Context, actor, id uuid.UUID, in UpdateSettingsInput) error {
	// Staff-only. The course date range decides which months a TA may log work
	// into and how the term hour ceiling is scaled, so it is not a per-course
	// preference a lecturer sets — it follows the academic term.
	priv, err := courseAccess(ctx, s.pool, actor, id)
	if err != nil {
		return err
	}
	if !priv {
		return Forbidden("ช่วงวันที่ของรายวิชาต้องให้เจ้าหน้าที่กำหนด อ้างอิงตามภาคการศึกษา")
	}
	// Validate the range the course will END UP with (sent fields over stored
	// ones): a reversed range (start 2030, end 2020) or one outside the term
	// used to save, leaving a course nobody could log work into.
	if in.StartsOn != nil || in.EndsOn != nil {
		var termID uuid.UUID
		var curStart, curEnd *string
		if err := s.pool.QueryRow(ctx,
			`SELECT term_id, TO_CHAR(starts_on,'YYYY-MM-DD'), TO_CHAR(ends_on,'YYYY-MM-DD')
			   FROM teaching_courses WHERE id = $1`, id).Scan(&termID, &curStart, &curEnd); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		st, en := curStart, curEnd
		if in.StartsOn != nil {
			st = in.StartsOn
		}
		if in.EndsOn != nil {
			en = in.EndsOn
		}
		if err := validateCourseDates(ctx, s.pool, termID, st, en); err != nil {
			return err
		}
	}
	sets := []string{}
	args := []any{}
	i := 1
	add := func(col string, v *string) {
		if v == nil {
			return
		}
		sets = append(sets, fmt.Sprintf("%s = $%d::date", col, i))
		if *v == "" {
			args = append(args, nil)
		} else {
			args = append(args, *v)
		}
		i++
	}
	add("starts_on", in.StartsOn)
	add("ends_on", in.EndsOn)
	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at = NOW()")
	args = append(args, id)
	q := fmt.Sprintf("UPDATE teaching_courses SET %s WHERE id = $%d", strings.Join(sets, ", "), i)
	// `in` is the REQUEST, not the row: it carries only the fields the caller
	// chose to send, and would have recorded a confident After even for an
	// update that matched nothing. The column diff is the row itself.
	return writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{
			ActorID: &actor, Action: "teaching_course.update_settings",
			Entity: "teaching_course", EntityID: id.String(),
		},
		"teaching_courses", id,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, q, args...)
			return err
		})
}

// UpdateCourseInfoInput carries the identity fields staff may correct after a
// course is open. Every field is a pointer: nil means "leave alone", so a screen
// that edits one thing does not have to resend the rest and cannot blank a field
// it never showed.
type UpdateCourseInfoInput struct {
	Code       *string `json:"code,omitempty"`
	NameTH     *string `json:"name_th,omitempty"`
	NameEN     *string `json:"name_en,omitempty"`
	Credits    *int    `json:"credits,omitempty"`
	LectureHrs *int    `json:"lecture_hrs,omitempty"`
	LabHrs     *int    `json:"lab_hrs,omitempty"`
	SelfHrs    *int    `json:"self_hrs,omitempty"`
	// Curriculum is a property of the SECTION, not the course, but staff set it
	// once for the whole course when they open one. Sent here it is written to
	// every section, which is what the open dialog promises ("แก้ทีหลังได้ที่
	// หน้าตั้งค่ารายวิชา"); per-section overrides stay available on each section.
	Curriculum *string `json:"curriculum,omitempty"`
	// Level is accepted only to be REFUSED with a reason. Without the field a
	// body {"level":"graduate"} decoded to nothing and answered ok while
	// changing nothing — staff believed the level had moved. See the doc
	// comment on UpdateCourseInfo for why it is not editable.
	Level *string `json:"level,omitempty"`
	// Confirm acknowledges a budget change on a course that already has
	// approved TAs or hours (guardBudgetChange). Ignored when the edit does not
	// move the budget.
	Confirm bool `json:"confirm,omitempty"`
}

// UpdateCourseInfo corrects a course's identity — code, name, credits, hours,
// curriculum — after it has been opened.
//
// The registrar file is the usual source of these, but it arrives with typos and
// with courses missing, and staff have had no way to fix either without deleting
// the course and rebuilding its sections and schedules by hand.
//
// Refused once the course is exported. The code and name are printed on the
// claim documents and the appointment order, so changing them afterwards would
// leave the system describing a course the signed paperwork does not.
//
// Level is deliberately NOT editable here: it decides the pay rate, which
// workload fields apply and which caps are enforced, so moving a course between
// ปริญญาตรี and บัณฑิตศึกษา would silently re-price work already logged under it.
func (s *TeachingService) UpdateCourseInfo(ctx context.Context, actor, id uuid.UUID, in UpdateCourseInfoInput) error {
	err := s.updateCourseInfo(ctx, actor, id, in)
	if err == nil {
		s.rematchTDBM(ctx, id)
	}
	return err
}

func (s *TeachingService) updateCourseInfo(ctx context.Context, actor, id uuid.UUID, in UpdateCourseInfoInput) error {
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return err
	}
	if !priv {
		return Forbidden("ข้อมูลรายวิชาต้องให้เจ้าหน้าที่แก้ไข")
	}
	if in.Level != nil {
		return Invalid("แก้ระดับรายวิชา (ปริญญาตรี/บัณฑิตศึกษา) ที่หน้านี้ไม่ได้ ระดับกำหนดอัตราค่าตอบแทนและเพดานที่ใช้กับงานที่ลงไว้แล้ว หากระดับผิดจริง ให้ลบรายวิชาแล้วเปิดใหม่ (ทำได้เมื่อยังไม่มี TA หรือบันทึกเวลา)")
	}
	if err := s.assertNotExported(ctx, nil, id); err != nil {
		return err
	}

	sets := []string{}
	args := []any{}
	i := 1
	addStr := func(col string, v string) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, i))
		args = append(args, v)
		i++
	}

	if in.Code != nil {
		code := strings.ToUpper(strings.Join(strings.Fields(*in.Code), ""))
		if err := s.validateCourseCode(ctx, code); err != nil {
			return err
		}
		// Unique within the term — the same code opened twice would make every
		// per-course figure ambiguous.
		var termID uuid.UUID
		if err := s.pool.QueryRow(ctx,
			`SELECT term_id FROM teaching_courses WHERE id = $1`, id).Scan(&termID); err != nil {
			return err
		}
		clash, err := codeTakenInTerm(ctx, s.pool, termID, code, id)
		if err != nil {
			return err
		}
		if clash {
			return Conflict(fmt.Sprintf("รหัสวิชา %s มีอยู่แล้วในภาคเรียนนี้", code))
		}
		addStr("code", code)
	}
	if in.NameTH != nil {
		name := strings.TrimSpace(*in.NameTH)
		if name == "" {
			return Invalid("ชื่อวิชาต้องไม่ว่าง")
		}
		addStr("name_th", name)
	}
	if in.NameEN != nil {
		name := strings.TrimSpace(*in.NameEN)
		sets = append(sets, fmt.Sprintf("name_en = $%d", i))
		if name == "" {
			args = append(args, nil)
		} else {
			args = append(args, name)
		}
		i++
	}
	// Numbers are checked as the course will END UP — the sent fields merged
	// over the stored ones — with the same rules every other path uses
	// (teaching_rules.go). Checking only the sent field would let a credits-
	// only edit leave "2 (3-0-6)" behind.
	if in.Credits != nil || in.LectureHrs != nil || in.LabHrs != nil || in.SelfHrs != nil {
		var cur courseNumbers
		if err := s.pool.QueryRow(ctx,
			`SELECT credits, lecture_hrs, lab_hrs, self_hrs FROM teaching_courses WHERE id = $1`, id).
			Scan(&cur.Credits, &cur.LectureHrs, &cur.LabHrs, &cur.SelfHrs); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		for _, f := range []struct {
			col string
			v   *int
			dst *int
		}{
			{"credits", in.Credits, &cur.Credits},
			{"lecture_hrs", in.LectureHrs, &cur.LectureHrs},
			{"lab_hrs", in.LabHrs, &cur.LabHrs},
			{"self_hrs", in.SelfHrs, &cur.SelfHrs},
		} {
			if f.v == nil {
				continue
			}
			*f.dst = *f.v
			sets = append(sets, fmt.Sprintf("%s = $%d", f.col, i))
			args = append(args, *f.v)
			i++
		}
		if err := validateCourseNumbers(cur); err != nil {
			return err
		}
	}
	if in.Curriculum != nil && *in.Curriculum != "" {
		if err := s.validateCurriculum(ctx, *in.Curriculum); err != nil {
			return err
		}
	}
	if len(sets) == 0 && in.Curriculum == nil {
		return nil
	}

	return writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{
			ActorID: &actor, Action: "teaching_course.update_info",
			Entity: "teaching_course", EntityID: id.String(),
		},
		"teaching_courses", id,
		func(tx pgx.Tx) error {
			before, err := courseFormulaBudget(ctx, tx, id)
			if err != nil {
				return err
			}
			if len(sets) > 0 {
				sets = append(sets, "updated_at = NOW()")
				q := fmt.Sprintf("UPDATE teaching_courses SET %s WHERE id = $%d",
					strings.Join(sets, ", "), i)
				if _, err := tx.Exec(ctx, q, append(args, id)...); err != nil {
					return err
				}
				if err := guardBudgetChange(ctx, tx, id, before, in.Confirm); err != nil {
					return err
				}
			}
			if in.Curriculum != nil {
				// "" clears it back to ยังไม่ระบุ, matching the per-section editor.
				var v any
				if *in.Curriculum != "" {
					v = *in.Curriculum
				}
				if _, err := tx.Exec(ctx,
					`UPDATE sections SET curriculum = $2 WHERE teaching_course_id = $1`,
					id, v); err != nil {
					return err
				}
			}
			return nil
		})
}

// ErrCourseLocked is returned when a mutation would change a course whose
// export snapshot has been taken. Frontend surfaces this as a lock icon.
//
// A *UserError so that every handler — not only the section-CRUD ones that
// special-case it — answers 409 with a sentence staff can read. As a plain
// error it reached the makeup endpoints as a bare 500 "ระบบขัดข้อง".
var ErrCourseLocked error = Conflict("รายวิชานี้ถูกล็อกหลังส่งออกเอกสารเบิกจ่ายแล้ว แก้ไขไม่ได้ (ผู้ดูแลระบบปลดล็อกได้)")

// assertNotExported returns ErrCourseLocked if the course has been exported.
// All section CRUD mutations gate on this so the export file stays the source
// of truth after staff has generated it.
//
// On a transaction it also LOCKS the course row, for two reasons. The check is
// then atomic with the edit that follows — an export cannot land between them.
// And it fixes the lock order: every course-level write (UpdateCourseInfo,
// SetNumStudents, Delete …) locks the course and then its sections, while the
// section edits used to lock the section first and reach the course only later
// via recomputeAggregate. Two such transactions on one course could deadlock
// (SQLSTATE 40P01). Taking the course here, before any section is touched,
// makes every path course → section.
func (s *TeachingService) assertNotExported(ctx context.Context, tx pgx.Tx, tcID uuid.UUID) error {
	var exported *time.Time
	q := "SELECT exported_at FROM teaching_courses WHERE id = $1"
	var err error
	if tx != nil {
		err = tx.QueryRow(ctx, q+" FOR UPDATE", tcID).Scan(&exported)
	} else {
		err = s.pool.QueryRow(ctx, q, tcID).Scan(&exported)
	}
	if err != nil {
		return err
	}
	if exported != nil {
		return ErrCourseLocked
	}
	return nil
}

// recomputeAggregate refreshes teaching_courses.num_students{,_regular,_special}
// as the sum of sections.num_students grouped by track. Callers pass their
// enclosing tx so aggregate updates are atomic with the row change.
func (s *TeachingService) recomputeAggregate(ctx context.Context, tx pgx.Tx, tcID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE teaching_courses tc SET
		  num_students_regular = COALESCE((SELECT SUM(num_students) FROM sections WHERE teaching_course_id=tc.id AND track='regular'), 0),
		  num_students_special = COALESCE((SELECT SUM(num_students) FROM sections WHERE teaching_course_id=tc.id AND track='special'), 0),
		  num_students = COALESCE((SELECT SUM(num_students) FROM sections WHERE teaching_course_id=tc.id), 0),
		  updated_at = NOW()
		WHERE tc.id = $1`, tcID)
	return err
}

type AddSectionInput struct {
	SecNo string  `json:"sec_no" validate:"required"`
	Track string  `json:"track" validate:"oneof=regular special"`
	Room  *string `json:"room,omitempty" validate:"omitempty,max=200"`
	// Untagged: validateSectionStudents answers in Thai; a tag would answer first, in English.
	NumStudents int `json:"num_students"`
	// Schedules is checked by validateSectionSchedules (kind/day/time-range/
	// overlap/credit-hour gating) — a dive tag can't express those, so this
	// stays untagged and the dedicated function remains the real check.
	Schedules []SectionSchedule `json:"schedules,omitempty"`
}

// errSectionsAreStaffOnly explains the roster half of the lecturer rules: which
// sections a course has, what they are numbered and how many students sit in
// them all come from the registrar file that staff import. A lecturer editing
// that list would put the system out of step with the registrar, so the whole
// of section add/rename/delete is staff-only.
func errSectionsAreStaffOnly(verb string) error {
	return Forbidden(verb + " section ต้องให้เจ้าหน้าที่ดำเนินการ รายชื่อ section มาจากไฟล์ทะเบียน")
}

// AddSection adds a new section to a course. Staff-only: see
// errSectionsAreStaffOnly. Returns ErrCourseLocked if the course has already
// been exported. Aggregate counts are recomputed on success.
func (s *TeachingService) AddSection(ctx context.Context, actor, tcID uuid.UUID, in AddSectionInput) (uuid.UUID, error) {
	priv, err := courseAccess(ctx, s.pool, actor, tcID)
	if err != nil {
		return uuid.Nil, err
	}
	if !priv {
		return uuid.Nil, errSectionsAreStaffOnly("การเพิ่ม")
	}
	if in.SecNo == "" || (in.Track != "regular" && in.Track != "special") {
		return uuid.Nil, ErrInvalidInput
	}
	if err := validateSectionStudents(in.NumStudents, ""); err != nil {
		return uuid.Nil, err
	}
	lecHrs, labHrs, err := s.creditHrsForCourse(ctx, tcID)
	if err != nil {
		return uuid.Nil, err
	}
	if err := validateSectionSchedules(in.Schedules, lecHrs, labHrs); err != nil {
		return uuid.Nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)
	if err := s.assertNotExported(ctx, tx, tcID); err != nil {
		return uuid.Nil, err
	}
	id := uuid.New()
	if _, err := tx.Exec(ctx,
		`INSERT INTO sections (id, teaching_course_id, sec_no, track, room, num_students)
		 VALUES ($1,$2,$3,$4::section_track,$5,$6)`,
		id, tcID, in.SecNo, in.Track, in.Room, in.NumStudents); err != nil {
		return uuid.Nil, err
	}
	for _, sch := range in.Schedules {
		if _, err := tx.Exec(ctx,
			`INSERT INTO section_schedules (id, section_id, kind, day_of_week, start_time, end_time, room)
			 VALUES ($1,$2,$3,$4,$5::time,$6::time,$7)`,
			uuid.New(), id, sch.Kind, sch.DayOfWeek, sch.StartTime, sch.EndTime, sch.Room); err != nil {
			return uuid.Nil, err
		}
	}
	if err := s.recomputeAggregate(ctx, tx, tcID); err != nil {
		return uuid.Nil, err
	}
	if err := assertCourseTotalStudents(ctx, tx, tcID); err != nil {
		return uuid.Nil, err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "section.add",
		Entity: "teaching_course", EntityID: tcID.String(), After: in}); err != nil {
		return uuid.Nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	// A newly added section (e.g. its sec_no/track now matches what TDBM sent
	// earlier) needs an immediate re-match — see TeachingService.tdbm's doc comment.
	if s.tdbm != nil {
		s.tdbm.ResolveMatchesForTeachingCourse(ctx, tcID)
	}
	return id, nil
}

// ReplaceSectionSchedules atomically clears and rewrites the schedule rows for
// one section. Gated on the course not being exported. Rejects unknown kinds,
// out-of-range days, malformed times, and any pair of blocks that overlap
// within the same day.
//
// Staff and admin may rewrite freely. A lecturer gets one write, and only into
// a section that has no timetable at all — the "WBA" case, where the registrar
// file listed the section but not its meeting times, and the lecturer is the
// only person who knows them. Once written (or if the times came from the file
// to begin with) the timetable is staff's to change: TA requests, workload
// caps and clash detection are all computed off these rows, so a lecturer
// quietly moving a class after TAs were assigned would silently invalidate
// decisions already made. See [[section-schedule-one-shot]].
func (s *TeachingService) ReplaceSectionSchedules(ctx context.Context, actor, tcID, sectionID uuid.UUID, schedules []SectionSchedule) error {
	err := s.replaceSectionSchedules(ctx, actor, tcID, sectionID, schedules)
	if err == nil {
		s.rematchTDBM(ctx, tcID)
	}
	return err
}

func (s *TeachingService) replaceSectionSchedules(ctx context.Context, actor, tcID, sectionID uuid.UUID, schedules []SectionSchedule) error {
	priv, err := courseAccess(ctx, s.pool, actor, tcID)
	if err != nil {
		return err
	}
	if !priv && len(schedules) == 0 {
		// Saving nothing would burn the lecturer's single write on an empty
		// timetable and leave the section still blocking TA requests.
		return Invalid("ต้องระบุคาบเรียนอย่างน้อย 1 คาบ")
	}
	lecHrs, labHrs, err := s.creditHrsForCourse(ctx, tcID)
	if err != nil {
		return err
	}
	if err := validateSectionSchedules(schedules, lecHrs, labHrs); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize with request creation/finalization before taking course locks.
	// Otherwise a request could approve against the old WBA timetable.
	var termID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT term_id FROM teaching_courses WHERE id=$1`, tcID).Scan(&termID); err != nil {
		return err
	}
	if err := lockTermRequests(ctx, tx, termID); err != nil {
		return err
	}
	if err := s.assertNotExported(ctx, tx, tcID); err != nil {
		return err
	}
	// Existence, current row count and the one-shot stamp in one read, inside
	// the transaction — two lecturers hitting save at once must not both see
	// "empty" and both write.
	var (
		existing int
		setAt    *time.Time
	)
	if err := tx.QueryRow(ctx,
		`SELECT (SELECT COUNT(*) FROM section_schedules WHERE section_id = s.id),
		        s.schedule_set_by_lecturer_at
		   FROM sections s
		  WHERE s.id = $1 AND s.teaching_course_id = $2
		  FOR UPDATE OF s`,
		sectionID, tcID).Scan(&existing, &setAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if !priv {
		switch {
		case setAt != nil:
			return Forbidden("คุณกำหนดตารางเวลาของกลุ่มนี้ไปแล้วเมื่อ " + thaiDate(*setAt) +
				" กำหนดได้ครั้งเดียว หากต้องแก้ไขกรุณาแจ้งเจ้าหน้าที่")
		case existing > 0:
			return Forbidden("ตารางเวลาของกลุ่มนี้มาจากไฟล์ที่เจ้าหน้าที่นำเข้า แก้ไขได้เฉพาะเจ้าหน้าที่")
		}
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM section_schedules WHERE section_id=$1`, sectionID); err != nil {
		return err
	}
	for _, sch := range schedules {
		if _, err := tx.Exec(ctx,
			`INSERT INTO section_schedules (id, section_id, kind, day_of_week, start_time, end_time, room)
			 VALUES ($1,$2,$3,$4,$5::time,$6::time,$7)`,
			uuid.New(), sectionID, sch.Kind, sch.DayOfWeek, sch.StartTime, sch.EndTime, sch.Room); err != nil {
			return err
		}
	}
	if err := assertSectionRequestSchedules(ctx, tx, sectionID); err != nil {
		return err
	}
	if !priv {
		// Spend the lecturer's one write. Staff edits deliberately leave the
		// stamp alone: it records who filled the blank, not who last saved.
		if _, err := tx.Exec(ctx,
			`UPDATE sections SET schedule_set_by_lecturer_at = NOW() WHERE id = $1`,
			sectionID); err != nil {
			return err
		}
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "section.schedules.replace",
		Entity: "section", EntityID: sectionID.String(), After: schedules}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE sections SET reg_pending_schedule=false, reg_pending_reason='' WHERE id=$1`, sectionID); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return nil
}

// validateSectionSchedules enforces the same rules the lecturer UI enforces so
// stray API callers can't skip them. Only intra-section overlap is checked —
// cross-section conflicts are the lecturer's judgement call and are surfaced
// later when TAs try to take a request that would collide.
//
// lectureHrs/labHrs are the course's per-term credit hours (teaching_courses);
// they gate which schedule kinds are allowed (see validateScheduleKinds).
// maxSectionSittingMinutes mirrors the undergrad daily hour cap (7 ชม.).
const maxSectionSittingMinutes = 7 * 60

func validateSectionSchedules(schedules []SectionSchedule, lectureHrs, labHrs int) error {
	kinds := make([]string, 0, len(schedules))
	for i, sch := range schedules {
		if sch.Kind != "lecture" && sch.Kind != "lab" {
			return errors.New("ประเภทคาบต้องเป็นบรรยาย (lecture) หรือปฏิบัติการ (lab) เท่านั้น")
		}
		if sch.DayOfWeek < 0 || sch.DayOfWeek > 6 {
			return errors.New("วันในสัปดาห์ต้องเป็น 0–6")
		}
		if !isHHMM(sch.StartTime) || !isHHMM(sch.EndTime) {
			return errors.New("รูปแบบเวลาต้องเป็น HH:MM")
		}
		if sch.StartTime >= sch.EndTime {
			return errors.New("เวลาสิ้นสุดต้องมากกว่าเวลาเริ่ม")
		}
		// One sitting longer than a TA may log in a day can never be staffed:
		// the request rule refuses the section outright, and a lecturer's
		// once-only timetable entry (e.g. อาทิตย์ 06:00–22:00) left the section
		// dead until staff stepped in. Refuse it where it is typed.
		if sm, ok1 := parseHM(sch.StartTime); ok1 {
			if em, ok2 := parseHM(sch.EndTime); ok2 && em-sm > maxSectionSittingMinutes {
				return fmt.Errorf("คาบเรียนหนึ่งคาบยาวได้ไม่เกิน %d ชั่วโมง (%s %s–%s) หากเรียนต่อเนื่องนานกว่านั้น ให้แยกเป็นหลายวัน",
					maxSectionSittingMinutes/60, kindLabelTH(sch.Kind), sch.StartTime, sch.EndTime)
			}
		}
		for j := 0; j < i; j++ {
			other := schedules[j]
			if other.DayOfWeek != sch.DayOfWeek {
				continue
			}
			if sch.StartTime < other.EndTime && other.StartTime < sch.EndTime {
				return errors.New("มีช่วงเวลาที่ทับซ้อนกันภายใน section เดียวกัน")
			}
		}
		kinds = append(kinds, sch.Kind)
	}
	return validateScheduleKinds(kinds, lectureHrs, labHrs)
}

// validateScheduleKinds enforces the two credit-gating rules for the manual
// section-CRUD paths (the Excel import trusts the registrar file and skips it):
//
//  1. A "lecture" block is only allowed when the course carries lecture credit
//     hours (teaching_courses.lecture_hrs > 0); a "lab" block only when
//     lab_hrs > 0. Otherwise the schedule would inflate the review-hours
//     billing cap downstream for hours the course doesn't actually teach.
//  2. Each kind may appear AT MOST ONCE per section — a section can hold one
//     lecture block and one lab block, no more.
//
// lecture_hrs/lab_hrs are INT NOT NULL DEFAULT 0, so a 0 reliably means "this
// course has no such hours" (never "unknown") and it is safe to block that
// kind on 0.
func validateScheduleKinds(kinds []string, lectureHrs, labHrs int) error {
	seen := map[string]bool{}
	for _, k := range kinds {
		switch k {
		case "lecture":
			if lectureHrs <= 0 {
				return errors.New("รายวิชานี้ไม่มีหน่วยชั่วโมงบรรยาย เพิ่มตารางบรรยายไม่ได้")
			}
		case "lab":
			if labHrs <= 0 {
				return errors.New("รายวิชานี้ไม่มีหน่วยชั่วโมงปฏิบัติการ เพิ่มตารางปฏิบัติการไม่ได้")
			}
		}
		if seen[k] {
			return errors.New("มีตารางบรรยาย/ปฏิบัติการซ้ำในกลุ่มเดียวกัน ระบุได้ประเภทละ 1 รายการต่อกลุ่ม")
		}
		seen[k] = true
	}
	return nil
}

// creditHrsForCourse resolves the teaching course's lecture_hrs / lab_hrs (now
// stored per-term on the course itself) so schedule mutations can gate which
// kinds are allowed.
func (s *TeachingService) creditHrsForCourse(ctx context.Context, tcID uuid.UUID) (lectureHrs, labHrs int, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT lecture_hrs, lab_hrs FROM teaching_courses WHERE id = $1`, tcID).Scan(&lectureHrs, &labHrs)
	return
}

// thaiDate renders a timestamp as d/m/พ.ศ. in Bangkok time, for user-facing
// messages. Buddhist era because that is what every other date the lecturer
// sees in this system uses.
func thaiDate(t time.Time) string {
	d := t.In(timeutil.Bangkok)
	return fmt.Sprintf("%d/%d/%d", d.Day(), int(d.Month()), d.Year()+543)
}

// isHHMM accepts either "HH:MM" or "HH:MM:SS" so callers may send whichever the
// picker widget emits. Postgres will parse both when we cast to TIME.
func isHHMM(v string) bool {
	if len(v) != 5 && len(v) != 8 {
		return false
	}
	if v[2] != ':' {
		return false
	}
	for _, r := range v[:2] + v[3:5] {
		if r < '0' || r > '9' {
			return false
		}
	}
	h := (int(v[0]-'0'))*10 + int(v[1]-'0')
	m := (int(v[3]-'0'))*10 + int(v[4]-'0')
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return false
	}
	if len(v) == 8 {
		if v[5] != ':' {
			return false
		}
		for _, r := range v[6:8] {
			if r < '0' || r > '9' {
				return false
			}
		}
		sec := (int(v[6]-'0'))*10 + int(v[7]-'0')
		if sec < 0 || sec > 59 {
			return false
		}
	}
	return true
}

type UpdateSectionInput struct {
	SecNo *string `json:"sec_no,omitempty" validate:"omitempty,max=200"`
	Room  *string `json:"room,omitempty" validate:"omitempty,max=200"`
	// Untagged: validateSectionStudents answers in Thai; a tag would answer first, in English.
	NumStudents *int `json:"num_students,omitempty"`
	// Confirm acknowledges a budget change on a course with approved TAs or
	// hours — see guardBudgetChange.
	Confirm bool `json:"confirm,omitempty"`
	// "" clears back to unknown; otherwise one of the CHECK-listed groups.
	// This is the staff override the import respects (re-import fills only
	// NULLs), so a wrong registrar value can be corrected once and stay put.
	//
	// Deliberately untagged: validator's omitempty does not treat a non-nil
	// pointer-to-"" as empty (only a nil pointer skips the check), so a
	// oneof tag here would reject the "clear back to unknown" sentinel this
	// field relies on. validateCurriculum() in UpdateSection is the database check.
	Curriculum *string `json:"curriculum,omitempty"`
}

// UpdateSection edits sec_no / room / num_students on a single section.
// Track is intentionally not editable — switching regular↔special would
// invalidate any budget/request math already based on the old track.
func (s *TeachingService) UpdateSection(ctx context.Context, actor, tcID, sectionID uuid.UUID, in UpdateSectionInput) error {
	err := s.updateSection(ctx, actor, tcID, sectionID, in)
	if err == nil {
		s.rematchTDBM(ctx, tcID)
	}
	return err
}

func (s *TeachingService) updateSection(ctx context.Context, actor, tcID, sectionID uuid.UUID, in UpdateSectionInput) error {
	priv, err := courseAccess(ctx, s.pool, actor, tcID)
	if err != nil {
		return err
	}
	if !priv {
		return errSectionsAreStaffOnly("การแก้ไข")
	}
	if in.NumStudents != nil {
		if err := validateSectionStudents(*in.NumStudents, ""); err != nil {
			return err
		}
	}
	if in.Curriculum != nil && *in.Curriculum != "" {
		if err := s.validateCurriculum(ctx, *in.Curriculum); err != nil {
			return err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.assertNotExported(ctx, tx, tcID); err != nil {
		return err
	}
	sets := []string{}
	args := []any{}
	i := 1
	if in.SecNo != nil {
		sets = append(sets, fmt.Sprintf("sec_no = $%d", i))
		args = append(args, *in.SecNo)
		i++
	}
	if in.Room != nil {
		sets = append(sets, fmt.Sprintf("room = $%d", i))
		if *in.Room == "" {
			args = append(args, nil)
		} else {
			args = append(args, *in.Room)
		}
		i++
	}
	if in.NumStudents != nil {
		sets = append(sets, fmt.Sprintf("num_students = $%d", i))
		args = append(args, *in.NumStudents)
		i++
	}
	if in.Curriculum != nil {
		sets = append(sets, fmt.Sprintf("curriculum = $%d", i))
		if *in.Curriculum == "" {
			args = append(args, nil)
		} else {
			args = append(args, *in.Curriculum)
		}
		i++
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, sectionID, tcID)
	q := fmt.Sprintf("UPDATE sections SET %s WHERE id=$%d AND teaching_course_id=$%d", strings.Join(sets, ", "), i, i+1)
	// Read on this transaction, immediately before the write. `in` (the request)
	// used to be recorded as the After; it carries only the fields the caller
	// chose to send and says nothing about what they replaced — and a section's
	// num_students feeds the workload formula, so this is a change that moves
	// money.
	secBefore, err := snapshotRow(ctx, tx, "sections", sectionID)
	if err != nil {
		return err
	}
	budgetBefore, err := courseFormulaBudget(ctx, tx, tcID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, q, args...); err != nil {
		return err
	}
	if in.NumStudents != nil {
		if err := s.recomputeAggregate(ctx, tx, tcID); err != nil {
			return err
		}
		if err := assertCourseTotalStudents(ctx, tx, tcID); err != nil {
			return err
		}
		if err := guardBudgetChange(ctx, tx, tcID, budgetBefore, in.Confirm); err != nil {
			return err
		}
	}
	secAfter, err := snapshotRow(ctx, tx, "sections", sectionID)
	if err != nil {
		return err
	}
	secEntry := audit.Entry{ActorID: &actor, Action: "section.update",
		Entity: "section", EntityID: sectionID.String()}
	setAuditDiff(&secEntry, secBefore, secAfter)
	if err := s.aud.LogTx(ctx, tx, secEntry); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return nil
}

// DeleteSection removes a section. Locked after export. Aggregate is
// recomputed. FK violations (e.g. sections still referenced by TA request
// assignments) surface as-is to the caller.
func (s *TeachingService) DeleteSection(ctx context.Context, actor, tcID, sectionID uuid.UUID) error {
	err := s.deleteSection(ctx, actor, tcID, sectionID)
	if err == nil {
		s.rematchTDBM(ctx, tcID)
	}
	return err
}

func (s *TeachingService) deleteSection(ctx context.Context, actor, tcID, sectionID uuid.UUID) error {
	priv, err := courseAccess(ctx, s.pool, actor, tcID)
	if err != nil {
		return err
	}
	if !priv {
		return errSectionsAreStaffOnly("การลบ")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.assertNotExported(ctx, tx, tcID); err != nil {
		return err
	}
	// Captured while it still exists: a deleted section takes its schedule,
	// room and student count with it, and nothing else records them.
	gone, err := snapshotRow(ctx, tx, "sections", sectionID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM sections WHERE id=$1 AND teaching_course_id=$2`, sectionID, tcID); err != nil {
		return err
	}
	if err := s.recomputeAggregate(ctx, tx, tcID); err != nil {
		return err
	}
	delEntry := audit.Entry{ActorID: &actor, Action: "section.delete",
		Entity: "section", EntityID: sectionID.String()}
	setAuditDiff(&delEntry, gone, nil)
	if err := s.aud.LogTx(ctx, tx, delEntry); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return nil
}

// MarkExported is called by ExportService after successfully building the zip.
// Sets the exported_at timestamp which freezes section edits.
func (s *TeachingService) MarkExported(ctx context.Context, tcID uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE teaching_courses SET exported_at = NOW() WHERE id = $1 AND exported_at IS NULL`, tcID)
	return err
}

// Unexport is the admin "ปลดล็อก" (POST /exports/course/:id/unlock). It
// used to clear only teaching_courses.exported_at: every exported month stayed
// exported and write-locked, so nothing became editable, and the dashboards
// that read the course flag said "not exported" while every screen reading the
// months said "exported".
//
// It now reopens the course's exported months (not finance_sent) the same way
// a staff send-back reopens one month (ReopenCourseExports →
// reopenCellForCorrection): rows back to the TA as rejected with the reason,
// months back to pending, the lecturer approves again, and the next export is
// a corrected version. Admin-only (enforced at the route).
func (s *TeachingService) Unexport(ctx context.Context, actor, tcID uuid.UUID, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "ผู้ดูแลระบบปลดล็อกเอกสารเบิกจ่ายของรายวิชาเพื่อให้แก้ไข"
	}
	periods := &SubmissionPeriodService{pool: s.pool, aud: s.aud, notify: s.notify}
	name := periods.userDisplayName(ctx, actor)
	var cells []reopenedCell
	// The before-image carries the exported_at that is being cleared — which
	// is the whole fact being reversed, and the only record that the course was
	// ever locked.
	if err := writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "course.unexport", Entity: "teaching_course",
			EntityID: tcID.String(), Note: reason},
		"teaching_courses", tcID,
		func(tx pgx.Tx) error {
			var flagged bool
			if err := tx.QueryRow(ctx,
				`SELECT exported_at IS NOT NULL FROM teaching_courses WHERE id = $1`, tcID).Scan(&flagged); err != nil {
				return err
			}
			var err error
			if cells, err = ReopenCourseExports(ctx, tx, actor, name, tcID, reason); err != nil {
				return err
			}
			if !flagged && len(cells) == 0 {
				return Invalid("รายวิชานี้ไม่มีเดือนที่ส่งออกแล้ว จึงไม่มีอะไรให้ปลดล็อก (เดือนที่ส่งการเงินแล้วปลดล็อกด้วยวิธีนี้ไม่ได้)")
			}
			// Which months moved is the part of this act the course row cannot
			// show, and the record anyone reconciling a re-issued document needs.
			return s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "submission_period.unlocked",
				Entity: "teaching_course", EntityID: tcID.String(), Note: reason,
				After: map[string]any{"reopened": cells}})
		}); err != nil {
		return err
	}
	periods.NotifyCourseReopened(ctx, actor, tcID, cells, reason)
	return nil
}

// kindLabelTH names a class period the way the UI does, so a refusal the
// lecturer reads matches the chip they clicked.
func kindLabelTH(kind string) string {
	switch kind {
	case "lecture":
		return "บรรยาย"
	case "lab":
		return "ปฏิบัติการ"
	}
	return kind
}

// AddMakeup — makeup schedule
func (s *TeachingService) AddMakeup(ctx context.Context, actor, sectionID uuid.UUID, m MakeupSchedule) error {
	if err := s.validateMakeup(ctx, actor, sectionID, m); err != nil {
		return err
	}
	return s.insertMakeup(ctx, actor, sectionID, m)
}

// ReplaceMakeup moves an existing makeup to new values. The screen used to do
// this as DELETE then POST from the browser: when the new date was refused (out
// of the course window, a holiday, a closed month) the old makeup AND the TA's
// draft hours on it were already gone, with nothing in their place. Now every
// check on the new values runs first; only then is the old row removed
// (DeleteMakeup's own guards and TA notices) and the new one written.
func (s *TeachingService) ReplaceMakeup(ctx context.Context, actor, sectionID, makeupID uuid.UUID, m MakeupSchedule) error {
	var origDate string
	var kind string
	if err := s.pool.QueryRow(ctx,
		`SELECT to_char(original_date, 'YYYY-MM-DD'), kind FROM makeup_schedules WHERE id = $1 AND section_id = $2`,
		makeupID, sectionID).Scan(&origDate, &kind); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	// The identity of the cancelled period cannot change through an edit.
	m.OriginalDate, m.Kind = origDate, kind
	if err := s.validateMakeup(ctx, actor, sectionID, m); err != nil {
		return err
	}
	if err := s.DeleteMakeup(ctx, actor, sectionID, makeupID); err != nil {
		return err
	}
	return s.insertMakeup(ctx, actor, sectionID, m)
}

// validateMakeup is every check AddMakeup makes before writing — ownership,
// dates in the course window, export and period locks, the period existing,
// the class not already taught, times, and nested holidays.
func (s *TeachingService) validateMakeup(ctx context.Context, actor, sectionID uuid.UUID, m MakeupSchedule) error {
	// sectionID carries no course id — resolve the parent course so we can
	// enforce ownership and the export lock the section-CRUD paths already use.
	var tcID uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT teaching_course_id FROM sections WHERE id=$1`, sectionID).Scan(&tcID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := assertCourseManager(ctx, s.pool, actor, tcID); err != nil {
		return err
	}
	origDay, err := time.Parse("2006-01-02", m.OriginalDate)
	if err != nil {
		return Invalid("รูปแบบวันที่ไม่ถูกต้อง")
	}
	if _, err := timeutil.ParseDate(m.MakeupDate); err != nil {
		return Invalid("รูปแบบวันที่ไม่ถูกต้อง")
	}
	// Both days inside the course window. assertMonthOpenForCourse below
	// treats "no submission period for that month" as open, so a makeup on
	// 2045-12-31 used to pass — and the TA could then never log it, because the
	// worklog refuses any date outside the term.
	if err := assertDateInCourseWindow(ctx, s.pool, tcID, m.OriginalDate, "วันที่งดสอน"); err != nil {
		return err
	}
	if err := assertDateInCourseWindow(ctx, s.pool, tcID, m.MakeupDate, "วันสอนชดเชย"); err != nil {
		return err
	}
	// The export lock is per MONTH, not per course. The old course-wide
	// assertNotExported meant that exporting ธันวาคม froze makeups for
	// มกราคม–มีนาคม too (and surfaced as a bare 500), even though those months
	// were nowhere near a payout file. Only the two months this makeup touches
	// matter: the cancelled day's and the replacement day's.
	for _, d := range []string{m.OriginalDate, m.MakeupDate} {
		if err := assertMonthNotExportedForCourse(ctx, s.pool, tcID, d); err != nil {
			return err
		}
	}
	// Makeups are the course's call only — lecturer, staff/admin, or TDBM
	// (faculty decision 27/09/2026; assertCourseManager above refuses TAs). A
	// TA who could file one could declare any ordinary teaching day
	// "cancelled", file a makeup on a Saturday and bill both sittings.
	// The period being replaced has to exist. Without this check a typo in `kind`
	// would file a makeup that no reader can ever match — the period would stay
	// "ยังไม่ได้กำหนดวันชดเชย" while the constraint refused a second attempt, which
	// is the dead end the old day-level model produced.
	if m.Kind != "lecture" && m.Kind != "lab" {
		return Invalid("ชนิดคาบต้องเป็น lecture หรือ lab")
	}
	var periodExists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM section_schedules
		   WHERE section_id = $1 AND kind = $2 AND day_of_week = $3)`,
		sectionID, m.Kind, int(origDay.Weekday())).Scan(&periodExists); err != nil {
		return err
	}
	if !periodExists {
		return Invalid("กลุ่มนี้ไม่มีคาบชนิดดังกล่าวในวันที่เลือก")
	}
	// A makeup REPLACES the original sitting. If a TA already sent or had
	// approved hours for that very sitting, the class evidently ran, and a
	// makeup on top of it would pay the same period twice — the worklog gate
	// only refuses the original date AFTER a makeup exists, so the order
	// "log the class, then file a makeup for it" slipped through.
	var taughtRows int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		  FROM work_logs wl
		  JOIN ta_request_assignments a ON a.id = wl.assignment_id
		 WHERE a.section_id = $1 AND wl.work_date = $2::date AND wl.activity = $3
		   AND wl.status IN ('submitted','approved')`,
		sectionID, m.OriginalDate, m.Kind).Scan(&taughtRows); err != nil {
		return err
	}
	if taughtRows > 0 {
		return Invalid(fmt.Sprintf(
			"คาบ%sของวันที่ %s มีการลงเวลาปฏิบัติงานที่ส่งหรืออนุมัติแล้ว %d รายการ แสดงว่ามีการสอนตามปกติ จึงกำหนดวันชดเชยไม่ได้ หากคาบนี้ถูกยกเลิกจริง ให้อาจารย์ตีกลับรายการของวันนั้นก่อน",
			kindLabelTH(m.Kind), thaiLongDateISO(m.OriginalDate), taughtRows))
	}
	// A makeup whose month's submission period is already closed cannot
	// produce payable work: the TA's work-log write for that month is frozen,
	// so the class would be filed and then be unloggable. This used to compare
	// the makeup date's (year, month) against today's regardless of what staff
	// actually configured for that month — which meant a period staff had
	// deliberately extended past the calendar month-end (the "ระยะเวลาเบิกจ่าย
	// รายเดือน" screen lets them set due_date independent of the month) still
	// got refused here. Deferring to the real submission_periods row keeps this
	// in sync with resolvePeriodState/assertWorklogWritable, the same check a
	// worklog write in that month is actually held to.
	if err := assertMonthOpenForCourse(ctx, s.pool, tcID, m.MakeupDate); err != nil {
		return err
	}
	if m.StartTime != nil && m.EndTime != nil {
		st, ok1 := parseHM(*m.StartTime)
		et, ok2 := parseHM(*m.EndTime)
		if !ok1 || !ok2 {
			return Invalid("รูปแบบเวลาต้องเป็น HH:MM")
		}
		if st >= et {
			return Invalid("เวลาสิ้นสุดต้องมากกว่าเวลาเริ่ม")
		}
	}
	// Nested holiday check: a makeup landing on another closure would just push
	// the problem to a different day. Reject at creation time so the lecturer
	// picks a workable slot up front.
	//
	// Partial-day holidays make this an OVERLAP test, not a date test — and that
	// is the case this feature exists for. A faculty ceremony 08:00–12:00 leaves
	// the afternoon of that same day free, and rescheduling the cancelled morning
	// lecture into it is the obvious move; the old date-level check refused it.
	// A makeup with no times given is treated as occupying the whole day, so any
	// closure on that date still blocks it.
	var nestedHoliday, nestedWindow string
	err = s.pool.QueryRow(ctx, `
		SELECT name_th,
		       CASE WHEN start_time IS NULL THEN 'ทั้งวัน'
		            ELSE TO_CHAR(start_time,'HH24:MI') || '–' || TO_CHAR(end_time,'HH24:MI') END
		  FROM public_holidays
		 WHERE holiday_date = $1::date
		   AND (start_time IS NULL
		        OR $2::time IS NULL OR $3::time IS NULL
		        OR (start_time < $3::time AND end_time > $2::time))
		 LIMIT 1`,
		m.MakeupDate, m.StartTime, m.EndTime).Scan(&nestedHoliday, &nestedWindow)
	if err == nil {
		return Invalid(fmt.Sprintf("วันชดเชย %s ตรงกับวันหยุด (%s · %s) กรุณาเลือกวันหรือช่วงเวลาอื่น",
			thaiLongDateISO(m.MakeupDate), nestedHoliday, nestedWindow))
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

// insertMakeup writes a makeup that validateMakeup has already passed.
func (s *TeachingService) insertMakeup(ctx context.Context, actor, sectionID uuid.UUID, m MakeupSchedule) error {
	return writeAudited(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "makeup.add", Entity: "section", EntityID: sectionID.String(), After: m},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO makeup_schedules (id, section_id, original_date, makeup_date, start_time, end_time, note, kind)
				 VALUES ($1,$2,$3::date,$4::date,$5,$6,$7,$8)`,
				uuid.New(), sectionID, m.OriginalDate, m.MakeupDate, m.StartTime, m.EndTime, m.Note, m.Kind)
			if err != nil && !isUniqueViolation(err) {
				return err
			}
			if err != nil {
				// UNIQUE (section_id, original_date, kind) violation — this PERIOD already
				// has a filed makeup. Names the period, because the other period of the
				// same day is a separate row the lecturer may still need to file.
				return Invalid(fmt.Sprintf("คาบ%sของวันที่ %s มีวันชดเชยอยู่แล้ว กรุณาลบวันเดิมก่อนแล้วเพิ่มใหม่",
					kindLabelTH(m.Kind), thaiLongDateISO(m.OriginalDate)))
			}
			// Unsent drafts for the cancelled sitting (the generator fills every
			// scheduled day) would otherwise ride along into the next submit and
			// bill the original day next to its replacement. Mirror of DeleteMakeup,
			// which clears drafts on a makeup date that goes away.
			_, err = tx.Exec(ctx, `
				DELETE FROM work_logs wl
				 USING ta_request_assignments a
				 WHERE a.id = wl.assignment_id
				   AND a.section_id = $1 AND wl.work_date = $2::date
				   AND wl.activity = $3 AND wl.status = 'draft'`,
				sectionID, m.OriginalDate, m.Kind)
			return err
		})
}

// DeleteMakeup removes a filed makeup. Guards against silently invalidating
// worklog rows that a TA has already submitted or an approver has cleared —
// those need explicit rejection first. Draft rows on the vanishing makeup date
// are removed in the same transaction and the owning TA is notified.
func (s *TeachingService) DeleteMakeup(ctx context.Context, actor, sectionID, makeupID uuid.UUID) error {
	// Resolve makeup + parent course; the section id is trusted from the URL,
	// but we double-check the row belongs to it so a lecturer can't delete a
	// makeup on another section by URL manipulation.
	var tcID uuid.UUID
	var makeupDate *time.Time
	var originalDate time.Time
	if err := s.pool.QueryRow(ctx, `
		SELECT sec.teaching_course_id, m.makeup_date, m.original_date
		FROM makeup_schedules m
		JOIN sections sec ON sec.id = m.section_id
		WHERE m.id = $1 AND m.section_id = $2`, makeupID, sectionID).Scan(&tcID, &makeupDate, &originalDate); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := assertCourseManager(ctx, s.pool, actor, tcID); err != nil {
		return err
	}
	// Month-level lock, same as AddMakeup: the months of both days.
	lockDates := []string{originalDate.Format("2006-01-02")}
	if makeupDate != nil {
		lockDates = append(lockDates, makeupDate.Format("2006-01-02"))
	}
	for _, d := range lockDates {
		if err := assertMonthNotExportedForCourse(ctx, s.pool, tcID, d); err != nil {
			return err
		}
	}

	// A waived row (makeup_date NULL — see WaiveMakeup) never had a class
	// scheduled on any date, so there is no work-log/draft cleanup to do: skip
	// straight to deleting the row.
	if makeupDate == nil {
		if _, err := s.pool.Exec(ctx, `DELETE FROM makeup_schedules WHERE id = $1`, makeupID); err != nil {
			return err
		}
		return s.aud.Log(ctx, audit.Entry{ActorID: &actor, Action: "makeup.unwaive", Entity: "section", EntityID: sectionID.String()})
	}

	makeupDateStr := makeupDate.Format("2006-01-02")

	// Block if any submitted/approved worklog references the makeup date on
	// this section — those need to go through Reject first so the audit trail
	// stays intact.
	var reviewedCount int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM work_logs wl
		JOIN ta_request_assignments a ON a.id = wl.assignment_id
		WHERE a.section_id = $1
		  AND wl.work_date = $2::date
		  AND wl.status IN ('submitted','approved')`,
		sectionID, makeupDateStr).Scan(&reviewedCount); err != nil {
		return err
	}
	if reviewedCount > 0 {
		return Invalid("ลบไม่ได้: มีบันทึกเวลาในวันชดเชยนี้ถูกส่งอนุมัติแล้ว กรุณาให้อาจารย์/เจ้าหน้าที่ปฏิเสธก่อน")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Collect draft-row TAs so we can notify each one that their day-of-work
	// row has been removed alongside the makeup.
	notifyTargets := []uuid.UUID{}
	nrows, err := tx.Query(ctx, `
		SELECT DISTINCT a.ta_id
		FROM work_logs wl
		JOIN ta_request_assignments a ON a.id = wl.assignment_id
		WHERE a.section_id = $1 AND wl.work_date = $2::date AND wl.status = 'draft'`,
		sectionID, makeupDateStr)
	if err != nil {
		return err
	}
	for nrows.Next() {
		var taID uuid.UUID
		if err := nrows.Scan(&taID); err != nil {
			nrows.Close()
			return err
		}
		notifyTargets = append(notifyTargets, taID)
	}
	if err := nrows.Err(); err != nil {
		nrows.Close()
		return err
	}
	nrows.Close()

	if _, err := tx.Exec(ctx, `
		DELETE FROM work_logs
		USING ta_request_assignments a
		WHERE work_logs.assignment_id = a.id
		  AND a.section_id = $1
		  AND work_logs.work_date = $2::date
		  AND work_logs.status = 'draft'`,
		sectionID, makeupDateStr); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM makeup_schedules WHERE id = $1`, makeupID); err != nil {
		return err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "makeup.delete", Entity: "section", EntityID: sectionID.String(), Note: makeupDateStr}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if s.notify != nil {
		var label string
		_ = s.pool.QueryRow(ctx, `
			SELECT tc.code || ' ' || COALESCE(tc.name_th, '')
			  FROM sections sec JOIN teaching_courses tc ON tc.id = sec.teaching_course_id
			 WHERE sec.id = $1`, sectionID).Scan(&label)
		code, _, _ := strings.Cut(strings.TrimSpace(label), " ")
		body := fmt.Sprintf("อาจารย์ผู้สอนรายวิชา %s ได้ยกเลิกวันสอนชดเชยวันที่ %s รายการบันทึกเวลาฉบับร่างของวันดังกล่าวจึงถูกลบออกจากระบบ",
			strings.TrimSpace(label), thaiLongDateISO(makeupDateStr))
		for _, taID := range notifyTargets {
			// Code in the title: unread notices fold by (title, link) and "/ta"
			// is shared by every course.
			s.notify.Send(ctx, taID, strings.TrimSpace(fmt.Sprintf("อาจารย์ผู้สอนยกเลิกวันสอนชดเชย %s", code)), body, "/ta")
		}
	}
	return nil
}

// WaiveMakeupRequest is AddMakeup's counterpart for declaring "no makeup
// needed" — same identity (section/date/period) but no makeup date/time,
// since none will ever be filed.
type WaiveMakeupRequest struct {
	// Untagged: WaiveMakeup checks both and answers in Thai.
	OriginalDate string  `json:"original_date"`
	Kind         string  `json:"kind"`
	Note         *string `json:"note,omitempty" validate:"omitempty,max=200"`
}

// WaiveMakeup records that a cancelled period will deliberately not get a
// makeup — see migration 0104. Uses the same permission surface and period
// validation as AddMakeup; the only difference is what lands in the row.
func (s *TeachingService) WaiveMakeup(ctx context.Context, actor, sectionID uuid.UUID, r WaiveMakeupRequest) error {
	var tcID uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT teaching_course_id FROM sections WHERE id=$1`, sectionID).Scan(&tcID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := assertCourseManager(ctx, s.pool, actor, tcID); err != nil {
		return err
	}
	origDay, err := time.Parse("2006-01-02", r.OriginalDate)
	if err != nil {
		return Invalid("รูปแบบวันที่ไม่ถูกต้อง")
	}
	if r.Kind != "lecture" && r.Kind != "lab" {
		return Invalid("ชนิดคาบต้องเป็น lecture หรือ lab")
	}
	// The same gates AddMakeup applies to the cancelled day. A waiver used to
	// skip them: it accepted 2040-01-02 (outside the course, so no TA could
	// ever be affected by it) and a day whose class already had approved
	// hours — "no makeup needed" for a class that evidently ran.
	if err := assertDateInCourseWindow(ctx, s.pool, tcID, r.OriginalDate, "วันที่งดสอน"); err != nil {
		return err
	}
	// Month-level lock, same as AddMakeup: only the cancelled day's month.
	if err := assertMonthNotExportedForCourse(ctx, s.pool, tcID, r.OriginalDate); err != nil {
		return err
	}
	// Waiving over a scheduled makeup would null its date in place and skip
	// every check DeleteMakeup makes (the makeup month's lock, reviewed rows
	// on that day, draft cleanup). Delete the makeup first, then waive.
	var hasMakeup bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM makeup_schedules
		  WHERE section_id = $1 AND original_date = $2::date AND kind = $3 AND makeup_date IS NOT NULL)`,
		sectionID, r.OriginalDate, r.Kind).Scan(&hasMakeup); err != nil {
		return err
	}
	if hasMakeup {
		return Conflict("คาบนี้กำหนดวันชดเชยไว้แล้ว กรุณาลบวันชดเชยเดิมก่อนจึงจะยกเว้นการชดเชยได้")
	}
	var periodExists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM section_schedules
		   WHERE section_id = $1 AND kind = $2 AND day_of_week = $3)`,
		sectionID, r.Kind, int(origDay.Weekday())).Scan(&periodExists); err != nil {
		return err
	}
	if !periodExists {
		return Invalid("กลุ่มนี้ไม่มีคาบชนิดดังกล่าวในวันที่เลือก")
	}
	// Sent/approved hours for this very sitting mean the class ran — same
	// refusal (and same way out) as AddMakeup's.
	var taughtRows int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		  FROM work_logs wl
		  JOIN ta_request_assignments a ON a.id = wl.assignment_id
		 WHERE a.section_id = $1 AND wl.work_date = $2::date AND wl.activity = $3
		   AND wl.status IN ('submitted','approved')`,
		sectionID, r.OriginalDate, r.Kind).Scan(&taughtRows); err != nil {
		return err
	}
	if taughtRows > 0 {
		return Invalid(fmt.Sprintf(
			"คาบ%sของวันที่ %s มีการลงเวลาปฏิบัติงานที่ส่งหรืออนุมัติแล้ว %d รายการ แสดงว่ามีการสอนตามปกติ จึงยกเว้นการชดเชยไม่ได้ หากคาบนี้ถูกยกเลิกจริง ให้อาจารย์ตีกลับรายการของวันนั้นก่อน",
			kindLabelTH(r.Kind), thaiLongDateISO(r.OriginalDate), taughtRows))
	}
	return writeAudited(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "makeup.waive", Entity: "section", EntityID: sectionID.String(), After: r},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO makeup_schedules (id, section_id, original_date, kind, waived, waived_by, waived_at, note)
				VALUES ($1,$2,$3::date,$4,true,$5,NOW(),$6)
				ON CONFLICT (section_id, original_date, kind) DO UPDATE
				   SET waived = true, waived_by = EXCLUDED.waived_by, waived_at = NOW(),
				       makeup_date = NULL, start_time = NULL, end_time = NULL, note = EXCLUDED.note`,
				uuid.New(), sectionID, r.OriginalDate, r.Kind, actor, r.Note)
			if err != nil {
				return err
			}
			// The sitting is cancelled with no replacement, so unsent drafts the
			// generator made for it must not ride along into the next submit —
			// the same cleanup AddMakeup does for the day it replaces.
			_, err = tx.Exec(ctx, `
				DELETE FROM work_logs wl
				 USING ta_request_assignments a
				 WHERE a.id = wl.assignment_id
				   AND a.section_id = $1 AND wl.work_date = $2::date
				   AND wl.activity = $3 AND wl.status = 'draft'`,
				sectionID, r.OriginalDate, r.Kind)
			return err
		})
}

func (s *TeachingService) AddReviewDate(ctx context.Context, actor, sectionID uuid.UUID, r LectureReview) error {
	// sectionID carries no course id — resolve the parent course so we can
	// enforce ownership and the export lock the section-CRUD paths already use.
	var tcID uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`SELECT teaching_course_id FROM sections WHERE id=$1`, sectionID).Scan(&tcID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := assertCourseManager(ctx, s.pool, actor, tcID); err != nil {
		return err
	}
	if err := s.assertNotExported(ctx, nil, tcID); err != nil {
		return err
	}
	if r.Hours <= 0 || r.Hours > 12 {
		return Invalid("จำนวนชั่วโมงไม่ถูกต้อง")
	}
	if _, err := time.Parse("2006-01-02", r.ReviewDate); err != nil {
		return Invalid("รูปแบบวันที่ไม่ถูกต้อง")
	}
	if r.StartTime != nil && r.EndTime != nil {
		st, ok1 := parseHM(*r.StartTime)
		et, ok2 := parseHM(*r.EndTime)
		if !ok1 || !ok2 {
			return Invalid("รูปแบบเวลาต้องเป็น HH:MM")
		}
		if st >= et {
			return Invalid("เวลาสิ้นสุดต้องมากกว่าเวลาเริ่ม")
		}
	}
	return writeAudited(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "review_date.add", Entity: "section", EntityID: sectionID.String(), After: r},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO lecture_review_dates (id, section_id, review_date, start_time, end_time, hours, note)
				 VALUES ($1,$2,$3::date,$4,$5,$6,$7)`,
				uuid.New(), sectionID, r.ReviewDate, r.StartTime, r.EndTime, r.Hours, r.Note)
			return err
		})
}

// -----------------------------------------------------------------------------
// Bulk import of "รายวิชาที่เปิดสอน" from the university-supplied Excel.
//
// The Normalized sheet is one row per (course × section × schedule) with 16
// columns: CourseCode, CourseName, Unit, Prerequisite, Section, ReservedFor,
// TotalSeats, Day, Time, SessionType, Room, MidtermExamDate, MidtermExamTime,
// FinalExamDate, FinalExamTime, Officer.
//
// Flow: staff uploads → PreviewImport reports what would happen per course
// (new / existing / unmatched_officer) → staff picks skip codes → CommitImport
// creates courses in per-course transactions so one failure never blocks the
// rest of the file. Course identity (code, names, credit hours, level) comes
// straight from the file — there is no central catalog to pre-populate.
// -----------------------------------------------------------------------------

type ImportResult struct {
	RowCount   int         `json:"row_count"`
	CreatedIDs []uuid.UUID `json:"created_ids,omitempty"`
	// CreatedCodes mirrors CreatedIDs as course codes — added alongside the
	// schedule_imports history (15/09/2026) for the same reason SkippedCodes/
	// MergedCodes are codes, not ids: a history screen and an officer reading
	// it both think in course codes, not uuids.
	CreatedCodes []string `json:"created_codes,omitempty"`
	// SkippedCodes carries course codes that were deliberately skipped by the
	// staff decision or because the course already exists in this term. Not an
	// error.
	SkippedCodes []string `json:"skipped_codes,omitempty"`
	// MergedCodes lists codes folded into another course on staff's say-so,
	// as "SC313302 → CP353301". Neither created nor skipped.
	MergedCodes []string `json:"merged_codes,omitempty"`
	// WarningCount/Warnings are rows this shape is EXPECTED to produce —
	// courses with no timetable at all (โครงงาน/สหกิจ/วิทยานิพนธ์). The import
	// still succeeded for these; nothing here needs an officer's attention.
	// Split out 15/09/2026 (TOR §3.3 ข.4) — before that these were counted as
	// errors, so a clean import of the real registrar file reported "error 65
	// รายการ" even though all 127 courses were created.
	WarningCount int      `json:"warning_count"`
	Warnings     []string `json:"warnings,omitempty"`
	// ErrorCount/Errors are genuine problems: a row that should have described
	// a real class period but couldn't be read, or a course that failed to
	// commit outright.
	ErrorCount int      `json:"error_count"`
	Errors     []string `json:"errors,omitempty"`
}

type ImportPreviewCourse struct {
	Code               string      `json:"code"`
	Name               string      `json:"name"`
	Status             string      `json:"status"` // "new" | "existing" | "unmatched_officer"
	SectionCount       int         `json:"section_count"`
	ScheduleCount      int         `json:"schedule_count"`
	OfficerRaw         string      `json:"officer_raw"`
	OfficerNames       []string    `json:"officer_names"`
	MatchedLecturerIDs []uuid.UUID `json:"matched_lecturer_ids"`
	// Who those ids are, by full name — so the person reviewing the import can
	// see WHICH lecturers will own the course, not only how many. A wrong
	// auto-match is invisible behind a count.
	MatchedLecturerNames []string `json:"matched_lecturer_names"`
	UnmatchedNames       []string `json:"unmatched_names,omitempty"`
	Note                 string   `json:"note,omitempty"`
	// Problems explains an "invalid" row — why it will NOT be imported
	// (unreadable credits, out-of-range hours or headcount). Shown in the
	// preview, before the commit, which is where staff can still fix the file.
	Problems []string `json:"problems,omitempty"`
}

type ImportPreview struct {
	Review        *REGReview            `json:"review,omitempty"`
	Filename      string                `json:"filename"`
	Courses       []ImportPreviewCourse `json:"courses"`
	NewCount      int                   `json:"new_count"`
	ExistingCount int                   `json:"existing_count"`
	BlockedCount  int                   `json:"blocked_count"`
	// InvalidCount counts "invalid" rows (see ImportPreviewCourse.Problems).
	InvalidCount int `json:"invalid_count"`
	// Warnings/Errors are the per-row parse messages CommitImport would
	// report — shown here so staff see them BEFORE committing, not after.
	Warnings []string `json:"warnings"`
	Errors   []string `json:"errors"`
	// MergeGroups are the same-name / different-code groups staff are asked
	// about before the commit (see teaching_merge.go). Empty when none.
	MergeGroups []ImportMergeGroup `json:"merge_groups"`
}

type parsedSchedule struct {
	kind      string
	dow       int
	startTime string
	endTime   string
	room      string
}

type parsedSection struct {
	sourceRows      []REGSourceRow
	studentCountRaw string
	capacityRaw     string
	reviewSchedules []REGSchedule
	originalRows    [][]string
	sourceRow       int
	reserved        string
	rawCells        []string
	rawDays         string
	rawTimes        string
	secNo           string
	track           string
	room            string
	numStudents     int
	curriculum      string // "" = ReservedFor carried no programme token
	schedules       []parsedSchedule
}

type parsedCourse struct {
	sourceFormat    string
	sourceHeaders   []string
	requiresReview  bool
	prerequisite    string
	rawCells        []string
	code            string
	name            string // Thai name (falls back to the English name / code)
	nameEN          string
	level           string // "undergrad" | "graduate"
	credits         int
	lectureHrs      int
	labHrs          int
	selfHrs         int
	officerRaw      string
	sectionsInOrder []string
	sections        map[string]*parsedSection
	// unitRaw/unitOK: the credit cell as written and whether parseUnit could
	// read it. firstRow is the sheet row (1-based) the course starts on, for
	// messages that point staff at the right place in the file.
	unitRaw  string
	unitOK   bool
	firstRow int
}

// Officer tokens that are not real personal names — staff wrote them as
// placeholders (guest lecturer, "and colleagues", honorific-only). They must
// not participate in the users lookup, otherwise every course with them would
// be flagged as unmatched even though the course itself is fine.
var officerNoiseTokens = map[string]struct{}{
	"อจ.พิเศษ": {},
	"และคณะ":   {},
	"อจ.":      {},
	"อาจารย์":  {},
}

// Thai month abbreviations as they appear in the Excel (with the trailing dot).
var thaiMonthAbbrev = map[string]int{
	"ม.ค.":  1,
	"ก.พ.":  2,
	"มี.ค.": 3,
	"เม.ย.": 4,
	"พ.ค.":  5,
	"มิ.ย.": 6,
	"ก.ค.":  7,
	"ส.ค.":  8,
	"ก.ย.":  9,
	"ต.ค.":  10,
	"พ.ย.":  11,
	"ธ.ค.":  12,
}

// dowFromAbbrev maps the day tokens the university uses (Sunday=0 convention,
// same as ScheduleGrid.tsx / TA class schedules).
func dowFromAbbrev(s string) (int, bool) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "SU":
		return 0, true
	case "M":
		return 1, true
	case "TU":
		return 2, true
	case "W":
		return 3, true
	case "TH":
		return 4, true
	case "F":
		return 5, true
	case "SA", "S":
		return 6, true
	}
	return 0, false
}

// parseTimeRange accepts "13:00-16:00" (allows internal whitespace) and
// returns each half as "HH:MM". No parse — Postgres does the type coercion via
// the ::time cast on insert.
func parseTimeRange(raw string) (string, string, bool) {
	s := strings.ReplaceAll(raw, " ", "")
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// parseThaiDate turns "29 ต.ค. 69" (Buddhist Era 2-digit year, Thai month
// abbrev) into an ISO YYYY-MM-DD string. Returns empty string for WBA/blank
// values or anything unparseable — callers treat empty as "no exam date".
func parseThaiDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "WBA") {
		return ""
	}
	// Strip a leading "Lec " / "Lab " qualifier if present.
	if strings.HasPrefix(s, "Lec ") || strings.HasPrefix(s, "Lab ") {
		s = strings.TrimSpace(s[4:])
	}
	fields := strings.Fields(s)
	if len(fields) < 3 {
		return ""
	}
	day, err := strconv.Atoi(fields[0])
	if err != nil || day < 1 || day > 31 {
		return ""
	}
	month, ok := thaiMonthAbbrev[fields[1]]
	if !ok {
		return ""
	}
	yy, err := strconv.Atoi(fields[2])
	if err != nil {
		return ""
	}
	// 2-digit Buddhist Era → Gregorian. "69" → 2569 BE → 2026 CE.
	beYear := 2500 + yy
	ce := beYear - 543
	return fmt.Sprintf("%04d-%02d-%02d", ce, month, day)
}

// isExamForLec / isExamForLab were used by the pre-2026-07-14 Excel importer
// to route "Lec ..."/"Lab ..." exam-date cells into per-course columns. Kept
// available in case a future importer needs the same prefix check.
// isExamForLec tests whether the exam-date cell describes a lecture exam. The
// university prefixes lecture exam dates with "Lec ". Everything without the
// prefix (bare "WBA", "Lab 22 ต.ค. 69", …) is treated as non-Lec here.
func isExamForLec(raw string) bool { return strings.HasPrefix(strings.TrimSpace(raw), "Lec ") }
func isExamForLab(raw string) bool { return strings.HasPrefix(strings.TrimSpace(raw), "Lab ") }

// pickImportSheet returns the sheet to read and whether it is the raw registrar
// export (`sysTitle` layout) rather than the flattened `Normalized` table.
// Preference: the flattened sheet (exact name "Normalized", or a header row
// containing "CourseCode"); then the raw sheet (name "sysTitle", or a header row
// containing "COURSECODE1"); then the last sheet, guessed by its header.
// errImportUnreadableMsg is the one answer for a file excelize cannot read,
// whatever its reason (truncated zip, broken sheet XML, …).
const errImportUnreadableMsg = "เปิดไฟล์ Excel ไม่ได้ ไฟล์อาจเสียหายหรือไม่ใช่ไฟล์ .xlsx ที่ถูกต้อง กรุณาดาวน์โหลดไฟล์จากระบบทะเบียนใหม่แล้วลองอีกครั้ง"

// errImportNoCourses answers an .xlsx that opens but holds no course rows —
// an empty workbook, or the wrong file. It used to return 200 with an empty
// preview and no word about why nothing would be imported.
var errImportNoCourses = Invalid("ไม่พบรายวิชาในไฟล์ กรุณาตรวจว่าเป็นไฟล์ 'รายวิชาที่เปิดสอน' จากระบบทะเบียน (ชีต Normalized ที่มีคอลัมน์ CourseCode หรือชีต sysTitle) และมีข้อมูลรายวิชาอย่างน้อย 1 แถว")

func pickImportSheet(f *excelize.File) (name string, raw bool, err error) {
	sheets := f.GetSheetList()
	if len(sheets) == 0 {
		return "", false, Invalid("ไฟล์ไม่มี sheet")
	}
	headerHas := func(sheet, needle string) bool {
		rows, e := f.GetRows(sheet)
		if e != nil || len(rows) == 0 {
			return false
		}
		for _, cell := range rows[0] {
			if strings.EqualFold(strings.TrimSpace(cell), needle) {
				return true
			}
		}
		return false
	}
	// 1. Flattened "Normalized" table (preferred — already one row per meeting).
	for _, s := range sheets {
		if s == "Normalized" {
			return s, false, nil
		}
	}
	for _, s := range sheets {
		if headerHas(s, "CourseCode") {
			return s, false, nil
		}
	}
	// 2. Raw registrar export (multi-line cells, header rows + section rows).
	for _, s := range sheets {
		if strings.EqualFold(s, "sysTitle") || headerHas(s, "COURSECODE1") {
			return s, true, nil
		}
	}
	for _, s := range sheets {
		if rows, e := f.GetRows(s); e == nil {
			if _, _, ok := programmeHeader(rows); ok {
				return s, false, nil
			}
		}
	}
	// Fall back to the last sheet; guess raw vs flat from its header.
	last := sheets[len(sheets)-1]
	return last, headerHas(last, "COURSECODE1"), nil
}

// parseUnit reads the registrar's credit notation "N (a-b-c)" into
// credits=N, lectureHrs=a, labHrs=b, selfHrs=c. ok=false when the cell does
// not have that shape — the caller marks the course invalid instead of
// importing it at 0 credits, which used to happen silently ("abc" → a course
// with no budget at all).
var unitRe = regexp.MustCompile(`^\s*(\d+)\s*\(\s*(\d+)\s*-\s*(\d+)\s*-\s*(\d+)\s*\)\s*$`)

func parseUnit(s string) (credits, lectureHrs, labHrs, selfHrs int, ok bool) {
	m := unitRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, 0, 0, 0, false
	}
	credits, _ = strconv.Atoi(m[1])
	lectureHrs, _ = strconv.Atoi(m[2])
	labHrs, _ = strconv.Atoi(m[3])
	selfHrs, _ = strconv.Atoi(m[4])
	return credits, lectureHrs, labHrs, selfHrs, true
}

// courseLevelFromReserved maps the "ReservedFor" text to a course level. The
// registrar writes "ตรี" / "ตรี โครงการพิเศษ" for undergrad and "บัณฑิต" / "โท" /
// "เอก" for graduate. Defaults to undergrad.
//
// Reads only the label of the FIRST clause ("ตรี : SC-IT ปี 3, โท : CP-DSAI ปี
// 1" is comma-separated clauses, each "label : detail") — same "first wins"
// rule curriculumFromReserved already uses for programme tokens. A whole-string
// substring scan used to answer graduate for that example just because "โท"
// appears somewhere in it, even though the section's own primary label is
// "ตรี". A section is one level; the first clause names which one.
func courseLevelFromReserved(reserved string) string {
	label := reserved
	if idx := strings.Index(label, ","); idx >= 0 {
		label = label[:idx]
	}
	if idx := strings.Index(label, ":"); idx >= 0 {
		label = label[:idx]
	}
	for _, kw := range []string{"บัณฑิต", "ปริญญาโท", "ปริญญาเอก", "ป.โท", "ป.เอก", "โท", "เอก"} {
		if strings.Contains(label, kw) {
			return "graduate"
		}
	}
	return "undergrad"
}

// curriculumTokenRE finds programme tokens like "SC-IT", "CP-Cy", "BS-Digi"
// inside the ReservedFor text. The registrar writes one or more of these per
// section, optionally with seat counts and year qualifiers around them.
var curriculumTokenRE = regexp.MustCompile(`([A-Za-z]{2})-([A-Za-z]+)`)

// curriculumFromReserved maps the "ReservedFor" text to a programme group for
// sections.curriculum. The FIRST token wins: the registrar lists the section's
// main reserved group first, extra groups are top-ups ("SC-IT ปี 3 (80),
// CP-Cy ปี 3 (20)" is an IT section that lends 20 seats).
//
// SC-/CP- prefixes are the college's own programmes and map by suffix — GIS
// deliberately collapses SC-GIS and CP-GIS into one group, same programme in
// two code eras. Any other prefix (BS-*, ...) means another faculty's students
// enrol here; per the 06/08/2026 decision those group as OTHER (คณะอื่น ๆ),
// never guessed into a programme. Empty when no token appears — "unknown" and
// "another faculty" are different answers and the dashboard keeps them apart.
func curriculumFromReserved(reserved string) string {
	m := curriculumTokenRE.FindStringSubmatch(reserved)
	if m == nil {
		return ""
	}
	prefix := strings.ToUpper(m[1])
	if prefix != "SC" && prefix != "CP" {
		return "OTHER"
	}
	switch strings.ToUpper(m[2]) {
	case "CS":
		return "CS"
	case "IT":
		return "IT"
	case "GIS":
		return "GIS"
	case "AI":
		return "AI"
	case "CY":
		return "CY"
	case "ITII":
		return "IT"
	}
	// An SC/CP token we don't recognise is still a college code — a new
	// programme would land here. OTHER would silently file it under another
	// faculty, so unknown is the honest value until the mapping learns it.
	return ""
}

// parseNormalizedSheet reads the Excel body and groups its rows into courses.
// It reports structural row problems in two separate lists — see `warnings`
// vs `errs` below — because until 15/09/2026 (TOR §3.3 ข.4) they were one
// list shown to staff as "error N รายการ", and a course with genuinely no
// timetable (โครงงาน/สหกิจ/วิทยานิพนธ์ — every one of them, by nature) counted
// as an "error" even though the import succeeded outright. Confirmed against
// the real registrar file (2026-09-14): 127/127 courses imported, 0 rows with
// an actual data problem, 65 rows that were simply "this course has no
// periods" — reported as 65 errors before this split.
//
//	warnings: a row this shape is EXPECTED to produce (no SessionType, no Time
//	          — nothing was ever going to be scheduled here).
//	errs:     a row that WAS supposed to describe a real class period but
//	          couldn't be read (unknown session-type text, unparseable day or
//	          time) — worth an officer's attention, unlike the above.
//
// importUnzipLimits bounds what a registrar .xlsx may expand to once
// decompressed. excelize's defaults are 16GB/16MB, sized for a general-purpose
// library rather than for this endpoint: a real registrar file is a few hundred
// KB, and the upload itself is already capped well below these numbers. Without
// a ceiling, a small file declaring a huge decompressed size is materialized in
// the shared process heap, which takes the whole backend down for every user —
// not just the officer who uploaded it.
//
// UnzipXMLSizeLimit matters as much as UnzipSizeLimit and is easy to miss: it
// is what makes an oversized worksheet/sharedStrings part spill to a temp file
// instead of growing in memory.
var importUnzipLimits = excelize.Options{
	UnzipSizeLimit:    100 << 20, // 100MB total
	UnzipXMLSizeLimit: 8 << 20,   // 8MB per part, then spill to disk
}

func parseNormalizedSheet(body []byte, options ...[]CourseCodeRule) (courses []*parsedCourse, warnings []string, errs []string, err error) {
	if IsLegacyREGWorkbook(body) {
		rows, e := readLegacyREGRows(body)
		if e != nil {
			return nil, nil, nil, e
		}
		return parseRawRows(rows, selectedCourseCodeRules(options))
	}
	f, err := excelize.OpenReader(bytes.NewReader(body), importUnzipLimits)
	if err != nil {
		// The handler already rejects a non-.xlsx upload by extension + magic
		// bytes (see ImportExcel), so reaching here with an OpenReader error
		// means a file that LOOKS like a zip but isn't a valid .xlsx —
		// truncated, corrupted, or a same-magic-bytes format under a renamed
		// extension. Wrapped so the client sees Thai + a reason instead of
		// excelize's raw Go error text (was "zip: not a valid zip file").
		//
		// The underlying text is logged, not shown: "zip: not a valid zip
		// file" / "EOF" tell an officer nothing and leak library internals.
		log.Printf("schedule import: open xlsx: %v", err)
		return nil, nil, nil, Invalid(errImportUnreadableMsg)
	}
	defer f.Close()
	sheet, raw, err := pickImportSheet(f)
	if err != nil {
		return nil, nil, nil, err
	}
	rows, err := f.GetRows(sheet)
	if err != nil {
		log.Printf("schedule import: read sheet %q: %v", sheet, err)
		return nil, nil, nil, Invalid(errImportUnreadableMsg)
	}
	// Raw registrar export (multi-line cells, header + section rows) is flattened
	// by parseRawRows into the same []*parsedCourse the Normalized branch builds.
	if header, columns, ok := programmeHeader(rows); ok {
		return parseProgrammeSheet(f, sheet, rows, header, columns, selectedCourseCodeRules(options))
	}
	if raw {
		return parseRawRows(rows, selectedCourseCodeRules(options))
	}
	if len(rows) < 2 {
		return nil, nil, nil, nil
	}
	// Header row → column index. Keys are lower-cased with spaces collapsed.
	headers := map[string]int{}
	for i, h := range rows[0] {
		key := strings.ToLower(strings.TrimSpace(h))
		if key != "" {
			headers[key] = i
		}
	}
	get := func(row []string, key string) string {
		i, ok := headers[key]
		if !ok || i >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[i])
	}

	byCode := map[string]*parsedCourse{}
	order := []string{}

	for r := 1; r < len(rows); r++ {
		row := rows[r]
		rawCode := get(row, "coursecode")
		code := strings.ToUpper(strings.TrimSpace(rawCode))
		if code != "" && !courseCodeMatches(code, selectedCourseCodeRules(options)) {
			return nil, nil, nil, Invalid(fmt.Sprintf("แถว %d: รหัสวิชา %q ไม่ตรงกับเงื่อนไขปัจจุบัน", r+1, code))
		}
		if code == "" {
			continue
		}
		course, seen := byCode[code]
		if !seen {
			name := get(row, "coursename")
			credits, lec, lab, self, unitOK := parseUnit(get(row, "unit"))
			course = &parsedCourse{
				code:       code,
				name:       name,
				nameEN:     name,
				level:      courseLevelFromReserved(get(row, "reservedfor")),
				credits:    credits,
				lectureHrs: lec,
				labHrs:     lab,
				selfHrs:    self,
				rawCells:   append([]string{}, row...), sourceHeaders: append([]string{}, rows[0]...),
				unitRaw:         get(row, "unit"),
				unitOK:          unitOK,
				firstRow:        r + 1,
				officerRaw:      get(row, "officer"),
				sections:        map[string]*parsedSection{},
				sectionsInOrder: []string{},
			}
			byCode[code] = course
			order = append(order, code)
		}
		// Take the first non-empty officer we see for the course — often only
		// row 1 of a course lists the officer; later rows leave it blank.
		if course.officerRaw == "" {
			if o := get(row, "officer"); o != "" {
				course.officerRaw = o
			}
		}
		// A course is graduate if ANY of its sections is reserved for grad
		// students (regular rows say "ตรี", so only upgrade, never downgrade).
		if course.level == "undergrad" && courseLevelFromReserved(get(row, "reservedfor")) == "graduate" {
			course.level = "graduate"
		}

		// Per-course exam dates removed 2026-07-14 — exam ranges now live on
		// academic_terms. Import silently skips these Excel columns.

		rawSection := get(row, "section")
		if rawSection == "" {
			continue
		}
		// "SEC 01" → "1"; also handle "SEC01", "01", etc.
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.ToUpper(rawSection), "SEC"))
		secNo := strings.TrimLeft(trimmed, "0")
		if secNo == "" {
			secNo = "0"
		}

		trackKey := sectionImportKey(secNo, regTrack(get(row, "reservedfor")))
		sec, ok := course.sections[trackKey]
		if !ok {
			track := "regular"
			if regTrack(get(row, "reservedfor")) == "special" {
				track = "special"
			}
			seatsRaw := get(row, "totalseats")
			seats, serr := strconv.Atoi(seatsRaw)
			if serr != nil && seatsRaw != "" {
				// Not silently 0: a headcount that cannot be read is a budget
				// that cannot be computed. The section imports with 0 and staff
				// is told which one to fill in.
				warnings = append(warnings, fmt.Sprintf("แถว %d (%s SEC %s): จำนวนที่นั่ง '%s' อ่านไม่ได้ นำเข้าเป็น 0 คน กรุณากรอกจำนวนนักศึกษาภายหลัง", r+1, code, secNo, seatsRaw))
			}
			sec = &parsedSection{secNo: secNo, track: track, numStudents: seats,
				curriculum: curriculumFromReserved(get(row, "reservedfor")), sourceRow: r + 1, reserved: get(row, "reservedfor")}
			course.sections[trackKey] = sec
			course.sectionsInOrder = append(course.sectionsInOrder, trackKey)
		}

		kindRaw := strings.ToLower(get(row, "sessiontype"))
		timeRaw := get(row, "time")
		// Keep every flattened source row for the reviewed path, including
		// meetings that the legacy parser below cannot schedule yet.
		sec.originalRows = append(sec.originalRows, append([]string{}, row...))
		if sec.reviewSchedules == nil {
			sec.reviewSchedules = []REGSchedule{}
		}
		rawMeeting := strings.TrimSpace(timeRaw + " " + kindRaw + " " + get(row, "room"))
		if sec.rawCells == nil {
			sec.rawCells = []string{code, get(row, "coursename"), get(row, "unit"), get(row, "prerequisite"), rawSection, get(row, "reservedfor"), get(row, "totalseats"), get(row, "day"), rawMeeting, get(row, "midtermexamdate"), get(row, "midtermexamtime"), get(row, "finalexamdate"), get(row, "finalexamtime"), get(row, "officer")}
		} else {
			sec.rawCells[7] += "\n" + get(row, "day")
			sec.rawCells[8] += "\n" + rawMeeting
		}
		sec.rawDays = sec.rawCells[7]
		sec.rawTimes = sec.rawCells[8]
		if kindRaw != "" || timeRaw != "" {
			kind := kindRaw
			if kind == "lec" {
				kind = "lecture"
			}
			start, end, _ := parseTimeRange(timeRaw)
			day, known := dowFromAbbrev(get(row, "day"))
			if !known {
				day = -1
			}
			slot := REGSchedule{Day: day, Start: start, End: end, Kind: kind, Room: get(row, "room"), Raw: rawMeeting, Pending: !known || start == "" || end == ""}
			if strings.EqualFold(get(row, "day"), "MW") {
				slot.Day = 1
				slot.Pending = start == "" || end == ""
				sec.reviewSchedules = append(sec.reviewSchedules, slot)
				slot.Day = 3
			}
			sec.reviewSchedules = append(sec.reviewSchedules, slot)
		}
		var kind string
		switch kindRaw {
		case "lec", "lecture":
			kind = "lecture"
		case "lab":
			kind = "lab"
		default:
			if kindRaw == "" && timeRaw == "" {
				// The expected shape for a course with no periods at all —
				// โครงงาน/สหกิจศึกษา/วิทยานิพนธ์ always look like this in the
				// registrar file. Not a data problem.
				warnings = append(warnings, fmt.Sprintf("แถว %d (%s SEC %s): ไม่มีตารางเรียน (วิชาโครงงาน/สหกิจ/วิทยานิพนธ์)", r+1, code, secNo))
			} else {
				errs = append(errs, fmt.Sprintf("แถว %d (%s SEC %s): ประเภทคาบ '%s' ไม่รู้จัก ข้าม", r+1, code, secNo, kindRaw))
			}
			continue
		}

		dow, dowOK := dowFromAbbrev(get(row, "day"))
		if !dowOK {
			errs = append(errs, fmt.Sprintf("แถว %d (%s SEC %s): วัน '%s' ไม่รู้จัก ข้าม", r+1, code, secNo, get(row, "day")))
			continue
		}
		start, end, tOK := parseTimeRange(timeRaw)
		if !tOK {
			errs = append(errs, fmt.Sprintf("แถว %d (%s SEC %s): เวลา '%s' อ่านไม่ได้ ข้าม", r+1, code, secNo, timeRaw))
			continue
		}
		room := get(row, "room")

		// The section-level room is the room of the first Lec (or first row if
		// no Lec appears). schedule-level room stays authoritative per row.
		if sec.room == "" && kind == "lecture" {
			sec.room = room
		}
		if sec.room == "" {
			sec.room = room
		}
		sec.schedules = append(sec.schedules, parsedSchedule{
			kind: kind, dow: dow, startTime: start, endTime: end, room: room,
		})
	}

	courses = make([]*parsedCourse, 0, len(order))
	for _, code := range order {
		courses = append(courses, byCode[code])
	}
	return courses, warnings, errs, nil
}

// splitLines splits a multi-line Excel cell (Alt+Enter line breaks) into its
// lines, normalising CRLF/CR to LF first.
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

// parseRawRows flattens the raw registrar export ("sysTitle" layout) into the
// same []*parsedCourse the Normalized branch produces. Layout by fixed column:
//
//	A code | B name | C unit | D prereq | E "SEC NN" | F reservedFor |
//	G seats | H day(s) | I "time  kind  room"(s) | J..M exam | N officer
//
// A course spans one header row (col A set) followed by its section rows
// (col E set). The Day (H) and Time (I) cells are multi-line — one line per
// meeting, aligned by index — so a section can hold several Lec/Lab meetings.
// parseRawRows never emits a "no schedule" warning of its own: a section with
// no meeting lines (timeLines empty — the blank "Time" cell of a
// โครงงาน/สหกิจ course) simply produces zero schedules, silently, which is
// the correct outcome and needs no message. Both messages below fire only
// when a meeting line DID exist but couldn't be read, so — unlike the
// Normalized-sheet branch above — everything this function reports is a
// genuine error, never routed through `warnings`.
func parseRawRows(rows [][]string, options ...[]CourseCodeRule) (courses []*parsedCourse, warnings []string, errs []string, err error) {
	cell := func(row []string, i int) string {
		if i >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[i])
	}
	byCode := map[string]*parsedCourse{}
	order := []string{}
	var cur *parsedCourse
	for r := 0; r < len(rows); r++ {
		row := rows[r]
		codeRaw := cell(row, 0)
		if strings.EqualFold(codeRaw, "COURSECODE1") || codeRaw == "รหัสวิชา" {
			continue // header row
		}
		if codeRaw != "" {
			if !courseCodeMatches(strings.ToUpper(codeRaw), selectedCourseCodeRules(options)) {
				return nil, nil, nil, Invalid(fmt.Sprintf("แถว %d: รหัสวิชา %q ไม่ถูกต้อง", r+1, codeRaw))
			}
			// Course header row.
			code := strings.ToUpper(codeRaw)
			c, ok := byCode[code]
			if !ok {
				name := cell(row, 1)
				credits, lec, lab, self, unitOK := parseUnit(cell(row, 2))
				c = &parsedCourse{
					code: code, name: name, nameEN: name, level: "undergrad",
					requiresReview: true, prerequisite: cell(row, 3), rawCells: append([]string(nil), row...),
					credits: credits, lectureHrs: lec, labHrs: lab, selfHrs: self,
					unitRaw: cell(row, 2), unitOK: unitOK, firstRow: r + 1,
					sections:        map[string]*parsedSection{},
					sectionsInOrder: []string{},
				}
				byCode[code] = c
				order = append(order, code)
			}
			if ok && (c.unitRaw != cell(row, 2) || normalizeCourseName(c.name) != normalizeCourseName(cell(row, 1))) {
				return nil, nil, nil, Invalid(fmt.Sprintf("แถว %d: รหัส %s ซ้ำแต่ชื่อหรือหน่วยกิตต่างกัน กรุณาตรวจไฟล์ต้นฉบับ", r+1, code))
			}
			cur = c
			if cell(row, 4) == "" {
				continue
			}
		}
		// A section without a preceding course must never disappear silently.
		rawSection := cell(row, 4)
		if rawSection == "" {
			if cell(row, 7) != "" || cell(row, 8) != "" {
				return nil, nil, nil, Invalid(fmt.Sprintf("แถว %d: มีตารางเรียนแต่ไม่ระบุ Section กรุณาตรวจรูปแบบไฟล์ REG", r+1))
			}
			continue
		}
		if cur == nil {
			return nil, nil, nil, Invalid(fmt.Sprintf("แถว %d: Section ไม่มีรหัสวิชาก่อนหน้า", r+1))
		}
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.ToUpper(rawSection), "SEC"))
		secNo := strings.TrimLeft(trimmed, "0")
		if secNo == "" {
			secNo = "0"
		}
		reserved := cell(row, 5)
		if cur.level == "undergrad" && courseLevelFromReserved(reserved) == "graduate" {
			cur.level = "graduate"
		}
		if o := cell(row, 13); o != "" {
			seen := map[string]bool{}
			for _, name := range strings.Fields(cur.officerRaw) {
				seen[name] = true
			}
			for _, name := range strings.Fields(o) {
				if !seen[name] {
					if cur.officerRaw != "" {
						cur.officerRaw += " "
					}
					cur.officerRaw += name
					seen[name] = true
				}
			}
		}
		key := sectionImportKey(secNo, regTrack(reserved))
		if _, exists := cur.sections[key]; exists {
			key = fmt.Sprintf("%s|row%d", key, r+1)
		}
		sec, ok := cur.sections[key]
		if !ok {
			track := "regular"
			if regTrack(reserved) == "special" {
				track = "special"
			}
			seatsRaw := cell(row, 6)
			seats, serr := strconv.Atoi(seatsRaw)
			if serr != nil && seatsRaw != "" {
				warnings = append(warnings, fmt.Sprintf("แถว %d (%s SEC %s): จำนวนที่นั่ง '%s' อ่านไม่ได้ นำเข้าเป็น 0 คน กรุณากรอกจำนวนนักศึกษาภายหลัง", r+1, cur.code, secNo, seatsRaw))
			}
			sec = &parsedSection{secNo: secNo, track: track, numStudents: seats,
				curriculum: curriculumFromReserved(reserved), sourceRow: r + 1, reserved: reserved, rawCells: append([]string(nil), row...), rawDays: cell(row, 7), rawTimes: cell(row, 8)}
			cur.sections[key] = sec
			cur.sectionsInOrder = append(cur.sectionsInOrder, key)
		}
		// Meetings: Day (col H) and "time kind room" (col I) are multi-line,
		// aligned line-by-line. Blank/WBA time → section with no schedule.
		dayLines := splitLines(cell(row, 7))
		timeLines := splitLines(cell(row, 8))
		for i, meetingRaw := range timeLines {
			meeting := strings.TrimSpace(meetingRaw)
			if meeting == "" {
				continue
			}
			fields := strings.Fields(meeting) // "13:00-16:00" "Lec" "CP9127"
			if len(fields) < 2 {
				continue
			}
			var kind string
			switch strings.ToLower(fields[1]) {
			case "lec", "lecture":
				kind = "lecture"
			case "lab":
				kind = "lab"
			default:
				continue
			}
			room := ""
			if len(fields) >= 3 {
				room = strings.Join(fields[2:], " ")
			}
			dayTok := ""
			if i < len(dayLines) {
				dayTok = strings.TrimSpace(dayLines[i])
			} else if len(dayLines) > 0 {
				dayTok = strings.TrimSpace(dayLines[len(dayLines)-1])
			}
			dow, dowOK := dowFromAbbrev(dayTok)
			if !dowOK {
				errs = append(errs, fmt.Sprintf("แถว %d (%s SEC %s): วัน '%s' ไม่รู้จัก ข้าม", r+1, cur.code, secNo, dayTok))
				continue
			}
			start, end, tOK := parseTimeRange(fields[0])
			if !tOK {
				errs = append(errs, fmt.Sprintf("แถว %d (%s SEC %s): เวลา '%s' อ่านไม่ได้ ข้าม", r+1, cur.code, secNo, fields[0]))
				continue
			}
			if sec.room == "" {
				sec.room = room
			}
			sec.schedules = append(sec.schedules, parsedSchedule{kind: kind, dow: dow, startTime: start, endTime: end, room: room})
		}
	}
	courses = make([]*parsedCourse, 0, len(order))
	for _, code := range order {
		courses = append(courses, byCode[code])
	}
	return courses, warnings, errs, nil
}

// officerTokens splits the raw Officer cell on whitespace and drops the
// placeholder tokens (อจ.พิเศษ, และคณะ, …).
func officerTokens(raw string) []string {
	fields := strings.Fields(raw)
	out := make([]string, 0, len(fields))
	for _, t := range fields {
		if _, noise := officerNoiseTokens[t]; noise {
			continue
		}
		out = append(out, t)
	}
	return out
}

// matchOfficers looks up each name in the users table. A name that matches
// exactly one active lecturer is auto-assigned; anything else (0 matches or
// >1 ambiguous match) is returned as unmatched so staff can resolve it.
//
// The registrar's Officer cell lists several lecturers by FIRST name, space-
// separated ("ณกร ศรัณย์" is two people), which is why each token is its own
// lookup. The one reading that breaks is a full name: "สมชาย ใจดี" written for
// one lecturer whose surname happens to be another lecturer's first name would
// silently make the second one a co-owner of the course, with authority over
// its TAs' hours. So a token that completes the previous token into an active
// lecturer's full name is never auto-assigned on its own: if it is nobody's
// first name it is just that surname and is skipped; if it is also someone's
// first name the cell is ambiguous and it goes to staff as unmatched.
func (s *TeachingService) matchOfficers(ctx context.Context, names []string) (matched []uuid.UUID, unmatched []string, err error) {
	// Non-nil so they marshal as [] instead of null — the import preview UI
	// reads .length on both without a guard.
	matched = []uuid.UUID{}
	unmatched = []string{}
	seen := map[uuid.UUID]struct{}{}
	surnameAt := map[int]bool{}
	for i := 0; i+1 < len(names); i++ {
		var fullName, firstName bool
		if err := s.pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM users u
			                 JOIN user_roles r ON r.user_id = u.id AND r.role = 'lecturer'
			                WHERE u.first_name = $1 AND u.last_name = $2
			                  AND u.is_active AND u.deleted_at IS NULL),
			       EXISTS (SELECT 1 FROM users u
			                 JOIN user_roles r ON r.user_id = u.id AND r.role = 'lecturer'
			                WHERE u.first_name = $2 AND u.is_active AND u.deleted_at IS NULL)`,
			names[i], names[i+1]).Scan(&fullName, &firstName); err != nil {
			return nil, nil, err
		}
		if !fullName {
			continue
		}
		surnameAt[i+1] = true
		if firstName {
			unmatched = append(unmatched, names[i+1])
		}
		i++ // the surname cannot also start a full name
	}
	for i, name := range names {
		if surnameAt[i] {
			continue
		}
		rows, err := s.pool.Query(ctx, `
			SELECT u.id FROM users u
			JOIN user_roles r ON r.user_id = u.id AND r.role = 'lecturer'
			WHERE u.first_name = $1 AND u.is_active AND u.deleted_at IS NULL`, name)
		if err != nil {
			return nil, nil, err
		}
		var ids []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, nil, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, err
		}
		rows.Close()
		if len(ids) == 1 {
			if _, dup := seen[ids[0]]; !dup {
				matched = append(matched, ids[0])
				seen[ids[0]] = struct{}{}
			}
		} else {
			// 0 = truly missing, >1 = ambiguous — both surface to staff as
			// unmatched so they can pick.
			unmatched = append(unmatched, name)
		}
	}
	return matched, unmatched, nil
}

// Import row outcomes. The SAME decision (decideImportCourse) drives the
// preview and the commit, so what the preview promises is what the commit
// does. They used to be computed separately: the preview called a course with
// an unknown lecturer "blocked" while the commit created it anyway, with no
// lecturer at all.
const (
	importNew       = "new"
	importExisting  = "existing"
	importUnmatched = "unmatched_officer" // needs staff's explicit "create unassigned"
	importInvalid   = "invalid"           // never imported; see Problems
)

type importDecision struct {
	Status     string
	ExistingID uuid.UUID
	Matched    []uuid.UUID
	Unmatched  []string
	Problems   []string
}

// decideImportCourse classifies one parsed course. Existing wins (a re-import
// only backfills curriculum, see commitOneCourse); then the course's own data
// must pass the shared number rules (teaching_rules.go) — an unreadable credit
// cell or a 2,000,000-seat section is "invalid", not a course at 0 credits;
// then its officers must all resolve to lecturers, or it needs staff's
// explicit go-ahead.
func (s *TeachingService) decideImportCourse(ctx context.Context, termID uuid.UUID, c *parsedCourse) (importDecision, error) {
	d := importDecision{Matched: []uuid.UUID{}, Unmatched: []string{}}
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM teaching_courses WHERE term_id = $1 AND (code = $2 OR $2 = ANY(alt_codes))`,
		termID, c.code).Scan(&d.ExistingID)
	if err == nil {
		d.Status = importExisting
		return d, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return d, err
	}
	d.Problems = parsedCourseProblems(c)
	if len(d.Problems) > 0 {
		d.Status = importInvalid
		return d, nil
	}
	matched, unmatched, err := s.matchOfficers(ctx, officerTokens(c.officerRaw))
	if err != nil {
		return d, err
	}
	if matched != nil {
		d.Matched = matched
	}
	if unmatched != nil {
		d.Unmatched = unmatched
	}
	if len(d.Unmatched) > 0 {
		d.Status = importUnmatched
	} else {
		d.Status = importNew
	}
	return d, nil
}

// parsedCourseProblems lists every reason a parsed course cannot be imported
// as-is, in Thai, row-referenced.
func parsedCourseProblems(c *parsedCourse) []string {
	var out []string
	where := fmt.Sprintf("แถว %d", c.firstRow)
	if !c.unitOK {
		raw := strings.TrimSpace(c.unitRaw)
		if raw == "" {
			out = append(out, where+": ไม่มีหน่วยกิต (คอลัมน์ Unit ว่าง)")
		} else {
			out = append(out, fmt.Sprintf("%s: อ่านหน่วยกิต '%s' ไม่ได้ ต้องอยู่ในรูป 3 (2-2-5)", where, raw))
		}
	} else if err := validateCourseNumbers(courseNumbers{c.credits, c.lectureHrs, c.labHrs, c.selfHrs}); err != nil {
		out = append(out, where+": "+err.Error())
	}
	total := 0
	for _, secNo := range c.sectionsInOrder {
		sec := c.sections[secNo]
		total += sec.numStudents
		if err := validateSectionStudents(sec.numStudents, "SEC "+sec.secNo); err != nil {
			out = append(out, err.Error())
		}
	}
	if err := validateCourseStudents(total); err != nil {
		out = append(out, err.Error())
	}
	return out
}

// PreviewImport parses the file and reports per-course what CommitImport
// would do. It performs no writes.
func (s *TeachingService) PreviewImport(ctx context.Context, actor uuid.UUID, termID uuid.UUID, filename string, body []byte) (*ImportPreview, error) {
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return nil, err
	}
	if !priv {
		return nil, ErrForbidden
	}
	policy, err := s.CourseCodePolicy(ctx)
	if err != nil {
		return nil, err
	}
	courses, warnings, parseErrs, err := parseNormalizedSheet(body, policy.Rules)
	if err != nil {
		return nil, err
	}
	if len(courses) == 0 {
		return nil, errImportNoCourses
	}
	out := &ImportPreview{Filename: filename, Courses: make([]ImportPreviewCourse, 0, len(courses)),
		Warnings: notNilStrs(warnings), Errors: notNilStrs(parseErrs)}
	mergeable := make([]*parsedCourse, 0, len(courses))
	for _, c := range courses {
		schedCount := 0
		for _, sec := range c.sections {
			schedCount += len(sec.schedules)
		}
		row := ImportPreviewCourse{
			Code:          c.code,
			Name:          c.name,
			SectionCount:  len(c.sections),
			ScheduleCount: schedCount,
			OfficerRaw:    c.officerRaw,
			OfficerNames:  officerTokens(c.officerRaw),
			// Default to empty slices: a nil slice reaches the client as JSON
			// null and crashes the preview table.
			MatchedLecturerIDs:   []uuid.UUID{},
			MatchedLecturerNames: []string{},
			UnmatchedNames:       []string{},
		}
		d, err := s.decideImportCourse(ctx, termID, c)
		if err != nil {
			return nil, err
		}
		row.Status = d.Status
		switch d.Status {
		case importExisting:
			out.ExistingCount++
		case importInvalid:
			row.Problems = d.Problems
			out.InvalidCount++
		default:
			row.MatchedLecturerIDs = d.Matched
			row.UnmatchedNames = d.Unmatched
			if len(d.Matched) > 0 {
				if err := s.pool.QueryRow(ctx, `
					SELECT COALESCE(array_agg(first_name || ' ' || last_name ORDER BY array_position($1::uuid[], id)), '{}')
					FROM users WHERE id = ANY($1)`, d.Matched).Scan(&row.MatchedLecturerNames); err != nil {
					return nil, err
				}
			}
			if d.Status == importUnmatched {
				out.BlockedCount++
			} else {
				out.NewCount++
			}
		}
		if d.Status != importInvalid {
			mergeable = append(mergeable, c)
		}
		out.Courses = append(out.Courses, row)
	}
	statusOf := make(map[string]string, len(out.Courses))
	for _, row := range out.Courses {
		statusOf[row.Code] = row.Status
	}
	// Invalid rows are never imported, so they are not offered for merging.
	groups, err := s.detectImportMergeGroups(ctx, termID, mergeable, statusOf)
	if err != nil {
		return nil, err
	}
	out.MergeGroups = groups
	return out, nil
}

// CommitImport writes the courses that pass PreviewImport's checks. Each
// course is written in its own tx: one failed course never blocks the rest of
// the file. Codes listed in skipCodes are ignored, letting staff resolve
// unmatched-officer rows preview-side.
func (s *TeachingService) CommitImport(ctx context.Context, actor uuid.UUID, termID uuid.UUID, filename string, body []byte, skipCodes []string, merges []ImportMerge, proceedCodes ...string) (*ImportResult, error) {
	started := time.Now()
	sum := sha256.Sum256(body)
	fileSHA256 := hex.EncodeToString(sum[:])

	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return nil, err
	}
	if !priv {
		return nil, ErrForbidden
	}
	policy, err := s.CourseCodePolicy(ctx)
	if err != nil {
		return nil, err
	}
	courses, warnings, parseErrs, err := parseNormalizedSheet(body, policy.Rules)
	if err != nil {
		// The whole commit failed before a single row was touched — record
		// the attempt anyway. Before this, a staff member who uploaded a
		// corrupt or wrong-format file left NO trace they had tried; the
		// history screen (GET /teaching-courses/import/history) would show
		// nothing for what they remember as "I tried to import this today".
		s.recordFailedImport(ctx, actor, termID, filename, fileSHA256, started, err)
		return nil, err
	}
	if len(courses) == 0 {
		s.recordFailedImport(ctx, actor, termID, filename, fileSHA256, started, errImportNoCourses)
		return nil, errImportNoCourses
	}
	for _, c := range courses {
		if c.requiresReview {
			return nil, Invalid("กรุณาตรวจสอบและยืนยันข้อมูล REG ก่อนบันทึก")
		}
	}
	res := &ImportResult{
		Warnings: warnings, WarningCount: len(warnings),
		Errors: parseErrs, ErrorCount: len(parseErrs),
	}
	skipSet := map[string]struct{}{}
	for _, c := range skipCodes {
		if v := strings.ToUpper(strings.TrimSpace(c)); v != "" {
			skipSet[v] = struct{}{}
		}
	}

	// proceedCodes: unmatched-officer courses staff explicitly chose to create
	// with no lecturer ("สร้างโดยยังไม่ผูก" in the preview). Any other
	// unmatched course is skipped — the preview calls it "ต้องตัดสินใจ", and
	// no decision is not a yes.
	proceedSet := map[string]struct{}{}
	for _, c := range proceedCodes {
		if v := strings.ToUpper(strings.TrimSpace(c)); v != "" {
			proceedSet[v] = struct{}{}
		}
	}
	// One decision per course, shared with PreviewImport.
	decisions := make(map[string]importDecision, len(courses))
	for _, c := range courses {
		d, err := s.decideImportCourse(ctx, termID, c)
		if err != nil {
			return nil, err
		}
		decisions[c.code] = d
	}

	// Staff's merge decisions: code → the primary it folds into. A code that
	// is also skipped stays skipped (an unmatched-officer member staff chose
	// not to import is not imported anywhere).
	inFile := make(map[string]bool, len(courses))
	for _, c := range courses {
		inFile[c.code] = true
	}
	mergeInto := map[string]string{}
	for _, m := range merges {
		primary := strings.ToUpper(strings.TrimSpace(m.Primary))
		// The course written first keeps its sections and timetable; the others
		// fold into them (mergeCodeTx). When every code comes from the file,
		// that base must be the newest-curriculum code: SC362005's three
		// timetabled groups were folded into 342233's two WBA placeholders
		// because 342233 came first in the file (03/10/2026). A course already
		// open in the term stays the base — its data is already there.
		if inFile[primary] {
			others := make([]string, 0, len(m.Codes))
			for _, c := range m.Codes {
				code := strings.ToUpper(strings.TrimSpace(c))
				if _, skipped := skipSet[code]; code == "" || !inFile[code] || skipped {
					continue
				}
				// Only a code that will actually be created can be the base.
				if d := decisions[code]; d.Status == importInvalid {
					continue
				} else if _, ok := proceedSet[code]; d.Status == importUnmatched && !ok {
					continue
				}
				others = append(others, code)
			}
			if best := primaryCode(primary, others); best != primary {
				m.Codes = append(append([]string{}, m.Codes...), primary)
				primary = best
			}
		}
		for _, c := range m.Codes {
			code := strings.ToUpper(strings.TrimSpace(c))
			if code == "" || code == primary {
				continue
			}
			mergeInto[code] = primary
		}
	}
	createdByCode := map[string]uuid.UUID{}
	for _, c := range courses {
		res.RowCount++
		if _, skip := skipSet[c.code]; skip {
			res.SkippedCodes = append(res.SkippedCodes, c.code)
			continue
		}
		d := decisions[c.code]
		if d.Status == importInvalid {
			res.ErrorCount++
			res.Errors = append(res.Errors, fmt.Sprintf("%s: ไม่ได้นำเข้า %s", c.code, strings.Join(d.Problems, " / ")))
			continue
		}
		if d.Status == importUnmatched {
			if _, ok := proceedSet[c.code]; !ok {
				res.SkippedCodes = append(res.SkippedCodes, c.code)
				res.Warnings = append(res.Warnings, fmt.Sprintf(
					"%s: ข้าม ไม่พบอาจารย์ผู้สอน %s ในระบบ และไม่ได้เลือก 'สร้างโดยยังไม่ผูก' ในหน้าตรวจสอบ",
					c.code, strings.Join(d.Unmatched, ", ")))
				res.WarningCount++
				continue
			}
		}
		if _, merged := mergeInto[c.code]; merged {
			continue // folded into its primary below
		}
		id, err := s.commitOneCourse(ctx, actor, termID, c)
		if err != nil {
			// Skip signals a benign non-creation (already exists in this term).
			// Only real errors bump the error count.
			if err == errImportSkipped {
				res.SkippedCodes = append(res.SkippedCodes, c.code)
				continue
			}
			res.ErrorCount++
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", c.code, err))
			continue
		}
		createdByCode[c.code] = id
		res.CreatedIDs = append(res.CreatedIDs, id)
		res.CreatedCodes = append(res.CreatedCodes, c.code)
	}
	// Second pass: merges, once every primary that comes from the file exists.
	// A primary already open in the term (or one created by an earlier run)
	// is looked up by code. File order keeps the result deterministic.
	for _, c := range courses {
		primary, merged := mergeInto[c.code]
		if !merged {
			continue
		}
		if _, skip := skipSet[c.code]; skip {
			continue
		}
		// Invalid and undecided-unmatched rows were already reported (and not
		// imported) in the first pass; merging them would import them anyway.
		if d := decisions[c.code]; d.Status == importInvalid {
			continue
		} else if _, ok := proceedSet[c.code]; d.Status == importUnmatched && !ok {
			continue
		}
		targetID, ok := createdByCode[primary]
		if !ok {
			err := s.pool.QueryRow(ctx,
				`SELECT id FROM teaching_courses WHERE term_id = $1 AND (code = $2 OR $2 = ANY(alt_codes))`,
				termID, primary).Scan(&targetID)
			if errors.Is(err, pgx.ErrNoRows) {
				res.ErrorCount++
				res.Errors = append(res.Errors, fmt.Sprintf("%s: รวมกับ %s ไม่ได้ ไม่พบวิชาหลัก", c.code, primary))
				continue
			} else if err != nil {
				return nil, err
			}
		}
		if err := s.mergeParsedCourse(ctx, actor, termID, targetID, c); err != nil {
			res.ErrorCount++
			res.Errors = append(res.Errors, fmt.Sprintf("%s: รวมกับ %s ไม่ได้: %v", c.code, primary, err))
			continue
		}
		res.MergedCodes = append(res.MergedCodes, c.code+" → "+primary)
	}

	summary := map[string]any{
		"row_count":     res.RowCount,
		"created_count": len(res.CreatedIDs),
		"skipped_count": len(res.SkippedCodes),
		"merged_count":  len(res.MergedCodes),
		"warning_count": res.WarningCount,
		"error_count":   res.ErrorCount,
	}
	// The import ledger row and its audit entry describe the same run, so they
	// go in together. The ledger write used to be `_, _ =` — discarded outright,
	// which meant a failed insert left the import unrecorded and unnoticed.
	// Columns beyond the original (term_id, file_sha256, the code lists, the
	// warning/error MESSAGES) were added 15/09/2026 for TOR §3.3 ข.5 — see
	// migration 0115_schedule_imports_detail; `summary` stays for the audit
	// trail's own JSON diff and is otherwise superseded by the typed columns.
	if err := writeAudited(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "schedule.import", Entity: "term", EntityID: termID.String(), After: summary},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO schedule_imports
				   (id, imported_by, filename, row_count, error_count, summary, at,
				    term_id, file_sha256, started_at,
				    created_count, skipped_count, merged_count, warning_count,
				    created_codes, skipped_codes, merged_codes, warnings, errors)
				 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
				uuid.New(), actor, filename, res.RowCount, res.ErrorCount, summary, time.Now(),
				termID, fileSHA256, started,
				len(res.CreatedIDs), len(res.SkippedCodes), len(res.MergedCodes), res.WarningCount,
				notNilStrs(res.CreatedCodes), notNilStrs(res.SkippedCodes), notNilStrs(res.MergedCodes),
				notNilStrs(res.Warnings), notNilStrs(res.Errors))
			return err
		}); err != nil {
		return nil, err
	}
	// The registrar import is the normal way courses get added each term —
	// so it's also the normal way TDBM data ends up unmatched (synced before
	// this import ran). Re-match now instead of waiting for the next TDBM
	// sync — see TeachingService.tdbm's doc comment.
	if s.tdbm != nil {
		s.tdbm.ResolveMatchesForTermID(ctx, termID)
	}
	return res, nil
}

// recordFailedImport writes a schedule_imports row for a commit that failed
// before touching a single course — an unreadable/corrupt file, most likely
// (see parseNormalizedSheet's own Invalid-wrapped errors). Best-effort: this
// runs after CommitImport has already decided to return failParseErr to the
// caller, so a logging failure here must not shadow that original error or
// leave the caller with a plain error where an Invalid/UserError belonged.
// notNilStrs coalesces a nil []string to a non-nil empty one. pgx encodes a
// nil Go slice as SQL NULL, not an empty array — which the schedule_imports
// TEXT[] columns refuse (NOT NULL DEFAULT '{}'). A clean import routinely
// leaves Warnings/Errors/etc. nil (nothing was ever appended to them), so
// every code/message list must go through this before reaching the INSERT.
func notNilStrs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *TeachingService) recordFailedImport(
	ctx context.Context, actor, termID uuid.UUID, filename, fileSHA256 string, started time.Time, failParseErr error,
) {
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO schedule_imports
		   (id, imported_by, filename, row_count, error_count, at,
		    term_id, file_sha256, started_at, fatal_error)
		 VALUES ($1,$2,$3,0,0,$4,$5,$6,$7,$8)`,
		uuid.New(), actor, filename, time.Now(), termID, fileSHA256, started, failParseErr.Error()); err != nil {
		log.Printf("schedule_imports: failed to record failed import for term=%s file=%q: %v", termID, filename, err)
	}
}

// ScheduleImportSummary is one row of the import history list — enough to
// recognise a past run (who, when, which file, how it went) without pulling
// the full message lists. TOR §3.3 ข.5.
type ScheduleImportSummary struct {
	ID             uuid.UUID  `json:"id"`
	TermID         *uuid.UUID `json:"term_id,omitempty"`
	ImportedBy     *uuid.UUID `json:"imported_by,omitempty"`
	ImportedByName string     `json:"imported_by_name,omitempty"`
	Filename       string     `json:"filename"`
	FileSHA256     *string    `json:"file_sha256,omitempty"`
	RowCount       int        `json:"row_count"`
	CreatedCount   int        `json:"created_count"`
	SkippedCount   int        `json:"skipped_count"`
	MergedCount    int        `json:"merged_count"`
	WarningCount   int        `json:"warning_count"`
	ErrorCount     int        `json:"error_count"`
	// FatalError is set only when the whole commit failed before any row was
	// touched (e.g. the file could not be parsed at all) — every count above
	// is 0 in that case.
	FatalError *string `json:"fatal_error,omitempty"`
	StartedAt  *string `json:"started_at,omitempty"`
	At         string  `json:"at"`
}

// ScheduleImportDetail adds the actual code lists and messages to one run —
// fetched separately from the list (ListImportHistory) since these can run
// to hundreds of lines for a large registrar file.
type ScheduleImportDetail struct {
	ReviewData json.RawMessage `json:"review_data,omitempty"`
	ScheduleImportSummary
	CreatedCodes []string `json:"created_codes"`
	SkippedCodes []string `json:"skipped_codes"`
	MergedCodes  []string `json:"merged_codes"`
	Warnings     []string `json:"warnings"`
	Errors       []string `json:"errors"`
}

// ListImportHistory returns the most recent registrar-import attempts,
// newest first. termID filters to one term when set; nil returns across all
// terms (an admin auditing overall import health, say). Admin/staff only —
// enforced by the caller (route gate + here, matching the rest of this file's
// defense-in-depth convention).
func (s *TeachingService) ListImportHistory(ctx context.Context, actor uuid.UUID, termID *uuid.UUID, limit int) ([]ScheduleImportSummary, error) {
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return nil, err
	}
	if !priv {
		return nil, ErrForbidden
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT si.id, si.term_id, si.imported_by,
		       COALESCE(u.first_name || ' ' || u.last_name, ''),
		       si.filename, si.file_sha256, si.row_count,
		       si.created_count, si.skipped_count, si.merged_count, si.warning_count, si.error_count,
		       si.fatal_error, TO_CHAR(si.started_at,'YYYY-MM-DD"T"HH24:MI:SS'),
		       TO_CHAR(si.at,'YYYY-MM-DD"T"HH24:MI:SS')
		  FROM schedule_imports si
		  LEFT JOIN users u ON u.id = si.imported_by
		 WHERE ($1::uuid IS NULL OR si.term_id = $1)
		 ORDER BY si.at DESC
		 LIMIT $2`, termID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ScheduleImportSummary{}
	for rows.Next() {
		var e ScheduleImportSummary
		var startedAt *string
		if err := rows.Scan(&e.ID, &e.TermID, &e.ImportedBy, &e.ImportedByName,
			&e.Filename, &e.FileSHA256, &e.RowCount,
			&e.CreatedCount, &e.SkippedCount, &e.MergedCount, &e.WarningCount, &e.ErrorCount,
			&e.FatalError, &startedAt, &e.At); err != nil {
			return nil, err
		}
		e.StartedAt = startedAt
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetImportHistoryDetail fetches one import run's full code lists and
// messages. Admin/staff only, same as ListImportHistory.
func (s *TeachingService) GetImportHistoryDetail(ctx context.Context, actor, id uuid.UUID) (*ScheduleImportDetail, error) {
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return nil, err
	}
	if !priv {
		return nil, ErrForbidden
	}
	var d ScheduleImportDetail
	var startedAt *string
	err = s.pool.QueryRow(ctx, `
		SELECT si.id, si.term_id, si.imported_by,
		       COALESCE(u.first_name || ' ' || u.last_name, ''),
		       si.filename, si.file_sha256, si.row_count,
		       si.created_count, si.skipped_count, si.merged_count, si.warning_count, si.error_count,
		       si.fatal_error, TO_CHAR(si.started_at,'YYYY-MM-DD"T"HH24:MI:SS'),
		       TO_CHAR(si.at,'YYYY-MM-DD"T"HH24:MI:SS'),
		       si.created_codes, si.skipped_codes, si.merged_codes, si.warnings, si.errors,si.review_data
		  FROM schedule_imports si
		  LEFT JOIN users u ON u.id = si.imported_by
		 WHERE si.id = $1`, id).Scan(
		&d.ID, &d.TermID, &d.ImportedBy, &d.ImportedByName,
		&d.Filename, &d.FileSHA256, &d.RowCount,
		&d.CreatedCount, &d.SkippedCount, &d.MergedCount, &d.WarningCount, &d.ErrorCount,
		&d.FatalError, &startedAt, &d.At,
		&d.CreatedCodes, &d.SkippedCodes, &d.MergedCodes, &d.Warnings, &d.Errors, &d.ReviewData)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.StartedAt = startedAt
	return &d, nil
}

// errImportSkipped signals commitOneCourse chose not to create the row because
// the course was already imported into this term. The caller records the code
// in SkippedCodes without incrementing ErrorCount.
var errImportSkipped = errors.New("skipped")

func (s *TeachingService) commitOneCourse(ctx context.Context, actor, termID uuid.UUID, c *parsedCourse) (uuid.UUID, error) {
	// Identity comes from the file; a course is unique within a term by code.
	var existing uuid.UUID
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM teaching_courses WHERE term_id = $1 AND (code = $2 OR $2 = ANY(alt_codes))`, termID, c.code).Scan(&existing)
	if err == nil {
		// The course itself is untouched, but a re-import is the designated way
		// to BACKFILL sections.curriculum for terms imported before the column
		// existed. Only NULLs are filled — a staff override must survive the
		// registrar file being uploaded again.
		for _, secNo := range c.sectionsInOrder {
			sec := c.sections[secNo]
			if sec.curriculum == "" {
				continue
			}
			if _, err := s.pool.Exec(ctx,
				`UPDATE sections SET curriculum = $1
				  WHERE teaching_course_id = $2 AND sec_no = $3 AND track = $4::section_track AND curriculum IS NULL`,
				sec.curriculum, existing, sec.secNo, sec.track); err != nil {
				return uuid.Nil, err
			}
		}
		return uuid.Nil, errImportSkipped
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	matched, _, err := s.matchOfficers(ctx, officerTokens(c.officerRaw))
	if err != nil {
		return uuid.Nil, err
	}

	if len(matched) > 1 {
		return uuid.Nil, Invalid("รายวิชาที่มีผู้สอนหลายคนต้องเลือกอาจารย์ผู้รับผิดชอบหลักในหน้าตรวจสอบการนำเข้า")
	}
	nameTH := strings.TrimSpace(c.name)
	if nameTH == "" {
		nameTH = c.code
	}
	var nameEN *string
	if v := strings.TrimSpace(c.nameEN); v != "" {
		nameEN = &v
	}
	level := c.level
	if level != "graduate" {
		level = "undergrad"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)
	if err := assertActiveLecturers(ctx, tx, matched); err != nil {
		return uuid.Nil, err
	}

	id := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO teaching_courses (
			id, term_id, code, name_th, name_en, level,
			credits, lecture_hrs, lab_hrs, self_hrs, created_by
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, termID, c.code, nameTH, nameEN, level,
		c.credits, c.lectureHrs, c.labHrs, c.selfHrs, actor); err != nil {
		return uuid.Nil, err
	}
	for i, lid := range matched {
		if _, err := tx.Exec(ctx,
			`INSERT INTO teaching_lecturers (teaching_course_id, lecturer_id, is_primary) VALUES ($1,$2,$3)
			 ON CONFLICT DO NOTHING`, id, lid, i == 0); err != nil {
			return uuid.Nil, err
		}
	}

	var sumRegular, sumSpecial int
	for _, secNo := range c.sectionsInOrder {
		sec := c.sections[secNo]
		secID := uuid.New()
		var roomPtr *string
		if sec.room != "" {
			r := sec.room
			roomPtr = &r
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO sections (id, teaching_course_id, sec_no, track, room, num_students, curriculum)
			 VALUES ($1,$2,$3,$4::section_track,$5,$6,$7)`,
			secID, id, sec.secNo, sec.track, roomPtr, sec.numStudents,
			emptyToNil(sec.curriculum)); err != nil {
			return uuid.Nil, err
		}
		if sec.track == "special" {
			sumSpecial += sec.numStudents
		} else {
			sumRegular += sec.numStudents
		}
		// The registrar file is the source of truth: a section may legitimately
		// hold several lab meetings (multiple rooms) and its session labels may
		// not line up with the course's credit split. We trust the file and
		// insert every meeting as-is rather than applying the manual-entry
		// credit-gate (validateScheduleKinds), which would reject those rows.
		for _, sch := range sec.schedules {
			var schRoomPtr *string
			if sch.room != "" {
				r := sch.room
				schRoomPtr = &r
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO section_schedules (id, section_id, kind, day_of_week, start_time, end_time, room)
				 VALUES ($1,$2,$3,$4,$5::time,$6::time,$7)`,
				uuid.New(), secID, sch.kind, sch.dow, sch.startTime, sch.endTime, schRoomPtr); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if sumRegular+sumSpecial > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE teaching_courses SET num_students=$1, num_students_regular=$2, num_students_special=$3
			 WHERE id=$4`, sumRegular+sumSpecial, sumRegular, sumSpecial, id); err != nil {
			return uuid.Nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// emptyToNil turns a raw string ("" ⇒ nil, else pointer). Used for optional
// date/text columns in INSERT statements.
func emptyToNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ImportScheduleExcel is a thin backward-compatibility wrapper. New callers
// should use PreviewImport + CommitImport. The wrapper commits without any
// skip list — equivalent to "import all novel courses, skip everything else".
func (s *TeachingService) ImportScheduleExcel(ctx context.Context, actor uuid.UUID, termID uuid.UUID, filename string, body []byte) (*ImportResult, error) {
	return s.CommitImport(ctx, actor, termID, filename, body, nil, nil)
}

// Terms
type Term struct {
	ID           uuid.UUID `json:"id"`
	AcademicYear int       `json:"academic_year" validate:"gte=2500,lte=2700"`
	Semester     int       `json:"semester" validate:"gte=1,lte=3"`
	StartsOn     *string   `json:"starts_on,omitempty"`
	EndsOn       *string   `json:"ends_on,omitempty"`
	// Faculty-published exam windows. Worklog entries falling inside either
	// range are rejected — the university closes the ledger during exams.
	// Required when creating/updating a term.
	MidtermStartsOn *string `json:"midterm_starts_on,omitempty"`
	MidtermEndsOn   *string `json:"midterm_ends_on,omitempty"`
	FinalStartsOn   *string `json:"final_starts_on,omitempty"`
	FinalEndsOn     *string `json:"final_ends_on,omitempty"`
	// Months: 0 is a valid input (UpsertTerm defaults it to the months the
	// term's dates span). Untagged: UpsertTerm bounds it by those dates, which a
	// tag cannot express, and answers in Thai.
	Months   int  `json:"months"`
	IsActive bool `json:"is_active"`
	// CourseBudgetCapBaht is the เพดานงบรายวิชา every course of the term shares
	// (nil = ไม่กำหนด). Read-only here: set through SetTermBudgetCap, which
	// runs the budget guards UpsertTerm does not.
	CourseBudgetCapBaht *float64 `json:"course_budget_cap_baht"`
}

// TermFilter narrows a ListTerms query. All fields optional; nil means no
// filter. Used to keep the /terms payload small when the settings UI only
// wants to render a slice of years at a time.
type TermFilter struct {
	Year     *int // exact match
	YearFrom *int // inclusive lower bound
	YearTo   *int // inclusive upper bound
}

func (s *TeachingService) ListTerms(ctx context.Context, f TermFilter) ([]Term, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, academic_year, semester,
		        TO_CHAR(starts_on,'YYYY-MM-DD'), TO_CHAR(ends_on,'YYYY-MM-DD'),
		        TO_CHAR(midterm_starts_on,'YYYY-MM-DD'), TO_CHAR(midterm_ends_on,'YYYY-MM-DD'),
		        TO_CHAR(final_starts_on,'YYYY-MM-DD'),   TO_CHAR(final_ends_on,'YYYY-MM-DD'),
		        months, is_active, course_budget_cap_baht::float8
		 FROM academic_terms
		 WHERE ($1::int IS NULL OR academic_year = $1::int)
		   AND ($2::int IS NULL OR academic_year >= $2::int)
		   AND ($3::int IS NULL OR academic_year <= $3::int)
		 ORDER BY academic_year DESC, semester DESC`,
		f.Year, f.YearFrom, f.YearTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Term{}
	for rows.Next() {
		var t Term
		if err := rows.Scan(
			&t.ID, &t.AcademicYear, &t.Semester,
			&t.StartsOn, &t.EndsOn,
			&t.MidtermStartsOn, &t.MidtermEndsOn,
			&t.FinalStartsOn, &t.FinalEndsOn,
			&t.Months, &t.IsActive, &t.CourseBudgetCapBaht,
		); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TermYearsCount returns the total number of distinct academic years. The
// settings UI reads this to show "N ปี" in the counter without needing the
// full term list up-front.
func (s *TeachingService) TermYearsCount(ctx context.Context) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(DISTINCT academic_year) FROM academic_terms`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// demoteOtherActiveTerms clears is_active on every term except keep, so that
// promoting one term automatically retires the previous current term.
//
// "ภาคเรียนปัจจุบัน" is a system-wide singleton — the term switcher, the default
// on every screen, and the windows that open "this term" all read it. Without
// this the box could be ticked on a second term while the first stayed ticked,
// and which one won depended on row order.
//
// It must run in the SAME transaction as the write that promotes `keep`, and
// before it: ux_academic_terms_single_active is a non-deferrable unique index,
// so a promotion landing while the old row is still active is rejected outright.
// Called with active=false it does nothing — unticking the only current term is
// allowed, since a year can end before the next one is set up.
func demoteOtherActiveTerms(ctx context.Context, tx pgx.Tx, keep uuid.UUID, active bool) error {
	if !active {
		return nil
	}
	_, err := tx.Exec(ctx,
		`UPDATE academic_terms SET is_active = FALSE WHERE is_active AND id <> $1`, keep)
	return err
}

// UpsertTerm creates a new term (when in.ID is nil) or updates an existing
// one by ID. On update, academic_year and semester are LOCKED — changing
// them would orphan any teaching_courses / schedules / budgets that already
// reference this term. Callers should delete + recreate if they truly need
// to rename the (year, semester) key.
func (s *TeachingService) UpsertTerm(ctx context.Context, actor uuid.UUID, in Term) (*Term, error) {
	// Each refusal names the field. A bare "ข้อมูลไม่ถูกต้อง" for all of them
	// left staff guessing which of nine inputs to change.
	if in.AcademicYear < 2500 || in.AcademicYear > 2700 {
		return nil, Invalid("ปีการศึกษาต้องอยู่ระหว่าง 2500–2700 (พ.ศ.)")
	}
	if in.Semester < 1 || in.Semester > 3 {
		return nil, Invalid("ภาคเรียนต้องเป็น 1, 2 หรือ 3")
	}
	if !nonEmpty(in.StartsOn) || !nonEmpty(in.EndsOn) {
		return nil, Invalid("กรุณาระบุวันเปิดและวันปิดภาคเรียน")
	}
	// Every date below is compared as a string, which only works for real
	// YYYY-MM-DD values — parse them all first.
	for _, d := range []struct {
		v     *string
		label string
	}{
		{in.StartsOn, "วันเปิดภาคเรียน"}, {in.EndsOn, "วันปิดภาคเรียน"},
		{in.MidtermStartsOn, "วันเริ่มสอบกลางภาค"}, {in.MidtermEndsOn, "วันสิ้นสุดสอบกลางภาค"},
		{in.FinalStartsOn, "วันเริ่มสอบปลายภาค"}, {in.FinalEndsOn, "วันสิ้นสุดสอบปลายภาค"},
	} {
		if nonEmpty(d.v) {
			if _, err := time.Parse("2006-01-02", *d.v); err != nil {
				return nil, Invalid(d.label + "ไม่ถูกต้อง (ต้องเป็น YYYY-MM-DD)")
			}
		}
	}
	if *in.StartsOn >= *in.EndsOn {
		return nil, Invalid("วันปิดภาคเรียนต้องอยู่หลังวันเปิดภาคเรียน")
	}
	// months multiplies EVERY course budget in the term, so it is bounded by
	// the calendar months the dates actually touch: a Jun 1–Sep 30 term saved
	// with months = 12 tripled every budget. 0 means "use the span".
	tStart, _ := time.Parse("2006-01-02", *in.StartsOn)
	tEnd, _ := time.Parse("2006-01-02", *in.EndsOn)
	span := TermMonthSpan(tStart, tEnd)
	if in.Months == 0 {
		in.Months = span
	}
	if in.Months < 1 || in.Months > span {
		return nil, Invalid(fmt.Sprintf(
			"จำนวนเดือนต้องอยู่ระหว่าง 1–%d ตามช่วงวันเปิด–ปิดภาคเรียน (%s ถึง %s ครอบคลุม %d เดือน) จำนวนเดือนนี้ใช้คูณงบประมาณของทุกรายวิชาในภาคเรียน",
			span, thaiLongDateISO(*in.StartsOn), thaiLongDateISO(*in.EndsOn), span))
	}
	// Exam windows are required and must be closed intervals (start <= end).
	// Faculty publishes these once per term — no partial saves.
	if !nonEmpty(in.MidtermStartsOn) || !nonEmpty(in.MidtermEndsOn) ||
		!nonEmpty(in.FinalStartsOn) || !nonEmpty(in.FinalEndsOn) {
		return nil, Invalid("กรุณาระบุช่วงสอบกลางภาคและปลายภาคให้ครบ")
	}
	if *in.MidtermStartsOn > *in.MidtermEndsOn {
		return nil, Invalid("วันสิ้นสุดสอบกลางภาคต้องไม่ก่อนวันเริ่มสอบ")
	}
	if *in.FinalStartsOn > *in.FinalEndsOn {
		return nil, Invalid("วันสิ้นสุดสอบปลายภาคต้องไม่ก่อนวันเริ่มสอบ")
	}
	// The exam windows close the worklog ledger, so a window outside the
	// term either blocks nothing or blocks the wrong term's days.
	if *in.MidtermStartsOn < *in.StartsOn || *in.MidtermEndsOn > *in.EndsOn {
		return nil, Invalid("ช่วงสอบกลางภาคต้องอยู่ภายในช่วงภาคเรียน")
	}
	if *in.FinalStartsOn < *in.MidtermEndsOn {
		return nil, Invalid("ช่วงสอบปลายภาคต้องอยู่หลังช่วงสอบกลางภาค")
	}

	if in.ID == uuid.Nil {
		in.ID = uuid.New()
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM academic_terms WHERE academic_year=$1 AND semester=$2)`,
			in.AcademicYear, in.Semester).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, ErrConflict
		}
		// Two terms whose teaching ranges overlap make every date-based rule
		// (worklog range, submission months, holidays) ambiguous. Checked on
		// create only, so a term that already overlaps in existing data can
		// still be edited (e.g. switched active) rather than locked out.
		// The demo sandbox opts out (AllowTermOverlap): its walkthrough and its
		// presentation dataset are both anchored on today by design.
		if !termOverlapAllowed(ctx) {
			var clash string
			if err := s.pool.QueryRow(ctx, `
				SELECT academic_year::text || '/' || semester::text FROM academic_terms
				 WHERE starts_on IS NOT NULL AND ends_on IS NOT NULL
				   AND starts_on <= $2::date AND ends_on >= $1::date
				 LIMIT 1`, *in.StartsOn, *in.EndsOn).Scan(&clash); err == nil {
				return nil, Invalid(fmt.Sprintf("ช่วงภาคเรียนทับซ้อนกับภาคเรียน %s", clash))
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		if err := writeAudited(ctx, s.pool, s.aud,
			audit.Entry{ActorID: &actor, Action: "term.create", Entity: "term", EntityID: in.ID.String(), After: in},
			func(tx pgx.Tx) error {
				if err := demoteOtherActiveTerms(ctx, tx, in.ID, in.IsActive); err != nil {
					return err
				}
				_, err := tx.Exec(ctx,
					`INSERT INTO academic_terms
					   (id, academic_year, semester, starts_on, ends_on,
					    midterm_starts_on, midterm_ends_on, final_starts_on, final_ends_on,
					    months, is_active, course_budget_cap_baht)
					 VALUES ($1,$2,$3,$4::date,$5::date,$6::date,$7::date,$8::date,$9::date,$10,$11,
					         -- A new term starts from the latest term's เพดานงบ: the
					         -- rule is the faculty's, not the term's, so staff set it
					         -- once and change it only when the rule changes.
					         (SELECT course_budget_cap_baht FROM academic_terms
					           ORDER BY academic_year DESC, semester DESC LIMIT 1))`,
					in.ID, in.AcademicYear, in.Semester,
					nilStr(in.StartsOn), nilStr(in.EndsOn),
					nilStr(in.MidtermStartsOn), nilStr(in.MidtermEndsOn),
					nilStr(in.FinalStartsOn), nilStr(in.FinalEndsOn),
					in.Months, in.IsActive)
				return err
			}); err != nil {
			return nil, err
		}
		return &in, nil
	}

	// Update by ID — reject if year/semester changed (they are the durable identity).
	var existYear, existSem, existMonths int
	var existStart, existEnd *string
	if err := s.pool.QueryRow(ctx,
		`SELECT academic_year, semester, months,
		        TO_CHAR(starts_on,'YYYY-MM-DD'), TO_CHAR(ends_on,'YYYY-MM-DD')
		   FROM academic_terms WHERE id=$1`, in.ID).Scan(&existYear, &existSem, &existMonths, &existStart, &existEnd); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if existYear != in.AcademicYear || existSem != in.Semester {
		return nil, ErrConflict
	}
	// Once any month of the term is on an issued payout file, the months and
	// the term dates are frozen: months scales every course budget the file
	// was priced against, and the dates decide which days were payable. The
	// exam windows and the active flag stay editable.
	sameStr := func(a, b *string) bool { return a != nil && b != nil && *a == *b }
	if in.Months != existMonths || !sameStr(in.StartsOn, existStart) || !sameStr(in.EndsOn, existEnd) {
		var label string
		err := s.pool.QueryRow(ctx, `
			SELECT sp.label
			  FROM submission_period_status st
			  JOIN submission_periods sp ON sp.id = st.submission_period_id
			 WHERE sp.term_id = $1 AND st.status IN ('exported','finance_sent')
			 ORDER BY sp.year_month LIMIT 1`, in.ID).Scan(&label)
		if err == nil {
			return nil, Conflict(fmt.Sprintf(
				"เปลี่ยนจำนวนเดือนหรือวันเปิด–ปิดภาคเรียนไม่ได้ เพราะเดือน %s ของภาคเรียนนี้ส่งออกเอกสารเบิกจ่ายแล้ว เอกสารที่ออกไปคำนวณงบจากจำนวนเดือนและช่วงวันที่เดิม (แก้ช่วงสอบหรือสถานะภาคเรียนปัจจุบันได้ตามปกติ)",
				label))
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	// Covers THIS term's row. demoteOtherActiveTerms below may also clear
	// is_active on a different term; that row is not in this diff, and the
	// action name is what says a demotion may have happened alongside.
	if err := writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "term.update", Entity: "term", EntityID: in.ID.String()},
		"academic_terms", in.ID,
		func(tx pgx.Tx) error {
			if err := demoteOtherActiveTerms(ctx, tx, in.ID, in.IsActive); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`UPDATE academic_terms SET
				   starts_on=$2::date, ends_on=$3::date,
				   midterm_starts_on=$4::date, midterm_ends_on=$5::date,
				   final_starts_on=$6::date,   final_ends_on=$7::date,
				   months=$8, is_active=$9
				 WHERE id=$1`,
				in.ID,
				nilStr(in.StartsOn), nilStr(in.EndsOn),
				nilStr(in.MidtermStartsOn), nilStr(in.MidtermEndsOn),
				nilStr(in.FinalStartsOn), nilStr(in.FinalEndsOn),
				in.Months, in.IsActive)
			return err
		}); err != nil {
		return nil, err
	}
	return &in, nil
}

// nonEmpty returns true if the pointer is non-nil and its string is non-empty.
func nonEmpty(s *string) bool { return s != nil && *s != "" }

// TermUsage summarizes how many rows reference this term. Used to preview
// the blast radius before a delete or to prevent it.
type TermUsage struct {
	TeachingCourses int `json:"teaching_courses"`
	ClassSchedules  int `json:"class_schedules"`
	Exports         int `json:"exports"`
	RequestWindows  int `json:"request_windows"`
}

// Blocking returns true if any references would be orphaned by a delete.
//
// The counted tables are exactly the ones whose FK to academic_terms is
// ON DELETE NO ACTION — with any of them present the DELETE fails inside
// Postgres, so this set has to mirror them or the user gets a 500 instead of a
// reason. Everything else that points at a term (request windows, submission
// periods, appointment orders, document progress, signature checklist)
// CASCADEs, so it doesn't block.
func (u TermUsage) Blocking() bool {
	return u.TeachingCourses+u.ClassSchedules+u.Exports > 0
}

func (s *TeachingService) TermUsage(ctx context.Context, id uuid.UUID) (*TermUsage, error) {
	u := &TermUsage{}
	err := s.pool.QueryRow(ctx, `
		SELECT
		  (SELECT COUNT(*) FROM teaching_courses    WHERE term_id = $1),
		  (SELECT COUNT(*) FROM ta_class_schedules  WHERE term_id = $1),
		  (SELECT COUNT(*) FROM exports             WHERE term_id = $1),
		  (SELECT COUNT(*) FROM ta_request_windows  WHERE term_id = $1)
	`, id).Scan(&u.TeachingCourses, &u.ClassSchedules, &u.Exports, &u.RequestWindows)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// DeleteTerm removes a term only when no dependent rows would be orphaned.
// Request windows attached to the term cascade away automatically.
func (s *TeachingService) DeleteTerm(ctx context.Context, actor uuid.UUID, id uuid.UUID) (*TermUsage, error) {
	var t Term
	if err := s.pool.QueryRow(ctx,
		`SELECT id, academic_year, semester, months, is_active FROM academic_terms WHERE id=$1`, id).
		Scan(&t.ID, &t.AcademicYear, &t.Semester, &t.Months, &t.IsActive); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	usage, err := s.TermUsage(ctx, id)
	if err != nil {
		return nil, err
	}
	if usage.Blocking() {
		return usage, ErrConflict
	}
	if err := writeAudited(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "term.delete", Entity: "term", EntityID: id.String(), Before: t},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM academic_terms WHERE id=$1`, id)
			return err
		}); err != nil {
		return nil, err
	}
	return usage, nil
}

func nilStr(s *string) any {
	if s == nil || *s == "" {
		return nil
	}
	return *s
}

// unused import guard
var _ io.Reader = (io.Reader)(nil)

// LecturerSupervisesTA reports whether the lecturer currently supervises this
// TA in the given term: an APPROVED, not-dropped assignment on one of the
// lecturer's courses (as requesting lecturer or co-lecturer) in that term.
// Used to scope the timetable form — a personal weekly schedule — so "is a
// lecturer" alone must not open it.
//
// All three conditions matter. Assignment rows are written when a request is
// SUBMITTED and never deleted, so without the status check any request the
// lecturer ever filed — rejected or self-cancelled — granted permanent access.
// Without the term, one old assignment opened the TA's timetable for every
// term, past and future.
func (s *TeachingService) LecturerSupervisesTA(ctx context.Context, lecturerID, taID, termID uuid.UUID) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM ta_request_assignments a
			JOIN ta_requests r      ON r.id = a.request_id AND r.status = 'approved'
			JOIN teaching_courses tc ON tc.id = r.teaching_course_id AND tc.term_id = $3
			LEFT JOIN teaching_lecturers tl ON tl.teaching_course_id = r.teaching_course_id
			WHERE a.ta_id = $1
			  AND a.state <> 'dropped'
			  AND (r.lecturer_id = $2 OR tl.lecturer_id = $2)
		)`, taID, lecturerID, termID).Scan(&ok)
	return ok, err
}

// studentCountState backs the export and worklog gates. zero = the course has
// no students at all; entered = staff filled the count in (an explicit 0 means
// nobody enrolled), false = still "-". Uses the same rule as the "ยังไม่กรอก"
// reminder: the regular track, plus the special track when a special section
// exists. entered is only meaningful when zero is true.
func studentCountState(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tcID uuid.UUID) (zero, entered bool, err error) {
	err = q.QueryRow(ctx, `
		SELECT tc.num_students <= 0,
		       (tc.num_students_regular > 0 OR tc.num_students_regular_entered)
		       AND (tc.num_students_special > 0 OR tc.num_students_special_entered
		            OR NOT EXISTS (SELECT 1 FROM sections sx
		                           WHERE sx.teaching_course_id = tc.id AND sx.track = 'special'))
		FROM teaching_courses tc WHERE tc.id = $1`, tcID).Scan(&zero, &entered)
	return
}
