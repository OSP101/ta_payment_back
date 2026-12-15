package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"ta-payment-back/internal/antivirus"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/pdfgen"
	"ta-payment-back/internal/pii"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/watermark"
)

type DocsService struct {
	requests *TARequestService
	mfa      *MFAService
	pool     *pgxpool.Pool
	aud      *audit.Auditor
	store    storage.Store
	// av scans uploads before they are stored. Never nil — antivirus.Disabled
	// stands in when no clamd address is configured, so the upload path can ask
	// Enabled() instead of nil-checking.
	av antivirus.Scanner
	// pii encrypts the one field migration 0047 now deliberately makes an
	// exception for — the citizen ID (see citizen_id.go). May be nil in tests
	// that never call a citizen-ID path; every such path guards against that
	// explicitly rather than risk a silent no-op.
	pii *pii.Cipher
	// notify tells the TA when a document or their profile is approved or sent
	// back. Added 15/09/2026 (TOR §3.7 ข.7) — until then a rejection was
	// silent: the TA only found out by opening /ta/documents on their own,
	// which routinely left a "ต้องแก้ไข" sitting unseen until the submission
	// window closed. May be nil in tests that construct DocsService directly
	// without a NotifyService; every send site guards against that.
	notify *NotifyService

	// zipTokens holds one-shot download tokens minted after approve-all so
	// the client can pull the ZIP without re-triggering the approve tx.
	zipTokens sync.Map // token(string) -> *zipTokenEntry
}

// zipTokenEntry pins a download token to a specific actor + user + doc set
// so a leaked token can't be repurposed. TTL is short (60s) and single-use.
type zipTokenEntry struct {
	Actor   uuid.UUID
	UserID  uuid.UUID
	DocIDs  []uuid.UUID
	Expires time.Time
}

// DocKinds is the closed set of supporting-document kinds a TA can submit.
// Kept as a package var so handlers/tests share the same source of truth.
//
// Which of them a TA owes depends on nationality: a Thai TA sends the
// citizen-ID copy (national_id); a foreign TA sends the passport copy
// (passport) instead — the office's rule, 06/10/2026. The per-user set lives
// in SQL, ta_required_doc_kinds (0151).
var DocKinds = map[string]bool{
	"national_id":   true,
	"passport":      true,
	"bank_book":     true,
	"creditor_form": true,
}

// maxDocBytes caps individual TA document uploads. Fiber's BodyLimit is a
// coarser backstop (32 MB for the whole request); this is the per-file rule and
// the one that produces a message a TA can act on. The UI advertises the same
// cap on the file picker so the reject path is rare.
//
// Raised from 2 MB: a phone-scanned ID copy routinely exceeds 2 MB, and TAs were
// being told to shrink the file with no practical way to do it on a phone.
//
// NOTE: config.MaxUploadMB (env MAX_UPLOAD_MB) does NOT control this — it is
// declared and never read anywhere. Setting that variable changes nothing; this
// constant is the limit.
const maxDocBytes int64 = 10 * 1024 * 1024

// maxDocMBLabel is the number the error messages quote. Derived from the
// constant rather than written out: the limit was previously spelled out by hand
// in every refusal, so moving it meant finding each one.
var maxDocMBLabel = strconv.FormatInt(maxDocBytes/(1024*1024), 10)

// errDocTooLarge is the single refusal for an oversized upload.
func errDocTooLarge() error {
	return Invalid("ไฟล์ใหญ่เกิน " + maxDocMBLabel + " MB กรุณาลดขนาดไฟล์แล้วอัปโหลดใหม่")
}

// acceptedDocMIMEs is the file type NEW uploads may use. PDF only, per the
// 24/07/2026 meeting.
//
// Images used to be accepted, and plenty of existing rows are JPEG/PNG — those
// stay readable and reviewable forever. The restriction applies at the door,
// for two reasons the meeting cared about:
//   - the officer download has to become a single merged PDF, which cannot be
//     assembled reliably from a pile of phone photos;
//   - a photo of a document is what a misfiled upload usually looks like, and
//     requiring PDF removes the commonest way to get it wrong.
var acceptedDocMIMEs = map[string]bool{
	"application/pdf": true,
}

// sniffAllowedDoc reports whether head (the leading bytes of an upload) begins
// with a PDF magic-byte signature. We verify the real bytes rather than
// trusting the client-supplied Content-Type / filename extension, both of
// which the client fully controls.
func sniffAllowedDoc(head []byte) bool {
	return bytes.HasPrefix(head, []byte("%PDF"))
}

// taFileStem builds the filename (without extension) for anything downloaded
// about one TA: `รหัสนักศึกษา_ชื่อ_นามสกุล`, e.g. `653020123-4_สมชาย_ใจดี`.
//
// Student ID leads because that is the key the finance office files and
// searches by; the name follows so a human can still recognise the file at a
// glance. Every per-person download shares this helper so the officer's folder
// sorts cleanly instead of mixing `creditor_form_ชื่อ` with `นามสกุล_ชื่อ_วันที่`.
//
// The ID is omitted rather than left blank when the user has none on record —
// a leading underscore reads like a broken export. Names keep their Thai
// characters; only separators that would confuse a filesystem are replaced.
func taFileStem(studentID, firstName, lastName string) string {
	parts := make([]string, 0, 3)
	for _, p := range []string{studentID, firstName, lastName} {
		if p = sanitizeFilenamePart(p); p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "ta_document"
	}
	return strings.Join(parts, "_")
}

// sanitizeFilenamePart strips whitespace and the characters Windows, macOS and
// ZIP entry names variously reject, so a name can never escape its directory
// or produce an unopenable download.
func sanitizeFilenamePart(s string) string {
	s = strings.TrimSpace(s)
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\n', '\r':
			return '_'
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '-'
		}
		return r
	}, s)
}

// filenameExt returns the lowercase extension after the last "." (no dot).
func filenameExt(name string) string {
	i := strings.LastIndex(name, ".")
	if i < 0 || i == len(name)-1 {
		return ""
	}
	return strings.ToLower(name[i+1:])
}

// TAProfile is bound from the client on three routes (UpsertProfile,
// CreditorFormPDF preview, ConfirmCreditorForm) and all three funnel through
// validateProfileInput below before anything is written or rendered — that
// function normalises (strips dashes/spaces) THEN checks exact length/format,
// so the validate tags here deliberately stay looser than the service check:
// they exist to reject an obviously-missing field before the DB/PDF work,
// not to re-derive the normalized format rule (which would risk rejecting a
// validly-formatted-but-not-yet-stripped value, e.g. a dashed national ID,
// before the service gets a chance to normalise it). This is doubly true for
// NationalID: see internal/service/citizen_id.go and internal/pii — it is
// PII that gets encrypted downstream, so the tag here is intentionally just
// "present", not a checksum/format re-implementation.
type TAProfile struct {
	// StudentID/Phone are TrimSpace'd/digit-stripped then pattern-checked by
	// validateProfileInput; required here only guards "missing entirely".
	StudentID string `json:"student_id" validate:"required"`
	Prefix    string `json:"prefix" validate:"required,oneof=นาย นาง นางสาว"`
	Phone     string `json:"phone" validate:"required"`
	// Sensitive inputs. These arrive in the request and are rendered onto the
	// creditor-form PDF. The ID (0076) and bank fields (0152) are also kept,
	// encrypted; the signature is never written anywhere. GetProfile always
	// returns them empty.
	NationalID string `json:"national_id" validate:"required"`
	BankName   string `json:"bank_name" validate:"required,max=200"`
	BankBranch string `json:"bank_branch" validate:"omitempty,max=200"`
	BranchCode string `json:"branch_code" validate:"omitempty,max=50"`
	// AccountNo is digit-stripped then length-checked against the selected
	// bank by validateBank; required here only guards "missing entirely".
	AccountNo   string `json:"account_no" validate:"required"`
	AccountName string `json:"account_name" validate:"required,max=200"`
	// The address feeds the finance office's Template-Suppliers sheet only
	// (not the PDF); sealed with the bank fields — see payee.go. The TA types
	// AddressLine (บ้านเลขที่ หมู่ ถนน) and picks SubDistrictID from the list
	// in thai_address.go; PostalCode is pre-filled from that pick but may be
	// changed. Address is the joined line, built by validateProfileInput.
	AddressLine     string  `json:"address_line" validate:"required,max=500"`
	SubDistrictID   int     `json:"sub_district_id" validate:"required"`
	PostalCode      string  `json:"postal_code"`
	Address         string  `json:"-"`
	SignatureSVG    string  `json:"signature_svg" validate:"required,max=300000"`
	SignaturePNGB64 string  `json:"signature_png_b64" validate:"omitempty,max=300000"`
	Status          string  `json:"status"`
	CurrentRound    int     `json:"current_round"`
	RejectReason    *string `json:"reject_reason,omitempty"`
	// Nationality is output only ("thai" | "foreign"), read from users by
	// GetProfile so the form knows which ID it asks for. Whatever a client
	// sends here is ignored: staff set it on the account, not the TA.
	Nationality string `json:"nationality"`
}

// AllowedPrefixes are the exact strings the PDF overlay knows how to circle.
// Any value outside this set is rejected on submit so the generator never has
// to guess coordinates for an unknown prefix.
var AllowedPrefixes = map[string]bool{
	"นาย":    true,
	"นาง":    true,
	"นางสาว": true,
}

// validateProfileInput checks and normalises a submitted form in place. It is
// shared by the preview, the confirm, and the profile submit so all three agree
// on what a complete form is — none of them can rely on a stored copy to fall
// back on any more.
//
// foreign switches the ID rule: see validateIDNumber.
func validateProfileInput(in *TAProfile, foreign bool) error {
	nid, err := validateIDNumber(in.NationalID, foreign)
	if err != nil {
		return err
	}
	in.NationalID = nid

	sid := strings.TrimSpace(in.StudentID)
	if !studentIDPattern(sid) {
		return Invalid("รหัสนักศึกษาต้องอยู่ในรูปแบบ XXXXXXXXX-X")
	}
	in.StudentID = sid
	if !AllowedPrefixes[in.Prefix] {
		return Invalid("คำนำหน้าต้องเป็น นาย, นาง หรือ นางสาว")
	}
	// Phone goes onto the creditor form, so require a dialable TH number:
	// 9 digits (landline) or 10 (mobile). A foreign TA may only have a home
	// number, so theirs may carry a country code: up to 15 digits (E.164).
	phone := stripNonDigits(in.Phone)
	if foreign {
		if len(phone) < 9 || len(phone) > 15 {
			return Invalid("เบอร์โทรศัพท์ต้องเป็นตัวเลข 9–15 หลัก (ใส่รหัสประเทศได้)")
		}
	} else if len(phone) != 9 && len(phone) != 10 {
		return Invalid("เบอร์โทรศัพท์ต้องเป็นตัวเลข 9–10 หลัก")
	}
	in.Phone = phone
	in.AddressLine = strings.Join(strings.Fields(in.AddressLine), " ")
	if in.AddressLine == "" {
		return Invalid("กรุณากรอกบ้านเลขที่")
	}
	if len([]rune(in.AddressLine)) > 200 {
		return Invalid("บ้านเลขที่ หมู่ ถนน ยาวเกิน 200 ตัวอักษร")
	}
	sd, ok := LookupSubDistrict(in.SubDistrictID)
	if !ok {
		return Invalid("กรุณาเลือกจังหวัด อำเภอ และตำบลจากรายการ")
	}
	in.Address = FormatThaiAddress(in.AddressLine, sd)
	in.PostalCode = stripNonDigits(in.PostalCode)
	if in.PostalCode == "" {
		in.PostalCode = sd.Zip
	}
	if len(in.PostalCode) != 5 {
		return Invalid("รหัสไปรษณีย์ต้องเป็นตัวเลข 5 หลัก")
	}
	if err := validateBank(*in); err != nil {
		return err
	}
	if strings.TrimSpace(in.SignatureSVG) == "" {
		return Invalid("กรุณาเซ็นชื่อในช่องลายเซ็น")
	}
	if !safeSignatureSVG(in.SignatureSVG) {
		return Invalid("ข้อมูลลายเซ็นไม่ถูกต้อง กรุณาเซ็นใหม่")
	}
	// Signature payloads are user-controlled and otherwise unbounded; cap both
	// the SVG path data and the rasterized PNG so a client can't wedge a request.
	if len(in.SignatureSVG) > 300000 || len(in.SignaturePNGB64) > 300000 {
		return Invalid("ลายเซ็นมีขนาดใหญ่เกินไป")
	}
	return nil
}

// UpsertProfile records that the TA submitted a complete form. It writes
// workflow state only — status, round, timestamps — plus the student id and
// phone, which live on `users` and are not part of the PDPA-sensitive set.
//
// The signature is never persisted. The national ID (migration 0076) and the
// bank account + address (migration 0152) are kept encrypted; everything else
// sensitive travels to BuildCreditorFormPDF in the same request and ends there.
func (s *DocsService) UpsertProfile(ctx context.Context, userID uuid.UUID, in TAProfile) error {
	// Defense-in-depth: the frontend already blocks this form behind
	// PdpaConsentModal until /me/pdpa-consent succeeds, so this should be
	// unreachable in normal use — but the API itself must not accept PII
	// from someone who was never shown the notice, in case that gate is ever
	// skipped (a direct API call, a future client, a frontend bug). Checked
	// before validation so the response is unambiguous: this request would
	// be refused regardless of what the payload contains.
	if consented, err := s.HasPdpaConsent(ctx, userID); err != nil {
		return err
	} else if !consented {
		return Forbidden("กรุณายอมรับข้อตกลงการเก็บและใช้ข้อมูลส่วนบุคคล (PDPA) ก่อนบันทึกข้อมูล")
	}
	foreign, err := userIsForeign(ctx, s.pool, userID)
	if err != nil {
		return err
	}
	if err := validateProfileInput(&in, foreign); err != nil {
		return err
	}
	sid, phone := in.StudentID, in.Phone

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Match Upload's lock order, including when the profile does not exist yet.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, userID.String()); err != nil {
		return err
	}

	// Determine the effective round: if the current profile is approved we
	// refuse to overwrite (should not happen — FE hides the form). Otherwise
	// if it exists and is 'rejected' or 'needs_fix' we bump the round.
	var prevStatus string
	var prevRound int
	err = tx.QueryRow(ctx,
		`SELECT status::text, current_round FROM ta_profiles WHERE user_id = $1 FOR UPDATE`, userID,
	).Scan(&prevStatus, &prevRound)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		prevStatus = ""
		prevRound = 0
	case err != nil:
		return err
	}
	if prevStatus == "approved" {
		// A UserError, not a bare error: this is an expected refusal the TA should
		// read, and a bare error surfaced as a 500 with English text.
		return Conflict("โปรไฟล์ได้รับการอนุมัติแล้ว หากต้องการแก้ไข กรุณาติดต่อเจ้าหน้าที่เพื่อเปิดแก้ไข")
	}

	// These fields produce the creditor form: accepting a correction to an
	// unrelated attachment must not allow changes behind its approved PDF.
	var creditorStatus string
	err = tx.QueryRow(ctx, `SELECT status::text FROM ta_documents
		WHERE user_id=$1 AND kind='creditor_form' AND superseded_at IS NULL FOR UPDATE`, userID).Scan(&creditorStatus)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if creditorStatus == "approved" {
		return Conflict("แบบแจ้งเจ้าหนี้ได้รับการอนุมัติแล้ว หากต้องการแก้ไขข้อมูลส่วนตัว บัญชี หรือลายเซ็น กรุณาติดต่อเจ้าหน้าที่เพื่อตีกลับเอกสารนี้ก่อน")
	}
	if _, err := tx.Exec(ctx,
		`UPDATE users SET student_id = $2, phone = $3, updated_at = NOW() WHERE id = $1`,
		userID, sid, phone); err != nil {
		return err
	}

	// Keep ta_enrollments (migration 0094) in sync with this self-service
	// edit. We only reach here when prevStatus != "approved" (checked just
	// above), so per the confirmed onboarding boundary this IS a still-open,
	// freely-editable round — a student_id correction here is not a new
	// education-level transition, it's a fix to the same period. So: update
	// the TA's active enrollment row in place rather than opening a new one.
	// A user with no enrollment row at all yet (their first-ever submission)
	// gets one created here, self-authored (created_by = their own id, not
	// staff) — EnrollmentService.RecordTransition is the staff-only path that
	// opens every SUBSEQUENT period, once one already exists.
	var hasActiveEnrollment, hasAnyEnrollment bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM ta_enrollments WHERE user_id = $1 AND ended_at IS NULL),
		       EXISTS (SELECT 1 FROM ta_enrollments WHERE user_id = $1)`,
		userID).Scan(&hasActiveEnrollment, &hasAnyEnrollment); err != nil {
		return err
	}
	switch {
	case hasActiveEnrollment:
		if _, err := tx.Exec(ctx,
			`UPDATE ta_enrollments SET student_id = $2 WHERE user_id = $1 AND ended_at IS NULL`,
			userID, sid); err != nil {
			return err
		}
	case !hasAnyEnrollment:
		var level string
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(study_level::text, 'undergrad') FROM users WHERE id = $1`, userID,
		).Scan(&level); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO ta_enrollments (user_id, student_id, study_level, created_by) VALUES ($1,$2,$3::study_level,$1)`,
			userID, sid, level); err != nil {
			return err
		}
	default:
		// Enrollment history exists but none of it is active — should not
		// happen under the staff-only RecordTransition flow (every close
		// pairs with an open in the same transaction). Leave ta_enrollments
		// untouched rather than have self-service silently open a new period
		// in an already-inconsistent state; users.student_id above still
		// gets updated as before.
	}

	round := prevRound
	if round == 0 {
		round = 1
	} else if prevStatus == "rejected" || prevStatus == "needs_fix" {
		round = prevRound + 1
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO ta_profiles (user_id, prefix, status, completed_at, current_round, reject_reason)
		VALUES ($1,$2,'submitted', NOW(), $3, NULL)
		ON CONFLICT (user_id) DO UPDATE SET
		  prefix = EXCLUDED.prefix,
		  status = 'submitted',
		  completed_at = NOW(),
		  current_round = EXCLUDED.current_round,
		  reject_reason = NULL`,
		userID, in.Prefix, round); err != nil {
		return err
	}

	// Encrypted, unlike everything else validateProfileInput checked — see
	// migration 0076 and internal/pii for why the citizen ID alone is kept.
	if err := s.storeCitizenID(ctx, tx, userID, in.NationalID); err != nil {
		return err
	}
	// Bank account + address, sealed the same way (migration 0152) for the
	// finance office's Template-Suppliers sheet.
	if err := s.storePayee(ctx, tx, userID, in); err != nil {
		return err
	}

	// Insert (or upsert) the immutable snapshot for this round. The row is
	// unique by (user_id, round) so re-saving the same round overwrites the
	// draft snapshot rather than creating dupes.
	// Per-round audit trail: when it was sent, what staff decided, why it was
	// sent back. The values themselves are deliberately not snapshotted.
	if _, err := tx.Exec(ctx, `
		INSERT INTO ta_profile_submissions (user_id, round, prefix, status)
		VALUES ($1,$2,$3,'submitted')
		ON CONFLICT (user_id, round) DO UPDATE SET
		  prefix=EXCLUDED.prefix, status='submitted', submitted_at=NOW(),
		  reviewed_at=NULL, reviewed_by=NULL, reject_reason=NULL`,
		userID, round, in.Prefix,
	); err != nil {
		return err
	}

	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &userID, Action: "ta_profile.submit", Entity: "ta_profile",
		EntityID: userID.String(), After: map[string]any{"round": round}}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return nil
}

// GetProfile returns the TA's payment profile, pre-filled from what the system
// already knows about them.
//
// The query starts FROM users with a LEFT JOIN, not from ta_profiles: a TA who
// has never opened this form has no ta_profiles row at all, and the previous
// inner join made that case an error, which the handler turned into a null
// body. The result was a first-time TA retyping their student id, phone and
// name — data staff had already entered — which is exactly what the
// 24/07/2026 meeting asked to stop.
//
// Only fields the system can know are seeded. Bank details and the national ID
// are left blank because guessing them would be worse than an empty box.
func (s *DocsService) GetProfile(ctx context.Context, userID uuid.UUID) (*TAProfile, error) {
	p := &TAProfile{}
	var userTitle, firstName, lastName string
	err := s.pool.QueryRow(ctx,
		// Only non-sensitive prefill. Bank details and the signature are not
		// stored anywhere (migration 0047), so the form comes back blank for
		// those and the TA re-enters them whenever a new creditor form has to
		// be produced. The national ID IS stored now (migration 0076), but
		// encrypted and deliberately NOT selected here — see citizen_id.go's
		// RevealCitizenID for the one function allowed to read it back.
		`SELECT COALESCE(u.student_id,''), COALESCE(p.prefix,''), COALESCE(u.phone,''),
		        COALESCE(p.status::text, 'pending'), p.reject_reason, COALESCE(p.current_round, 1),
		        COALESCE(u.title,''), COALESCE(u.first_name,''), COALESCE(u.last_name,''),
		        u.nationality
		 FROM users u
		 LEFT JOIN ta_profiles p ON p.user_id = u.id
		 WHERE u.id = $1`, userID).Scan(
		&p.StudentID, &p.Prefix, &p.Phone,
		&p.Status, &p.RejectReason, &p.CurrentRound,
		&userTitle, &firstName, &lastName, &p.Nationality)
	if err != nil {
		return nil, err
	}

	// users.title carries academic titles too ("ผศ. ดร."), which the creditor
	// form's prefix circles cannot render — seed only when it is one of the
	// three the form accepts.
	if p.Prefix == "" && AllowedPrefixes[userTitle] {
		p.Prefix = userTitle
	}
	// The bank account name is the person's own name in almost every case.
	// Seeding it saves the most-retyped field; it stays editable because the
	// passbook is the authority when they disagree.
	if p.AccountName == "" {
		p.AccountName = strings.TrimSpace(strings.Join(
			[]string{p.Prefix, firstName, lastName}, " "))
		p.AccountName = strings.Join(strings.Fields(p.AccountName), " ")
	}
	return p, nil
}

// scanUpload runs the virus scan and decides what a failure means.
//
// FAIL-CLOSED, on purpose. There are three outcomes and they are NOT two:
//
//   - clean            → allow
//   - signature found  → reject, and record it (the uploader is told nothing
//     about the signature; naming it only helps an attacker
//     iterate)
//   - scan unavailable → REJECT. This is the decision worth being explicit
//     about: treating "the scanner is down" as "the file is fine" turns the
//     control off exactly when it is least observable, and an attacker who can
//     reach clamd can then also disable it. An upload outage is visible and
//     recoverable; a silently unscanned file is neither.
//
// When no scanner is configured at all (antivirus.Disabled), uploads proceed —
// otherwise no deployment could ever run without clamd. That gap is logged at
// startup rather than here, so it is stated once and loudly instead of once per
// upload.
func (s *DocsService) scanUpload(ctx context.Context, userID uuid.UUID, kind, filename string, body []byte) error {
	if s.av == nil || !s.av.Enabled() {
		return nil
	}
	err := s.av.Scan(ctx, bytes.NewReader(body))
	if err == nil {
		return nil
	}

	var infected *antivirus.ErrInfected
	if errors.As(err, &infected) {
		if err := s.aud.Log(ctx, audit.Entry{
			ActorID: &userID, Action: "ta_doc.upload_infected", Entity: "ta_document",
			After: map[string]any{
				"kind": kind, "filename": filename,
				"signature": infected.Signature, "size_bytes": len(body),
			},
		}); err != nil {
			return err
		}
		return &UserError{
			Status: 422,
			Msg:    "ไฟล์นี้ตรวจพบความเสี่ยงด้านความปลอดภัย จึงไม่รับอัปโหลด กรุณาสแกนไวรัสในเครื่องแล้วสร้างไฟล์ PDF ใหม่",
		}
	}

	// Scan could not complete. Log the reason for whoever has to fix clamd, and
	// refuse — see the fail-closed note above.
	log.Printf("antivirus: scan failed for %s upload by %s: %v", kind, userID, err)
	if err := s.aud.Log(ctx, audit.Entry{
		ActorID: &userID, Action: "ta_doc.upload_scan_failed", Entity: "ta_document",
		After: map[string]any{"kind": kind, "filename": filename, "error": err.Error()},
	}); err != nil {
		return err
	}
	return &UserError{
		Status: 503,
		Msg:    "ระบบตรวจไวรัสไม่พร้อมใช้งานชั่วคราว จึงยังไม่รับอัปโหลด กรุณาลองใหม่อีกครั้ง หากยังไม่ได้โปรดแจ้งผู้ดูแลระบบ",
	}
}

// Upload stores a supporting document and marks any previous non-superseded
// row of the same kind for that user as superseded. Round increments each
// time the TA replaces a rejected doc so history shows submission attempts.
// assertMayStoreDocument holds the two preconditions for persisting a TA's
// national-ID scan, bank book, or creditor form:
//
//  1. PDPA consent for the current notice version. These are the most sensitive
//     records in the system; the API must refuse to collect them from someone
//     who was never shown the notice, whichever client or route they arrive by.
//
//  2. The profile is not already approved. An approved profile is the staff's
//     sign-off on the documents behind it, including the bank account payouts
//     go to. Replacing one afterwards would silently swap a reviewed value for
//     an unreviewed one — and, because review queues key off the profile flag,
//     the swap would not appear in any queue. Staff reopen the profile (or
//     reject a document, which now also reopens it) when a change is genuine.
func (s *DocsService) assertMayStoreDocument(ctx context.Context, userID uuid.UUID) error {
	if consented, err := s.HasPdpaConsent(ctx, userID); err != nil {
		return err
	} else if !consented {
		return Forbidden("กรุณายอมรับข้อตกลงการเก็บและใช้ข้อมูลส่วนบุคคล (PDPA) ก่อนส่งเอกสาร")
	}
	var status string
	err := s.pool.QueryRow(ctx,
		`SELECT status::text FROM ta_profiles WHERE user_id = $1`, userID).Scan(&status)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if status == "approved" {
		return Conflict("โปรไฟล์ได้รับการอนุมัติแล้ว หากต้องการแก้ไขเอกสาร กรุณาติดต่อเจ้าหน้าที่เพื่อเปิดแก้ไข")
	}
	return nil
}

func (s *DocsService) Upload(ctx context.Context, userID uuid.UUID, kind, filename, mime string, size int64, r io.Reader) (uuid.UUID, error) {
	if !DocKinds[kind] {
		return uuid.Nil, Invalid("ประเภทเอกสารไม่ถูกต้อง")
	}
	// A kind that is valid but not this TA's (a passport from a Thai TA) would
	// sit outside every completeness count and never be reviewed.
	if required, err := requiredDocKindsOf(ctx, s.pool, userID); err != nil {
		return uuid.Nil, err
	} else if !slices.Contains(required, kind) {
		return uuid.Nil, Invalid("เอกสารประเภทนี้ไม่ต้องส่งสำหรับบัญชีของท่าน")
	}
	// Both rules below live HERE, at the one function every document write goes
	// through, rather than on individual routes. They used to be enforced only
	// by UpsertProfile, so POST /me/documents and the generated creditor form
	// (AttachGeneratedCreditorForm) both skipped them — each new caller was a
	// new way around a rule nobody had meant to relax.
	if err := s.assertMayStoreDocument(ctx, userID); err != nil {
		return uuid.Nil, err
	}
	if size > maxDocBytes {
		return uuid.Nil, errDocTooLarge()
	}
	// Reject unsupported file types up front — same rule the UI enforces.
	// Trust MIME when the client sets a known one, else fall back to the
	// filename extension so browsers that omit type still work.
	if mime != "" && !acceptedDocMIMEs[mime] {
		return uuid.Nil, Invalid("รองรับเฉพาะไฟล์ PDF เท่านั้น หากถ่ายรูปมา กรุณาแปลงเป็น PDF ก่อนอัปโหลด")
	}
	if mime == "" && filenameExt(filename) != "pdf" {
		return uuid.Nil, Invalid("รองรับเฉพาะไฟล์ PDF เท่านั้น หากถ่ายรูปมา กรุณาแปลงเป็น PDF ก่อนอัปโหลด")
	}

	// Read the whole file into memory before anything touches storage.
	//
	// The previous version streamed straight to disk and then checked the size
	// again afterwards, deleting the file if it turned out too big — the client
	// supplies Content-Length, so that second check was load-bearing. Buffering
	// removes the write-then-delete dance, and it is what makes scanning
	// possible at all: the scanner and the store both need the same bytes, and a
	// stream can only be read once.
	//
	// Bounded by construction: LimitReader stops one byte past the cap, so a
	// client lying about its length cannot make this allocate without limit.
	buf, err := io.ReadAll(io.LimitReader(r, maxDocBytes+1))
	if err != nil {
		return uuid.Nil, err
	}
	if int64(len(buf)) > maxDocBytes {
		return uuid.Nil, errDocTooLarge()
	}
	if len(buf) == 0 {
		return uuid.Nil, Invalid("ไฟล์ว่าง กรุณาเลือกไฟล์ใหม่")
	}

	// Content sniffing: the MIME/extension checks above are advisory only since
	// the client controls both. Confirm the file is genuinely a PDF from its
	// leading bytes.
	if !sniffAllowedDoc(buf) {
		return uuid.Nil, Invalid("ไฟล์นี้ไม่ใช่ PDF จริง (ตรวจจากเนื้อไฟล์ ไม่ใช่นามสกุล) กรุณาแปลงเป็น PDF ก่อนอัปโหลด")
	}

	// Virus scan BEFORE storage, so an infected file never lands on disk at all
	// — quarantining afterwards would mean the malicious bytes were written,
	// indexed, and briefly downloadable.
	if err := s.scanUpload(ctx, userID, kind, filename, buf); err != nil {
		return uuid.Nil, err
	}

	// A "%PDF" header is not a readable PDF. Run the file through the same
	// pass the staff preview uses, so what is accepted here is what an officer
	// can open (UAT DEF-002). After the scan, so pdfcpu never parses bytes the
	// scanner has not cleared.
	if err := watermark.CheckPDF(buf); err != nil {
		return uuid.Nil, Invalid("ไฟล์ PDF นี้เสียหาย ตั้งรหัสผ่านไว้ หรือเปิดอ่านไม่ได้ กรุณาบันทึกหรือส่งออกเป็น PDF ใหม่ (ไม่ตั้งรหัสผ่าน) แล้วอัปโหลดอีกครั้ง")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)

	// Serialize uploads even before a profile/current document exists. The
	// profile lock is shared with staff approval/rejection transactions.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, userID.String()); err != nil {
		return uuid.Nil, err
	}
	var profileStatus string
	err = tx.QueryRow(ctx, `SELECT status::text FROM ta_profiles WHERE user_id=$1 FOR UPDATE`, userID).Scan(&profileStatus)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	if profileStatus == "approved" {
		return uuid.Nil, Conflict("โปรไฟล์ได้รับการอนุมัติแล้ว หากต้องการแก้ไขเอกสาร กรุณาติดต่อเจ้าหน้าที่เพื่อเปิดแก้ไข")
	}

	var prevID uuid.UUID
	var prevRound int
	var prevStatus, prevKey string
	err = tx.QueryRow(ctx, `
		SELECT id, round, status::text, storage_key FROM ta_documents
		WHERE user_id = $1 AND kind = $2 AND superseded_at IS NULL FOR UPDATE`,
		userID, kind,
	).Scan(&prevID, &prevRound, &prevStatus, &prevKey)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		prevRound = 0
	case err != nil:
		return uuid.Nil, err
	}
	if prevStatus == "approved" {
		return uuid.Nil, Conflict("เอกสารนี้ได้รับการอนุมัติแล้ว หากต้องการแก้ไข กรุณาติดต่อเจ้าหน้าที่เพื่อตีกลับเอกสาร")
	}
	// A retry of a pending upload is the same submission, including when the
	// file was renamed. Rejected documents may be deliberately resubmitted.
	if prevStatus == "submitted" {
		previous, err := s.store.Open(prevKey)
		if err != nil {
			return uuid.Nil, err
		}
		old, readErr := io.ReadAll(io.LimitReader(previous, maxDocBytes+1))
		closeErr := previous.Close()
		if readErr != nil {
			return uuid.Nil, readErr
		}
		if closeErr != nil {
			return uuid.Nil, closeErr
		}
		if bytes.Equal(old, buf) {
			return prevID, nil
		}
	}

	key, savedSize, err := s.store.Save("ta_docs", filename, bytes.NewReader(buf))
	if err != nil {
		return uuid.Nil, err
	}
	size = savedSize

	// A staff reset can retire the current row before its replacement arrives.
	// Count history too so that replacement never restarts at round 1.
	var newRound int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(round),0)+1 FROM ta_documents WHERE user_id=$1 AND kind=$2`, userID, kind).Scan(&newRound); err != nil {
		_ = s.store.Delete(key)
		return uuid.Nil, err
	}

	// Three-step supersede so we satisfy both constraints in the schema:
	//   1) Free the partial unique index (user_id, kind) WHERE superseded_at IS NULL
	//      by marking the old row's superseded_at first (superseded_by still NULL,
	//      so the FK check is trivially satisfied).
	//   2) INSERT the new row.
	//   3) Point superseded_by at the new row — now the FK target exists.
	// Doing this in a single UPDATE + INSERT pair fails with FK 23503 because
	// the new id doesn't exist yet when the UPDATE runs.
	id := uuid.New()
	if prevRound > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE ta_documents SET superseded_at = NOW() WHERE id = $1`,
			prevID); err != nil {
			_ = s.store.Delete(key)
			return uuid.Nil, err
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ta_documents (id, user_id, kind, filename, mime, size_bytes, storage_key, status, round)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'submitted',$8)`,
		id, userID, kind, filename, mime, size, key, newRound); err != nil {
		_ = s.store.Delete(key)
		return uuid.Nil, err
	}
	if prevRound > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE ta_documents SET superseded_by = $2 WHERE id = $1`,
			prevID, id); err != nil {
			_ = s.store.Delete(key)
			return uuid.Nil, err
		}
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &userID, Action: "ta_doc.upload", Entity: "ta_document",
		EntityID: id.String(), After: map[string]any{"kind": kind, "filename": filename, "round": newRound}}); err != nil {
		// The blob is already in object storage but the row will roll back, so
		// it has to go too — same cleanup every other failure below the upload
		// performs. Without it a failed audit leaks an unreferenced file.
		_ = s.store.Delete(key)
		return uuid.Nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		_ = s.store.Delete(key)
		return uuid.Nil, err
	}
	return id, nil
}

type Document struct {
	ID            uuid.UUID  `json:"id"`
	Kind          string     `json:"kind"`
	Filename      string     `json:"filename"`
	MIME          string     `json:"mime"`
	Size          int64      `json:"size_bytes"`
	Status        string     `json:"status"`
	Round         int        `json:"round"`
	UploadedAt    *time.Time `json:"uploaded_at,omitempty"`
	ReviewedAt    *time.Time `json:"reviewed_at,omitempty"`
	Superseded    bool       `json:"superseded"`
	RejectReason  *string    `json:"reject_reason,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	FileDeletedAt *time.Time `json:"file_deleted_at,omitempty"`
	StorageKey    string     `json:"-"`
}

// ListForUser returns only current (non-superseded) documents for a user.
// This is what the TA sees on their onboarding page.
func (s *DocsService) ListForUser(ctx context.Context, userID uuid.UUID) ([]Document, error) {
	return s.queryDocs(ctx,
		`SELECT id, kind, filename, mime, size_bytes, status::text, COALESCE(round,1),
		        uploaded_at, reviewed_at, superseded_at IS NOT NULL, reject_reason,
		        expires_at, file_deleted_at, storage_key
		 FROM ta_documents
		 WHERE user_id = $1 AND superseded_at IS NULL
		 ORDER BY uploaded_at DESC`, userID)
}

// ListAllForUser returns every doc the user has ever uploaded, current and
// superseded, newest first. Used by staff review to inspect history.
func (s *DocsService) ListAllForUser(ctx context.Context, userID uuid.UUID) ([]Document, error) {
	return s.queryDocs(ctx,
		`SELECT id, kind, filename, mime, size_bytes, status::text, COALESCE(round,1),
		        uploaded_at, reviewed_at, superseded_at IS NOT NULL, reject_reason,
		        expires_at, file_deleted_at, storage_key
		 FROM ta_documents
		 WHERE user_id = $1
		 ORDER BY uploaded_at DESC`, userID)
}

func (s *DocsService) queryDocs(ctx context.Context, sql string, args ...any) ([]Document, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Document{}
	for rows.Next() {
		var d Document
		var uploadedAt, reviewedAt, expiresAt, fileDeletedAt *time.Time
		if err := rows.Scan(&d.ID, &d.Kind, &d.Filename, &d.MIME, &d.Size, &d.Status, &d.Round,
			&uploadedAt, &reviewedAt, &d.Superseded, &d.RejectReason,
			&expiresAt, &fileDeletedAt, &d.StorageKey); err != nil {
			return nil, err
		}
		d.UploadedAt = uploadedAt
		d.ReviewedAt = reviewedAt
		d.ExpiresAt = expiresAt
		d.FileDeletedAt = fileDeletedAt
		out = append(out, d)
	}
	return out, rows.Err()
}

// OpenStored fetches the file bytes plus the owner user_id so callers can
// enforce access control.
func (s *DocsService) OpenStored(ctx context.Context, id uuid.UUID) (rc io.ReadCloser, filename, mime string, ownerID uuid.UUID, err error) {
	var key string
	err = s.pool.QueryRow(ctx,
		`SELECT storage_key, filename, mime, user_id FROM ta_documents WHERE id = $1`, id,
	).Scan(&key, &filename, &mime, &ownerID)
	if err != nil {
		return nil, "", "", uuid.Nil, err
	}
	rc, err = s.store.Open(key)
	return rc, filename, mime, ownerID, err
}

// assertReviewableDocument must run after taking the owner's profile lock.
// An officer's stale tab must never approve/reject a superseded revision.
func assertReviewableDocument(ctx context.Context, tx pgx.Tx, docID uuid.UUID, approve bool) error {
	// Guard: cannot review a superseded doc — that would silently rewrite
	// history and break the audit trail.
	var superseded bool
	var curStatus string
	err := tx.QueryRow(ctx,
		`SELECT superseded_at IS NOT NULL, status::text FROM ta_documents WHERE id = $1 FOR UPDATE`, docID,
	).Scan(&superseded, &curStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return NotFound("ไม่พบเอกสารนี้ อาจถูกลบไปแล้ว กรุณารีเฟรชหน้า")
	}
	if err != nil {
		return err
	}
	if superseded {
		return Conflict("เอกสารฉบับนี้ถูกแทนที่ด้วยฉบับใหม่แล้ว กรุณารีเฟรชหน้าแล้วตรวจฉบับล่าสุด")
	}
	// A rejected document stays rejected until the TA uploads a replacement
	// (which supersedes this row). Approving it in place would pass the very
	// file the officer already judged wrong, without the TA fixing anything.
	if approve && (curStatus == "rejected" || curStatus == "needs_fix") {
		return Conflict("เอกสารนี้ถูกตีกลับแล้ว ต้องรอให้ TA อัปโหลดฉบับใหม่ก่อนจึงจะอนุมัติได้")
	}

	return nil
}

func (s *DocsService) Review(ctx context.Context, actor, docID uuid.UUID, approve bool, reason string) error {
	reason = strings.TrimSpace(reason)
	// Every refusal below is something an officer can trigger from the UI (a
	// whitespace-only reason, an old tab after the TA re-uploaded), so each is
	// a Thai UserError — the English errors.New these used to be reached the
	// officer as a bare "ระบบขัดข้อง" 500.
	if !approve && reason == "" {
		return Invalid("กรุณาระบุเหตุผลที่ตีกลับเอกสาร")
	}
	status := "approved"
	if !approve {
		status = "rejected"
	}

	if !approve {
		// A transaction for a single UPDATE, so the rejection and the record of
		// it land together — the approve branch below already works that way,
		// and a document whose rejection is missing from the trail is exactly
		// the case a TA would dispute.
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		var owner uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT user_id FROM ta_documents WHERE id=$1`, docID).Scan(&owner); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return NotFound("ไม่พบเอกสารนี้ อาจถูกลบไปแล้ว กรุณารีเฟรชหน้า")
			}
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT user_id FROM ta_profiles WHERE user_id=$1 FOR UPDATE`, owner); err != nil {
			return err
		}
		if err := assertReviewableDocument(ctx, tx, docID, approve); err != nil {
			return err
		}
		var rejUserID uuid.UUID
		if err := tx.QueryRow(ctx,
			`UPDATE ta_documents SET status=$1::doc_status, reject_reason=$2, reviewed_at=NOW(), reviewed_by=$3
			 WHERE id=$4 RETURNING user_id`,
			status, reason, actor, docID).Scan(&rejUserID); err != nil {
			return err
		}
		// Every rejection returns the profile and its current submission for
		// correction, including a first submission still awaiting review.
		if _, err := tx.Exec(ctx, `
			UPDATE ta_profiles
			   SET status='needs_fix', reject_reason=$2, verified_at=NOW(), verified_by=$3
			 WHERE user_id=$1`,
			rejUserID, reason, actor); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ta_profile_submissions
			   SET status='needs_fix', reject_reason=$2, reviewed_at=NOW(), reviewed_by=$3
			 WHERE user_id=$1
			   AND round=(SELECT current_round FROM ta_profiles WHERE user_id=$1)`,
			rejUserID, reason, actor); err != nil {
			return err
		}
		if err := pauseDocumentRetention(ctx, tx, rejUserID); err != nil {
			return err
		}
		if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_doc.review", Entity: "ta_document",
			EntityID: docID.String(), After: map[string]any{"status": status, "reason": reason}}); err != nil {
			return err
		}
		verdicts, err := settledVerdicts(ctx, tx, rejUserID)
		if err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		s.notifyReviewResult(ctx, rejUserID, verdicts, false)
		return nil
	}
	// Approve. Three things happen together, so they share a transaction: the
	// document flips and — if this was the
	// last required document — the profile is approved and all file clocks start.
	//
	// That last part used to be a separate click ("อนุมัติและดาวน์โหลดเอกสาร
	// ทั้งหมด"). Approving all three documents and then not being approved was a
	// state with no meaning: the officer had already made every judgement the
	// approval represents. Now the third approval finalises the profile, and the
	// download is its own action.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Serialize approvals for this TA before touching any document so concurrent
	// final approvals see each other's committed verdicts.
	var owner uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT user_id FROM ta_documents WHERE id=$1`, docID).Scan(&owner); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("ไม่พบเอกสารนี้ อาจถูกลบไปแล้ว กรุณารีเฟรชหน้า")
		}
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT user_id FROM ta_profiles WHERE user_id=$1 FOR UPDATE`, owner); err != nil {
		return err
	}
	if err := assertReviewableDocument(ctx, tx, docID, approve); err != nil {
		return err
	}

	var userID uuid.UUID
	if err := tx.QueryRow(ctx, `
		UPDATE ta_documents
		   SET status='approved', reject_reason=NULL, reviewed_at=NOW(), reviewed_by=$1
		 WHERE id=$2
		 RETURNING user_id`,
		actor, docID).Scan(&userID); err != nil {
		return err
	}

	profileApproved, round, err := s.finalizeProfileIfComplete(ctx, tx, actor, userID)
	if err != nil {
		return err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_doc.review", Entity: "ta_document",
		EntityID: docID.String(), After: map[string]any{"status": status}}); err != nil {
		return err
	}
	// The auto-approval happened inside finalizeProfileIfComplete, on this same
	// transaction — so its record belongs here too, not after the commit.
	if profileApproved {
		if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_profile.auto_approved", Entity: "ta_profile",
			EntityID: userID.String(),
			After:    map[string]any{"round": round, "trigger_doc": docID.String()}}); err != nil {
			return err
		}
	}

	verdicts, err := settledVerdicts(ctx, tx, userID)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// One notice for the whole review, sent by whichever verdict settles it
	// (docs_review_mail.go) — never one per approved file.
	s.reevaluatePendingRequests(ctx, userID)
	s.notifyReviewResult(ctx, userID, verdicts, profileApproved)
	return nil
}

// finalizeProfileIfComplete approves the TA's profile when all three required
// documents are approved, and reports whether it did.
//
// Runs inside the caller's transaction with the profile row locked, so two
// officers approving the last two documents at the same moment cannot both
// decide they were the one who completed the set and write the approval twice.
//
// Returns (false, round, nil) — not an error — when the set is incomplete or the
// profile is already approved. Both are ordinary outcomes of approving a
// document, not failures.
func (s *DocsService) finalizeProfileIfComplete(
	ctx context.Context, tx pgx.Tx, actor, userID uuid.UUID,
) (bool, int, error) {
	var status string
	var round int
	err := tx.QueryRow(ctx,
		`SELECT status::text, COALESCE(current_round, 1) FROM ta_profiles
		  WHERE user_id = $1 FOR UPDATE`, userID).Scan(&status, &round)
	if errors.Is(err, pgx.ErrNoRows) {
		// A document with no profile row: nothing to finalise, and not this
		// function's problem to complain about.
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	if status == "approved" {
		return false, round, nil
	}

	var complete bool
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) = cardinality(ta_required_doc_kinds($1)) FROM ta_documents
		 WHERE user_id = $1 AND kind = ANY(ta_required_doc_kinds($1))
		   AND superseded_at IS NULL AND status = 'approved'`,
		userID).Scan(&complete); err != nil {
		return false, 0, err
	}
	if !complete {
		return false, round, nil
	}

	if _, err := tx.Exec(ctx, `
		UPDATE ta_profiles
		   SET status='approved', reject_reason=NULL, verified_at=NOW(), verified_by=$1
		 WHERE user_id=$2`, actor, userID); err != nil {
		return false, 0, err
	}
	if err := startDocumentRetention(ctx, tx, userID); err != nil {
		return false, 0, err
	}
	// Freeze the submission snapshot for this round, exactly as the old
	// approve-all click did — the history row is what staff read back later.
	if _, err := tx.Exec(ctx, `
		UPDATE ta_profile_submissions
		   SET status='approved', reject_reason=NULL, reviewed_at=NOW(), reviewed_by=$1
		 WHERE user_id=$2 AND round=$3`, actor, userID, round); err != nil {
		return false, 0, err
	}
	return true, round, nil
}

func (s *DocsService) ReviewProfile(ctx context.Context, actor, userID uuid.UUID, approve bool, reason string) error {
	reason = strings.TrimSpace(reason)
	if !approve && reason == "" {
		return Invalid("กรุณาระบุเหตุผลที่ตีกลับ")
	}
	status := "approved"
	if !approve {
		status = "rejected"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var round int
	err = tx.QueryRow(ctx,
		`SELECT COALESCE(current_round, 1) FROM ta_profiles WHERE user_id = $1`, userID,
	).Scan(&round)
	if errors.Is(err, pgx.ErrNoRows) {
		return NotFound("ไม่พบโปรไฟล์ของ TA คนนี้")
	}
	if err != nil {
		return err
	}

	// RULE C6: staff may not approve a profile until every mandatory supporting
	// document is present AND has cleared review. Require a current (not
	// superseded) row of each kind sitting at status='approved'.
	if approve {
		var complete bool
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(DISTINCT kind) = cardinality(ta_required_doc_kinds($1)) FROM ta_documents
			WHERE user_id = $1
			  AND kind = ANY(ta_required_doc_kinds($1))
			  AND superseded_at IS NULL
			  AND status = 'approved'`, userID,
		).Scan(&complete); err != nil {
			return err
		}
		if !complete {
			kinds, err := requiredDocKindsOf(ctx, tx, userID)
			if err != nil {
				return err
			}
			return Invalid("ไม่สามารถอนุมัติได้: เอกสารบังคับยังไม่ครบหรือยังไม่ผ่านการตรวจ (" + kindShortList(kinds) + ")")
		}
	}

	if _, err := tx.Exec(ctx,
		`UPDATE ta_profiles SET status=$1::doc_status, reject_reason=$2, verified_at=NOW(), verified_by=$3
		 WHERE user_id=$4`,
		status, nilStrPtr(reason), actor, userID); err != nil {
		return err
	}
	// Freeze the outcome on the submission row too so history stays honest.
	if _, err := tx.Exec(ctx,
		`UPDATE ta_profile_submissions
		 SET status=$1::doc_status, reject_reason=$2, reviewed_at=NOW(), reviewed_by=$3
		 WHERE user_id=$4 AND round=$5`,
		status, nilStrPtr(reason), actor, userID, round); err != nil {
		return err
	}

	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_profile.review", Entity: "ta_profile",
		EntityID: userID.String(), After: map[string]any{"status": status, "reason": reason, "round": round}}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.reevaluatePendingRequests(ctx, userID)
	if s.notify != nil {
		if approve {
			s.notify.Send(ctx, userID, "ข้อมูลส่วนตัวผ่านการตรวจสอบแล้ว",
				"ข้อมูลส่วนตัวของท่านผ่านการตรวจสอบจากเจ้าหน้าที่แล้ว", "/ta/documents")
		} else {
			s.notify.SendAction(ctx, userID, "ข้อมูลส่วนตัวต้องแก้ไข",
				fmt.Sprintf("ข้อมูลส่วนตัวของท่านยังไม่ผ่านการตรวจสอบ เนื่องจาก %s กรุณาแก้ไขและส่งข้อมูลใหม่อีกครั้ง", reason),
				"/ta/documents")
		}
	}
	return nil
}

// Profiles for staff to review. `bucket` selects a tab-style filter:
//
//	"pending"    (default) → submitted + needs_fix AND all 3 docs in, oldest first
//	"incomplete"           → submitted + needs_fix but still missing a document
//	"approved"             → approved, most recently verified first
//	"rejected"             → rejected, most recently verified first
type PendingProfile struct {
	// RevisionPending distinguishes corrected documents awaiting staff from first submissions.
	RevisionPending bool      `json:"revision_pending"`
	UserID          uuid.UUID `json:"user_id"`
	FullName        string    `json:"full_name"`
	Email           string    `json:"email"`
	Status          string    `json:"status"`
	Round           int       `json:"round"`
	SubmittedAt     *string   `json:"submitted_at,omitempty"`
	VerifiedAt      *string   `json:"verified_at,omitempty"`
	// EarliestExpiresAt is the soonest expires_at among the TA's current
	// approved required docs. Only meaningful for the approved bucket —
	// null in pending/rejected. The FE uses it to show "จะลบใน N วัน".
	EarliestExpiresAt *string `json:"earliest_expires_at,omitempty"`
	// AllFilesDeleted is true when the retention job has purged every one
	// of the current approved docs. FE hides the re-download button and
	// shows an "ถูกลบแล้ว" hint in that case.
	AllFilesDeleted bool `json:"all_files_deleted,omitempty"`
	// DownloadsUsed / DownloadsLimit are the download quota, counted per TA for
	// good (see maxDocDownloads). Surfaced so the button can say how many pulls
	// are left instead of letting the officer discover the limit by hitting it.
	DownloadsUsed  int `json:"downloads_used"`
	DownloadsLimit int `json:"downloads_limit"`
	// EverDownloaded is whether these documents have left the system AT ALL,
	// including via the quota-exempt bulk download. Distinct from DownloadsUsed on
	// purpose: the "อย่าลืมดาวน์โหลด" reminder asks this question, and asking the
	// quota counter instead made it nag about files already saved in bulk.
	EverDownloaded bool `json:"ever_downloaded"`
	// DocsIn is how many of the required kinds currently have a document, out
	// of DocsNeeded (3 for either nationality today). Only interesting in
	// the incomplete bucket, where it is the whole point: "2/3" tells the
	// officer whether to nudge or wait.
	DocsIn     int  `json:"docs_in"`
	DocsNeeded int  `json:"docs_needed"`
	Foreign    bool `json:"foreign"`
}

// ProfileDocsInSQL counts the required documents a TA currently has, as a scalar
// subquery correlated on the given user-id column (`p.user_id`, `u.id`, …). Every
// place that decides whether a TA is "ส่งครบ" must use THIS, or the review page
// and the dashboard card that links to it will disagree about who is waiting.
//
// Compare it with ProfileDocsNeededSQL, never with a literal: a Thai TA owes
// three documents and so does a foreign TA, but not the same three
// (ta_required_doc_kinds, 0151).
//
// COUNT(*) = needed is sound as an all-present test only because of the partial
// unique index ta_documents_current_uidx on (user_id, kind) WHERE superseded_at
// IS NULL — without it, three uploads of the same kind would count as complete.
//
// Deliberately counts documents regardless of their review status: a rejected
// document is still a document that was submitted, and its owner belongs in the
// review queue (the officer is who rejected it). Missing is what excludes.
func ProfileDocsInSQL(userCol string) string {
	return `(
		SELECT COUNT(*) FROM ta_documents d
		WHERE d.user_id = ` + userCol + `
		  AND d.kind = ANY(ta_required_doc_kinds(` + userCol + `))
		  AND d.superseded_at IS NULL
	)`
}

// ProfileDocsNeededSQL is how many documents the TA owes in total; see
// ProfileDocsInSQL.
func ProfileDocsNeededSQL(userCol string) string {
	return `cardinality(ta_required_doc_kinds(` + userCol + `))`
}

// ProfileDocsCompleteSQL / ProfileDocsMissingSQL are the two comparisons every
// caller actually wants.
func ProfileDocsCompleteSQL(userCol string) string {
	return ProfileDocsInSQL(userCol) + ` = ` + ProfileDocsNeededSQL(userCol)
}

func ProfileDocsMissingSQL(userCol string) string {
	return ProfileDocsInSQL(userCol) + ` < ` + ProfileDocsNeededSQL(userCol)
}

func (s *DocsService) ListReview(ctx context.Context, bucket string) ([]PendingProfile, error) {
	policy, err := s.DocumentPolicy(ctx)
	if err != nil {
		return nil, err
	}
	// Every bucket except "incomplete" is about a profile that exists, so the
	// base relation is users LEFT JOIN profiles and their p.status predicate
	// excludes the profile-less rows on its own. "incomplete" is the reason for
	// the LEFT: a TA who never opened the form has no ta_profiles row at all, and
	// they are exactly the people staff most need to chase.
	docsIn := ProfileDocsInSQL("u.id")
	docsNeeded := ProfileDocsNeededSQL("u.id")
	var where, order string
	switch bucket {
	case "approved":
		where = "p.status = 'approved'"
		order = "p.verified_at DESC NULLS LAST"
	case "rejected":
		where = "p.status = 'rejected'"
		order = "p.verified_at DESC NULLS LAST"
	case "incomplete":
		// Not a queue — a chase list. Driven off the TA ROLE rather than off the
		// profile table, so "has not started" and "started but stalled" appear
		// together: staff asked to see how many TAs owe documents at all, and a
		// TA with no profile row is invisible to any profile-driven query.
		//
		// Approved is excluded belt-and-braces: approval requires every
		// document, so docs_in already equals docs_needed for those rows.
		where = `u.is_active
			  AND EXISTS (SELECT 1 FROM user_roles ur WHERE ur.user_id = u.id AND ur.role = 'ta')
			  AND COALESCE(p.status::text, '') <> 'approved'
			  AND ` + ProfileDocsMissingSQL("u.id")
		// Furthest behind first: 0/3 is a different conversation from 2/3, and
		// the people who have not started are the ones at risk of being missed.
		order = docsNeeded + ` - ` + docsIn + ` DESC, u.first_name, u.last_name`
	default: // pending
		// Saving the step-1 profile form is what sets status='submitted', which
		// happens before a single file is uploaded. Listing on status alone put
		// TAs with 0 of 3 documents in the review queue, so an officer opened
		// them only to find nothing to review.
		where = "p.status IN ('submitted','needs_fix') AND " + ProfileDocsCompleteSQL("u.id")
		order = "p.completed_at NULLS LAST"
	}
	// LEFT JOIN a subquery on ta_documents so we can surface the retention
	// clock next to each approved row without an extra roundtrip. The
	// subquery aggregates min(expires_at) + a boolean for "everything purged"
	// across just the three required kinds on their current (non-superseded)
	// rows.
	rows, err := s.pool.Query(ctx, `
		SELECT u.id, u.first_name || ' ' || u.last_name, u.email,
		       -- No profile row yet: a distinct status rather than an empty
		       -- string, so the FE can say "ยังไม่เริ่ม" instead of showing blank.
		       CASE WHEN p.status = 'submitted' AND EXISTS (
		           SELECT 1 FROM ta_documents returned
		           WHERE returned.user_id = u.id AND returned.superseded_at IS NULL
		             AND returned.kind = ANY(ta_required_doc_kinds(u.id))
		             AND returned.status IN ('rejected','needs_fix')
		       ) THEN 'needs_fix' ELSE COALESCE(p.status::text, 'not_started') END,
		       COALESCE(p.current_round, 1), p.completed_at, p.verified_at,
		       d.earliest_expires_at, COALESCE(d.all_deleted, FALSE),
		       COALESCE(dl.used, 0), COALESCE(dl.ever, FALSE), `+docsIn+`,
		       COALESCE(`+docsNeeded+`, 0), u.nationality = 'foreign',
		       COALESCE(p.status IN ('submitted','needs_fix'), FALSE)
		       AND NOT EXISTS (
		           SELECT 1 FROM ta_documents current_doc
		           WHERE current_doc.user_id = u.id AND current_doc.superseded_at IS NULL
		             AND current_doc.kind = ANY(ta_required_doc_kinds(u.id))
		             AND current_doc.status IN ('rejected','needs_fix')
		       )
		       AND EXISTS (
		           SELECT 1 FROM ta_documents corrected
		           WHERE corrected.user_id = u.id AND corrected.superseded_at IS NULL
		             AND corrected.kind = ANY(ta_required_doc_kinds(u.id))
		             AND corrected.status = 'submitted'
		             AND EXISTS (
		                 SELECT 1 FROM ta_documents previous
		                 WHERE previous.user_id = corrected.user_id AND previous.kind = corrected.kind
		                   AND previous.superseded_at IS NOT NULL AND previous.round < corrected.round
		                   AND previous.status IN ('rejected','needs_fix')
		             )
		       )
		FROM users u
		LEFT JOIN ta_profiles p ON p.user_id = u.id
		LEFT JOIN LATERAL (
			SELECT MIN(expires_at) AS earliest_expires_at,
			       BOOL_AND(file_deleted_at IS NOT NULL) AS all_deleted
			FROM ta_documents
			WHERE user_id = u.id
			  AND kind = ANY(ta_required_doc_kinds(u.id))
			  AND superseded_at IS NULL
			  AND status = 'approved'
		) d ON TRUE
		-- Two different questions off one table, which is why both are here:
		--   used  must count exactly what the quota check counts (see
		--         docDownloadsUsed) — quota-consuming rows only, every round;
		--   ever  must count every row, bulk included, because it answers "have
		--         these files been handed off" for the reminder.
		LEFT JOIN LATERAL (
			SELECT COUNT(*) FILTER (WHERE counts_toward_quota) AS used,
			       COUNT(*) > 0 AS ever
			FROM ta_doc_downloads
			WHERE user_id = u.id
		) dl ON TRUE
		WHERE `+where+` ORDER BY `+order)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingProfile{}
	for rows.Next() {
		var p PendingProfile
		var completedAt, verifiedAt, earliestExp *time.Time
		if err := rows.Scan(&p.UserID, &p.FullName, &p.Email, &p.Status, &p.Round,
			&completedAt, &verifiedAt, &earliestExp, &p.AllFilesDeleted,
			&p.DownloadsUsed, &p.EverDownloaded, &p.DocsIn, &p.DocsNeeded, &p.Foreign, &p.RevisionPending); err != nil {
			return nil, err
		}
		p.DownloadsLimit = policy.DownloadLimit
		if completedAt != nil {
			s := completedAt.Format(time.RFC3339)
			p.SubmittedAt = &s
		}
		if verifiedAt != nil {
			s := verifiedAt.Format(time.RFC3339)
			p.VerifiedAt = &s
		}
		if earliestExp != nil {
			s := earliestExp.Format(time.RFC3339)
			p.EarliestExpiresAt = &s
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ProfileSubmission is one immutable snapshot of a profile submission round.
type ProfileSubmission struct {
	ID     uuid.UUID `json:"id"`
	Round  int       `json:"round"`
	Prefix string    `json:"prefix"`
	// No value columns: a submission round records that it happened and what
	// staff decided, not what was in it (PDPA, migration 0047).
	Status       string     `json:"status"`
	SubmittedAt  time.Time  `json:"submitted_at"`
	ReviewedAt   *time.Time `json:"reviewed_at,omitempty"`
	RejectReason *string    `json:"reject_reason,omitempty"`
}

// History bundles all past profile submissions and every uploaded document
// (current + superseded) for a user. Consumed by the staff review UI to
// display full submission history even after final approval.
type History struct {
	Profile     *TAProfile          `json:"profile"`
	Submissions []ProfileSubmission `json:"submissions"`
	Documents   []Document          `json:"documents"`
}

func (s *DocsService) GetHistory(ctx context.Context, userID uuid.UUID) (*History, error) {
	h := &History{}
	prof, err := s.GetProfile(ctx, userID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	h.Profile = prof

	rows, err := s.pool.Query(ctx, `
		SELECT id, round, COALESCE(prefix,''),
		       status::text, submitted_at, reviewed_at, reject_reason
		FROM ta_profile_submissions
		WHERE user_id = $1
		ORDER BY round DESC`, userID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var sub ProfileSubmission
		if err := rows.Scan(&sub.ID, &sub.Round, &sub.Prefix, &sub.Status,
			&sub.SubmittedAt, &sub.ReviewedAt, &sub.RejectReason); err != nil {
			rows.Close()
			return nil, err
		}
		h.Submissions = append(h.Submissions, sub)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	docs, err := s.ListAllForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	h.Documents = docs
	return h, nil
}

// BuildCreditorFormPDF renders the filled creditor form from the payload the
// TA just submitted — NOT from the database.
//
// PDPA (policy 2026-07-29): the national ID, bank details and signature are
// never stored. They arrive in the request, get drawn onto the PDF, and leave
// with the response. The PDF is the only artefact that keeps them, and it is
// deleted by the retention sweep like any other document. Reading them back
// from a table is not merely discouraged here — there is no table to read.
//
// Returns (pdfBytes, filenameSuggestion). Callers stream this either as a
// preview response or hand it to storage.Save when the TA confirms.
//
// grid=true draws a debug coordinate grid on top — used during calibration to
// tune the hard-coded field positions in internal/pdfgen. Never expose this
// flag on a public route.
func (s *DocsService) BuildCreditorFormPDF(ctx context.Context, userID uuid.UUID, in TAProfile, templatePath, fontDir string, grid bool) ([]byte, string, error) {
	foreign, err := userIsForeign(ctx, s.pool, userID)
	if err != nil {
		return nil, "", err
	}
	if err := validateProfileInput(&in, foreign); err != nil {
		return nil, "", err
	}
	var fn, ln, phone, email, studentID string
	if err := s.pool.QueryRow(ctx,
		`SELECT first_name, last_name, COALESCE(phone,''), email, COALESCE(student_id,'')
		   FROM users WHERE id=$1`, userID,
	).Scan(&fn, &ln, &phone, &email, &studentID); err != nil {
		return nil, "", err
	}
	p := in
	if p.Phone != "" {
		phone = p.Phone
	}
	var sig []byte
	if p.SignaturePNGB64 != "" {
		// Accept both raw base64 and data URLs like "data:image/png;base64,..."
		b64 := p.SignaturePNGB64
		if i := strings.Index(b64, ","); i >= 0 && strings.Contains(b64[:i], "base64") {
			b64 = b64[i+1:]
		}
		if b, err := base64.StdEncoding.DecodeString(b64); err == nil {
			sig = b
		}
	}
	if _, err := os.Stat(templatePath); err != nil {
		return nil, "", errors.New("creditor form template not found at " + templatePath)
	}
	body, err := pdfgen.FillCreditor(pdfgen.CreditorInput{
		TemplatePath: templatePath,
		FontDir:      fontDir,
		Debug:        grid,
		Data: pdfgen.CreditorData{
			Prefix:       p.Prefix,
			FullName:     fn + " " + ln,
			NationalID:   p.NationalID,
			Phone:        phone,
			Email:        email,
			AccountName:  p.AccountName,
			BankName:     p.BankName,
			BranchCode:   p.BranchCode,
			Branch:       p.BankBranch,
			AccountNo:    p.AccountNo,
			SignaturePNG: sig,
		},
	})
	if err != nil {
		return nil, "", err
	}
	// The TA types their student ID into the form on this same screen, so prefer
	// the value they just submitted over the users row, which may not be
	// updated yet on a first submission.
	if in.StudentID != "" {
		studentID = in.StudentID
	}
	return body, taFileStem(studentID, fn, ln) + ".pdf", nil
}

// AttachGeneratedCreditorForm generates the creditor-form PDF, stores it, and
// upserts a ta_documents row of kind=creditor_form (superseding any previous
// creditor_form doc for that user in the same way as a manual upload). Called
// when the TA clicks "ยืนยัน" on the preview.
func (s *DocsService) AttachGeneratedCreditorForm(ctx context.Context, userID uuid.UUID, in TAProfile, templatePath, fontDir string) (uuid.UUID, error) {
	// Upload enforces this too; checking first just avoids rendering a PDF full
	// of PII that is about to be refused.
	if err := s.assertMayStoreDocument(ctx, userID); err != nil {
		return uuid.Nil, err
	}
	body, filename, err := s.BuildCreditorFormPDF(ctx, userID, in, templatePath, fontDir, false)
	if err != nil {
		return uuid.Nil, err
	}
	// No scrub step any more: nothing sensitive was written in the first place
	// (migration 0047). The PDF holds the data and the retention sweep deletes
	// it on the same clock as every other uploaded document.
	return s.Upload(ctx, userID, "creditor_form", filename, "application/pdf", int64(len(body)), bytes.NewReader(body))
}

// validateIDNumber normalises the number for the form's ID box
// ("เลขบัตรประจำตัวประชาชน/เลขประจำตัวผู้เสียภาษี").
//
// A Thai TA gives the citizen ID, returned digits-only. Its 13th digit is a
// check digit. A single mistyped digit otherwise went straight onto the
// creditor form and the transfer cover sent to finance, and surfaced only as a
// failed bank transfer weeks later.
//
// A foreign TA gives their passport number (the office, 06/10/2026), which also
// becomes their PromptPay number on the transfer cover. Returned upper-case,
// letters and digits only. Formats differ by country, so it is held to a
// plausible shape only — 6 to 12 characters with at least one digit — and staff
// check it against the passport copy.
func validateIDNumber(raw string, foreign bool) (string, error) {
	if foreign {
		pp := passportNumber(raw)
		if len(pp) < 6 || len(pp) > 12 || !strings.ContainsAny(pp, "0123456789") {
			return "", Invalid("เลข Passport ต้องเป็นตัวอักษรภาษาอังกฤษหรือตัวเลข 6–12 ตัว และมีตัวเลขอย่างน้อย 1 ตัว")
		}
		return pp, nil
	}
	nid := stripNonDigits(raw)
	if len(nid) != 13 {
		return "", Invalid("เลขบัตรประชาชนต้องเป็นตัวเลข 13 หลัก")
	}
	if !validThaiCitizenID(nid) {
		return "", Invalid("เลขบัตรประชาชนไม่ถูกต้อง (หลักตรวจสอบไม่ตรง) กรุณาตรวจสอบอีกครั้ง")
	}
	return nid, nil
}

// passportNumber keeps letters and digits, upper-cased: "ab 123-4567" → "AB1234567".
func passportNumber(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(raw) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// userIsForeign reports users.nationality = 'foreign'. A missing user reads as
// Thai; every caller fails on the missing user a line later anyway.
func userIsForeign(ctx context.Context, q querier, userID uuid.UUID) (bool, error) {
	var foreign bool
	err := q.QueryRow(ctx,
		`SELECT nationality = 'foreign' FROM users WHERE id = $1`, userID).Scan(&foreign)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return foreign, err
}

// requiredDocKindsOf is ta_required_doc_kinds (0151) for one user.
func requiredDocKindsOf(ctx context.Context, q querier, userID uuid.UUID) ([]string, error) {
	var kinds []string
	err := q.QueryRow(ctx, `SELECT COALESCE(ta_required_doc_kinds($1), '{}')`, userID).Scan(&kinds)
	return kinds, err
}

// validThaiCitizenID checks the mod-11 check digit of a 13-digit Thai citizen
// ID: digit 13 = (11 − Σ dᵢ·(14−i) mod 11) mod 10 over the first 12 digits.
func validThaiCitizenID(nid string) bool {
	if len(nid) != 13 || !isAllDigits(nid) {
		return false
	}
	sum := 0
	for i := 0; i < 12; i++ {
		sum += int(nid[i]-'0') * (13 - i)
	}
	return (11-sum%11)%10 == int(nid[12]-'0')
}

// safeSignatureSVG accepts only the path-only drawing the signature pad emits.
// The SVG is stored and could one day be rendered for review; anything able to
// run or fetch — scripts, event handlers, links, foreign content — is refused
// up front rather than trusted to every future renderer to strip.
func safeSignatureSVG(svg string) bool {
	low := strings.ToLower(svg)
	if !strings.HasPrefix(strings.TrimSpace(low), "<svg") {
		return false
	}
	for _, bad := range []string{"<script", "javascript:", "foreignobject", "href", "<iframe", "<image", "<use", "data:"} {
		if strings.Contains(low, bad) {
			return false
		}
	}
	return !signatureEventAttr.MatchString(low)
}

var signatureEventAttr = regexp.MustCompile(`\son[a-z]+\s*=`)

func validateBank(p TAProfile) error {
	name := strings.TrimSpace(p.BankName)
	if name == "" {
		return Invalid("กรุณาเลือกธนาคาร")
	}
	bank := lookupBank(name)
	if bank == nil {
		return Invalid("ธนาคารที่เลือกไม่อยู่ในรายการที่รองรับ")
	}
	if strings.TrimSpace(p.AccountName) == "" {
		return Invalid("กรุณากรอกชื่อบัญชี")
	}
	acct := stripNonDigits(p.AccountNo)
	if !acceptsAccountLen(bank, len(acct)) {
		return Invalid("จำนวนหลักของเลขที่บัญชีไม่ตรงกับธนาคารที่เลือก กรุณาตรวจสอบอีกครั้ง")
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// stripNonDigits removes anything that isn't 0-9. Used before length-checking
// bank account numbers and national IDs so users can freely include dashes
// or spaces while typing.
func stripNonDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// studentIDPattern accepts KKU student IDs of the form XXXXXXXXX-X: nine
// digits, a single dash, then a check digit (11 chars total).
func studentIDPattern(s string) bool {
	if len(s) != 11 || s[9] != '-' {
		return false
	}
	for i, c := range s {
		if i == 9 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func nilStrPtr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
