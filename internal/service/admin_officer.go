package service

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"ta-payment-back/internal/audit"
)

// AdminOfficer is a staff-maintained administrative position. Names and academic
// prefixes are resolved from the linked account; an unassigned seat stays inactive.
type AdminOfficer struct {
	// An omitted ID creates a new position.
	ID             uuid.UUID `json:"id"`
	UserID         uuid.UUID `json:"user_id"`
	AcademicPrefix string    `json:"academic_prefix"`
	FullName       string    `json:"full_name"`
	Title          string    `json:"title"`
	IsActive       bool      `json:"is_active"`
	// IsDean is derived from Title, never stored. Sent to the client so the
	// appointment screen can warn that a deputy will sign as acting without
	// re-implementing the rule — see signer_authority.go.
	IsDean bool `json:"is_dean"`
	// IsHead marks the head-of-department seat, which certifies claim forms.
	// Derived the same way and for the same reason as IsDean.
	IsHead bool `json:"is_head"`
	// CanSignForDean is signer_authority's CanSignForDean for this seat, so the
	// appointment-order screen lists only officers the order will accept
	// instead of offering a head of department and failing on submit.
	CanSignForDean bool `json:"can_sign_for_dean"`
	// LinkedEmail/LinkedActive describe the account UserID points at, so the
	// settings screen can show which account backs a seat and flag one whose
	// account has since been deactivated. Nil only for a pre-migration row
	// nobody has re-linked yet.
	LinkedEmail  *string `json:"linked_email,omitempty"`
	LinkedActive *bool   `json:"linked_active,omitempty"`
}

type AdminOfficerService struct {
	pool *pgxpool.Pool
	aud  *audit.Auditor
}

// userTitleToPrefix mirrors the frontend's USER_TITLE_TO_PREFIX
// (settings/page.tsx) — accounts use the abbreviated academic-title
// vocabulary (see staff/users TITLE_OPTIONS), documents spell it out in
// full. Kept in sync by hand; both lists are short and rarely change.
var userTitleToPrefix = map[string]string{
	"อาจารย์": "อาจารย์",
	"อ. ดร.":  "ดร.",
	"ดร.":     "ดร.",
	"ผศ.":     "ผู้ช่วยศาสตราจารย์",
	"ผศ. ดร.": "ผู้ช่วยศาสตราจารย์ ดร.",
	"รศ.":     "รองศาสตราจารย์",
	"รศ. ดร.": "รองศาสตราจารย์ ดร.",
	"ศ.":      "ศาสตราจารย์",
	"ศ. ดร.":  "ศาสตราจารย์ ดร.",
}

// documentAcademicPrefix spells an account's abbreviated academic title the way
// documents print it ("ผศ. ดร." → "ผู้ช่วยศาสตราจารย์ ดร."). A title outside the
// vocabulary passes through as written rather than vanishing: a signature line
// missing its owner's rank is wrong in a way a slightly unexpected rank is not.
func documentAcademicPrefix(title string) string {
	title = strings.TrimSpace(title)
	if full, ok := userTitleToPrefix[title]; ok {
		return full
	}
	return title
}

// List takes the caller's privilege because this route is deliberately open to
// any authenticated user (document templates render the roster), while
// LinkedEmail/LinkedActive exist only for the staff settings screen. Account
// email is PII this API otherwise restricts to admin/staff/lecturer and records
// via AuditRead, so a plain TA must not receive it here. Both fields are
// `omitempty`: a non-privileged response simply omits them and every rendering
// field is untouched.
func (s *AdminOfficerService) List(ctx context.Context, includeInactive, privileged bool) ([]AdminOfficer, error) {
	q := `SELECT ao.id, ao.user_id, ao.academic_prefix, ao.full_name, ao.title, ao.is_active,
	             u.email, u.is_active
	      FROM admin_officers ao
	      LEFT JOIN users u ON u.id = ao.user_id`
	if !includeInactive {
		q += ` WHERE ao.is_active = TRUE`
	}
	q += ` ORDER BY ao.created_at`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminOfficer{}
	for rows.Next() {
		var o AdminOfficer
		var userID *uuid.UUID
		if err := rows.Scan(&o.ID, &userID, &o.AcademicPrefix, &o.FullName, &o.Title, &o.IsActive,
			&o.LinkedEmail, &o.LinkedActive); err != nil {
			return nil, err
		}
		if userID != nil {
			o.UserID = *userID
		}
		if !privileged {
			o.LinkedEmail = nil
			o.LinkedActive = nil
		}
		o.IsDean = IsDeanTitle(o.Title)
		o.CanSignForDean = CanSignForDean(o.Title)
		o.IsHead = IsHeadTitle(o.Title)
		out = append(out, o)
	}
	return out, rows.Err()
}

// Upsert creates or edits a position, including its name and holder.
func (s *AdminOfficerService) Upsert(ctx context.Context, actor uuid.UUID, in AdminOfficer) (*AdminOfficer, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || utf8.RuneCountInString(in.Title) > 255 {
		return nil, Invalid("กรุณาระบุชื่อตำแหน่งไม่เกิน 255 ตัวอักษร")
	}
	creating := in.ID == uuid.Nil
	action := "admin_officer.update"
	if creating {
		in.ID = uuid.New()
		action = "admin_officer.create"
	}
	if in.UserID == uuid.Nil && in.IsActive {
		return nil, Invalid("กรุณาเลือกผู้ดำรงตำแหน่งก่อนเปิดใช้งาน")
	}
	in.FullName, in.AcademicPrefix = "", ""
	if in.UserID != uuid.Nil {
		// FullName and AcademicPrefix always track the linked account — never the
		// client's own text — so the roster can't say a different name or prefix
		// than the account does.
		var firstName, lastName string
		var userTitle *string
		if err := s.pool.QueryRow(ctx,
			`SELECT first_name, last_name, title FROM users WHERE id=$1 AND deleted_at IS NULL`,
			in.UserID).Scan(&firstName, &lastName, &userTitle); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, Invalid("ไม่พบบัญชีผู้ใช้ที่เลือก")
			}
			return nil, err
		}
		in.FullName = strings.TrimSpace(firstName + " " + lastName)
		in.AcademicPrefix = ""
		if userTitle != nil {
			// documentAcademicPrefix, not a bare map lookup: a title outside the
			// vocabulary used to come back "" and the signer printed with no rank.
			in.AcademicPrefix = documentAcademicPrefix(*userTitle)
		}
	}
	// Derived, so a client that posts it back cannot contradict the title.
	in.IsDean = IsDeanTitle(in.Title)
	in.CanSignForDean = CanSignForDean(in.Title)
	in.IsHead = IsHeadTitle(in.Title)

	// An administrative seat changing hands decides who signs the claim
	// documents, so the trail has to name the person it was taken FROM — not
	// only the one it went to, which is all the request struct could say.
	if err := writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: action, Entity: "admin_officer", EntityID: in.ID.String()},
		"admin_officers", in.ID,
		func(tx pgx.Tx) error {
			var userID any
			if in.UserID != uuid.Nil {
				userID = in.UserID
			}
			if creating {
				_, err := tx.Exec(ctx, `INSERT INTO admin_officers
      (id, user_id, academic_prefix, full_name, title, is_active)
      VALUES ($1,$2,$3,$4,$5,$6)`, in.ID, userID, in.AcademicPrefix, in.FullName, in.Title, in.IsActive)
				return err
			}
			res, err := tx.Exec(ctx, `
				UPDATE admin_officers
				SET user_id=$2, academic_prefix=$3, full_name=$4, is_active=$5, title=$6, updated_at=NOW()
				WHERE id=$1`,
				in.ID, userID, in.AcademicPrefix, in.FullName, in.IsActive, in.Title)
			if err != nil {
				return err
			}
			if res.RowsAffected() == 0 {
				return ErrNotFound
			}
			return nil
		}); err != nil {
		if isUniqueViolation(err) {
			return nil, Invalid("บัญชีนี้ถือตำแหน่งฝ่ายบริหารที่เปิดใช้งานอยู่แล้ว ปิดใช้งานรายชื่อเดิมก่อน")
		}
		return nil, err
	}
	return &in, nil
}

// Delete preserves referenced seats: staff can deactivate them instead.
func (s *AdminOfficerService) Delete(ctx context.Context, actor, id uuid.UUID) error {
	err := writeAuditedRow(ctx, s.pool, s.aud,
		audit.Entry{ActorID: &actor, Action: "admin_officer.delete", Entity: "admin_officer", EntityID: id.String()},
		"admin_officers", id, func(tx pgx.Tx) error {
			res, err := tx.Exec(ctx, `DELETE FROM admin_officers WHERE id=$1`, id)
			if err != nil {
				return err
			}
			if res.RowsAffected() == 0 {
				return ErrNotFound
			}
			return nil
		})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return Invalid("ตำแหน่งนี้มีเอกสารอ้างอิงอยู่ กรุณาปิดใช้งานแทนการลบ")
	}
	return err
}
