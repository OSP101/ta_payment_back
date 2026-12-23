package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/jpeg" // registered for image.DecodeConfig (background size check)
	_ "image/png"
	"io"
	"log"
	"log/slog"
	"strconv"
	"strings"
	"ta-payment-back/internal/i18n"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	_ "golang.org/x/image/webp"

	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/rbac"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/watermark"
)

// -------------------- User --------------------

type UserHandler struct{ Svc *service.Container }

func (h *UserHandler) List(c *fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "50"))
	offset, _ := strconv.Atoi(c.Query("offset", "0"))
	f := service.UserListFilter{
		Role:   c.Query("role"),
		Search: c.Query("q"),
		Status: c.Query("status"),
		Sort:   c.Query("sort"),
		Desc:   c.Query("dir") == "desc",
		Limit:  limit,
		Offset: offset,
	}
	// Lecturers may only list TA accounts (used by the "request TA" flow)
	if rbac.Has(Roles(c), rbac.RoleLecturer) && !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		if f.Role != rbac.RoleTA {
			return fiber.NewError(fiber.StatusForbidden, "lecturers may only list TA accounts")
		}
	}
	users, total, err := h.Svc.Users.List(c.Context(), f)
	if err != nil {
		return err
	}
	// A lecturer lists TAs to pick them for a request; that needs name, email
	// and study level, not every TA's phone number across the faculty (found
	// in the UAT privacy check — no lecturer screen reads it).
	if rbac.Has(Roles(c), rbac.RoleLecturer) && !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		for i := range users {
			users[i].Phone = nil
		}
	}
	return c.JSON(fiber.Map{"items": users, "total": total})
}

func (h *UserHandler) Create(c *fiber.Ctx) error {
	var in service.CreateUserInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	// Lecturers may only create TA accounts
	if rbac.Has(Roles(c), rbac.RoleLecturer) && !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		if len(in.Roles) != 1 || in.Roles[0] != rbac.RoleTA {
			return fiber.NewError(fiber.StatusForbidden, "lecturers may only create TA accounts")
		}
	}
	out, err := h.Svc.Users.Create(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(out)
}

func (h *UserHandler) Get(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	u, err := h.Svc.Users.Get(c.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "user not found")
		}
		return err
	}
	return c.JSON(u)
}

func (h *UserHandler) Update(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.UpdateUserInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	u, err := h.Svc.Users.Update(c.Context(), UserID(c), id, in)
	if err != nil {
		return err
	}
	// Role changes use ChangeRoles, which commits revocation with the audit.
	return c.JSON(u)
}

func (h *UserHandler) ResetPassword(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// staff รีเซ็ตรหัสให้บัญชี admin/staff/executive ไม่ได้ — เฉพาะ admin เท่านั้น
	// เหตุผลเดียวกับที่ /users/:id/2fa/reset เป็น admin-only (ดูข้างบน): staff
	// ที่รีเซ็ตรหัส admin ได้ + อ่าน temp_password จาก response ได้ = เส้นทาง
	// ยึดบัญชี admin แบบคลิกเดียว ที่มี 2FA บังคับเป็นตัวกั้นตัวเดียว — และ
	// MFA_MANDATORY_ENFORCED ปิดตัวกั้นนั้นได้ด้วย env ตัวเดียว
	if !rbac.Has(Roles(c), rbac.RoleAdmin) {
		targetRoles, err := h.Svc.Users.RolesOf(c.Context(), id)
		if err != nil {
			return err
		}
		if rbac.Has(targetRoles, rbac.RoleAdmin, rbac.RoleStaff, rbac.RoleExecutive) {
			return fiber.NewError(fiber.StatusForbidden, "รีเซ็ตรหัสผ่านของบัญชีผู้ดูแล/เจ้าหน้าที่ ต้องให้ผู้ดูแลระบบดำเนินการ")
		}
	}
	pw, err := h.Svc.Users.ResetPassword(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	// The old password's session(s) must not survive a reset — otherwise
	// whoever was already signed in keeps working under the OLD password's
	// session while the new temp password sits unused.
	if err := h.Svc.Sessions.RevokeAllForUser(c.Context(), id, "password_reset"); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"temp_password": pw})
}

// SendCredentials mails the account its temporary password, from the
// one-time panel shown after create / reset. The service only accepts the
// account's own unused temporary password, so this cannot mail anything else.
// Lecturers reach it for the TA accounts they create, and only for those.
func (h *UserHandler) SendCredentials(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := Bind(c, &in); err != nil {
		return err
	}
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		targetRoles, err := h.Svc.Users.RolesOf(c.Context(), id)
		if err != nil {
			return err
		}
		if len(targetRoles) != 1 || targetRoles[0] != rbac.RoleTA {
			return fiber.NewError(fiber.StatusForbidden, "อาจารย์ส่งข้อมูลเข้าสู่ระบบได้เฉพาะบัญชีผู้ช่วยสอน")
		}
	}
	if err := h.Svc.Users.SendCredentials(c.Context(), UserID(c), id, in.Password); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *UserHandler) Deactivate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// Require the caller to re-type the target user's email to confirm.
	var body struct {
		ConfirmEmail string `json:"confirm_email" validate:"required"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if strings.TrimSpace(body.ConfirmEmail) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "confirm_email required")
	}
	email, err := h.Svc.Users.GetEmail(c.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "user not found")
		}
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(body.ConfirmEmail), email) {
		return fiber.NewError(fiber.StatusBadRequest, "confirmation email does not match")
	}
	if err := h.Svc.Users.Deactivate(c.Context(), UserID(c), id); err != nil {
		return err
	}
	// Deactivation, session revocation and audit commit together in Users.Deactivate.
	return c.JSON(fiber.Map{"ok": true})
}

// UnlockPasswordGate clears the re-authentication lockout on a user who mistyped
// their password too many times at the document-download or worklog-edit gate.
//
// No confirm-email step, unlike Deactivate: this restores access rather than
// removing it, and the worst case of a misfired click is that someone who was
// not locked out stays not locked out. was_locked tells the admin which of those
// just happened.
func (h *UserHandler) UnlockPasswordGate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	wasLocked, err := h.Svc.Users.ClearPasswordGateLockout(c.Context(), UserID(c), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "user not found")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true, "was_locked": wasLocked})
}

func (h *UserHandler) Activate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Users.Activate(c.Context(), UserID(c), id); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// -------------------- Enrollment --------------------

// EnrollmentHandler exposes a TA's education-level history — see
// internal/service/enrollment.go and migration 0094.
type EnrollmentHandler struct{ Svc *service.Container }

func (h *EnrollmentHandler) List(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	items, err := h.Svc.Enrollments.List(c.Context(), id)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items})
}

// RecordTransition is staff/admin only (see the route gate in router.go) —
// closes the TA's current active enrollment period and opens a new one.
func (h *EnrollmentHandler) RecordTransition(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.RecordTransitionInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	e, err := h.Svc.Enrollments.RecordTransition(c.Context(), UserID(c), id, in)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "user not found")
		}
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(e)
}

func (h *EnrollmentHandler) GetTAIdentity(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Docs.GetTAIdentity(c.Context(), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// CorrectTAIdentity is staff/admin only — fixes a student id, citizen id or
// prefix the TA typed wrong on their profile form. See DocsService.CorrectTAIdentity.
func (h *EnrollmentHandler) CorrectTAIdentity(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.CorrectTAIdentityInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.Docs.CorrectTAIdentity(c.Context(), UserID(c), id, in); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// SetSessionScope is POST /me/enrollment-scope — self-only, no role gate
// beyond being authenticated: EnrollmentService.SetSessionScope's own
// ownership check is what actually protects this, the same way any other
// "/me/..." write only ever acts on the caller's own account.
func (h *EnrollmentHandler) SetSessionScope(c *fiber.Ctx) error {
	var in struct {
		EnrollmentID uuid.UUID `json:"enrollment_id" validate:"required"`
	}
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.Enrollments.SetSessionScope(c.Context(), UserID(c), SessionID(c), in.EnrollmentID); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// -------------------- Course --------------------

type CourseHandler struct{ Svc *service.Container }

func (h *CourseHandler) PayRate(c *fiber.Ctx) error {
	pr, err := h.Svc.Courses.LatestPayRate(c.Context())
	if err != nil {
		return c.JSON(nil)
	}
	return c.JSON(pr)
}

// ScheduledPayRates lists versions saved ahead of time that are not in force yet.
func (h *CourseHandler) ScheduledPayRates(c *fiber.Ctx) error {
	out, err := h.Svc.Courses.ScheduledPayRates(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// DeleteScheduledPayRate withdraws a version whose date has not arrived (admin).
func (h *CourseHandler) DeleteScheduledPayRate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.ErrBadRequest
	}
	if err := h.Svc.Courses.DeleteScheduledPayRate(c.Context(), UserID(c), id); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *CourseHandler) CreatePayRate(c *fiber.Ctx) error {
	var in service.PayRate
	if err := Bind(c, &in); err != nil {
		return err
	}
	out, err := h.Svc.Courses.UpsertPayRate(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// -------------------- Teaching --------------------

type TeachingHandler struct{ Svc *service.Container }

func (h *TeachingHandler) ListTerms(c *fiber.Ctx) error {
	var f service.TermFilter
	if v := c.Query("year"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			f.Year = &n
		}
	}
	if v := c.Query("year_from"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			f.YearFrom = &n
		}
	}
	if v := c.Query("year_to"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			f.YearTo = &n
		}
	}
	out, err := h.Svc.Teaching.ListTerms(c.Context(), f)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *TeachingHandler) TermYearsCount(c *fiber.Ctx) error {
	n, err := h.Svc.Teaching.TermYearsCount(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"count": n})
}

func (h *TeachingHandler) UpsertTerm(c *fiber.Ctx) error {
	var in service.Term
	if err := Bind(c, &in); err != nil {
		return err
	}
	out, err := h.Svc.Teaching.UpsertTerm(c.Context(), UserID(c), in)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalidInput):
			return fiber.NewError(fiber.StatusBadRequest, "ข้อมูลไม่ถูกต้อง")
		case errors.Is(err, service.ErrNotFound):
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบภาคเรียน")
		case errors.Is(err, service.ErrConflict):
			// Two possible causes: duplicate (year,semester) on create, or year/semester
			// change on update. Both are the client's problem — same status.
			return fiber.NewError(fiber.StatusConflict, "ปีการศึกษา/ภาคซ้ำ หรือแก้ไขคีย์หลักไม่ได้")
		}
		return err
	}
	return c.JSON(out)
}

func (h *TeachingHandler) TermUsage(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	u, err := h.Svc.Teaching.TermUsage(c.Context(), id)
	if err != nil {
		return err
	}
	return c.JSON(u)
}

func (h *TeachingHandler) DeleteTerm(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	usage, err := h.Svc.Teaching.DeleteTerm(c.Context(), UserID(c), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบภาคเรียน")
		}
		if errors.Is(err, service.ErrConflict) {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"error": "term_in_use",
				"usage": usage,
			})
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ListMyTACourses returns teaching courses where the current user (must be a TA)
// is assigned via an approved TA request. Filterable by ?term_id=.
func (h *TeachingHandler) ListMyTACourses(c *fiber.Ctx) error {
	taID := UserID(c)
	var termID *uuid.UUID
	if v := c.Query("term_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			termID = &id
		}
	}
	out, err := h.Svc.Teaching.ListForTA(c.Context(), taID, termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// ListMyAssignments returns the assignment rows (one per section) held by the
// current TA. Optional ?teaching_course_id= narrows to a single course — used by
// the per-course TA view to resolve the assignment_id for /assignments/:id/worklog.
// TimetableForm builds the faculty's signed weekly form for one TA and term —
// their own classes and every TA duty they hold, in one grid.
//
// A TA may only ask for their own; staff, admin and a lecturer may ask for
// anyone's, because the lecturer signs it and staff review against it.
// timetableFormTarget resolves whose form is being asked for, and whether the
// caller may see it. A TA gets their own; staff, admin and lecturers may name
// anyone. Shared by the JSON and PDF handlers so the two cannot drift into
// different permissions for the same document.
func (h *TeachingHandler) timetableFormTarget(c *fiber.Ctx) (taID, termID uuid.UUID, yearMonth string, err error) {
	taID = UserID(c)
	// Parsed first: the lecturer check below is scoped to this term.
	termID, perr := uuid.Parse(c.Query("term_id"))
	if perr != nil {
		return uuid.Nil, uuid.Nil, "", fiber.NewError(fiber.StatusBadRequest, "term_id is required")
	}
	if raw := c.Query("user_id"); raw != "" {
		id, perr := uuid.Parse(raw)
		if perr != nil {
			return uuid.Nil, uuid.Nil, "", fiber.NewError(fiber.StatusBadRequest, "invalid user_id")
		}
		if id != taID {
			switch {
			case rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff):
				// Staff prints forms for anyone; that is the job.
			case rbac.Has(Roles(c), rbac.RoleLecturer):
				// A lecturer prints forms for THEIR TAs. Before this check any
				// lecturer account could pull any TA's weekly whereabouts by
				// iterating user ids — a personal timetable is not faculty-wide
				// data.
				ok, qerr := h.Svc.Teaching.LecturerSupervisesTA(c.Context(), UserID(c), id, termID)
				if qerr != nil {
					return uuid.Nil, uuid.Nil, "", qerr
				}
				if !ok {
					return uuid.Nil, uuid.Nil, "", fiber.NewError(fiber.StatusForbidden, "forbidden")
				}
			default:
				return uuid.Nil, uuid.Nil, "", fiber.NewError(fiber.StatusForbidden, "forbidden")
			}
		}
		taID = id
	}
	return taID, termID, c.Query("year_month"), nil
}
func (h *TeachingHandler) TimetableForm(c *fiber.Ctx) error {
	taID, termID, yearMonth, err := h.timetableFormTarget(c)
	if err != nil {
		return err
	}
	out, err := h.Svc.Teaching.BuildTimetableForm(c.Context(), taID, termID, yearMonth)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// TimetableFormPDF serves the same document as a real PDF, so it can be filed
// and signed without a browser in the loop.
func (h *TeachingHandler) TimetableFormPDF(c *fiber.Ctx) error {
	taID, termID, yearMonth, err := h.timetableFormTarget(c)
	if err != nil {
		return err
	}
	body, err := h.Svc.Teaching.BuildTimetableFormPDF(c.Context(), taID, termID, yearMonth)
	if errors.Is(err, service.ErrNoFontDir) {
		// A deployment gap, not a bad request: say so instead of 400/500.
		return fiber.NewError(fiber.StatusServiceUnavailable, "ไม่สามารถสร้าง PDF ได้ชั่วคราว กรุณาติดต่อเจ้าหน้าที่")
	}
	if err != nil {
		return err
	}
	name := "ตารางปฏิบัติงาน-TA"
	if yearMonth != "" {
		name += "-" + yearMonth
	}
	c.Set("Content-Type", "application/pdf")
	c.Set("Content-Disposition", contentDisposition("inline", name+".pdf"))
	return c.Send(body)
}

func (h *TeachingHandler) ListMyAssignments(c *fiber.Ctx) error {
	taID := UserID(c)
	var tcID *uuid.UUID
	if v := c.Query("teaching_course_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			tcID = &id
		}
	}
	out, err := h.Svc.Teaching.ListAssignmentsForTA(c.Context(), taID, tcID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// ClassKinds — GET /class-kinds?term_id=… : the term's timetable with its
// lecture/lab labels, used by the TA .ics import to fill in ประเภท (the .ics
// itself has no such field).
func (h *TeachingHandler) ClassKinds(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id is required")
	}
	out, err := h.Svc.Teaching.ClassKinds(c.Context(), termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *TeachingHandler) List(c *fiber.Ctx) error {
	var termID *uuid.UUID
	if v := c.Query("term_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			termID = &id
		}
	}
	var lecturerID *uuid.UUID
	if rbac.Has(Roles(c), rbac.RoleLecturer) && !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		lid := UserID(c)
		lecturerID = &lid
	} else if v := c.Query("lecturer_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			lecturerID = &id
		}
	}
	out, err := h.Svc.Teaching.List(c.Context(), termID, lecturerID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *TeachingHandler) Create(c *fiber.Ctx) error {
	var in service.CreateTeachingCourseInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	id, err := h.Svc.Teaching.Create(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
}

func (h *TeachingHandler) Get(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Teaching.Get(c.Context(), id)
	if err != nil {
		return err
	}
	out.CanManageTA, err = h.Svc.Teaching.CanManageTA(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// Delete removes a mistakenly-opened course (only when it has no downstream
// records — the service enforces the guard).
func (h *TeachingHandler) Delete(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Teaching.Delete(c.Context(), UserID(c), id); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) SetNumStudents(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// Accept either legacy `num_students` (aggregate) or per-track split.
	// -1 means "no change" so callers can update one track without touching the other,
	// so the floor is -1 (the sentinel), not 0.
	// Untagged: the service bounds these (and the -1 sentinel) in Thai; a
	// validator tag would answer first, in English. confirm acknowledges a
	// budget change on a course with approved TAs (409 preview otherwise).
	body := struct {
		NumStudents        int  `json:"num_students"`
		NumStudentsRegular int  `json:"num_students_regular"`
		NumStudentsSpecial int  `json:"num_students_special"`
		Confirm            bool `json:"confirm"`
	}{NumStudents: -1, NumStudentsRegular: -1, NumStudentsSpecial: -1}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Teaching.SetNumStudents(c.Context(), UserID(c), id,
		body.NumStudents, body.NumStudentsRegular, body.NumStudentsSpecial, body.Confirm); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// RegenerateCreditorForm is POST /users/:id/creditor-form/regenerate — staff
// rebuild a TA's creditor form after correcting their details and download it
// there and then. Password-gated like every other download of a document
// carrying a full citizen ID and bank details.
func (h *EnrollmentHandler) RegenerateCreditorForm(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in struct {
		Code string `json:"code" validate:"required"`
	}
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.MFA.VerifyStepUp(c.Context(), UserID(c), in.Code); err != nil {
		return err
	}
	body, name, err := h.Svc.Docs.RegenerateCreditorForm(c.Context(), UserID(c), id,
		h.Svc.Cfg.CreditorTemplatePath, h.Svc.Cfg.FontDir)
	if err != nil {
		return err
	}
	c.Set("Content-Type", "application/pdf")
	c.Set("Content-Disposition", contentDisposition("attachment", name))
	c.Set("Cache-Control", "no-store")
	return c.Send(body)
}

// BulkNumStudents is POST /terms/:id/num-students/bulk — staff paste the real
// enrolment (code, regular, special) for many courses at once. dry_run
// previews; confirm acknowledges budget changes on courses with approved TAs;
// allow_zero lets rows take a course with students down to 0.
func (h *TeachingHandler) BulkNumStudents(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Rows      []service.BulkCountRow `json:"rows"`
		Confirm   bool                   `json:"confirm"`
		AllowZero bool                   `json:"allow_zero"`
		DryRun    bool                   `json:"dry_run"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	items, err := h.Svc.Teaching.BulkSetNumStudents(c.Context(), UserID(c), termID, body.Rows, body.Confirm, body.AllowZero, body.DryRun)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items})
}

// Keep this switch aligned with the frontend gate in
// app/staff/teaching/regSources.ts.
const regEnrolmentEnabled = true

func regEnrolmentSuspended() error {
	return fiber.NewError(fiber.StatusServiceUnavailable,
		"ปิดการดึงข้อมูลจาก REG ชั่วคราว กรุณานำเข้าหรือวางข้อมูลจาก Excel")
}

func (h *TeachingHandler) RegSources(c *fiber.Ctx) error {
	if !regEnrolmentEnabled {
		return regEnrolmentSuspended()
	}
	sources, err := h.Svc.RegEnrolment.Sources(c.Context(), UserID(c))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"sources": sources})
}

// RegEnrolment is GET /terms/:id/reg-enrolment — the term's fetch from the
// registrar (running or finished), {job: null} when none was started.
func (h *TeachingHandler) RegEnrolment(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	job, err := h.Svc.RegEnrolment.Status(c.Context(), UserID(c), termID, c.Query("source"))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"job": job})
}

// StartRegEnrolment starts a paced, read-only fetch for the selected term.
func (h *TeachingHandler) StartRegEnrolment(c *fiber.Ctx) error {
	if !regEnrolmentEnabled {
		return regEnrolmentSuspended()
	}
	termID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Scope  string `json:"scope"`
		Source string `json:"source"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if body.Scope != "" && body.Scope != service.RegScopeAll && body.Scope != service.RegScopeRequested {
		return fiber.NewError(fiber.StatusBadRequest, "invalid scope")
	}
	if body.Source != "" && body.Source != "new" && body.Source != "legacy" {
		return fiber.NewError(fiber.StatusBadRequest, "invalid REG source")
	}
	job, err := h.Svc.RegEnrolment.Start(c.Context(), UserID(c), termID, body.Scope, body.Source)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"job": job})
}

// StopRegEnrolment is DELETE /terms/:id/reg-enrolment — stop the running
// fetch; what was fetched so far is kept.
func (h *TeachingHandler) StopRegEnrolment(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	job, err := h.Svc.RegEnrolment.Stop(c.Context(), UserID(c), termID, c.Query("source"))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"job": job})
}

// SetTermBudgetCap is PATCH /terms/:id/budget-cap — {budget_cap_baht:
// number|null, confirm}: the เพดานงบรายวิชา every course of the term shares.
// null clears it (ไม่กำหนด).
func (h *TeachingHandler) SetTermBudgetCap(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		BudgetCapBaht *float64 `json:"budget_cap_baht"`
		Confirm       bool     `json:"confirm"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Teaching.SetTermBudgetCap(c.Context(), UserID(c), id, body.BudgetCapBaht, body.Confirm); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// FoldSection is POST /teaching-courses/:id/sections/:sectionId/fold —
// {into_section_id}: staff merge a section with no automatic partner into the
// section it is taught with. See TeachingService.FoldSection.
func (h *TeachingHandler) FoldSection(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	secID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	var body struct {
		IntoSectionID uuid.UUID `json:"into_section_id" validate:"required"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Teaching.FoldSection(c.Context(), UserID(c), id, secID, body.IntoSectionID); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) ReplaceLecturers(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	body := struct {
		LecturerIDs []uuid.UUID `json:"lecturer_ids" validate:"required,min=1,dive,required"`
		PrimaryID   uuid.UUID   `json:"primary_id" validate:"required"`
		Reason      string      `json:"reason"`
	}{}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Teaching.ReplaceLecturers(c.Context(), UserID(c), id, body.LecturerIDs, body.PrimaryID, body.Reason); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) UpdateSettings(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.UpdateSettingsInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.Teaching.UpdateSettings(c.Context(), UserID(c), id, in); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// UpdateCourseInfo — PATCH /teaching-courses/:id/info
//
// Corrects a course's code, name, credits, credit hours and curriculum after it
// has been opened. Staff-only, and refused once the course is exported.
func (h *TeachingHandler) UpdateCourseInfo(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.UpdateCourseInfoInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.Teaching.UpdateCourseInfo(c.Context(), UserID(c), id, in); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// Section CRUD — all three gate on the course NOT being exported. Locked
// courses return 409 so the frontend can render a lock banner.
func (h *TeachingHandler) AddSection(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.AddSectionInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	id, err := h.Svc.Teaching.AddSection(c.Context(), UserID(c), tcID, in)
	if err != nil {
		if errors.Is(err, service.ErrCourseLocked) {
			return fiber.NewError(fiber.StatusConflict, "รายวิชานี้ถูกล็อกหลังส่งออกไฟล์แล้ว")
		}
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
}

func (h *TeachingHandler) UpdateSection(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	var in service.UpdateSectionInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.Teaching.UpdateSection(c.Context(), UserID(c), tcID, sectionID, in); err != nil {
		if errors.Is(err, service.ErrCourseLocked) {
			return fiber.NewError(fiber.StatusConflict, "รายวิชานี้ถูกล็อกหลังส่งออกไฟล์แล้ว")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) DeleteSection(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	if err := h.Svc.Teaching.DeleteSection(c.Context(), UserID(c), tcID, sectionID); err != nil {
		if errors.Is(err, service.ErrCourseLocked) {
			return fiber.NewError(fiber.StatusConflict, "รายวิชานี้ถูกล็อกหลังส่งออกไฟล์แล้ว")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ReplaceSectionSchedules writes the full weekly schedule for one section.
// Body: [{ kind, day_of_week, start_time, end_time, room? }, ...]
// Empty array clears the schedule entirely.
func (h *TeachingHandler) ReplaceSectionSchedules(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	var body struct {
		Schedules []service.SectionSchedule `json:"schedules"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Teaching.ReplaceSectionSchedules(c.Context(), UserID(c), tcID, sectionID, body.Schedules); err != nil {
		if errors.Is(err, service.ErrCourseLocked) {
			return fiber.NewError(fiber.StatusConflict, "รายวิชานี้ถูกล็อกหลังส่งออกไฟล์แล้ว")
		}
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบ section")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) AddMakeup(c *fiber.Ctx) error {
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	var m service.MakeupSchedule
	if err := Bind(c, &m); err != nil {
		return err
	}
	if err := h.Svc.Teaching.AddMakeup(c.Context(), UserID(c), sectionID, m); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// WaiveMakeup declares "no makeup needed" for a cancelled period — same
// identity (section/date/kind) as AddMakeup, no date/time.
func (h *TeachingHandler) WaiveMakeup(c *fiber.Ctx) error {
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	var r service.WaiveMakeupRequest
	if err := Bind(c, &r); err != nil {
		return err
	}
	if err := h.Svc.Teaching.WaiveMakeup(c.Context(), UserID(c), sectionID, r); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ReplaceMakeup moves a filed makeup to a new date/time in one call, checking
// the new values before the old row is touched (see the service comment).
func (h *TeachingHandler) ReplaceMakeup(c *fiber.Ctx) error {
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	makeupID, err := uuid.Parse(c.Params("makeupId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid makeup id")
	}
	var m service.MakeupSchedule
	if err := Bind(c, &m); err != nil {
		return err
	}
	if err := h.Svc.Teaching.ReplaceMakeup(c.Context(), UserID(c), sectionID, makeupID, m); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// DeleteMakeup removes a filed makeup for the section. Service enforces that
// submitted/approved worklog rows on the vanishing date block the delete.
func (h *TeachingHandler) DeleteMakeup(c *fiber.Ctx) error {
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	makeupID, err := uuid.Parse(c.Params("makeupId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid makeup id")
	}
	if err := h.Svc.Teaching.DeleteMakeup(c.Context(), UserID(c), sectionID, makeupID); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// HolidayImpacts is the TA/lecturer per-course join: which holidays hit a
// scheduled class day, and did the lecturer file a makeup? Open to anyone who
// can already read the course (TA on the course, lecturer, staff/admin) — the
// service authz is handled implicitly since the shape of the response mirrors
// section_schedules that the reader can already fetch.
func (h *TeachingHandler) HolidayImpacts(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Holiday.ImpactsForCourse(c.Context(), tcID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// RemindLecturerAboutMakeup — TA nudges the course's lecturer(s) that a
// holiday still needs a makeup date. Throttled 1/24h per (TA, course, date).
func (h *TeachingHandler) RemindLecturerAboutMakeup(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	originalDate := c.Params("originalDate")
	var body struct {
		Note string `json:"note"`
	}
	// Empty body is fine — note is optional. Ignore parse errors that come
	// from an empty body.
	_ = c.BodyParser(&body)
	if err := h.Svc.Holiday.RemindLecturer(c.Context(), UserID(c), tcID, originalDate, body.Note); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) AddReviewDate(c *fiber.Ctx) error {
	sectionID, err := uuid.Parse(c.Params("sectionId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid section id")
	}
	var r service.LectureReview
	if err := Bind(c, &r); err != nil {
		return err
	}
	if err := h.Svc.Teaching.AddReviewDate(c.Context(), UserID(c), sectionID, r); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) ImportExcel(c *fiber.Ctx) error {
	termIDStr := c.FormValue("term_id")
	termID, err := uuid.Parse(termIDStr)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id required")
	}
	fh, err := c.FormFile("file")
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "file required")
	}
	src, err := fh.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	body, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	// REG exports are either legacy BIFF8/OLE2 or modern OOXML/ZIP.
	// Require both a supported extension and its matching container signature;
	// each reader then validates workbook contents and returns a Thai error.
	const maxImportBytes = 20 << 20 // 20 MB — registrar files run a few hundred KB
	if !((strings.HasSuffix(strings.ToLower(fh.Filename), ".xlsx") && bytes.HasPrefix(body, []byte("PK\x03\x04"))) || (strings.HasSuffix(strings.ToLower(fh.Filename), ".xls") && service.IsLegacyREGWorkbook(body))) {
		return fiber.NewError(fiber.StatusUnprocessableEntity,
			"รองรับไฟล์ REG แบบ .xls หรือ .xlsx ที่เป็นไฟล์ Excel จริงเท่านั้น")
	}
	if len(body) > maxImportBytes {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "ไฟล์ใหญ่เกิน 20 MB")
	}
	var review *service.REGReview
	if raw := c.FormValue("review"); raw != "" {
		if len(raw) > 10<<20 {
			return fiber.NewError(fiber.StatusRequestEntityTooLarge, "ข้อมูลตรวจสอบใหญ่เกินไป")
		}
		review = &service.REGReview{}
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(review); err != nil {
			return fiber.NewError(fiber.StatusUnprocessableEntity, "ข้อมูลตรวจสอบไม่ถูกต้อง")
		}
	}
	// Preview path: staff uploads to see per-course preview (new / existing /
	// missing_catalog / unmatched_officer) without touching the DB.
	if c.Query("dry_run") == "1" {
		preview, err := h.Svc.Teaching.PreviewREGReview(c.Context(), UserID(c), termID, fh.Filename, body, review)
		if err != nil {
			return err
		}
		return c.JSON(preview)
	}
	if review == nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "กรุณาตรวจสอบและยืนยันข้อมูล REG ก่อนบันทึก")
	}
	res, err := h.Svc.Teaching.CommitREGReview(c.Context(), UserID(c), termID, fh.Filename, body, review)
	if err != nil {
		return err
	}
	return c.JSON(res)
}

// ImportHistory lists past registrar-import attempts, newest first —
// TOR §3.3 ข.5. `term_id` narrows to one term; omitted, it lists across all.
func (h *TeachingHandler) ImportHistory(c *fiber.Ctx) error {
	termID, err := optUUID(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid term_id")
	}
	limit, _ := strconv.Atoi(c.Query("limit", "50"))
	out, err := h.Svc.Teaching.ListImportHistory(c.Context(), UserID(c), termID, limit)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// ImportHistoryDetail returns one import run's full code lists and warning/
// error messages, fetched separately from the list since these can run long.
func (h *TeachingHandler) ImportHistoryDetail(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Teaching.GetImportHistoryDetail(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// MergeCourseCode folds a second registrar code (with its sections) into an
// existing course — the manual open-course form's answer to "this name is
// already open under another code".
func (h *TeachingHandler) MergeCourseCode(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.MergeCodeInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.Teaching.MergeCourseCode(c.Context(), UserID(c), tcID, in); err != nil {
		if errors.Is(err, service.ErrCourseLocked) {
			return fiber.NewError(fiber.StatusConflict, "รายวิชานี้ถูกล็อกหลังส่งออกไฟล์แล้ว")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *TeachingHandler) Budget(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// A lecturer may only read their own course's budget; staff/admin see
	// all. BudgetService.Compute itself takes no actor — it is also called
	// from several admin/staff-only aggregate views (dashboards, exports)
	// that legitimately span every course, so the ownership check belongs
	// here, at this specific lecturer-reachable route, not inside Compute.
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		owns, err := h.Svc.Teaching.LecturerOwnsCourse(c.Context(), UserID(c), id)
		if err != nil {
			return err
		}
		if !owns {
			return fiber.NewError(fiber.StatusForbidden, "forbidden")
		}
	}
	snap, err := h.Svc.Budget.Compute(c.Context(), id)
	if err != nil {
		return err
	}
	return c.JSON(snap)
}

// -------------------- TA request --------------------

type TARequestHandler struct{ Svc *service.Container }

func (h *TARequestHandler) List(c *fiber.Ctx) error {
	isStaff := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	if isStaff {
		// Staff sees the full history by default so decided requests remain
		// visible; ?scope=pending (or legacy ?pending=1) narrows to submitted.
		if c.Query("scope") == "pending" || c.Query("pending") == "1" {
			out, err := h.Svc.TARequest.ListPending(c.Context())
			if err != nil {
				return err
			}
			return c.JSON(out)
		}
		out, err := h.Svc.TARequest.ListAll(c.Context())
		if err != nil {
			return err
		}
		return c.JSON(out)
	}
	uid := UserID(c)
	out, err := h.Svc.TARequest.ListForLecturer(c.Context(), uid)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// MyPending lists the requests that name the calling TA and are still waiting
// on a verdict, with what is holding each one up.
func (h *TARequestHandler) MyPending(c *fiber.Ctx) error {
	out, err := h.Svc.TARequest.ListPendingForTA(c.Context(), UserID(c))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *TARequestHandler) Detail(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.TARequest.Detail(c.Context(), id)
	if err != nil {
		return err
	}
	// Staff/admin can view anything; a lecturer, requests of a course they
	// teach NOW. Keyed on teaching_lecturers, not ta_requests.lecturer_id: a
	// lecturer taken off the course kept reading the TAs' details (and a
	// co-lecturer could not open a request someone else filed).
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		var teaches bool
		if err := h.Svc.Pool.QueryRow(c.Context(), `
			SELECT EXISTS (
			  SELECT 1 FROM ta_requests r
			  JOIN teaching_lecturers tl ON tl.teaching_course_id = r.teaching_course_id
			  WHERE r.id = $1 AND tl.lecturer_id = $2)`, id, UserID(c)).Scan(&teaches); err != nil || !teaches {
			return fiber.NewError(fiber.StatusForbidden, "forbidden")
		}
	}
	return c.JSON(out)
}

// AddSections puts more sections of the same course on a TA already on the
// request, without cancelling it (a TA may have logged hours already).
func (h *TARequestHandler) AddSections(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.AddSectionsInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	var res *service.CreateResult
	if rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		// Staff add sections for the request's own lecturer (on behalf).
		res, err = h.Svc.TARequest.AddSectionsOnBehalf(c.Context(), UserID(c), id, in)
	} else {
		res, err = h.Svc.TARequest.AddSections(c.Context(), UserID(c), id, in)
	}
	if err != nil {
		var ue *service.UserError
		if errors.As(err, &ue) {
			return err // carries its own status (409 for a frozen grad lump)
		}
		// Plain errors go through ErrorHandler too: Thai business text → 400,
		// internal/DB errors → generic 500 instead of echoing them.
		return err
	}
	return c.JSON(res)
}

// createTARequestBody is the request form's payload plus, for staff filing
// on a lecturer's behalf, the lecturer the request is for.
type createTARequestBody struct {
	service.CreateTARequestInput
	LecturerID *uuid.UUID `json:"lecturer_id,omitempty"`
}

func (h *TARequestHandler) Create(c *fiber.Ctx) error {
	var body createTARequestBody
	if err := Bind(c, &body); err != nil {
		return err
	}
	in := body.CreateTARequestInput
	actor := UserID(c)
	officer := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	var res *service.CreateResult
	var err error
	switch {
	case body.LecturerID != nil && *body.LecturerID != actor:
		// Staff filing for a lecturer who does not do it themselves.
		if !officer {
			return fiber.NewError(fiber.StatusForbidden, "forbidden")
		}
		res, err = h.Svc.TARequest.CreateOnBehalf(c.Context(), actor, *body.LecturerID, in)
	case rbac.Has(Roles(c), rbac.RoleLecturer):
		res, err = h.Svc.TARequest.Create(c.Context(), actor, in)
	default:
		return fiber.NewError(fiber.StatusBadRequest, "กรุณาเลือกอาจารย์ผู้สอนที่ต้องการส่งคำขอแทน")
	}
	if err != nil {
		// ErrorHandler, not a blanket 400: business refusals keep their Thai
		// text and status, while a DB/driver failure must not be echoed raw.
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(res)
}

func (h *TARequestHandler) EditInput(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	load := h.Svc.TARequest.EditInput
	if rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		load = h.Svc.TARequest.EditInputOnBehalf
	}
	in, err := load(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(in)
}

func (h *TARequestHandler) Edit(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.CreateTARequestInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	edit := h.Svc.TARequest.Edit
	if rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		edit = h.Svc.TARequest.EditOnBehalf
	}
	result, err := edit(c.Context(), UserID(c), id, in)
	if err != nil {
		return err
	}
	return c.JSON(result)
}

// Cancel — POST /ta-requests/:id/cancel — withdraws the caller's own request.
// TARequestService.Cancel is the single source of truth for whether this is
// currently allowed (ownership, status, no work_logs yet); this handler does
// no additional gating of its own.
func (h *TARequestHandler) Cancel(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	cancel := h.Svc.TARequest.Cancel
	if rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		cancel = h.Svc.TARequest.CancelOnBehalf // for the request's own lecturer
	}
	if err := cancel(c.Context(), UserID(c), id); err != nil {
		// See Create: ErrorHandler maps UserError/Thai text to 4xx and anything
		// internal to a generic 500 without leaking it.
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ListAssignmentWorkloadsForTA — GET /teaching-courses/:tcId/ta/:taId/workload
// Staff/admin only (see router.go). Lists every assignment a TA holds in one
// course with its current declared workload, so the staff correction UI can
// resolve which assignment(s) to edit and pre-fill their values.
func (h *TARequestHandler) ListAssignmentWorkloadsForTA(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid teaching course id")
	}
	taID, err := uuid.Parse(c.Params("taId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid ta id")
	}
	out, err := h.Svc.TARequest.ListAssignmentsForTAInCourse(c.Context(), taID, tcID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// UpdateAssignmentWorkload — PATCH /assignments/:id/workload
// Staff/admin only (see router.go). The correction path
// TARequestService.Cancel's own error message points at
// ("กรุณาติดต่อเจ้าหน้าที่เพื่อดำเนินการ") but that, until now, had no tool.
func (h *TARequestHandler) UpdateAssignmentWorkload(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.WorkloadInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.TARequest.UpdateAssignmentWorkload(c.Context(), UserID(c), id, in); err != nil {
		return err // see Create
	}
	return c.JSON(fiber.Map{"ok": true})
}

// PreviewConflicts previews the schedule-conflict verdict for a TA against
// every section of a teaching course. Used by the lecturer's request form to
// flag conflicts inline at TA-picking time (instead of at submit time).
func (h *TARequestHandler) PreviewConflicts(c *fiber.Ctx) error {
	taID, err := uuid.Parse(c.Query("ta_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid ta_id")
	}
	tcID, err := uuid.Parse(c.Query("teaching_course_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid teaching_course_id")
	}
	// This route is lecturer-only (router.go), and PreviewConflicts itself
	// takes no actor — without this, any lecturer could probe another
	// course's schedule-conflict data for an arbitrary TA by teaching_course_id.
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		owns, err := h.Svc.Teaching.LecturerOwnsCourse(c.Context(), UserID(c), tcID)
		if err != nil {
			return err
		}
		if !owns {
			return fiber.NewError(fiber.StatusForbidden, "forbidden")
		}
	}
	out, err := h.Svc.TARequest.PreviewConflicts(c.Context(), taID, tcID)
	if err != nil {
		return err // see Create — never echo a raw internal error as the 500 body
	}
	response := fiber.Map{"conflicts": out}
	if c.Query("include_schedule") == "1" {
		details, err := h.Svc.TARequest.PreviewConflictSchedule(c.Context(), taID, tcID)
		if err != nil {
			return err
		}
		response["schedule"] = details
	}
	return c.JSON(response)
}

// Candidates lists selectable TAs for a course's request form, each with their
// approved-course count + at-quota flag so the picker can exclude full TAs.
func (h *TARequestHandler) Candidates(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Query("teaching_course_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid teaching_course_id")
	}
	// A lecturer may only browse candidates for their own course (names,
	// emails, approved-course counts) — staff/admin see all. Candidates
	// itself takes no actor, same reasoning as PreviewConflicts above.
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		owns, err := h.Svc.Teaching.LecturerOwnsCourse(c.Context(), UserID(c), tcID)
		if err != nil {
			return err
		}
		if !owns {
			return fiber.NewError(fiber.StatusForbidden, "forbidden")
		}
	}
	// Cached pre-search clients still expect a complete collection. New clients
	// always send limit or ids, so a backend-first rollout remains compatible.
	if c.Query("limit") == "" && c.Query("q") == "" && c.Query("ids") == "" && c.Query("offset") == "" {
		out, err := h.Svc.TARequest.Candidates(c.Context(), tcID)
		if err != nil {
			return err
		}
		return c.JSON(fiber.Map{"items": out, "has_more": false})
	}
	limit, err := strconv.Atoi(c.Query("limit", "30"))
	if err != nil || limit < 1 || limit > 100 {
		return fiber.NewError(fiber.StatusBadRequest, "limit must be 1..100")
	}
	offset, err := strconv.Atoi(c.Query("offset", "0"))
	if err != nil || offset < 0 || offset > 100000 {
		return fiber.NewError(fiber.StatusBadRequest, "invalid offset")
	}
	f := service.CandidateFilter{Search: c.Query("q"), Limit: limit + 1, Offset: offset}
	if len(f.Search) > 300 {
		return fiber.NewError(fiber.StatusBadRequest, "search too long")
	}
	if raw := c.Query("ids"); raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) > 100 {
			return fiber.NewError(fiber.StatusBadRequest, "too many ids")
		}
		for _, part := range parts {
			id, parseErr := uuid.Parse(part)
			if parseErr != nil {
				return fiber.NewError(fiber.StatusBadRequest, "invalid candidate id")
			}
			f.IDs = append(f.IDs, id)
		}
		f.Search, f.Limit, f.Offset = "", 100, 0
	}
	out, err := h.Svc.TARequest.Candidates(c.Context(), tcID, f)
	if err != nil {
		return err
	}
	hasMore := len(f.IDs) == 0 && len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	return c.JSON(fiber.Map{"items": out, "has_more": hasMore})
}

func (h *TARequestHandler) ListWindows(c *fiber.Ctx) error {
	var termID *uuid.UUID
	if v := c.Query("term_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			termID = &id
		}
	}
	out, err := h.Svc.TARequest.ListWindows(c.Context(), termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *TARequestHandler) UpsertWindow(c *fiber.Ctx) error {
	var w service.Window
	if err := Bind(c, &w); err != nil {
		return err
	}
	out, err := h.Svc.TARequest.UpsertWindow(c.Context(), UserID(c), w)
	if err != nil {
		return err
	}
	// Mail lecturers now if the window is already live, rather than at the
	// next hourly tick. Detached from the request: dozens of SMTP round trips
	// must not hold the save open, and the ledger makes a concurrent tick safe.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if _, err := h.Svc.TARequest.SweepWindowNotices(ctx); err != nil {
			log.Printf("ta_window_notice: post-save sweep: %v", err)
		}
	}()
	return c.JSON(out)
}

// WindowReadiness backs the "ready to notify lecturers" panel next to the
// window list: who the mail will reach, and the course data still missing.
func (h *TARequestHandler) WindowReadiness(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid term_id")
	}
	out, err := h.Svc.TARequest.WindowReadiness(c.Context(), termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *TARequestHandler) DeleteWindow(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.TARequest.DeleteWindow(c.Context(), UserID(c), id); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// -------------------- Docs --------------------

type DocsHandler struct{ Svc *service.Container }

func (h *DocsHandler) GetProfile(c *fiber.Ctx) error {
	p, err := h.Svc.Docs.GetProfile(c.Context(), UserID(c))
	if err != nil {
		return c.JSON(nil)
	}
	return c.JSON(p)
}

func (h *DocsHandler) UpsertProfile(c *fiber.Ctx) error {
	var p service.TAProfile
	if err := Bind(c, &p); err != nil {
		return err
	}
	if err := h.Svc.Docs.UpsertProfile(c.Context(), UserID(c), p); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// RecordPdpaConsent is called by the PdpaConsentModal on the frontend before
// UpsertProfile will accept a submission — see that function's own consent
// check for why this is not merely a UI nicety.
func (h *DocsHandler) RecordPdpaConsent(c *fiber.Ctx) error {
	if err := h.Svc.Docs.RecordPdpaConsent(c.Context(), UserID(c), c.IP(), c.Get("User-Agent")); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

type revealCitizenIDReq struct {
	Code string `json:"code" validate:"required"`
}

// RevealCitizenID lets a TA see their own full citizen ID on /account/my-data
// — the PDPA "view my data" access right. Password-gated (same step-up-auth
// pattern MFAHandler.Disable/RegenerateRecoveryCodes use) rather than free on
// any authenticated request, since it decrypts and returns the one field this
// codebase otherwise treats as write-only. Reuses RevealCitizenID's existing
// audited path with actor == target == the caller themselves.
func (h *DocsHandler) RevealCitizenID(c *fiber.Ctx) error {
	var in revealCitizenIDReq
	if err := Bind(c, &in); err != nil {
		return err
	}
	uid := UserID(c)
	if err := h.Svc.MFA.VerifyStepUp(c.Context(), uid, in.Code); err != nil {
		return err
	}
	nationalID, err := h.Svc.Docs.RevealCitizenID(c.Context(), uid, uid, "self-service PDPA data access")
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"national_id": nationalID})
}

func (h *DocsHandler) ListDocs(c *fiber.Ctx) error {
	out, err := h.Svc.Docs.ListForUser(c.Context(), UserID(c))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *DocsHandler) UploadDoc(c *fiber.Ctx) error {
	kind := c.FormValue("kind")
	fh, err := c.FormFile("file")
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "file required")
	}
	src, err := fh.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	id, err := h.Svc.Docs.Upload(c.Context(), UserID(c), kind, fh.Filename, fh.Header.Get("Content-Type"), fh.Size, src)
	if err != nil {
		// Return the error as-is so ErrorHandler can honour a UserError's own
		// status. Wrapping everything in StatusBadRequest flattened the
		// distinctions the upload path is careful to make: a virus detection
		// (422) and "the scanner is down, try again" (503) both arrived as 400,
		// so a client could not tell a rejected file from an outage.
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
}

// CreditorFormPDF renders the filled creditor form from the posted payload so
// the TA can preview it in an <iframe> before confirming.
//
// POST, not GET, because the body carries the data: nothing sensitive is
// stored, so there is no server-side state to render from (see migration
// 0047). That also keeps the national ID and account number out of the URL,
// out of history, and out of access logs.
//
// ?grid=1 overlays a calibration grid on the caller's own preview — it draws
// over data the caller just submitted, so it leaks nothing.
func (h *DocsHandler) CreditorFormPDF(c *fiber.Ctx) error {
	var in service.TAProfile
	if err := Bind(c, &in); err != nil {
		return err
	}
	grid := c.Query("grid") == "1"
	body, name, err := h.Svc.Docs.BuildCreditorFormPDF(c.Context(), UserID(c), in,
		h.Svc.Cfg.CreditorTemplatePath, h.Svc.Cfg.FontDir, grid)
	if err != nil {
		return err
	}
	c.Set("Content-Type", "application/pdf")
	c.Set("Content-Disposition", contentDisposition("inline", name))
	c.Set("X-Content-Type-Options", "nosniff")
	// Never let a browser or intermediary cache a PDF containing PII.
	c.Set("Cache-Control", "no-store")
	return c.Send(body)
}

// ConfirmCreditorForm renders the PDF from the posted payload and attaches it
// as the TA's creditor_form document (superseding any prior version), so the
// review pipeline treats it identically to a manually-uploaded file.
func (h *DocsHandler) ConfirmCreditorForm(c *fiber.Ctx) error {
	var in service.TAProfile
	if err := Bind(c, &in); err != nil {
		return err
	}
	id, err := h.Svc.Docs.AttachGeneratedCreditorForm(c.Context(), UserID(c), in,
		h.Svc.Cfg.CreditorTemplatePath, h.Svc.Cfg.FontDir)
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
}

// BlankCreditorForm serves the untouched PDF template so a TA who doesn't
// trust the overlay can print, fill by hand, and upload manually. No PII;
// safe to serve without cache-control headers.
func (h *DocsHandler) BlankCreditorForm(c *fiber.Ctx) error {
	c.Set("Content-Type", "application/pdf")
	c.Set("Content-Disposition", contentDisposition("attachment", "creditor_form_blank.pdf"))
	return c.SendFile(h.Svc.Cfg.CreditorTemplatePath)
}

func (h *DocsHandler) Download(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// Ownership first: answering 410 "purged" before the permission check told
	// any logged-in user that a given document id exists and whose retention
	// clock ran out.
	//
	// Owner only. Staff used to be let through here too, which returned the
	// original, unwatermarked ID card / bank book / signature with no password
	// and no copy limit — around every control of the review path
	// (docs_review.go: password, maxDocDownloads, PreviewWatermarked). Staff
	// read documents through /ta-review/... instead; nothing in the UI calls
	// this route for anyone but the TA themselves.
	var owner uuid.UUID
	if err := h.Svc.Pool.QueryRow(c.Context(),
		`SELECT user_id FROM ta_documents WHERE id = $1`, id).Scan(&owner); err != nil || owner != UserID(c) {
		return fiber.NewError(fiber.StatusForbidden, "ไม่มีสิทธิ์เข้าถึงเอกสารนี้")
	}
	// Retention-policy guard: if the file has been purged from disk (7 days
	// past approval), fail fast with 410 before trying to open a stale path.
	deleted, err := h.Svc.Docs.IsFileDeleted(c.Context(), id)
	if err != nil {
		return err
	}
	if deleted {
		return fiber.NewError(fiber.StatusGone, "ไฟล์ถูกลบตามระยะเวลาเก็บรักษาที่กำหนดแล้ว")
	}
	rc, filename, mime, ownerID, err := h.Svc.Docs.OpenStored(c.Context(), id)
	if err != nil {
		return err
	}
	defer rc.Close()

	// Re-checked against the row OpenStored resolved (belt and braces).
	caller := UserID(c)
	if caller != ownerID {
		return fiber.NewError(fiber.StatusForbidden, "ไม่มีสิทธิ์เข้าถึงเอกสารนี้")
	}
	body, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	// Inline, for the TA's "ดูไฟล์ที่ส่ง" check; browsers will download
	// anything they can't render. `Content-Disposition: inline` gives them
	// the choice while still setting a filename for downloads.
	c.Set("Content-Type", firstNonEmpty(mime, "application/octet-stream"))
	c.Set("Content-Disposition", contentDisposition("inline", filename))
	c.Set("X-Content-Type-Options", "nosniff")
	// The TA re-opens their own ID card / bank book here to check it; a shared
	// computer's browser cache must not keep a copy.
	c.Set("Cache-Control", "no-store")
	return c.Send(body)
}

// History returns the full submission trail for a TA (all profile snapshots +
// all documents including superseded ones). Staff-only.
func (h *DocsHandler) History(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	hist, err := h.Svc.Docs.GetHistory(c.Context(), uid)
	if err != nil {
		return err
	}
	return c.JSON(hist)
}

// SelfHistory returns the caller's own submission history. Lets a TA review
// what they've submitted across rounds without exposing it to peers.
func (h *DocsHandler) SelfHistory(c *fiber.Ctx) error {
	hist, err := h.Svc.Docs.GetHistory(c.Context(), UserID(c))
	if err != nil {
		return err
	}
	return c.JSON(hist)
}

func (h *DocsHandler) ListPending(c *fiber.Ctx) error {
	out, err := h.Svc.Docs.ListReview(c.Context(), c.Query("status"))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *DocsHandler) ListDocsForUser(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	docs, err := h.Svc.Docs.ListForUser(c.Context(), uid)
	if err != nil {
		return err
	}
	prof, _ := h.Svc.Docs.GetProfile(c.Context(), uid)
	return c.JSON(fiber.Map{
		"documents": docs,
		"profile":   prof,
	})
}

func (h *DocsHandler) ReviewProfile(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Approve bool   `json:"approve"`
		Reason  string `json:"reason" validate:"omitempty,max=500"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Docs.ReviewProfile(c.Context(), UserID(c), uid, body.Approve, body.Reason); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *DocsHandler) ReviewDoc(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Approve bool   `json:"approve"`
		Reason  string `json:"reason" validate:"omitempty,max=500"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Docs.Review(c.Context(), UserID(c), id, body.Approve, body.Reason); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ApproveAll approves all three required docs + the profile in one shot and
// returns a one-shot ZIP-download token so the FE can trigger auto-download
// via same-tab navigation (no popup blocker).
func (h *DocsHandler) ApproveAll(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	res, err := h.Svc.Docs.ApproveAll(c.Context(), UserID(c), uid)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{
		"ok":            true,
		"approved_docs": res.ApprovedDocIDs,
		"zip_token":     res.ZipToken,
	})
}

// RejectBatch rejects a list of {doc_id, reason} entries in a single tx and
// flips the profile to needs_fix so the TA can re-upload just the flagged
// files. Reasons are required per file.
func (h *DocsHandler) RejectBatch(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Items []service.RejectItem `json:"items" validate:"required,dive"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Docs.RejectBatch(c.Context(), UserID(c), uid, body.Items); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// MintZipToken lets an officer re-download the approved-docs ZIP later from
// the "approved" bucket in the review UI. Fresh token per call, TTL 60s.
// Officer must re-confirm their password because the ZIP contains PII
// (national ID + bank account) and this endpoint is reachable long after
// the original approval action.
// MintAllApprovedZipToken gates the bulk download behind the officer's password
// and returns how many TAs the resulting file will cover, so the UI can say so
// before the download starts.
//
// user_ids is required: the TAs the officer approved on the screen in front of
// them. See MintAllApprovedZipToken for why there is no "everyone" default.
func (h *DocsHandler) MintAllApprovedZipToken(c *fiber.Ctx) error {
	var body struct {
		Code    string      `json:"code" validate:"required"`
		UserIDs []uuid.UUID `json:"user_ids" validate:"required,dive,required"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	token, taCount, err := h.Svc.Docs.MintAllApprovedZipToken(
		c.Context(), UserID(c), body.Code, body.UserIDs)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"zip_token": token, "ta_count": taCount})
}

// DownloadAllZip serves the bulk bundle. The token was minted against
// uuid.Nil, so ConsumeZipToken's owner binding only matches here — a bulk token
// cannot be redirected at the single-TA route, and vice versa.
func (h *DocsHandler) DownloadAllZip(c *fiber.Ctx) error {
	token := c.Query("token")
	if token == "" {
		return fiber.NewError(fiber.StatusBadRequest, "token required")
	}
	docIDs, err := h.Svc.Docs.ConsumeZipToken(token, UserID(c), uuid.Nil)
	if err != nil {
		return err
	}
	taCount := h.Svc.Docs.CountTAsInDocs(c.Context(), docIDs)
	// No ClaimZipDownload here: the bulk pull is exempt from the per-TA quota (it
	// would otherwise spend everyone's allowance at once).
	//
	// It IS recorded as a hand-off, which is a different thing from being counted —
	// BuildAllApprovedBundle does that itself, deliberately, so this route cannot
	// serve documents without recording that they left.
	body, name, err := h.Svc.Docs.BuildAllApprovedBundle(c.Context(), UserID(c), docIDs, taCount)
	if err != nil {
		return err
	}
	if strings.HasSuffix(name, ".pdf") {
		c.Set("Content-Type", "application/pdf")
	} else {
		c.Set("Content-Type", "application/zip")
	}
	c.Set("Content-Disposition", contentDisposition("attachment", name))
	c.Set("Cache-Control", "no-store")
	return c.Send(body)
}

func (h *DocsHandler) MintZipToken(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Code string `json:"code" validate:"required"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	token, err := h.Svc.Docs.MintZipToken(c.Context(), UserID(c), uid, body.Code)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"zip_token": token})
}

// DownloadZip consumes the one-shot token minted by ApproveAll (or
// MintZipToken) and streams a ZIP of the three approved documents. The zip
// contents are the raw originals — no watermark — because this is the audit
// copy the officer keeps offline.
func (h *DocsHandler) DownloadZip(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	token := c.Query("token")
	if token == "" {
		return fiber.NewError(fiber.StatusBadRequest, "token required")
	}
	docIDs, err := h.Svc.Docs.ConsumeZipToken(token, UserID(c), uid)
	if err != nil {
		return err
	}
	body, name, err := h.Svc.Docs.BuildDocsZip(c.Context(), docIDs)
	if err != nil {
		return err
	}
	// Spend one of the round's allowed downloads. After the build so a failed
	// build costs nothing, and before the send so the bytes never leave when
	// the allowance is gone.
	if err := h.Svc.Docs.ClaimZipDownload(c.Context(), UserID(c), uid); err != nil {
		return err
	}
	// The bundle is normally a single merged PDF now; it falls back to a ZIP
	// when a set contains a pre-PDF-only image. Derive the type from what was
	// actually produced — a merged PDF served as application/zip downloads as
	// an unopenable archive.
	if strings.HasSuffix(name, ".pdf") {
		c.Set("Content-Type", "application/pdf")
	} else {
		c.Set("Content-Type", "application/zip")
	}
	c.Set("Content-Disposition", contentDisposition("attachment", name))
	c.Set("Cache-Control", "no-store")
	return c.Send(body)
}

// PreviewWatermarked serves a doc file with an officer-identifying watermark
// baked into the render, so a screenshot or download-from-preview leaks the
// officer's identity. Download endpoint (audit copy) is unwatermarked.
func (h *DocsHandler) PreviewWatermarked(c *fiber.Ctx) error {
	uid, err := uuid.Parse(c.Params("userId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	docID, err := uuid.Parse(c.Params("docId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid doc id")
	}
	meta, err := h.Svc.Docs.LoadPreviewMeta(c.Context(), docID)
	if err != nil {
		return err
	}
	if meta.OwnerID != uid {
		return fiber.NewError(fiber.StatusBadRequest, "doc does not belong to user")
	}
	if meta.FileDeletedAt != nil {
		return fiber.NewError(fiber.StatusGone, "ไฟล์ถูกลบตามระยะเวลาเก็บรักษาที่กำหนดแล้ว")
	}
	rc, err := h.Svc.Docs.OpenByKey(meta.StorageKey)
	if err != nil {
		return err
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	caller := UserID(c)
	// This route is adminOrStaff-only (router.go) — the visitor is always
	// someone other than the document's owner, so every call is a "PII read
	// back out" event in the same sense citizen_id.go's RevealCitizenID
	// already treats that way. The watermark below traces a LEAKED copy back
	// to the viewer; this traces the VIEW itself, queryable from the audit
	// log without needing the leaked file in hand.
	if err := h.Svc.Auditor.Log(c.Context(), audit.Entry{
		ActorID: &caller, Action: "ta_doc.view_watermarked", Entity: "ta_document", EntityID: docID.String(),
		IP: c.IP(), UserAgent: c.Get("User-Agent"),
	}); err != nil {
		return err
	}
	email, err := h.Svc.Docs.LookupEmail(c.Context(), caller)
	if err != nil {
		return err
	}
	text := email + " | " + time.Now().Format("2006-01-02 15:04")
	if meta.Superseded {
		text = "SUPERSEDED (round " + strconv.Itoa(meta.Round) + ") | " + text
	}
	stamped, outMime, err := watermark.Apply(body, meta.MIME, text)
	if err != nil {
		// Files uploaded before the upload-time check (DEF-002) can still be
		// unreadable: say so instead of "ระบบขัดข้อง", so the officer rejects
		// the document and the TA uploads it again.
		log.Printf("preview watermark %s: %v", meta.Filename, err)
		return fiber.NewError(fiber.StatusUnprocessableEntity,
			"ไฟล์นี้เสียหายหรือเปิดอ่านไม่ได้ กรุณาส่งกลับให้ผู้ช่วยสอนอัปโหลดใหม่")
	}
	c.Set("Content-Type", outMime)
	c.Set("Content-Disposition", contentDisposition("inline", meta.Filename))
	c.Set("Cache-Control", "private, no-store")
	c.Set("X-Content-Type-Options", "nosniff")
	return c.Send(stamped)
}

// -------------------- Workload / class schedule --------------------

type WorkloadHandler struct{ Svc *service.Container }

func (h *WorkloadHandler) ListClasses(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id required")
	}
	out, err := h.Svc.Workload.ListClasses(c.Context(), UserID(c), termID)
	if err != nil {
		return err
	}
	// The lock ships with the data so the page can render read-only instead of
	// letting the TA edit for a minute and then fail on save.
	reason, err := h.Svc.Workload.OwnScheduleLockedReason(c.Context(), UserID(c), termID)
	if err != nil {
		return err
	}
	access, err := h.Svc.Workload.ScheduleChangeAccess(c.Context(), UserID(c), termID)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"blocks": out, "locked": reason != "", "lock_reason": reason, "appointment_issued": access.AppointmentIssued, "can_request_change": access.CanRequest, "can_cancel_change": access.CanCancel, "change_lock_reason": access.Reason, "needs_schedule_resubmission": access.NeedsResubmission, "schedule_resubmission_id": access.ResubmissionID})
}

// ListClassesForTA / ReplaceClassesForTA — staff view and correct a TA's
// timetable (GET/PUT /users/:id/schedule?term_id=). The TA's own save refuses
// to remove classes once a request is approved; this is the sanctioned path
// for a real change, audited under the staff member.
func (h *WorkloadHandler) ListClassesForTA(c *fiber.Ctx) error {
	taID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id required")
	}
	out, err := h.Svc.Workload.ListClasses(c.Context(), taID, termID)
	if err != nil {
		return err
	}
	reason, err := h.Svc.Workload.ScheduleLockedReason(c.Context(), taID, termID)
	if err != nil {
		return err
	}
	if reason == "" {
		if issued, e := h.Svc.Workload.ScheduleChangeAccess(c.Context(), taID, termID); e != nil {
			return e
		} else if issued.AppointmentIssued {
			reason = "ออกใบแต่งตั้งแล้ว กรุณาตรวจคำร้องแก้ไขตารางเรียนในศูนย์ช่วยเหลือ"
		}
	}
	return c.JSON(fiber.Map{"blocks": out, "locked": reason != "", "lock_reason": reason})
}

func (h *WorkloadHandler) ReplaceClassesForTA(c *fiber.Ctx) error {
	taID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id required")
	}
	var blocks []service.ClassBlock
	if err := c.BodyParser(&blocks); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid body")
	}
	if err := h.Svc.Workload.ReplaceClassesForTA(c.Context(), UserID(c), taID, termID, blocks); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true, "count": len(blocks)})
}

func (h *WorkloadHandler) ReplaceClasses(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id required")
	}
	// Bind doesn't apply here: the body is a bare JSON array, and
	// validator.Struct requires a struct (or pointer to one) — passed a slice
	// it returns InvalidValidationError, which Bind would surface as a
	// blanket "invalid body" for every request, valid or not.
	var blocks []service.ClassBlock
	if err := c.BodyParser(&blocks); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid body")
	}
	// confirm=1 is the TA accepting the impact the previous attempt listed
	// (status 428) — sessions of an approved assignment the new timetable clashes with.
	if err := h.Svc.Workload.SaveOwnClasses(c.Context(), UserID(c), termID, blocks, c.QueryBool("confirm")); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true, "count": len(blocks)})
}

// -------------------- Work logs --------------------

type WorkLogHandler struct{ Svc *service.Container }

func (h *WorkLogHandler) Generate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.WorkLog.Generate(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *WorkLogHandler) PayRate(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.WorkLog.PayRateFor(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *WorkLogHandler) List(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	out, err := h.Svc.WorkLog.List(c.Context(), UserID(c), id, privileged)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *WorkLogHandler) Upsert(c *fiber.Ctx) error {
	var w service.WorkLog
	if err := Bind(c, &w); err != nil {
		return err
	}
	// Always trust the URL param for the assignment id — never the body — so a
	// TA cannot target another TA's assignment by forging the payload.
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	w.AssignmentID = id
	wid, err := h.Svc.WorkLog.Upsert(c.Context(), UserID(c), w)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"id": wid})
}

func (h *WorkLogHandler) Submit(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// months (["YYYY-MM", …]) is the TA's pick in the send dialog; no body or
	// an empty list sends every open month. Same swallowed-parse reasoning as
	// Approve below: an empty-body POST must keep meaning "all".
	var body struct {
		Months []string `json:"months"`
	}
	_ = c.BodyParser(&body)
	if err := h.Svc.WorkLog.Submit(c.Context(), UserID(c), id, body.Months...); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *WorkLogHandler) Approve(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// year_month ("YYYY-MM") scopes the decision to one month; absent = all
	// submitted rows (legacy behaviour, still used by staff bulk tools). The
	// parse error is intentionally swallowed — callers that send no body at
	// all (or the wrong content-type) still get that "all rows" behaviour, so
	// this can't become Bind: Bind would 400 on exactly the empty-body calls
	// this endpoint is meant to accept. Format is still checked downstream by
	// WorkLog.Approve's own validateYearMonth.
	var body struct {
		YearMonth string `json:"year_month"`
		Reason    string `json:"reason"`
	}
	_ = c.BodyParser(&body)
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	if err := h.Svc.WorkLog.Approve(c.Context(), UserID(c), id, body.YearMonth, privileged, body.Reason); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ApproveBatch — POST /worklog/approve-batch — approve several assignments in
// ONE transaction. The lecturer's "อนุมัติทั้งคนนี้" covers a TA who helps with
// several sections; looping over the single-assignment endpoint left them
// half-approved whenever the second call was refused.
func (h *WorkLogHandler) ApproveBatch(c *fiber.Ctx) error {
	var body struct {
		AssignmentIDs []string `json:"assignment_ids" validate:"required,min=1,dive,uuid4"`
		YearMonth     string   `json:"year_month" validate:"omitempty,datetime=2006-01"`
		Reason        string   `json:"reason"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if len(body.AssignmentIDs) == 0 {
		return fiber.NewError(fiber.StatusBadRequest, "assignment_ids required")
	}
	// A cap on the batch: this is one transaction holding an advisory lock per
	// course, and an unbounded list would hold it for as long as the caller
	// cared to make it.
	if len(body.AssignmentIDs) > 100 {
		return fiber.NewError(fiber.StatusBadRequest, "assignment_ids: มากเกินไป (สูงสุด 100)")
	}
	ids := make([]uuid.UUID, 0, len(body.AssignmentIDs))
	for _, raw := range body.AssignmentIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "invalid assignment id: "+raw)
		}
		ids = append(ids, id)
	}
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	if err := h.Svc.WorkLog.ApproveMany(c.Context(), UserID(c), ids, body.YearMonth, privileged, body.Reason); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ReviewEdit — POST /worklogs/:logId/review-edit — the lecturer corrects the
// clock/hours of a submitted sitting (every co-taught copy) with a reason.
func (h *WorkLogHandler) ReviewEdit(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("logId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		StartTime string  `json:"start_time" validate:"required"`
		EndTime   string  `json:"end_time" validate:"required"`
		Hours     float64 `json:"hours" validate:"gt=0"`
		Reason    string  `json:"reason" validate:"required,max=1000"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	if err := h.Svc.WorkLog.LecturerAdjust(c.Context(), UserID(c), privileged, service.LecturerAdjustInput{
		LogID: id, StartTime: body.StartTime, EndTime: body.EndTime, Hours: body.Hours, Reason: body.Reason,
	}); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ReviewCut — POST /worklogs/:logId/review-cut — the lecturer removes a
// submitted sitting from the claim, with a reason the TA sees.
func (h *WorkLogHandler) ReviewCut(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("logId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Reason string `json:"reason" validate:"required,max=1000"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	if err := h.Svc.WorkLog.LecturerCut(c.Context(), UserID(c), privileged, id, body.Reason); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// Changes — GET /assignments/:id/worklog/changes — lecturer corrections to
// this assignment's rows, for the review screen and the TA's own page.
func (h *WorkLogHandler) Changes(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	out, err := h.Svc.WorkLog.ListChanges(c.Context(), UserID(c), id, privileged)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *WorkLogHandler) PendingReports(c *fiber.Ctx) error {
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	out, err := h.Svc.WorkLog.ListPending(c.Context(), UserID(c), privileged)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// ApprovalHistory — GET /teaching-courses/:id/approval-history — the
// lecturer's own approve/reject actions for a single course, newest first.
// Backs the "ประวัติการอนุมัติ" panel on the reports page.
func (h *WorkLogHandler) ApprovalHistory(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.WorkLog.ListApprovalHistory(c.Context(), UserID(c), tcID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// StaffListByCourse — GET /staff/courses/:tcId/worklogs — every TA's entries.
func (h *WorkLogHandler) StaffListByCourse(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// A lecturer may only read their own course's rows; staff/admin see all.
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		owns, err := h.Svc.Teaching.LecturerOwnsCourse(c.Context(), UserID(c), tcID)
		if err != nil {
			return err
		}
		if !owns {
			return fiber.NewError(fiber.StatusForbidden, "forbidden")
		}
	}
	out, err := h.Svc.WorkLog.StaffListByCourse(c.Context(), tcID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// StaffListAssignments — GET /staff/courses/:tcId/assignments — approved
// (TA × section) slots for the editor's add-row picker.
func (h *WorkLogHandler) StaffListAssignments(c *fiber.Ctx) error {
	tcID, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// A lecturer may only read their own course's rows; staff/admin see all.
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		owns, err := h.Svc.Teaching.LecturerOwnsCourse(c.Context(), UserID(c), tcID)
		if err != nil {
			return err
		}
		if !owns {
			return fiber.NewError(fiber.StatusForbidden, "forbidden")
		}
	}
	out, err := h.Svc.WorkLog.StaffListAssignments(c.Context(), tcID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// StaffUpsert — PUT /staff/worklogs — edit or add a row on any TA's behalf.
func (h *WorkLogHandler) StaffUpsert(c *fiber.Ctx) error {
	// password/reason ride alongside the work log fields; they are required
	// only when the row being edited is already approved (the service decides).
	var in struct {
		service.WorkLog
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	if err := Bind(c, &in); err != nil {
		return err
	}
	// No hours in the name of a deactivated TA (see EnsureAssignmentTAActive).
	if err := h.Svc.TARequest.EnsureAssignmentTAActive(c.Context(), in.WorkLog.ID, in.WorkLog.AssignmentID); err != nil {
		return err
	}
	// Staff/admin may edit any course; a lecturer only their own, enforced in
	// the service so the rule survives a future caller.
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	id, err := h.Svc.WorkLog.StaffUpsert(c.Context(), UserID(c), privileged, in.WorkLog,
		&service.EditStepUp{Code: in.Code, Reason: in.Reason})
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"id": id})
}

// StaffDelete — DELETE /staff/worklogs/:id — remove a draft/rejected row.
// Delete removes a single work_log row owned by the calling TA. The URL uses
// the log id under the /assignments prefix so the same collection namespace is
// reused; the handler ignores the :id param and trusts the log's own owner
// check in the service layer.
func (h *WorkLogHandler) Delete(c *fiber.Ctx) error {
	logID, err := uuid.Parse(c.Params("logId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid log id")
	}
	if err := h.Svc.WorkLog.Delete(c.Context(), UserID(c), logID); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *WorkLogHandler) StaffDelete(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	if err := h.Svc.WorkLog.StaffDelete(c.Context(), UserID(c), privileged, id); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *WorkLogHandler) Reject(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Reason    string `json:"reason" validate:"required,max=500"`
		YearMonth string `json:"year_month" validate:"omitempty,datetime=2006-01"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	if err := h.Svc.WorkLog.Reject(c.Context(), UserID(c), id, body.Reason, body.YearMonth, privileged); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// -------------------- TA review schedules --------------------

// ListTAReviewSchedules — GET /assignments/:id/review-schedules
func (h *WorkLogHandler) ListTAReviewSchedules(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.WorkLog.ListTAReviewSchedules(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// ScheduleBusy — GET /assignments/:id/schedule-busy — the TA's occupied weekly
// slots (class timetable + teaching + review) for the review-editor overlap preview.
func (h *WorkLogHandler) ScheduleBusy(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.WorkLog.ScheduleBusyBlocks(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// AddTAReviewSchedule — POST /assignments/:id/review-schedules
func (h *WorkLogHandler) AddTAReviewSchedule(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var in service.TAReviewScheduleInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	rsID, err := h.Svc.WorkLog.AddTAReviewSchedule(c.Context(), UserID(c), id, in)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"id": rsID})
}

// UpdateTAReviewSchedule — PATCH /assignments/:id/review-schedules/:rsId
func (h *WorkLogHandler) UpdateTAReviewSchedule(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	rsID, err := uuid.Parse(c.Params("rsId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid rs id")
	}
	var in service.TAReviewScheduleInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.WorkLog.UpdateTAReviewSchedule(c.Context(), UserID(c), id, rsID, in); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// DeleteTAReviewSchedule — DELETE /assignments/:id/review-schedules/:rsId
func (h *WorkLogHandler) DeleteTAReviewSchedule(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	rsID, err := uuid.Parse(c.Params("rsId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid rs id")
	}
	if err := h.Svc.WorkLog.DeleteTAReviewSchedule(c.Context(), UserID(c), id, rsID); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// -------------------- Notify --------------------

type NotifyHandler struct{ Svc *service.Container }

func (h *NotifyHandler) List(c *fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "20"))
	unreadOnly := c.Query("unread") == "1" || c.Query("unread") == "true"
	out, err := h.Svc.Notify.List(c.Context(), UserID(c), limit, unreadOnly)
	if err != nil {
		return err
	}
	// Stored in Thai (the same text went out by e-mail); shown in the
	// reader's language.
	if loc := Locale(c); loc != "th" {
		for i := range out {
			out[i].Title = i18n.T(loc, out[i].Title)
			out[i].Body = i18n.T(loc, out[i].Body)
		}
	}
	return c.JSON(out)
}

func (h *NotifyHandler) UnreadCount(c *fiber.Ctx) error {
	n, err := h.Svc.Notify.UnreadCount(c.Context(), UserID(c))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"count": n})
}

func (h *NotifyHandler) MarkRead(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Notify.MarkRead(c.Context(), UserID(c), id); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *NotifyHandler) MarkAllRead(c *fiber.Ctx) error {
	n, err := h.Svc.Notify.MarkAllRead(c.Context(), UserID(c))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true, "count": n})
}

// -------------------- Announce --------------------

type AnnounceHandler struct{ Svc *service.Container }

// List branches on caller role: staff/admin get every row (drafts + scheduled
// + expired) so the composer can act on them; everyone else sees only the
// live window for their own role.
func (h *AnnounceHandler) List(c *fiber.Ctx) error {
	roles := Roles(c)
	isStaff := rbac.Has(roles, rbac.RoleAdmin, rbac.RoleStaff)
	scope := c.Query("scope")
	includeAll := isStaff && (scope == "" || scope == "all")

	role := c.Query("role")
	if !isStaff {
		// Non-staff always filter to their own primary role; the query param
		// is ignored so a curious client can't peek at another audience.
		if len(roles) > 0 {
			role = roles[0]
		}
	}
	if !includeAll && role == "" && len(roles) > 0 {
		role = roles[0]
	}
	out, err := h.Svc.Announce.List(c.Context(), service.ListFilter{
		RoleFilter: role,
		IncludeAll: includeAll,
		// Targeting is per person, so the feed is filtered by who is asking
		// rather than by their role alone.
		ViewerID: UserID(c),
	})
	if err != nil {
		return err
	}
	if !isStaff {
		for i := range out {
			stripAnnounceTargeting(&out[i])
		}
	}
	return c.JSON(out)
}

// stripAnnounceTargeting removes the staff-only aim of an announcement before
// it goes to an ordinary reader. The target lists are the sensitive part: an
// announcement aimed via "ta_missing_documents" carries, in target_user_ids,
// the roster of exactly who has not turned their papers in — which is the
// kind of disclosure the private targeting exists to avoid.
func stripAnnounceTargeting(a *service.Announcement) {
	a.TargetUserIDs = nil
	a.TargetCourseIDs = nil
	a.TargetFilters = nil
	a.TargetCourses = nil
	a.TargetUsers = nil
	a.Recipients = nil
	a.AudienceCount = 0
	a.FailedCount, a.PendingCount, a.ReadCount = 0, 0, 0
	a.RemindedAt = nil
}

// Get returns one announcement. Non-staff callers can only see it if the row
// is live for their role — this makes /announcements/:id direct links safe.
func (h *AnnounceHandler) Get(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	a, err := h.Svc.Announce.Get(c.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	if !rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff) {
		// Who was aimed at, who was emailed — staff bookkeeping, not part of
		// the notice. See stripAnnounceTargeting for why the target lists in
		// particular must never reach a reader.
		stripAnnounceTargeting(a)
		if a.Status != "live" {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		// The recipient ledger is the one gate. A role test used to run first,
		// which turned away exactly the people an announcement was aimed at by
		// name or by course with no role ticked — they were emailed a link that
		// answered "forbidden".
		// Targeting is per person (the feed reads announcement_recipients);
		// the role test alone let anyone in the audience role read a notice
		// aimed at a few people once they had its id. Same 404 as not-live so
		// the id's existence is not confirmed either.
		var recipient bool
		if err := h.Svc.Pool.QueryRow(c.Context(), `
			SELECT EXISTS (SELECT 1 FROM announcement_recipients
			                WHERE announcement_id = $1 AND user_id = $2)`,
			id, UserID(c)).Scan(&recipient); err != nil {
			return err
		}
		if !recipient {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
	}
	// Opening the announcement is what "อ่านแล้ว" counts. A no-op for anyone
	// who is not on its recipient list.
	h.Svc.Announce.MarkRead(c.Context(), id, UserID(c))
	return c.JSON(a)
}

func (h *AnnounceHandler) Upsert(c *fiber.Ctx) error {
	var in service.UpsertInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	id, err := h.Svc.Announce.Upsert(c.Context(), UserID(c), in)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	return c.JSON(fiber.Map{"id": id})
}

func (h *AnnounceHandler) Delete(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Announce.Delete(c.Context(), UserID(c), id); err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *AnnounceHandler) Publish(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Announce.Publish(c.Context(), UserID(c), id); err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *AnnounceHandler) Unpublish(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Announce.Unpublish(c.Context(), UserID(c), id); err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// Allowed cover-image content types. WebP is included because the FE resizer
// can output it to keep upload sizes small on modern browsers.
var announceImageMIME = map[string]string{
	"image/jpeg": ".jpg",
	"image/jpg":  ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
}

// Hard cap on upload size. Bigger than that and we return 413 instead of
// silently storing megabytes of PII-adjacent binary. FE targets ~1600x900
// after resize, which comfortably fits under 4 MB even for photography.
const announceImageMaxBytes = 5 * 1024 * 1024

// UploadImage accepts a cover image, validates MIME + magic bytes + size,
// and stores it via the shared encrypted-at-rest store. Returns the key so
// the composer can attach it to the announcement.
// AudiencePreview — POST /announcements/preview-audience — "who will get this".
//
// Answered by the same resolver that will actually deliver it, so the number
// on screen is the number of people reached, not an estimate.
func (h *AnnounceHandler) AudiencePreview(c *fiber.Ctx) error {
	var rule service.AudienceRule
	if err := Bind(c, &rule); err != nil {
		return err
	}
	out, err := h.Svc.Announce.PreviewAudience(c.Context(), rule)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// AudienceFilters — GET /announcements/audience-filters — the closed set of
// narrowing conditions, so the composer cannot offer one the resolver has no
// query for.
func (h *AnnounceHandler) AudienceFilters(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"items": service.AnnounceFilterOptions()})
}

// PublicGet — GET /public/announcements/:id — no authentication.
//
// The service decides what is visible; this handler adds nothing but the HTTP
// shape, so there is one place to reason about what an anonymous reader can
// reach. Anything not opted into sharing is reported as missing rather than
// forbidden: "this exists but you may not see it" is itself information.
func (h *AnnounceHandler) PublicGet(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
	}
	a, err := h.Svc.Announce.PublicGet(c.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	return c.JSON(a)
}

// Resend — POST /announcements/:id/send-email — delivers to everyone on the
// audience who has not had it yet. Widening the target after publishing is the
// normal case; this is the button for it.
func (h *AnnounceHandler) Resend(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	res, err := h.Svc.Announce.Redeliver(c.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	return c.JSON(res)
}

// Remind — POST /announcements/:id/remind — nudges recipients who have not
// opened the announcement. At most once a day per announcement.
func (h *AnnounceHandler) Remind(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	n, err := h.Svc.Announce.RemindUnread(c.Context(), UserID(c), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประกาศ")
		}
		return err
	}
	return c.JSON(fiber.Map{"reminded": n})
}

// announceBackgroundMaxBytes caps a background upload. Higher than a cover's
// 5 MB: a 1920×1080 PNG with a photograph in it is easily 4–6 MB.
const announceBackgroundMaxBytes = 8 * 1024 * 1024

// ListBackgrounds — GET /announcements/backgrounds.
func (h *AnnounceHandler) ListBackgrounds(c *fiber.Ctx) error {
	out, err := h.Svc.Announce.ListBackgrounds(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": out})
}

// UploadBackground — POST /announcements/backgrounds (multipart: file, name,
// text_tone). The size rule is checked from the decoded image header, never
// from anything the client says about it.
func (h *AnnounceHandler) UploadBackground(c *fiber.Ctx) error {
	fh, err := c.FormFile("file")
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "กรุณาเลือกไฟล์รูป")
	}
	if fh.Size > announceBackgroundMaxBytes {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "ไฟล์ใหญ่เกิน 8MB")
	}
	ext, ok := announceImageMIME[strings.ToLower(fh.Header.Get("Content-Type"))]
	if !ok {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "รองรับเฉพาะ JPEG / PNG / WebP")
	}
	src, err := fh.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	buf, err := io.ReadAll(io.LimitReader(src, announceBackgroundMaxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(buf)) > announceBackgroundMaxBytes {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "ไฟล์ใหญ่เกิน 8MB")
	}
	if !imageMagicMatches(buf, ext) {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "ประเภทไฟล์ไม่ตรงกับเนื้อหา")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(buf))
	if err != nil {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "อ่านขนาดรูปไม่ได้ ไฟล์อาจเสีย")
	}
	if err := service.CheckBackgroundSize(cfg.Width, cfg.Height); err != nil {
		return err
	}
	if err := h.Svc.ScanUpload(c.Context(), UserID(c), "announcement_background", fh.Filename, buf); err != nil {
		return err
	}
	key, _, err := h.Svc.Storage.Save("announcements", uuid.New().String()+ext, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	b, err := h.Svc.Announce.AddBackground(c.Context(), UserID(c), c.FormValue("name"), key,
		cfg.Width, cfg.Height, c.FormValue("text_tone"))
	if err != nil {
		_ = h.Svc.Storage.Delete(key) // nothing refers to it
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(b)
}

// DeleteBackground — DELETE /announcements/backgrounds/:id.
func (h *AnnounceHandler) DeleteBackground(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	key, err := h.Svc.Announce.DeleteBackground(c.Context(), UserID(c), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบพื้นหลัง")
		}
		return err
	}
	// The file goes too; covers made from it are copies and stay.
	if err := h.Svc.Storage.Delete(key); err != nil {
		slog.Warn("announce background file not removed", "key", key, "err", err)
	}
	return c.JSON(fiber.Map{"ok": true})
}

// MarkRead — POST /announcements/:id/read — the reader's feed reports that it
// showed the whole announcement inline, without the detail page being opened.
// Only ever touches the caller's own ledger row, so it needs no role check.
func (h *AnnounceHandler) MarkRead(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	h.Svc.Announce.MarkRead(c.Context(), id, UserID(c))
	return c.JSON(fiber.Map{"ok": true})
}

// SendTest — POST /announcements/send-test — mails the caller a copy of the
// draft on screen. Nothing is saved and nobody else is told.
func (h *AnnounceHandler) SendTest(c *fiber.Ctx) error {
	var in struct {
		Title    string `json:"title" validate:"required,max=200"`
		Body     string `json:"body" validate:"required,max=8000"`
		Category string `json:"category" validate:"omitempty,oneof=info news warning urgent event"`
	}
	if err := Bind(c, &in); err != nil {
		return err
	}
	if err := h.Svc.Announce.SendTest(c.Context(), UserID(c), in.Title, in.Body, in.Category); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// announceMediaKinds maps an accepted MIME to (kind, extension). The kind is
// decided HERE, from the sniffed bytes — never from the filename — because it
// is what the reader's browser will be told to do with the file.
var announceMediaKinds = map[string]struct {
	Kind string
	Ext  string
}{
	"image/jpeg":      {"image", ".jpg"},
	"image/jpg":       {"image", ".jpg"},
	"image/png":       {"image", ".png"},
	"image/webp":      {"image", ".webp"},
	"image/gif":       {"image", ".gif"},
	"video/mp4":       {"video", ".mp4"},
	"video/webm":      {"video", ".webm"},
	"video/quicktime": {"video", ".mov"},
	"application/pdf": {"file", ".pdf"},
}

// Per-kind ceilings. Video is the outlier: a two-minute clip from a phone is
// tens of megabytes, and refusing it would make the feature useless, while an
// unbounded upload would let one announcement fill the disk.
var announceMediaMaxBytes = map[string]int64{
	"image": 8 * 1024 * 1024,
	"video": 80 * 1024 * 1024,
	"file":  20 * 1024 * 1024,
}

// announceMediaMagic confirms the bytes really are what the MIME claims, for
// the formats where a wrong guess would be dangerous to serve.
func announceMediaMagic(head []byte, ext string) bool {
	switch ext {
	case ".pdf":
		return len(head) >= 5 && string(head[:5]) == "%PDF-"
	case ".mp4", ".mov":
		// ISO base media: bytes 4..8 are "ftyp".
		return len(head) >= 12 && string(head[4:8]) == "ftyp"
	case ".webm":
		return len(head) >= 4 && head[0] == 0x1A && head[1] == 0x45 && head[2] == 0xDF && head[3] == 0xA3
	case ".gif":
		return len(head) >= 6 && string(head[:3]) == "GIF"
	default:
		return imageMagicMatches(head, ext)
	}
}

// UploadMedia accepts one attachment — image, video or PDF — and returns the
// key plus the kind the composer should render it as.
func (h *AnnounceHandler) UploadMedia(c *fiber.Ctx) error {
	fh, err := c.FormFile("file")
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "file required")
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(fh.Header.Get("Content-Type"), ";")[0]))
	spec, ok := announceMediaKinds[mime]
	if !ok {
		return fiber.NewError(fiber.StatusUnsupportedMediaType,
			"รองรับเฉพาะรูปภาพ (JPEG/PNG/WebP/GIF), วิดีโอ (MP4/WebM/MOV) และ PDF")
	}
	if max := announceMediaMaxBytes[spec.Kind]; fh.Size > max {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge,
			"ไฟล์ใหญ่เกิน "+strconv.FormatInt(max/(1024*1024), 10)+" MB")
	}
	src, err := fh.Open()
	if err != nil {
		return err
	}
	defer src.Close()

	head := make([]byte, 16)
	n, _ := src.Read(head)
	if !announceMediaMagic(head[:n], spec.Ext) {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "ประเภทไฟล์ไม่ตรงกับเนื้อหา")
	}
	if _, err := src.Seek(0, 0); err != nil {
		return err
	}

	// PDPA-02: this is the most exposed of the four unscanned upload paths —
	// what lands here is served to anyone with no account at all via
	// GET /public/announcements/media/*. Buffering the whole file is what
	// scanning needs anyway (the scanner and the store both need the same
	// bytes, and an HTTP multipart part can only be read once).
	buf, err := io.ReadAll(io.LimitReader(src, announceMediaMaxBytes[spec.Kind]+1))
	if err != nil {
		return err
	}
	if int64(len(buf)) > announceMediaMaxBytes[spec.Kind] {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge,
			"ไฟล์ใหญ่เกิน "+strconv.FormatInt(announceMediaMaxBytes[spec.Kind]/(1024*1024), 10)+" MB")
	}
	if err := h.Svc.ScanUpload(c.Context(), UserID(c), "announcement_media", fh.Filename, buf); err != nil {
		return err
	}

	key, size, err := h.Svc.Storage.Save("announcements", uuid.New().String()+spec.Ext, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{
		"kind": spec.Kind, "storage_key": key, "size_bytes": size, "mime": mime,
		"filename": fh.Filename,
		"url":      service.AttachmentURL(key),
	})
}

// ServeMedia streams an attachment to a signed-in reader.
func (h *AnnounceHandler) ServeMedia(c *fiber.Ctx) error {
	if err := h.authorizeMedia(c, c.Params("*")); err != nil {
		return err
	}
	return serveAnnounceMedia(c, h.Svc, c.Params("*"), false)
}

func (h *AnnounceHandler) authorizeMedia(c *fiber.Ctx, key string) error {
	visible, err := h.Svc.Announce.MediaVisibleTo(c.Context(), UserID(c), key)
	if err != nil {
		return err
	}
	if !visible {
		return fiber.NewError(fiber.StatusNotFound, "ไม่พบไฟล์")
	}
	return nil
}

// ServePublicMedia streams an attachment to anyone, but only when the
// announcement carrying it is publicly shared and live.
//
// Without this the public page renders <img> tags at an authenticated URL, so
// every shared announcement with a picture showed a broken image to exactly
// the people it was shared with.
func (h *AnnounceHandler) ServePublicMedia(c *fiber.Ctx) error {
	key := c.Params("*")
	ok, err := h.Svc.Announce.MediaIsPublic(c.Context(), key)
	if err != nil {
		return err
	}
	if !ok {
		// 404, not 403: an anonymous caller must not learn that a key exists.
		return fiber.NewError(fiber.StatusNotFound, "ไม่พบไฟล์")
	}
	return serveAnnounceMedia(c, h.Svc, key, true)
}

// serveAnnounceMedia is the shared streaming half — one place that decides
// content type and headers, so the public and private routes cannot drift.
func serveAnnounceMedia(c *fiber.Ctx, svc *service.Container, key string, shortCache bool) error {
	if key == "" {
		return fiber.NewError(fiber.StatusBadRequest, "key required")
	}
	if strings.Contains(key, "..") || !strings.HasPrefix(key, "announcements/") {
		return fiber.NewError(fiber.StatusBadRequest, "invalid key")
	}
	rc, err := svc.Storage.Open(key)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "ไม่พบไฟล์")
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	k := strings.TrimSuffix(key, ".enc")
	ct := "application/octet-stream"
	// Guard the slice: LastIndex on an extensionless key returns -1 and
	// k[-1:] panics. Our minted keys always carry an extension, but a served
	// path must not be one odd row away from a crash.
	ext := ""
	if dot := strings.LastIndex(k, "."); dot >= 0 {
		ext = strings.ToLower(k[dot:])
	}
	switch ext {
	case ".jpg", ".jpeg":
		ct = "image/jpeg"
	case ".png":
		ct = "image/png"
	case ".webp":
		ct = "image/webp"
	case ".gif":
		ct = "image/gif"
	case ".mp4":
		ct = "video/mp4"
	case ".webm":
		ct = "video/webm"
	case ".mov":
		ct = "video/quicktime"
	case ".pdf":
		ct = "application/pdf"
	}
	c.Set("Content-Type", ct)
	// Public files get a short window on purpose. Withdrawing an announcement
	// has to take its pictures down with it, and an hour-long cache would keep
	// serving them from the reader's own browser long after — verified on
	// 06/08/2026, when a withdrawn post's image still loaded from cache.
	if shortCache {
		c.Set("Cache-Control", "private, max-age=60, must-revalidate")
	} else {
		c.Set("Cache-Control", "private, max-age=3600")
	}
	// Stops a browser from re-interpreting a PDF or a clip as something it can
	// execute in the page's origin.
	c.Set("X-Content-Type-Options", "nosniff")
	return c.Send(body)
}

func (h *AnnounceHandler) UploadImage(c *fiber.Ctx) error {
	fh, err := c.FormFile("file")
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "file required")
	}
	if fh.Size > announceImageMaxBytes {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "ไฟล์ใหญ่เกิน 5MB")
	}
	mime := strings.ToLower(fh.Header.Get("Content-Type"))
	ext, ok := announceImageMIME[mime]
	if !ok {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "รองรับเฉพาะ JPEG / PNG / WebP")
	}
	src, err := fh.Open()
	if err != nil {
		return err
	}
	defer src.Close()

	// Sniff the first bytes to confirm MIME. Header-only trust is a common
	// upload attack vector; verifying the magic makes a client-lied MIME
	// harmless.
	head := make([]byte, 12)
	n, _ := src.Read(head)
	if !imageMagicMatches(head[:n], ext) {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "ประเภทไฟล์ไม่ตรงกับเนื้อหา")
	}
	// Rewind — the sniff consumed the head bytes.
	if _, err := src.Seek(0, 0); err != nil {
		return err
	}

	// PDPA-02: buffer for scanning — the scanner and the store both need the
	// same bytes, and an HTTP multipart part can only be read once.
	buf, err := io.ReadAll(io.LimitReader(src, announceImageMaxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(buf)) > announceImageMaxBytes {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "ไฟล์ใหญ่เกิน 5MB")
	}
	if err := h.Svc.ScanUpload(c.Context(), UserID(c), "announcement_image", fh.Filename, buf); err != nil {
		return err
	}

	// Preserve the true extension based on the sniffed MIME rather than the
	// (possibly forged) filename.
	stored := uuid.New().String() + ext
	key, size, err := h.Svc.Storage.Save("announcements", stored, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{
		"key":  key,
		"size": size,
		"url":  "/api/v1/announcements/images/" + key,
	})
}

// ServeImage streams a stored cover image back through the same auth wall
// as the rest of the API. Cache is public within the session — same image
// per announcement is stable enough that a small cache saves round trips.
func (h *AnnounceHandler) ServeImage(c *fiber.Ctx) error {
	key := c.Params("*")
	if err := h.authorizeMedia(c, key); err != nil {
		return err
	}
	if key == "" {
		return fiber.NewError(fiber.StatusBadRequest, "key required")
	}
	// Reject any traversal attempt; the stored layout is strictly
	// "announcements/YYYY/MM/DD/<uuid>.ext[.enc]".
	if strings.Contains(key, "..") || !strings.HasPrefix(key, "announcements/") {
		return fiber.NewError(fiber.StatusBadRequest, "invalid key")
	}
	rc, err := h.Svc.Storage.Open(key)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "ไม่พบรูปภาพ")
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	// Content-Type from stored extension. Strip the encryption suffix.
	k := strings.TrimSuffix(key, ".enc")
	ext := ""
	if dot := strings.LastIndex(k, "."); dot >= 0 {
		ext = strings.ToLower(k[dot:])
	}
	switch ext {
	case ".jpg", ".jpeg":
		c.Set("Content-Type", "image/jpeg")
	case ".png":
		c.Set("Content-Type", "image/png")
	case ".webp":
		c.Set("Content-Type", "image/webp")
	default:
		c.Set("Content-Type", "application/octet-stream")
	}
	c.Set("Cache-Control", "private, max-age=3600")
	c.Set("X-Content-Type-Options", "nosniff")
	return c.Send(body)
}

// imageMagicMatches sniffs the first bytes of an upload and returns true if
// they match the expected format. Keeps the check tight — no autodetection
// fallback, so a corrupted or mislabeled upload never lands.
func imageMagicMatches(head []byte, ext string) bool {
	switch ext {
	case ".jpg", ".jpeg":
		return len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff
	case ".png":
		return len(head) >= 8 &&
			head[0] == 0x89 && head[1] == 0x50 && head[2] == 0x4e && head[3] == 0x47 &&
			head[4] == 0x0d && head[5] == 0x0a && head[6] == 0x1a && head[7] == 0x0a
	case ".webp":
		return len(head) >= 12 &&
			string(head[0:4]) == "RIFF" && string(head[8:12]) == "WEBP"
	}
	return false
}

// -------------------- Dashboard --------------------

type DashboardHandler struct{ Svc *service.Container }

func (h *DashboardHandler) Executive(c *fiber.Ctx) error {
	var termID *uuid.UUID
	if v := c.Query("term_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			termID = &id
		}
	}
	out, err := h.Svc.Dashboard.Executive(c.Context(), termID, h.Svc.Budget, h.Svc.Appointment)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// Analytics — GET /dashboard/analytics — the executive budget view (monthly
// disbursement, per-curriculum, per-course). Read-only; also served to the
// synthetic executive role.
func (h *DashboardHandler) Analytics(c *fiber.Ctx) error {
	var termID *uuid.UUID
	if v := c.Query("term_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			termID = &id
		}
	}
	out, err := h.Svc.Dashboard.Analytics(c.Context(), termID, h.Svc.Budget, h.Svc.Export)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// AnalyticsXLSX — GET /dashboard/analytics.xlsx — the same figures as a
// three-sheet workbook for further analysis.
func (h *DashboardHandler) AnalyticsXLSX(c *fiber.Ctx) error {
	var termID *uuid.UUID
	if v := c.Query("term_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			termID = &id
		}
	}
	a, err := h.Svc.Dashboard.Analytics(c.Context(), termID, h.Svc.Budget, h.Svc.Export)
	if err != nil {
		return err
	}
	body, err := service.AnalyticsWorkbook(a)
	if err != nil {
		return err
	}
	name := "ta-budget-analytics.xlsx"
	if a.TermLabel != "" {
		name = "ta-budget-" + strings.ReplaceAll(a.TermLabel, "/", "-") + ".xlsx"
	}
	c.Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	c.Set("Content-Disposition", contentDisposition("attachment", name))
	return c.Send(body)
}

// TaOverview — GET /dashboard/ta/me — TA's per-course status + estimated pay.
func (h *DashboardHandler) TaOverview(c *fiber.Ctx) error {
	out, err := h.Svc.Dashboard.TaOverview(c.Context(), UserID(c), SelectedEnrollmentID(c))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// LecturerOverview — GET /dashboard/lecturer/me — per-course TA count, hours, budget.
func (h *DashboardHandler) LecturerOverview(c *fiber.Ctx) error {
	var termID *uuid.UUID
	if v := c.Query("term_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			termID = &id
		}
	}
	out, err := h.Svc.Dashboard.LecturerOverview(c.Context(), UserID(c), termID, h.Svc.Budget)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// -------------------- Export --------------------

type ExportHandler struct{ Svc *service.Container }

func (h *ExportHandler) CourseZip(c *fiber.Ctx) error {
	// HEAD must not reach the body below. Fiber's Get() registers HEAD on the
	// same handler, and this handler is not a read: it locks every fully
	// approved month, writes the PII access trail and records the batch. A
	// link prefetcher, a monitoring probe or a scanner issuing HEAD would
	// freeze a course's worklogs — irreversibly, since only an admin can
	// unlock — while transferring no file at all. Verified live on 04/08/2026:
	// a HEAD returned 200 and left a locked course and a history row behind.
	//
	// GET is refused too (the route is POST since 27/09/2026): the session
	// cookie is SameSite=Lax, which a cross-site top-level GET still carries,
	// and OriginCheck skips GET — so a link on any site opened by a signed-in
	// staff member locked a course and wrote a PII-access row in their name.
	// A POST carries an Origin header the check verifies, and Lax withholds
	// the cookie from a cross-site POST altogether.
	if c.Method() != fiber.MethodPost {
		return fiber.NewError(fiber.StatusMethodNotAllowed,
			"ต้องเรียกด้วย POST เท่านั้น เพราะการดาวน์โหลดมีผลล็อกข้อมูล")
	}
	if _, err := service.ParseExportFormats(c.Query("formats")); err != nil {
		return err
	}
	raw := strings.TrimSuffix(c.Params("id"), ".zip")
	id, err := uuid.Parse(raw)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// Resolve BEFORE anything uses it. An absent ?months= means "the whole
	// term", and passing that through as nil made the batch ledger record SQL
	// NULL — indistinguishable from a pre-split row, and invisible to the
	// `months && $1` round predicates, which left whole-term exports flagged as
	// still owing round 2 forever. See ExportService.ResolveCourseMonths.
	months, err := h.Svc.Export.ResolveCourseMonths(c.Context(), id, monthsParam(c))
	if err != nil {
		return err
	}
	var termID uuid.UUID
	if err := h.Svc.Pool.QueryRow(c.Context(), `SELECT term_id FROM teaching_courses WHERE id=$1`, id).Scan(&termID); err != nil {
		return err
	}
	legacy, err := h.Svc.Export.LegacyPayoutMonths(c.Context(), termID)
	if err != nil {
		return err
	}
	for _, ym := range months {
		if !legacy[ym] {
			return service.Invalid("กรุณาออกชุดเบิกรวมประจำเดือนที่หน้าตรวจและส่งออกเอกสาร")
		}
	}
	body, name, err := h.issueCourseZip(c, id, months, nil, "")
	if err != nil {
		return err
	}
	c.Set("Content-Type", "application/zip")
	c.Set("Content-Disposition", contentDisposition("attachment", name))
	return c.Send(body)
}

// issueCourseZip is also used by the month pack, after every course passed
// preflight. A retry reuses already locked course files rather than repricing.
func (h *ExportHandler) issueCourseZip(c *fiber.Ctx, id uuid.UUID, months []string, prepared *service.CourseZip, preparedFP string) ([]byte, string, error) {
	formats, err := service.ParseExportFormats(c.Query("formats"))
	if err != nil {
		return nil, "", err
	}
	// A download of months that are already exported (and not sent back) is a
	// re-download: hand back the exact ZIP finance received rather than a
	// rebuild, which used to be refused with 409 once anything in the term had
	// moved the live pricing. Audited like BatchDownload — it carries PII.
	if arch, err := h.Svc.Export.ArchivedReissue(c.Context(), id, months); err != nil {
		return nil, "", err
	} else if arch != nil {
		delivery, err := service.FormatPayoutArchive(arch.Body, formats)
		if err != nil {
			return nil, "", err
		}
		actor := UserID(c)
		if err := h.Svc.Auditor.Log(c.Context(), audit.Entry{ActorID: &actor, Action: "export.batch_download", Entity: "export_batch", EntityID: arch.Batch.BatchID.String(), IP: c.IP(), UserAgent: c.Get("User-Agent"), After: map[string]any{"formats": formats.Label()}}); err != nil {
			return nil, "", err
		}
		return delivery, formats.FileName(arch.Batch.FileName), nil
	}
	builtFP := preparedFP
	if prepared == nil {
		builtFP, err = h.Svc.SubmissionPeriods.CourseWorklogFingerprint(c.Context(), id, months)
		if err != nil {
			return nil, "", err
		}
		prepared, err = h.Svc.Export.BuildCourseZipPack(c.Context(), id, months)
		if err != nil {
			return nil, "", err
		}
	}
	pack := prepared
	body, name, taCount := pack.Body, pack.Name, pack.TACount
	delivery, err := service.FormatPayoutArchive(body, formats)
	if err != nil {
		return nil, "", err
	}
	actor := UserID(c)
	// Lock every fully-approved (TA × month) in the course BEFORE the file leaves
	// the server: downloading the ZIP IS the freeze point for the payout numbers
	// (no digital signatures). This MUST NOT be best-effort — if the lock fails
	// and we still shipped the file, finance would hold a payout document whose
	// underlying worklogs stayed editable (file silently diverges from the DB).
	// Fail the request instead so staff retries; months still being worked on
	// stay editable and lock on a later re-export.
	// The pack's per-(TA, month) figures are recorded with the lock, so the
	// locked months are priced from what this file says from now on.
	if _, err := h.Svc.SubmissionPeriods.MarkCourseExportedWithFigures(c.Context(), actor, id, months, builtFP, pack.Figures); err != nil {
		return nil, "", err
	}
	// The graduate-special lump each exported month carries is fixed from here
	// on (grad_lump_ledger): a later month gaining weight must not shrink a
	// month finance already has. Same rule as the lock above — not best-effort.
	// It freezes the split THIS pack printed, and refuses (409, file not sent)
	// if a concurrent export already froze different figures.
	if err := h.Svc.Export.FreezeGradLumpSnapshot(c.Context(), actor, pack.GradLumps, months); err != nil {
		return nil, "", err
	}
	// Freeze section edits — this export is now the source of truth for the
	// course's section list + student counts. Non-fatal if it fails; the numbers
	// are already locked above and staff can mark sections manually if needed.
	_ = h.Svc.Teaching.MarkExported(c.Context(), id)
	// The export contains national IDs + bank details — audit who pulled it and
	// when (PII access trail, M5). This one must NOT be best-effort: the file is
	// about to leave the server carrying personal data, and an access trail with
	// a hole in it is the failure the trail exists to prevent. Refusing here
	// costs staff a retry; letting it through costs a PII disclosure nobody can
	// account for afterwards.
	if err := h.Svc.Auditor.Log(c.Context(), audit.Entry{ActorID: &actor, Action: "export.course", Entity: "teaching_course", EntityID: id.String(), IP: c.IP(), UserAgent: c.Get("User-Agent"), After: map[string]any{"formats": formats.Label()}}); err != nil {
		return nil, "", err
	}

	// Keep the actual bytes so staff can re-download this exact file later
	// (BatchDownload) instead of only seeing a history row with no file behind
	// it. Best-effort like the Record below — a storage failure must not hide
	// the (already-locked) zip the request came here for; the history row is
	// simply left with an empty FilePath, which BatchDownload reports plainly.
	filePath := ""
	if key, _, serr := h.Svc.Storage.Save("export_batches", name, bytes.NewReader(body)); serr == nil {
		filePath = key
	} else {
		return nil, "", serr
	}
	// Persist the batch so the dashboard can list history + budget snapshot.
	// TotalBaht is the ACTUAL paid sum (Σ actual_paid after the pro-rata cap) so
	// the recorded figure matches the ZIP the staff hands to finance — the old
	// Budget.UsedBaht used different math and never reconciled with the file.
	// Best-effort — a DB write failure must NOT hide the (already-locked) zip.
	// Read with the pack's lump split so the recorded total is the file's.
	if prev, perr := h.Svc.Export.CoursePreview(service.WithGradLumpSnapshot(c.Context(), pack.GradLumps), id, months); perr == nil {
		_, recordErr := h.Svc.ExportBatches.Record(c.Context(), actor, service.ExportBatch{
			TeachingCourseID: id,
			FilePath:         filePath,
			FileName:         name,
			TACount:          taCount,
			Months:           months,
			TotalBaht:        prev.TotalActual,
		})
		if recordErr != nil {
			return nil, "", recordErr
		}
	} else {
		return nil, "", perr
	}

	return delivery, formats.FileName(name), nil
}

// CoursesSummary powers the exports dashboard: budget/usage/pending months per
// course, filtered by ?term_id=.
func (h *ExportHandler) CoursesSummary(c *fiber.Ctx) error {
	var termID uuid.UUID
	if raw := c.Query("term_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "invalid term_id")
		}
		termID = id
	}
	out, err := h.Svc.ExportBatches.DashboardSummary(c.Context(), h.Svc.Budget, h.Svc.Export, termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// CoursePreview returns the read-only payout preview (per-TA numbers + profile
// readiness) so staff can review before the locking download. No side effects.
func (h *ExportHandler) CoursePreview(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Export.CoursePreview(c.Context(), id, monthsParam(c))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// TAClaimMonths — GET /me/ta-courses/:tcId/claim-sheet/months — the months the
// download picker offers, with the caller's approved hours in each.
func (h *ExportHandler) TAClaimMonths(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Export.TAClaimMonths(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// TAClaimSheet — GET /me/ta-courses/:tcId/claim-sheet.xlsx?months=YYYY-MM,… —
// the caller's own
// claim sheet for the course, cut from the same workbook staff export. Reads
// only: it locks no month and records no batch.
func (h *ExportHandler) TAClaimSheet(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	body, name, err := h.Svc.Export.BuildTAClaimWorkbook(c.Context(), UserID(c), id, monthsParam(c))
	if err != nil {
		return err
	}
	c.Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	c.Set("Content-Disposition", contentDisposition("attachment", name))
	return c.Send(body)
}

// CourseExportCoverage — GET /exports/course/:id/coverage — the term's months
// with Thai labels, which of them this course has already exported, and where
// the budget year cuts. Drives the month picker on the payout screen.
func (h *ExportHandler) CourseExportCoverage(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Export.CourseExportCoverage(c.Context(), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// BudgetSettlement reports which months of a course the budget can pay for.
// Readable by the course's lecturers and its TAs as well as staff — it decides
// their own pay, and warning them is the whole point of computing it early.
func (h *ExportHandler) BudgetSettlement(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Export.SettlementForViewer(
		c.Context(), UserID(c), id, rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// PlanFacts feeds the lecturer's TA planner: real class counts per section from
// the calendar, the two pools, and what approved TAs already commit. Read-only.
func (h *ExportHandler) PlanFacts(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.Export.PlanFactsForViewer(
		c.Context(), UserID(c), id, rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff))
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// Unsent request-form drafts: the lecturer's own, keyed by course. The body
// is stored verbatim; the service only checks ownership, size and JSON-ness.
func (h *ExportHandler) GetRequestDraft(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	d, err := h.Svc.Export.GetRequestDraft(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	if d == nil {
		return c.SendStatus(fiber.StatusNoContent)
	}
	return c.JSON(d)
}

func (h *ExportHandler) PutRequestDraft(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	body := append([]byte(nil), c.Body()...)
	d, err := h.Svc.Export.SaveRequestDraft(c.Context(), UserID(c), id, body)
	if err != nil {
		return err
	}
	return c.JSON(d)
}

func (h *ExportHandler) DeleteRequestDraft(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Export.DeleteRequestDraft(c.Context(), UserID(c), id); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// SetSettlementMode switches a course between paying คาบ in date order until the
// budget runs out and spreading the budget across every month.
//
// No role guard on the route: the service checks that the caller teaches the
// course, because this is the lecturer's decision to make — they are the one who
// knows whether the budget can carry it. Staff pass on the privileged flag.
func (h *ExportHandler) SetSettlementMode(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("tcId"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		Mode string `json:"settlement_mode"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid body")
	}
	if err := h.Svc.Export.SetSettlementMode(
		c.Context(), UserID(c), id, service.SettlementMode(body.Mode),
		rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff),
	); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// CourseHistory returns the export batches for a single course, newest first.
func (h *ExportHandler) CourseHistory(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	out, err := h.Svc.ExportBatches.ListByCourse(c.Context(), id)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// BatchDownload re-serves the exact ZIP a past export produced (see the
// export_batches history list), so staff don't have to re-run the export
// (which would re-lock already-locked months) just to get the file again.
func (h *ExportHandler) BatchDownload(c *fiber.Ctx) error {
	formats, err := service.ParseExportFormats(c.Query("formats"))
	if err != nil {
		return err
	}
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	b, err := h.Svc.ExportBatches.Get(c.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "ไม่พบประวัติการส่งออกนี้")
		}
		return err
	}
	if b.FilePath == "" {
		return fiber.NewError(fiber.StatusNotFound, "ไม่พบไฟล์ของการส่งออกนี้ในระบบจัดเก็บ (อาจเป็นรายการเก่าก่อนระบบเก็บไฟล์)")
	}
	rc, err := h.Svc.Storage.Open(b.FilePath)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "ไม่พบไฟล์ในระบบจัดเก็บ")
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	body, err = service.FormatPayoutArchive(body, formats)
	if err != nil {
		return err
	}
	// The zip carries national IDs + bank details — audit re-downloads the
	// same as the original download (CourseZip). Not best-effort, same reason.
	actor := UserID(c)
	if err := h.Svc.Auditor.Log(c.Context(), audit.Entry{ActorID: &actor, Action: "export.batch_download", Entity: "export_batch", EntityID: b.ID.String(), IP: c.IP(), UserAgent: c.Get("User-Agent"), After: map[string]any{"formats": formats.Label()}}); err != nil {
		return err
	}
	c.Set("Content-Type", "application/zip")
	c.Set("Content-Disposition", contentDisposition("attachment", formats.FileName(b.FileName)))
	return c.Send(body)
}

// AppointmentPreview shows who the next คำสั่งแต่งตั้ง round would contain and
// which courses it skips, so staff confirm before a document that cannot be
// recalled gets printed.
func (h *ExportHandler) AppointmentPreview(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id is required")
	}
	out, err := h.Svc.Appointment.Preview(c.Context(), termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// AppointmentRemindTimetable reminds TAs whose missing class timetable holds
// a course out of the appointment order. ta_ids empty means all of them.
func (h *ExportHandler) AppointmentRemindTimetable(c *fiber.Ctx) error {
	var in struct {
		TermID     uuid.UUID   `json:"term_id" validate:"required"`
		TAIDs      []uuid.UUID `json:"ta_ids" validate:"max=200"`
		RequestIDs []uuid.UUID `json:"request_ids" validate:"max=200"`
	}
	if err := Bind(c, &in); err != nil {
		return err
	}
	var out *service.RemindTimetableResult
	var err error
	if in.RequestIDs != nil {
		out, err = h.Svc.Appointment.RemindRequestTimetables(c.Context(), UserID(c), in.TermID, in.RequestIDs)
	} else {
		out, err = h.Svc.Appointment.RemindTimetable(c.Context(), UserID(c), in.TermID, in.TAIDs)
	}
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// AppointmentRounds lists the orders already issued for a term.
func (h *ExportHandler) AppointmentRounds(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Query("term_id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "term_id is required")
	}
	out, err := h.Svc.Appointment.ListRounds(c.Context(), termID)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": out})
}

func (h *ExportHandler) AppointmentOrder(c *fiber.Ctx) error {
	var in service.AppointmentOrderInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	body, name, err := h.Svc.Appointment.Build(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, docxContentType)
	c.Set(fiber.HeaderContentDisposition, contentDisposition("attachment", name))
	return c.Send(body)
}

// docxContentType is what a Word document is served as. Both appointment
// endpoints hand back a bare .docx since 06/08/2026 (the PDF, and the zip that
// wrapped the pair, were dropped) — announcing it as application/zip left the
// browser to guess from the extension alone.
const docxContentType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

// Certifier reports who will sign the ผู้รับรอง block on this term's claim
// forms — the explicit choice if one was made, otherwise the seat holder.
func (h *ExportHandler) Certifier(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid term id")
	}
	out, err := h.Svc.Export.ResolveCertifier(c.Context(), termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// SetCertifier records the choice. An empty officer_id clears it, returning the
// term to following whoever holds the seat.
func (h *ExportHandler) SetCertifier(c *fiber.Ctx) error {
	termID, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid term id")
	}
	var body struct {
		// Empty clears the override (falls back to the seat holder), so this
		// is intentionally not `required` — only its shape is checked when set.
		OfficerID string `json:"officer_id" validate:"omitempty,uuid4"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	var officer *uuid.UUID
	if strings.TrimSpace(body.OfficerID) != "" {
		id, err := uuid.Parse(body.OfficerID)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "invalid officer id")
		}
		officer = &id
	}
	if err := h.Svc.Export.SetCertifier(c.Context(), UserID(c), termID, officer); err != nil {
		return err
	}
	out, err := h.Svc.Export.ResolveCertifier(c.Context(), termID)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// AppointmentReprint hands back a copy of an order already issued. It is a GET
// because it changes nothing: no new round, no ledger row, no renumbering —
// the same bytes the original download produced.
func (h *ExportHandler) AppointmentReprint(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	body, name, err := h.Svc.Appointment.Reprint(c.Context(), UserID(c), id)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, docxContentType)
	c.Set(fiber.HeaderContentDisposition, contentDisposition("attachment", name))
	return c.Send(body)
}

func (h *ExportHandler) UnlockCourse(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	// The reason is optional (existing callers send no body); it reaches the TA
	// and the lecturer with the reopened months, and the audit trail.
	var body struct {
		Reason string `json:"reason" validate:"max=500"`
	}
	if len(c.Body()) > 0 {
		if err := Bind(c, &body); err != nil {
			return err
		}
	}
	if err := h.Svc.Teaching.Unexport(c.Context(), UserID(c), id, body.Reason); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// -------------------- Audit --------------------

type AuditHandler struct{ Svc *service.Container }

// List answers one question about the audit trail.
//
// It replaced a handler that read the newest 200 rows and left every filter to
// the browser — which meant no question could reach a row outside that window,
// however it was phrased. Everything is now decided in SQL against the indexes
// migration 0107 added.
func (h *AuditHandler) List(c *fiber.Ctx) error {
	q, err := auditQueryFrom(c)
	if err != nil {
		return err
	}

	items, total, err := h.Svc.Audit.ListAudit(c.Context(), q)
	if err != nil {
		return err
	}
	localizeFields(Locale(c), &items, auditWordingFields...)

	// Looking someone up in the audit trail is itself an act worth recording —
	// the trail's own blind spot is the person reading it. Only TARGETED
	// lookups are recorded: paging through the newest rows is routine and
	// writing a row for it would bury the searches that mean something under
	// the ones that do not.
	if subject := auditLookupSubject(q); subject != "" {
		actor := UserID(c)
		if err := h.Svc.Auditor.Log(c.Context(), audit.Entry{
			ActorID: &actor, Action: "audit_log.search", Entity: "audit_log",
			Note: subject,
		}); err != nil {
			return err
		}
	}
	return c.JSON(fiber.Map{"items": items, "total": total})
}

// auditLookupSubject describes a targeted search, or "" for plain browsing.
func auditLookupSubject(q service.AuditQuery) string {
	var parts []string
	if q.ActorID != nil {
		parts = append(parts, "actor="+q.ActorID.String())
	}
	if q.EntityID != "" {
		parts = append(parts, "entity_id="+q.EntityID)
	}
	if q.IP != "" {
		parts = append(parts, "ip="+q.IP)
	}
	if q.RequestID != nil {
		parts = append(parts, "request="+q.RequestID.String())
	}
	if q.SessionID != nil {
		parts = append(parts, "session="+q.SessionID.String())
	}
	if q.Q != "" {
		parts = append(parts, "q="+q.Q)
	}
	return strings.Join(parts, " ")
}

// Summary feeds the overview strip above the table: what happened in the window
// and who was active in it, so the first question ("is anything wrong?") is
// answered without reading a single row.
func (h *AuditHandler) Summary(c *fiber.Ctx) error {
	from, err := optTime(c.Query("from"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "from ไม่ใช่วันที่ที่ถูกต้อง")
	}
	to, err := optTime(c.Query("to"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "to ไม่ใช่วันที่ที่ถูกต้อง")
	}
	sum, err := h.Svc.Audit.SummarizeAudit(c.Context(), from, to)
	if err != nil {
		return err
	}
	localizeFields(Locale(c), sum, auditWordingFields...)
	return c.JSON(sum)
}

// Actions lists the distinct action names, so the screen's filter offers what
// the table actually contains rather than a list hardcoded in the frontend that
// drifts every time a new action is audited.
func (h *AuditHandler) Actions(c *fiber.Ctx) error {
	actions, err := h.Svc.Audit.ListAuditActions(c.Context())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": actions})
}

// optTime parses an optional RFC3339 timestamp; "" means "not given".
func optTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, s)
}

// optUUID parses an optional uuid; "" means "not given".
func optUUID(s string) (*uuid.UUID, error) {
	if s == "" {
		return nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// -------------------- Admin officers (executive roster) --------------------

type AdminOfficerHandler struct{ Svc *service.Container }

func (h *AdminOfficerHandler) List(c *fiber.Ctx) error {
	includeInactive := c.Query("include_inactive") == "1"
	// Only admin/staff see which account backs a seat; every other authenticated
	// reader (document rendering, TA-facing screens) gets the roster fields only.
	privileged := rbac.Has(Roles(c), rbac.RoleAdmin, rbac.RoleStaff)
	out, err := h.Svc.AdminOfficers.List(c.Context(), includeInactive, privileged)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *AdminOfficerHandler) Upsert(c *fiber.Ctx) error {
	var in service.AdminOfficer
	if err := Bind(c, &in); err != nil {
		return err
	}
	out, err := h.Svc.AdminOfficers.Upsert(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// ============================================================================
// HolidayHandler — staff/admin CRUD for the public_holidays table.
// ============================================================================

type HolidayHandler struct{ Svc *service.Container }

// List returns holidays, optionally filtered to one calendar year via ?year=.
// Any authenticated user may read (TA/lecturer UIs surface the list too), but
// mutations are gated at the router.
func (h *HolidayHandler) List(c *fiber.Ctx) error {
	year := 0
	if v := c.Query("year"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1900 && n <= 3000 {
			year = n
		}
	}
	out, err := h.Svc.Holiday.List(c.Context(), year)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *HolidayHandler) Create(c *fiber.Ctx) error {
	var in service.HolidayInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	id, err := h.Svc.Holiday.Create(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
}

func (h *HolidayHandler) BulkCreate(c *fiber.Ctx) error {
	// The wire body is a bare JSON array, not an {"items": [...]} envelope, so
	// this can't go through Bind: validator.Struct only accepts a struct (or
	// pointer to one) at the top level and errors out on a slice kind before
	// it ever looks at the `validate` tags on HolidayInput. Parse as before,
	// then validate each element with the same validator + error formatting
	// Bind uses internally, so a bad row in the batch gets the same kind of
	// message a single bad Create body would.
	var in []service.HolidayInput
	if err := c.BodyParser(&in); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid body")
	}
	for i := range in {
		if err := validate.Struct(&in[i]); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, humanizeValidationError(err))
		}
	}
	inserted, err := h.Svc.Holiday.BulkCreate(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"inserted": inserted, "total": len(in)})
}

func (h *HolidayHandler) Patch(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	var body struct {
		NameTH string  `json:"name_th" validate:"required,max=200"`
		NameEN *string `json:"name_en,omitempty" validate:"omitempty,max=200"`
		Note   *string `json:"note,omitempty" validate:"omitempty,max=1000"`
		// Time window ("HH:MM"); both omitted/empty = all-day. Absent fields clear
		// the window, which is what the staff form sends when the user switches a
		// partial holiday back to "หยุดทั้งวัน". Format-only check here;
		// HolidayService.Patch (via normalizeHolidayWindow) still enforces "both
		// or neither" + end > start.
		StartTime *string `json:"start_time,omitempty" validate:"omitempty,datetime=15:04"`
		EndTime   *string `json:"end_time,omitempty" validate:"omitempty,datetime=15:04"`
	}
	if err := Bind(c, &body); err != nil {
		return err
	}
	if err := h.Svc.Holiday.Patch(c.Context(), UserID(c), id, body.NameTH, body.NameEN, body.Note,
		body.StartTime, body.EndTime); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

func (h *HolidayHandler) Delete(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid id")
	}
	if err := h.Svc.Holiday.Delete(c.Context(), UserID(c), id); err != nil {
		return err
	}
	return c.JSON(fiber.Map{"ok": true})
}

// ============================================================================
// TDBMHandler — the webhook TDBM calls, plus a staff-facing manual trigger
// and sync history. See docs/TDBM-API-requirements.md and internal/service/tdbm.go.
// ============================================================================

type TDBMHandler struct{ Svc *service.Container }

// Webhook is POST /tdbm-webhook — called by TDBM, not a signed-in user, and
// deliberately UNAUTHENTICATED (decided 2026-09-15, reversing an earlier
// shared-secret design): the body is only ever
// {"event":"...","type":"holidays"|"extra-teachings"} and is never trusted
// beyond "something changed, sync now". The existing route is retained for
// compatibility. All data is read from MariaDB, never from the webhook body
// or the retired public API. A full snapshot covers all locally used terms,
// including edits to older terms and multi-row changes behind a single ping.
//
// Answers immediately; the pull itself runs in the background via
// TriggerAsync so TDBM's request doesn't sit open for however long two
// upstream calls take.
func (h *TDBMHandler) Webhook(c *fiber.Ctx) error {
	var body struct {
		Event string `json:"event"`
		Type  string `json:"type"`
	}
	_ = c.BodyParser(&body)
	log.Printf("tdbm webhook received: event=%q type=%q", body.Event, body.Type)
	h.Svc.TDBM.TriggerAsync("webhook")
	return c.SendStatus(fiber.StatusOK)
}

// SyncNow is a staff-facing manual trigger (e.g. "ซิงก์ตอนนี้" button), for
// testing the pipeline or nudging it after fixing a config problem without
// waiting for the next webhook ping or hourly sweep. Runs synchronously —
// unlike the webhook path — so the caller's button can show the actual
// counts instead of "queued".
func (h *TDBMHandler) SyncNow(c *fiber.Ctx) error {
	results, err := h.Svc.TDBM.SyncAll(c.Context(), "manual")
	if err != nil {
		return err
	}
	return c.JSON(results)
}

// SyncLog lists recent tdbm_sync_log rows, newest first, so staff can see
// whether the last pull actually happened and what it found without reading
// server logs.
func (h *TDBMHandler) SyncLog(c *fiber.Ctx) error {
	limit, _ := strconv.Atoi(c.Query("limit", "50"))
	year, _ := strconv.Atoi(c.Query("academic_year", "0"))
	semester, _ := strconv.Atoi(c.Query("semester", "0"))
	out, err := h.Svc.TDBM.RecentSyncLog(c.Context(), limit, year, semester)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// ExtraTeachings lists the raw makeup-teaching submissions TDBM sent for one
// term, joined with our own match info — the page that actually answers "did
// the sync really pull real data". ?academic_year & ?semester default to the
// active term when either is omitted or fails to parse.
func (h *TDBMHandler) ExtraTeachings(c *fiber.Ctx) error {
	year, _ := strconv.Atoi(c.Query("academic_year"))
	semester, _ := strconv.Atoi(c.Query("semester"))
	out, err := h.Svc.TDBM.ListExtraTeachings(c.Context(), year, semester)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *TeachingHandler) MergeExistingCourse(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.ErrBadRequest
	}
	var in service.ExistingMergeInput
	if err = Bind(c, &in); err != nil {
		return err
	}
	result, err := h.Svc.Teaching.ExistingCourseMerge(c.Context(), UserID(c), id, in, c.Query("commit") == "1")
	if err != nil {
		return err
	}
	return c.JSON(result)
}

// MatchMakeups files the explicitly reviewed original sittings atomically.
func (h *TDBMHandler) MatchMakeups(c *fiber.Ctx) error {
	var in service.TDBMMatchInput
	if err := Bind(c, &in); err != nil {
		return err
	}
	count, err := h.Svc.TDBM.MatchMakeups(c.Context(), UserID(c), in)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"matched": count})
}
