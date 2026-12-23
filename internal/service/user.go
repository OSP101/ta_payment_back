package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/auth"
)

type User struct {
	ID                 uuid.UUID `json:"id"`
	Email              string    `json:"email"`
	Title              *string   `json:"title,omitempty"`
	FirstName          string    `json:"first_name"`
	LastName           string    `json:"last_name"`
	Phone              *string   `json:"phone,omitempty"`
	StudyLevel         *string   `json:"study_level,omitempty"`
	StudyYear          *int      `json:"study_year,omitempty"`
	StudentID          *string   `json:"student_id,omitempty"`
	// Nationality is "thai" or "foreign" (migration 0151). It decides which ID
	// a TA gives on the creditor form and which documents they owe.
	Nationality string `json:"nationality"`
	Department         *string   `json:"department,omitempty"`
	IsActive           bool      `json:"is_active"`
	ProfileComplete    bool      `json:"profile_completed"`
	MustChangePassword bool      `json:"must_change_password"`
	// IsExecutive grants the read-only budget-analytics dashboard. Derived,
	// never stored directly: true whenever this account holds an active row
	// in admin_officers (see AdminOfficerService) — holding an administrative
	// seat is what grants the view, not a separately-ticked flag. Not a
	// role_code value — see rbac.RoleExecutive.
	IsExecutive bool `json:"is_executive"`
	// AdminPosition is a free-text administrative role (e.g. "หัวหน้าสาขาวิชา
	// วิทยาการคอมพิวเตอร์") shown next to the person's role label. Display
	// only: it does not feed appointment orders or the term certifier, which
	// draw from the separate admin_officers roster.
	AdminPosition *string  `json:"admin_position,omitempty"`
	Roles         []string `json:"roles"`
	// TOTPEnabled is whether this account has completed 2FA enrolment
	// (users.totp_enabled_at IS NOT NULL). Never expose totp_secret_enc,
	// totp_pending_secret_enc, or totp_last_step through this or any other
	// API response.
	TOTPEnabled bool `json:"totp_enabled"`
	// RecoveryCodesRemaining is 0 when TOTPEnabled is false. Shown on
	// /account so a user notices before they run out, without ever
	// re-displaying the codes themselves.
	RecoveryCodesRemaining int `json:"recovery_codes_remaining"`
	// PdpaConsentedAt is when this user accepted the CURRENT pdpaConsentVersion
	// notice (see pdpa_consent.go), or nil if never. Only meaningful for TAs —
	// the documents page uses its absence to gate the profile form behind
	// PdpaConsentModal before any PII can be typed in.
	PdpaConsentedAt *time.Time `json:"pdpa_consented_at,omitempty"`
	// AvatarURL is derived, never stored: the API path that streams the
	// picture, with the last-changed timestamp as a cache-buster. Nil when the
	// user has not set one, which is what tells the UI to draw initials.
	AvatarURL *string `json:"avatar_url,omitempty"`
	// UITheme ("light", "dark", "system") and UILocale ("th", "en") are
	// display preferences only (migration 0153). See SetUIPreferences.
	UITheme  string `json:"ui_theme"`
	UILocale string `json:"ui_locale"`
}

type UserService struct {
	mfa  *MFAService
	pool *pgxpool.Pool
	aud  *audit.Auditor
	// notify mails sign-in details (SendCredentials). Set after construction
	// in container.go: NotifyService is built after UserService.
	notify *NotifyService
}

type CreateUserInput struct {
	Email      string   `json:"email" validate:"required,email"`
	Title      *string  `json:"title,omitempty"`
	FirstName  string   `json:"first_name" validate:"required,max=100"`
	LastName   string   `json:"last_name" validate:"required,max=100"`
	Phone      *string  `json:"phone,omitempty" validate:"omitempty,max=20"`
	Roles      []string `json:"roles" validate:"required,min=1,dive,oneof=admin staff lecturer ta"`
	StudyLevel *string  `json:"study_level,omitempty"`
	StudyYear  *int     `json:"study_year,omitempty" validate:"omitempty,gte=1,lte=8"`
	// Nationality: "thai" (the default when omitted) or "foreign".
	Nationality *string `json:"nationality,omitempty" validate:"omitempty,oneof=thai foreign"`
	// Password is intentionally untagged: Create's own logic (user.go) treats
	// it as optional (nil/"" → a generated temp password) with a conditional
	// length check only when it IS supplied — a blanket validate tag can't
	// express "required only if present at all, and only when non-empty".
	Password *string `json:"password,omitempty"`
}

type CreateUserResult struct {
	User         *User  `json:"user"`
	TempPassword string `json:"temp_password"`
}

func (s *UserService) Create(ctx context.Context, actor uuid.UUID, in CreateUserInput) (*CreateUserResult, error) {
	in.Email = strings.TrimSpace(in.Email)
	in.FirstName = strings.TrimSpace(in.FirstName)
	in.LastName = strings.TrimSpace(in.LastName)
	if in.Email == "" || in.FirstName == "" || in.LastName == "" {
		return nil, Invalid("กรุณากรอกอีเมล ชื่อ และนามสกุลให้ครบ")
	}
	if !validEmail(in.Email) {
		return nil, Invalid("รูปแบบอีเมลไม่ถูกต้อง")
	}
	if len(in.Roles) == 0 {
		return nil, Invalid("ต้องระบุบทบาทอย่างน้อย 1 บทบาท")
	}
	if err := validateRoles(in.Roles); err != nil {
		return nil, err
	}
	// Only an admin may create another admin.
	if containsRole(in.Roles, "admin") {
		actorAdmin, err := hasRole(ctx, s.pool, actor, "admin")
		if err != nil {
			return nil, err
		}
		if !actorAdmin {
			return nil, Forbidden("เฉพาะผู้ดูแลระบบ (admin) เท่านั้นที่สร้างบัญชี admin ได้")
		}
	}
	// Enforce the FULL password policy, not just a length floor. An operator-set
	// initial password is a live credential the moment it is written: login works
	// immediately, and because ChangePassword skips the current-password proof
	// while must_change_password is true, whoever reaches /me/password first owns
	// the account for good. A blocklisted value here is therefore not a temporary
	// weakness, so it gets the same check a user's own password change gets.
	// (The crypto/rand temp-password branch below needs no check.)
	if in.Password != nil && *in.Password != "" {
		if err := ValidatePassword(*in.Password); err != nil {
			return nil, err
		}
	}
	if err := validateStudyYear(in.StudyYear); err != nil {
		return nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if err := activeEmailConflict(ctx, tx, in.Email, uuid.Nil, "สร้างบัญชีใหม่"); err != nil {
		return nil, err
	}

	tempPw := ""
	var pwHash *string
	if in.Password != nil && *in.Password != "" {
		h, err := auth.HashPassword(*in.Password)
		if err != nil {
			return nil, err
		}
		pwHash = &h
	} else {
		tempPw = generateTempPassword(12)
		h, err := auth.HashPassword(tempPw)
		if err != nil {
			return nil, err
		}
		pwHash = &h
	}
	nationality := "thai"
	if in.Nationality != nil && *in.Nationality != "" {
		if !validNationality(*in.Nationality) {
			return nil, Invalid("สัญชาติต้องเป็น ไทย หรือ ต่างชาติ")
		}
		nationality = *in.Nationality
	}
	id := uuid.New()
	_, err = tx.Exec(ctx,
		`INSERT INTO users (id, email, title, first_name, last_name, phone, study_level, study_year, password_hash, must_change_password, nationality)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,TRUE,$10)`,
		id, strings.ToLower(in.Email), in.Title, in.FirstName, in.LastName, in.Phone, in.StudyLevel, in.StudyYear, pwHash, nationality)
	if isActiveEmailViolation(err) {
		return nil, activeEmailConflict(ctx, s.pool, in.Email, id, "สร้างบัญชีใหม่")
	}
	if err != nil {
		return nil, err
	}
	for _, r := range in.Roles {
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_roles (user_id, role) VALUES ($1, $2::role_code)`, id, r); err != nil {
			return nil, err
		}
	}
	// Explicit allowlist: request DTOs can contain credentials, now or later.
	created := map[string]any{
		"email": in.Email, "title": in.Title,
		"first_name": in.FirstName, "last_name": in.LastName,
		"phone": in.Phone, "roles": in.Roles, "study_level": in.StudyLevel,
		"study_year": in.StudyYear, "nationality": nationality,
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "user.create", Entity: "user", EntityID: id.String(), After: created}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	u, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &CreateUserResult{User: u, TempPassword: tempPw}, nil
}

func (s *UserService) Get(ctx context.Context, id uuid.UUID) (*User, error) {
	u := &User{ID: id}
	var avatarKey *string
	var avatarAt *time.Time
	var totpEnabledAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT email, title, first_name, last_name, phone, study_level::text, study_year, student_id, nationality, department, is_active, profile_completed, must_change_password,
		        EXISTS (SELECT 1 FROM admin_officers ao WHERE ao.user_id = users.id AND ao.is_active),
		        -- The executive seat is the source of truth for the title;
		        -- users.admin_position is a free-text fallback for people
		        -- who hold a post without a seat here.
		        COALESCE((SELECT NULLIF(ao.title, '') FROM admin_officers ao WHERE ao.user_id = users.id AND ao.is_active LIMIT 1), NULLIF(admin_position, '')),
		        avatar_key, avatar_updated_at, totp_enabled_at,
		        (SELECT COUNT(*) FROM mfa_recovery_codes r WHERE r.user_id = users.id AND r.used_at IS NULL),
		        (SELECT consented_at FROM pdpa_consents c WHERE c.user_id = users.id AND c.version = $2),
		        ui_theme, ui_locale
		 FROM users WHERE id = $1 AND deleted_at IS NULL`, id, pdpaConsentVersion).Scan(
		&u.Email, &u.Title, &u.FirstName, &u.LastName, &u.Phone, &u.StudyLevel, &u.StudyYear, &u.StudentID, &u.Nationality, &u.Department, &u.IsActive, &u.ProfileComplete, &u.MustChangePassword, &u.IsExecutive, &u.AdminPosition, &avatarKey, &avatarAt, &totpEnabledAt, &u.RecoveryCodesRemaining, &u.PdpaConsentedAt,
		&u.UITheme, &u.UILocale,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT role::text FROM user_roles WHERE user_id=$1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		u.Roles = append(u.Roles, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Banking details are deliberately not returned: they are not stored
	// (PDPA, migration 0047). Staff read them from the creditor-form PDF the
	// TA submitted, which is the only place they exist.
	applyDerivedStudyYear(u, currentAcademicYearBE(ctx, s.pool))
	u.AvatarURL = avatarURL(id, avatarKey, avatarAt)
	u.TOTPEnabled = totpEnabledAt != nil
	return u, nil
}

// avatarURL turns a stored key into the API path that serves it. The picture
// itself is never handed out by key — that would let anyone who saw one URL
// enumerate the store — so the path is keyed by user id and resolved server-side.
func avatarURL(id uuid.UUID, key *string, at *time.Time) *string {
	if key == nil || *key == "" {
		return nil
	}
	v := int64(0)
	if at != nil {
		v = at.Unix()
	}
	u := "/api/v1/users/" + id.String() + "/avatar?v=" + strconv.FormatInt(v, 10)
	return &u
}

// AvatarKey returns the stored key for a user's picture, or "" when unset.
func (s *UserService) AvatarKey(ctx context.Context, id uuid.UUID) (string, error) {
	var key *string
	err := s.pool.QueryRow(ctx,
		`SELECT avatar_key FROM users WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&key)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if key == nil {
		return "", nil
	}
	return *key, nil
}

// SetAvatar points the user at a freshly stored image and returns both the URL
// to show and the key that was replaced, if any. Deleting the old blob is the
// caller's job: it must happen only after the row commits, or a failed update
// would leave the user pointing at a file that no longer exists. `actor` is
// logged separately from `id` so a staff member setting a picture on someone
// else's behalf (e.g. while creating the account) shows up correctly in the
// audit trail instead of looking like the target user acted alone.
func (s *UserService) SetAvatar(ctx context.Context, actor, id uuid.UUID, key string) (url string, replaced string, err error) {
	var old *string
	var at time.Time
	err = s.pool.QueryRow(ctx,
		`WITH prev AS (
		     SELECT id, avatar_key FROM users WHERE id=$1 AND deleted_at IS NULL FOR UPDATE
		 )
		 UPDATE users u SET avatar_key=$2, avatar_updated_at=NOW(), updated_at=NOW()
		 FROM prev WHERE u.id = prev.id
		 RETURNING prev.avatar_key, u.avatar_updated_at`,
		id, key).Scan(&old, &at)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", ErrNotFound
		}
		return "", "", err
	}
	if err := s.aud.Log(ctx, audit.Entry{ActorID: &actor, Action: "user.avatar.set", Entity: "user", EntityID: id.String()}); err != nil {
		return "", "", err
	}
	if old != nil && *old != "" && *old != key {
		replaced = *old
	}
	return *avatarURL(id, &key, &at), replaced, nil
}

// RolesOf answers what roles a user holds, including the synthetic
// "executive" role — same query rbac.RBAC.Roles runs, duplicated here because
// UserService has no dependency on the rbac package (it would be circular:
// rbac.Has is what callers use to interpret the result). Used by
// UploadAvatarFor (AUTHZ-01) to check the TARGET's roles, not the caller's.
// LecturerMayEditTA reports whether a lecturer may act on a TA account's
// profile picture: the TA is (or was requested) on one of the lecturer's own
// courses, or the TA is a brand-new account on no course yet — the "just
// created from the request form" case the avatar upload exists for. Any other
// TA in the system belongs to someone else's course.
func (s *UserService) LecturerMayEditTA(ctx context.Context, lecturerID, taID uuid.UUID) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
		         SELECT 1 FROM ta_request_assignments a
		           JOIN ta_requests r        ON r.id = a.request_id
		           JOIN teaching_lecturers l ON l.teaching_course_id = r.teaching_course_id
		          -- Live requests only: a throwaway request that was auto-rejected
		          -- or cancelled must not hand a lecturer another course's TA.
		          WHERE a.ta_id = $2 AND l.lecturer_id = $1
		            AND r.status IN ('submitted','approved'))
		    OR NOT EXISTS (SELECT 1 FROM ta_request_assignments a WHERE a.ta_id = $2)`,
		lecturerID, taID).Scan(&ok)
	return ok, err
}

func (s *UserService) RolesOf(ctx context.Context, userID uuid.UUID) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT role::text FROM user_roles WHERE user_id = $1
		 UNION ALL
		 SELECT 'executive' FROM admin_officers WHERE user_id = $1 AND is_active
		 ORDER BY 1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClearAvatar removes the picture and returns the key to delete from the store.
func (s *UserService) ClearAvatar(ctx context.Context, id uuid.UUID) (string, error) {
	var old *string
	err := s.pool.QueryRow(ctx,
		`WITH prev AS (
		     SELECT id, avatar_key FROM users WHERE id=$1 AND deleted_at IS NULL FOR UPDATE
		 )
		 UPDATE users u SET avatar_key=NULL, avatar_updated_at=NOW(), updated_at=NOW()
		 FROM prev WHERE u.id = prev.id
		 RETURNING prev.avatar_key`, id).Scan(&old)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if err := s.aud.Log(ctx, audit.Entry{ActorID: &id, Action: "user.avatar.clear", Entity: "user", EntityID: id.String()}); err != nil {
		return "", err
	}
	if old == nil {
		return "", nil
	}
	return *old, nil
}

// Authenticate resolves an email + password to a User for the login route.
// It owns the whole login business rule rather than just the credential
// check, so AuthHandler.Login does not have to reimplement any of it:
//
//   - user-enumeration-safe timing — auth.DummyCompare spends the same time a
//     real bcrypt compare would when the account doesn't exist or has no
//     password, so a missing account is indistinguishable from a wrong one.
//   - the per-account lockout in login_gate.go, layered under the route's
//     own per-IP limiter (see handler.Mount's loginLimiter).
//   - an audit entry for every outcome — success, wrong password, or locked
//     — so "why does this account keep getting locked out" has an answer.
//     Best-effort like the login success entry always was: a failed audit
//     write must not itself turn into "you cannot log in".
func (s *UserService) Authenticate(ctx context.Context, email, password, ip, userAgent string) (*User, error) {
	u, hash, err := s.FindByEmail(ctx, email)
	if err != nil || u == nil || hash == "" {
		auth.DummyCompare(password)
		// AUTH-01: ก่อนหน้านี้อีเมลที่หาบัญชีไม่เจอไม่เคยถูก lock เลย ขณะที่
		// อีเมลจริงถูก lock ที่ครั้งที่ 8 ด้วย 429 — ความต่างนั้นเป็น oracle ที่
		// สะอาดมากสำหรับนับว่าอีเมลไหนมีบัญชีจริง (เดิมคอมเมนต์ที่นี่บอกว่า
		// "บัญชีที่ไม่มีอยู่จริงไม่มีอะไรต้องปกป้อง" ซึ่งข้ามเรื่องนี้ไป) —
		// unknownGateCheck/unknownGateFail ให้ผลลัพธ์และข้อความเดียวกันทุก
		// ประการกับเส้นทางบัญชีจริงที่ถูก lock ดู login_gate.go
		if gateErr := unknownGateCheck(email); gateErr != nil {
			return nil, gateErr
		}
		unknownGateFail(email)
		// An attempt against an address that is not an account used to leave NO
		// trace whatsoever — no audit row, nothing but a 401. That is the exact
		// shape of credential stuffing and of someone guessing at staff
		// addresses, and it was the one attack the trail could not see. IP,
		// user agent and request id come from the context.
		//
		// There is no actor_id to record: nobody did this, in the sense the
		// column means. The identifier is recorded as its DOMAIN in clear plus a
		// SHA-256 of the full address — the domain answers "are they working
		// through our own address space", the hash groups repeats and can be
		// matched against a specific address once you have one to test. Neither
		// puts a third party's email address permanently in a table that this
		// migration also made impossible to delete from.
		_ = s.aud.Log(ctx, audit.Entry{
			Action: "auth.login_unknown_account", Entity: "user",
			IP: ip, UserAgent: userAgent,
			Note: attemptedIdentifier(email),
		})
		return nil, &UserError{Status: 401, Msg: "อีเมลหรือรหัสผ่านไม่ถูกต้อง"}
	}
	if err := loginGateCheck(u.ID); err != nil {
		_ = s.aud.Log(ctx, audit.Entry{
			ActorID: &u.ID, Action: "auth.login_locked", Entity: "user",
			EntityID: u.ID.String(), IP: ip, UserAgent: userAgent,
		})
		return nil, err
	}
	if !auth.CheckPassword(hash, password) {
		loginGateFail(u.ID)
		_ = s.aud.Log(ctx, audit.Entry{
			ActorID: &u.ID, Action: "auth.login_failed", Entity: "user",
			EntityID: u.ID.String(), IP: ip, UserAgent: userAgent,
		})
		return nil, &UserError{Status: 401, Msg: "อีเมลหรือรหัสผ่านไม่ถูกต้อง"}
	}
	loginGateSucceed(u.ID)
	_ = s.aud.Log(ctx, audit.Entry{
		ActorID: &u.ID, Action: "auth.login", Entity: "user",
		EntityID: u.ID.String(), IP: ip, UserAgent: userAgent,
	})
	return u, nil
}

func (s *UserService) FindByEmail(ctx context.Context, email string) (*User, string, error) {
	var id uuid.UUID
	var pwHash *string
	err := s.pool.QueryRow(ctx,
		`SELECT id, password_hash FROM users WHERE email = $1 AND is_active AND deleted_at IS NULL`,
		strings.ToLower(email)).Scan(&id, &pwHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	u, err := s.Get(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if pwHash == nil {
		return u, "", nil
	}
	return u, *pwHash, nil
}

// maxUserPage caps one page of List. The screen pages at 15; this ceiling only
// bounds what a hand-written request can ask for.
const maxUserPage = 500

// UserListFilter is every knob the users screen can turn. It is a struct rather
// than more positional arguments because role/search/status/sort are all
// optional strings — as parameters they were trivially swappable at the call
// site with nothing to catch it.
//
// Status and Sort belong HERE, on the server, not in the browser. The screen
// pages at 15 rows; filtering or sorting a page after the fact would drop rows
// out of a page that still claimed to hold 15, and would sort only within the
// page — the first page of a name sort would not be the first 15 names.
type UserListFilter struct {
	Role   string // "" = any role
	Search string // matches email, first/last name, or student id
	Status string // "", "active", "inactive"
	Sort   string // "name" (default) or "email"
	Desc   bool
	Limit  int
	Offset int
}

// orderBy maps the sort key to SQL. It is a whitelist, never interpolation of
// caller input: the ORDER BY clause cannot be parameterized, so an unknown key
// must fall back to the default rather than reach the query.
func (f UserListFilter) orderBy() string {
	dir := "ASC"
	if f.Desc {
		dir = "DESC"
	}
	switch f.Sort {
	case "email":
		return "u.email " + dir
	default:
		return "u.first_name " + dir + ", u.last_name " + dir
	}
}

func (s *UserService) List(ctx context.Context, f UserListFilter) ([]User, int, error) {
	limit, offset := f.Limit, f.Offset
	// An over-large limit clamps to the ceiling; it must NOT fall back to the
	// default. It used to do both in one condition, so asking for 500 returned
	// the SMALLEST page — the users screen requested 500, got 50, and printed an
	// honest total of 51 above a list missing its last row. The one account that
	// sorts last was invisible, and the count above it said otherwise.
	if limit <= 0 {
		limit = 50
	}
	if limit > maxUserPage {
		limit = maxUserPage
	}
	if offset < 0 {
		offset = 0
	}
	where := "u.deleted_at IS NULL"
	args := []any{}
	i := 1
	if f.Role != "" {
		where += " AND EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id=u.id AND ur.role=$" + itoa(i) + "::role_code)"
		args = append(args, f.Role)
		i++
	}
	if f.Search != "" {
		where += " AND (u.email ILIKE $" + itoa(i) + " OR u.first_name ILIKE $" + itoa(i) + " OR u.last_name ILIKE $" + itoa(i) + " OR (u.first_name || ' ' || u.last_name) ILIKE $" + itoa(i) + " OR COALESCE(u.student_id,'') ILIKE $" + itoa(i) + ")"
		args = append(args, "%"+f.Search+"%")
		i++
	}
	switch f.Status {
	case "active":
		where += " AND u.is_active"
	case "inactive":
		where += " AND NOT u.is_active"
	}
	var total int
	if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM users u WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	// u.id closes the ordering. Two people can share a name, and LIMIT/OFFSET
	// over a non-unique sort key lets Postgres return tied rows in a different
	// order per query — the same person could appear on two pages while someone
	// else appeared on none.
	q := `SELECT u.id, u.email, u.title, u.first_name, u.last_name, u.phone, u.study_level::text, u.study_year, u.student_id, u.nationality, u.department, u.is_active, u.profile_completed, u.must_change_password,
	             EXISTS (SELECT 1 FROM admin_officers ao WHERE ao.user_id = u.id AND ao.is_active),
	             COALESCE((SELECT NULLIF(ao.title, '') FROM admin_officers ao WHERE ao.user_id = u.id AND ao.is_active LIMIT 1), NULLIF(u.admin_position, '')),
	             u.avatar_key, u.avatar_updated_at, u.totp_enabled_at IS NOT NULL
	      FROM users u WHERE ` + where + ` ORDER BY ` + f.orderBy() + `, u.id
		  LIMIT $` + itoa(i) + ` OFFSET $` + itoa(i+1)
	args = append(args, limit, offset)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var u User
		var avatarKey *string
		var avatarAt *time.Time
		if err := rows.Scan(&u.ID, &u.Email, &u.Title, &u.FirstName, &u.LastName, &u.Phone, &u.StudyLevel, &u.StudyYear, &u.StudentID, &u.Nationality, &u.Department, &u.IsActive, &u.ProfileComplete, &u.MustChangePassword, &u.IsExecutive, &u.AdminPosition, &avatarKey, &avatarAt, &u.TOTPEnabled); err != nil {
			return nil, 0, err
		}
		u.AvatarURL = avatarURL(u.ID, avatarKey, avatarAt)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	// bulk-load roles
	for k := range out {
		r, err := s.pool.Query(ctx, `SELECT role::text FROM user_roles WHERE user_id=$1`, out[k].ID)
		if err != nil {
			return nil, 0, err
		}
		for r.Next() {
			var s string
			if err := r.Scan(&s); err != nil {
				r.Close()
				return nil, 0, err
			}
			out[k].Roles = append(out[k].Roles, s)
		}
		if err := r.Err(); err != nil {
			r.Close()
			return nil, 0, err
		}
		r.Close()
	}
	// Auto-derive study_year from the student id so it stays current without
	// manual edits every academic year.
	cur := currentAcademicYearBE(ctx, s.pool)
	for k := range out {
		applyDerivedStudyYear(&out[k], cur)
	}
	return out, total, nil
}

// currentAcademicYearBE returns the active term's academic year (Buddhist era),
// or 0 if no term is active.
func currentAcademicYearBE(ctx context.Context, pool *pgxpool.Pool) int {
	var y int
	_ = pool.QueryRow(ctx,
		`SELECT academic_year FROM academic_terms WHERE is_active
		 ORDER BY academic_year DESC, semester DESC LIMIT 1`).Scan(&y)
	return y
}

// deriveStudyYear computes an undergrad's current year from the 2-digit Buddhist
// admission-year prefix of the KKU student id (e.g. "67…" → admitted 2567,
// so in academic year 2569 they are in year 3). Returns 0 when it cannot derive
// a sane 1..8 value, so callers keep the stored value as a fallback for
// irregular ids / transfer students.
func deriveStudyYear(studentID string, curYearBE int) int {
	digits := make([]byte, 0, 2)
	for i := 0; i < len(studentID) && len(digits) < 2; i++ {
		if c := studentID[i]; c >= '0' && c <= '9' {
			digits = append(digits, c)
		}
	}
	if len(digits) < 2 || curYearBE <= 0 {
		return 0
	}
	admitBE := 2500 + int(digits[0]-'0')*10 + int(digits[1]-'0')
	yr := curYearBE - admitBE + 1
	if yr < 1 || yr > 8 {
		return 0
	}
	return yr
}

// applyDerivedStudyYear overrides study_year in place for undergrad users who
// have a student id, keeping the value current automatically.
func applyDerivedStudyYear(u *User, curYearBE int) {
	if u.StudyLevel == nil || *u.StudyLevel != "undergrad" || u.StudentID == nil {
		return
	}
	if yr := deriveStudyYear(*u.StudentID, curYearBE); yr > 0 {
		u.StudyYear = &yr
	}
}

// UpdateInput is a partial patch — only non-nil fields are applied.
type UpdateUserInput struct {
	Email      *string   `json:"email,omitempty" validate:"omitempty,email"`
	Title      *string   `json:"title,omitempty" validate:"omitempty,max=50"`
	FirstName  *string   `json:"first_name,omitempty" validate:"omitempty,min=1,max=100"`
	LastName   *string   `json:"last_name,omitempty" validate:"omitempty,min=1,max=100"`
	Phone      *string   `json:"phone,omitempty" validate:"omitempty,max=20"`
	StudyLevel *string   `json:"study_level,omitempty" validate:"omitempty,oneof=undergrad master phd"`
	StudyYear  *int      `json:"study_year,omitempty" validate:"omitempty,gte=1,lte=8"`
	Roles      *[]string `json:"roles,omitempty" validate:"omitempty,min=1,dive,oneof=admin staff lecturer ta"`
	// Nationality: "thai" or "foreign". Refused once the TA's profile is
	// approved — the approved documents were judged against the old set.
	Nationality *string `json:"nationality,omitempty" validate:"omitempty,oneof=thai foreign"`
	// AdminPosition: pass "" to clear. Staff/admin only — see the handler gate.
	AdminPosition *string `json:"admin_position,omitempty" validate:"omitempty,max=200"`
	// Bank* fields are accepted and ignored (see migration 0047 and Update's
	// own comment below) — never reach the DB or any business logic, so a
	// validate tag here would constrain input that is immediately discarded.
	BankName   *string `json:"bank_name,omitempty"`
	BankBranch *string `json:"bank_branch,omitempty"`
	BranchCode *string `json:"branch_code,omitempty"`
	AccountNo  *string `json:"account_no,omitempty"`
}

func validNationality(v string) bool { return v == "thai" || v == "foreign" }

// assertMayManage keeps the admin account out of staff's reach. Staff run the
// day-to-day user list, but every reversal in this system (unlocking a course,
// reverting a finance_sent month, reading the audit log) needs an admin — so a
// staff member who could switch the admin off, or rewrite its email, could
// remove the only check on staff. Admin targets therefore need an admin actor
// for any change at all.
func (s *UserService) assertMayManage(ctx context.Context, actor, target uuid.UUID) error {
	targetAdmin, err := hasRole(ctx, s.pool, target, "admin")
	if err != nil || !targetAdmin {
		return err
	}
	actorAdmin, err := hasRole(ctx, s.pool, actor, "admin")
	if err != nil {
		return err
	}
	if !actorAdmin {
		return Forbidden("เฉพาะผู้ดูแลระบบ (admin) เท่านั้นที่จัดการบัญชีผู้ดูแลระบบได้")
	}
	return nil
}

func (s *UserService) Update(ctx context.Context, actor, id uuid.UUID, in UpdateUserInput) (*User, error) {
	if in.Roles != nil {
		return nil, Invalid("กรุณาใช้ขั้นตอนเปลี่ยนสิทธิ์ พร้อมเหตุผลและรหัส TOTP")
	}
	if err := s.assertMayManage(ctx, actor, id); err != nil {
		return nil, err
	}
	// KKU SSO signs a person in by EMAIL, so the email of a privileged account
	// is its key. Staff could free their own address, write it onto another
	// staff or executive account and then SSO straight into it — the same
	// takeover ResetPassword already refuses for these roles. Admin only.
	if in.Email != nil && actor != id {
		var cur string
		if err := s.pool.QueryRow(ctx, `SELECT email FROM users WHERE id=$1`, id).Scan(&cur); err != nil {
			return nil, err
		}
		if !strings.EqualFold(cur, strings.TrimSpace(*in.Email)) {
			privileged, err := hasRole(ctx, s.pool, id, "admin", "staff", "executive")
			if err != nil {
				return nil, err
			}
			if privileged {
				actorAdmin, err := hasRole(ctx, s.pool, actor, "admin")
				if err != nil {
					return nil, err
				}
				if !actorAdmin {
					return nil, Forbidden("เปลี่ยนอีเมลของบัญชีผู้ดูแลหรือเจ้าหน้าที่ ต้องให้ผู้ดูแลระบบดำเนินการ")
				}
			}
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// Serialize permission-sensitive profile edits with role changes, then
	// snapshot the stored account rather than recording the PATCH as its state.
	if err := lockUserAdministration(ctx, tx); err != nil {
		return nil, err
	}
	// A target may have become an admin while the profile PATCH was in
	// flight. Recheck after the same lock used by ChangeRoles.
	var mayManage bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id WHERE u.id=$2
	 AND u.is_active AND u.deleted_at IS NULL AND r.role IN ('admin','staff')) AND
	 (NOT EXISTS(SELECT 1 FROM user_roles WHERE user_id=$1 AND role='admin')
	 OR EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id WHERE u.id=$2
	 AND u.is_active AND u.deleted_at IS NULL AND r.role='admin'))`, id, actor).Scan(&mayManage); err != nil {
		return nil, err
	}
	if !mayManage {
		return nil, Forbidden("เฉพาะผู้ดูแลระบบ (admin) เท่านั้นที่จัดการบัญชีผู้ดูแลระบบได้")
	}
	if in.Email != nil && actor != id {
		var mayChangeEmail bool
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM users u WHERE u.id=$1
		 AND lower(u.email)<>lower(trim($3::text))
		 AND (EXISTS(SELECT 1 FROM user_roles r WHERE r.user_id=u.id AND r.role IN ('admin','staff'))
		 OR EXISTS(SELECT 1 FROM admin_officers ao WHERE ao.user_id=u.id AND ao.is_active)))
		 OR EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id WHERE u.id=$2
		 AND u.is_active AND u.deleted_at IS NULL AND r.role='admin')`, id, actor, *in.Email).Scan(&mayChangeEmail); err != nil {
			return nil, err
		}
		if !mayChangeEmail {
			return nil, Forbidden("เปลี่ยนอีเมลของบัญชีผู้ดูแลหรือเจ้าหน้าที่ ต้องให้ผู้ดูแลระบบดำเนินการ")
		}
	}
	beforeUser, err := userSnapshotWithRoles(ctx, tx, id)
	if err != nil {
		return nil, err
	}

	sets := []string{}
	args := []any{}
	i := 1
	add := func(col string, val any) {
		sets = append(sets, col+"=$"+itoa(i))
		args = append(args, val)
		i++
	}
	if in.Email != nil {
		// Only an ACTIVE account can collide (migration 0143); a closed one
		// may keep an address someone else now uses — Activate checks then.
		if err := activeEmailConflict(ctx, tx, *in.Email, id, "ใช้อีเมลนี้"); err != nil {
			var ue *UserError
			if !errors.As(err, &ue) {
				return nil, err
			}
			var active bool
			if qerr := tx.QueryRow(ctx, `SELECT is_active FROM users WHERE id=$1`, id).Scan(&active); qerr != nil {
				return nil, qerr
			}
			if active {
				return nil, err
			}
		}
		add("email", strings.ToLower(*in.Email))
	}
	if in.Title != nil {
		add("title", *in.Title)
	}
	if in.FirstName != nil {
		add("first_name", *in.FirstName)
	}
	if in.LastName != nil {
		add("last_name", *in.LastName)
	}
	if in.Phone != nil {
		add("phone", *in.Phone)
	}
	if in.StudyLevel != nil {
		if *in.StudyLevel == "" {
			sets = append(sets, "study_level=NULL")
		} else {
			sets = append(sets, "study_level=$"+itoa(i)+"::study_level")
			args = append(args, *in.StudyLevel)
			i++
		}
	}
	if in.Nationality != nil {
		if !validNationality(*in.Nationality) {
			return nil, Invalid("สัญชาติต้องเป็น ไทย หรือ ต่างชาติ")
		}
		var cur string
		var approved bool
		if err := tx.QueryRow(ctx, `
			SELECT u.nationality, COALESCE(p.status::text = 'approved', FALSE)
			  FROM users u LEFT JOIN ta_profiles p ON p.user_id = u.id
			 WHERE u.id = $1`, id).Scan(&cur, &approved); err != nil {
			return nil, err
		}
		if cur != *in.Nationality {
			// The approved set was checked as the other nationality's
			// documents; switching would leave an approved profile missing
			// documents nobody reviewed.
			if approved {
				return nil, Conflict("เอกสารของผู้ช่วยสอนคนนี้อนุมัติแล้ว จึงเปลี่ยนสัญชาติไม่ได้")
			}
			add("nationality", *in.Nationality)
		}
	}
	if in.AdminPosition != nil {
		if strings.TrimSpace(*in.AdminPosition) == "" {
			sets = append(sets, "admin_position=NULL")
		} else {
			add("admin_position", strings.TrimSpace(*in.AdminPosition))
		}
	}
	if in.StudyYear != nil {
		// 0 is the "clear" sentinel; any other value is validated to 1..8.
		if *in.StudyYear == 0 {
			sets = append(sets, "study_year=NULL")
		} else {
			if err := validateStudyYear(in.StudyYear); err != nil {
				return nil, err
			}
			sets = append(sets, "study_year=$"+itoa(i))
			args = append(args, *in.StudyYear)
			i++
		}
	}
	if len(sets) > 0 {
		sets = append(sets, "updated_at=NOW()")
		q := "UPDATE users SET " + strings.Join(sets, ", ") + " WHERE id=$" + itoa(i)
		args = append(args, id)
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			if isActiveEmailViolation(err) && in.Email != nil {
				return nil, activeEmailConflict(ctx, s.pool, *in.Email, id, "ใช้อีเมลนี้")
			}
			return nil, err
		}
	}

	// An officer seat keeps a spelled-out copy of the holder's rank for the
	// signature lines (admin_officers.academic_prefix). It was only written
	// when the seat was assigned, so a promotion — ผศ. to รศ. — kept signing
	// every claim with the old rank while the name beside it read live.
	if in.Title != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE admin_officers SET academic_prefix = $2 WHERE user_id = $1`,
			id, documentAcademicPrefix(*in.Title)); err != nil {
			return nil, err
		}
	}

	// Bank fields on the request are accepted and ignored — see migration
	// 0047. Rejecting them would break older clients for no benefit; silently
	// dropping them is what "never stored" means here.

	afterUser, err := userSnapshotWithRoles(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	userEntry := audit.Entry{ActorID: &actor, Action: "user.update", Entity: "user", EntityID: id.String()}
	setAuditDiff(&userEntry, beforeUser, afterUser)
	if err := s.aud.LogTx(ctx, tx, userEntry); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *UserService) Deactivate(ctx context.Context, actor, id uuid.UUID) error {
	if err := s.assertMayManage(ctx, actor, id); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockUserAdministration(ctx, tx); err != nil {
		return err
	}
	// Recheck both identities after serialization, rather than trusting a
	// role read or JWT from before a concurrent demotion/deactivation.
	var allowed bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id
	 WHERE u.id=$1 AND u.is_active AND u.deleted_at IS NULL AND r.role IN ('admin','staff'))
	 AND (NOT EXISTS(SELECT 1 FROM user_roles WHERE user_id=$2 AND role='admin')
	 OR EXISTS(SELECT 1 FROM user_roles WHERE user_id=$1 AND role='admin'))`, actor, id).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return Forbidden("ไม่มีสิทธิ์ปิดใช้งานบัญชีนี้")
	}
	if err = protectLastAdmin(ctx, tx, id); err != nil {
		return err
	}
	if actor == id {
		return Invalid("ไม่สามารถปิดใช้งานบัญชีของตนเองได้")
	}
	before, err := snapshotRow(ctx, tx, "users", id)
	if err != nil {
		return err
	}
	if before == nil {
		return ErrNotFound
	}
	if _, err = tx.Exec(ctx, `UPDATE users SET is_active=FALSE,updated_at=NOW() WHERE id=$1`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE sessions SET revoked_at=NOW(),revoke_reason='account_deactivated' WHERE user_id=$1 AND revoked_at IS NULL`, id); err != nil {
		return err
	}
	after, err := snapshotRow(ctx, tx, "users", id)
	if err != nil {
		return err
	}
	entry := audit.Entry{ActorID: &actor, Action: "user.deactivate", Entity: "user", EntityID: id.String()}
	setAuditDiff(&entry, before, after)
	if err = s.aud.LogTx(ctx, tx, entry); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Activate re-enables a previously deactivated account.
func (s *UserService) Activate(ctx context.Context, actor, id uuid.UUID) error {
	if err := s.assertMayManage(ctx, actor, id); err != nil {
		return err
	}
	var email string
	if err := s.pool.QueryRow(ctx, `SELECT email FROM users WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&email); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := activeEmailConflict(ctx, s.pool, email, id, "เปิดใช้งานบัญชีนี้"); err != nil {
		return err
	}
	err := writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "user.activate", Entity: "user", EntityID: id.String()},
		"users", id,
		func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx,
				`UPDATE users SET is_active = TRUE, updated_at=NOW() WHERE id=$1 AND deleted_at IS NULL`, id)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
			return nil
		})
	if isActiveEmailViolation(err) {
		return activeEmailConflict(ctx, s.pool, email, id, "เปิดใช้งานบัญชีนี้")
	}
	return err
}

// GetEmail returns the current email for a user (used for deactivation confirmation).
func (s *UserService) GetEmail(ctx context.Context, id uuid.UUID) (string, error) {
	var e string
	err := s.pool.QueryRow(ctx, `SELECT email FROM users WHERE id=$1`, id).Scan(&e)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return e, err
}

// passwordRe* match ValidatePassword's character-class requirements.
var (
	passwordHasUpper   = regexp.MustCompile(`[A-Z]`)
	passwordHasLower   = regexp.MustCompile(`[a-z]`)
	passwordHasDigit   = regexp.MustCompile(`[0-9]`)
	passwordHasSpecial = regexp.MustCompile(`[!@#$%^&*()\-_=+\[\]{};:,.<>/?]`)
)

// ValidatePassword enforces the same rule the change-password page already
// shows as live checklist items (ta_payment_front/app/change-password/page.tsx)
// — length + uppercase + lowercase + digit + special char, plus rejecting
// known-weak passwords (see common_passwords.go) — so a caller that reaches
// this endpoint directly (skipping the UI) cannot set something weaker than
// what the UI would have accepted. Kept in sync with that page on purpose:
// the backend being STRICTER than what the UI promises would reject input
// the user was told was fine. Only caller is ChangePassword/UpdatePassword
// (the self-service /change-password flow) — staff account creation and
// admin password reset intentionally use a lighter rule, see their own
// validation.
func ValidatePassword(pw string) error {
	if len(pw) < 8 {
		return Invalid("รหัสผ่านต้องมีอย่างน้อย 8 ตัวอักษร")
	}
	if !passwordHasUpper.MatchString(pw) {
		return Invalid("รหัสผ่านต้องมีตัวพิมพ์ใหญ่อย่างน้อย 1 ตัว")
	}
	if !passwordHasLower.MatchString(pw) {
		return Invalid("รหัสผ่านต้องมีตัวพิมพ์เล็กอย่างน้อย 1 ตัว")
	}
	if !passwordHasDigit.MatchString(pw) {
		return Invalid("รหัสผ่านต้องมีตัวเลขอย่างน้อย 1 ตัว")
	}
	if !passwordHasSpecial.MatchString(pw) {
		return Invalid("รหัสผ่านต้องมีอักขระพิเศษอย่างน้อย 1 ตัว")
	}
	if isCommonPassword(pw) {
		return Invalid("รหัสผ่านนี้พบได้บ่อยเกินไป ไม่ปลอดภัย กรุณาตั้งรหัสอื่น")
	}
	return nil
}

func (s *UserService) UpdatePassword(ctx context.Context, id uuid.UUID, newPassword string) error {
	if err := ValidatePassword(newPassword); err != nil {
		return err
	}
	h, err := auth.HashPassword(newPassword)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`UPDATE users SET password_hash=$1, must_change_password=FALSE, updated_at=NOW() WHERE id=$2`, h, id)
	return err
}

// ChangePassword implements the self-service password change endpoint
// (POST /me/password), covering both a forced first-login change (fresh off
// a system-generated temp password) and a voluntary change from Account
// Settings:
//   - A voluntary change (MustChangePassword == false) must supply and prove
//     a fresh TOTP code, so a hijacked live session on an unattended
//     machine cannot silently take over the account.
//   - Either way, the new password must not equal the current one — for a
//     forced change this is what stops a TA from just keeping the temp
//     password staff saw and relayed to them in plaintext (TempPasswordPanel),
//     and for a voluntary change there is nothing gained from a same-password
//     "change".
//
// ValidatePassword's fuller rule (length/case/digit/special/blocklist) is
// enforced by UpdatePassword below, same as before this method existed.
func (s *UserService) ChangePassword(ctx context.Context, userID uuid.UUID, code, newPassword string) error {
	u, err := s.Get(ctx, userID)
	if err != nil {
		return err
	}
	_, hash, err := s.FindByEmail(ctx, u.Email)
	if err != nil {
		return err
	}
	if !u.MustChangePassword {
		if err := s.mfa.VerifyStepUp(ctx, userID, code); err != nil {
			return err
		}
	}
	if auth.CheckPassword(hash, newPassword) {
		return Invalid("รหัสผ่านใหม่ต้องไม่ซ้ำกับรหัสผ่านเดิม")
	}
	return s.UpdatePassword(ctx, userID, newPassword)
}

// ResetPassword issues a fresh temp password and forces a change on next login.
func (s *UserService) ResetPassword(ctx context.Context, actor, id uuid.UUID) (string, error) {
	tempPw := generateTempPassword(12)
	h, err := auth.HashPassword(tempPw)
	if err != nil {
		return "", err
	}
	// password_hash is redacted in the snapshot, so this records THAT the
	// credential changed and the flags around it (must_change_password, the
	// gate counters) without keeping a second copy of the hash anywhere.
	if err := writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "user.reset_password", Entity: "user", EntityID: id.String()},
		"users", id,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`UPDATE users SET password_hash=$1, must_change_password=TRUE, updated_at=NOW() WHERE id=$2`, h, id)
			return err
		}); err != nil {
		return "", err
	}
	return tempPw, nil
}

func (s *UserService) MarkProfileComplete(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET profile_completed=TRUE, updated_at=NOW() WHERE id=$1`, id)
	return err
}

// activeEmailConflict refuses when ANOTHER active account already holds email.
// Since migration 0143 an address is unique only among active accounts: a
// closed account keeps its address, so staff can create a fresh account for
// someone whose first one was made wrong, but two live accounts can never
// share one — sign-in resolves an address to exactly one active account.
// exclude is the account being changed (uuid.Nil on create).
func activeEmailConflict(ctx context.Context, q querier, email string, exclude uuid.UUID, verb string) error {
	var first, last string
	err := q.QueryRow(ctx,
		`SELECT first_name, last_name FROM users
		  WHERE email = $1 AND is_active AND deleted_at IS NULL AND id <> $2 LIMIT 1`,
		strings.ToLower(strings.TrimSpace(email)), exclude).Scan(&first, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return Conflict(fmt.Sprintf(
		"อีเมล %s ผูกกับบัญชีที่เปิดใช้งานอยู่แล้ว (%s %s) อีเมลหนึ่งเปิดใช้งานได้ครั้งละ 1 บัญชี กรุณาปิดบัญชีนั้นก่อนจึงจะ%sได้",
		strings.ToLower(strings.TrimSpace(email)), first, last, verb))
}

// isActiveEmailViolation reports the race the pre-check above cannot close:
// two requests passing it at once, the second losing on ux_users_email_active.
func isActiveEmailViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "ux_users_email_active"
}

// validateStudyYear allows nil (not set) or 1..8; 0 is handled by callers as a
// clear sentinel and should not reach here as a stored value.
func validateStudyYear(y *int) error {
	if y == nil || *y == 0 {
		return nil
	}
	if *y < 1 || *y > 8 {
		return Invalid("ชั้นปีต้องอยู่ระหว่าง 1 ถึง 8")
	}
	return nil
}

var validRoles = map[string]bool{"admin": true, "staff": true, "lecturer": true, "ta": true}

func validateRoles(roles []string) error {
	for _, r := range roles {
		if !validRoles[r] {
			return Invalid("บทบาทไม่ถูกต้อง: " + r)
		}
	}
	return nil
}

func containsRole(roles []string, want string) bool {
	for _, r := range roles {
		if r == want {
			return true
		}
	}
	return false
}

// validEmail does a lightweight structural check (local@domain.tld). It is not a
// full RFC 5322 validator — just enough to reject obvious garbage.
func validEmail(s string) bool {
	at := strings.IndexByte(s, '@')
	if at <= 0 || at == len(s)-1 {
		return false
	}
	if strings.Count(s, "@") != 1 {
		return false
	}
	domain := s[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	return true
}

func coalesceStr(p *string) any {
	if p == nil {
		return nil
	}
	if *p == "" {
		return nil
	}
	return *p
}

// generateTempPassword returns a URL-safe, human-friendly random string.
// Uses an unambiguous alphabet (no 0/O, 1/l/I) so users can transcribe it.
func generateTempPassword(n int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// Fall back to a fixed but obviously-temporary string; caller can reset again.
		return "Temp-Password-Change-Me"
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func itoa(i int) string {
	// tiny helper to avoid strconv import churn. i is always a small positional
	// SQL placeholder index (1, 2, 3, ...) from a bounded loop over a struct's
	// own fields, never user input — the uint64 conversion cannot overflow.
	return uintToString(uint64(i)) // #nosec G115 -- i is a small bounded counter, not attacker-controlled
}
func uintToString(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// attemptedIdentifier describes a login identifier that matched no account,
// without storing it. "domain=kkumail.com sha256=1f3a…" — enough to count
// attempts, spot a targeted domain and confirm a suspected address, and not
// enough to harvest one.
func attemptedIdentifier(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	domain := ""
	if i := strings.LastIndex(email, "@"); i >= 0 && i+1 < len(email) {
		domain = email[i+1:]
	}
	sum := sha256.Sum256([]byte(email))
	return fmt.Sprintf("domain=%s sha256=%x", domain, sum[:8])
}

// userSnapshotWithRoles is the users row plus the roles it holds, as one image.
//
// Roles live in their own table with no id of its own, so the generic row
// snapshot cannot reach them — and they are the privilege-escalation surface:
// an account quietly gaining "admin" is the change this trail most needs to be
// able to show, side by side with what it held before.
func userSnapshotWithRoles(ctx context.Context, tx pgx.Tx, id uuid.UUID) (map[string]any, error) {
	row, err := snapshotRow(ctx, tx, "users", id)
	if err != nil || row == nil {
		return row, err
	}
	rows, err := tx.Query(ctx,
		`SELECT role::text FROM user_roles WHERE user_id = $1 ORDER BY role`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roles := []string{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		roles = append(roles, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	row["roles"] = roles
	return row, nil
}

// SetUIPreferences saves the caller's own theme and/or language. Either may
// be empty to leave it unchanged. Not audited: it changes how the screen
// looks, nothing anyone else sees or relies on.
func (s *UserService) SetUIPreferences(ctx context.Context, id uuid.UUID, theme, locale string) error {
	if theme != "" && theme != "light" && theme != "dark" && theme != "system" {
		return fmt.Errorf("%w: theme", ErrInvalidInput)
	}
	if locale != "" && locale != "th" && locale != "en" {
		return fmt.Errorf("%w: locale", ErrInvalidInput)
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE users SET ui_theme = COALESCE(NULLIF($2, ''), ui_theme),
		                  ui_locale = COALESCE(NULLIF($3, ''), ui_locale)
		  WHERE id = $1 AND deleted_at IS NULL`, id, theme, locale)
	return err
}
