package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pdfcpuAPI "github.com/pdfcpu/pdfcpu/pkg/api"
	pdfcpuModel "github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	pdfcpuTypes "github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"

	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/timeutil"
)

// The set of documents the review flow expects depends on the TA's
// nationality and lives in SQL: ta_required_doc_kinds(user_id), migration
// 0151. Without all of them there is nothing meaningful to approve.

// zipTokenTTL keeps the one-shot approve→download handshake tight so a
// captured token can't be replayed hours later.
const zipTokenTTL = 60 * time.Second

// RejectItem is a single (doc, reason) entry the officer submits in a batch
// rejection. Reason must be non-empty after trim (RejectBatch below rejects
// an empty one unconditionally, unlike Review/ReviewProfile's reason which is
// only required when rejecting — every RejectBatch item IS a rejection).
type RejectItem struct {
	DocID  uuid.UUID `json:"doc_id" validate:"required"`
	Reason string    `json:"reason" validate:"required,max=500"`
}

// ApproveAllResult carries what the FE needs to trigger the auto-download:
// the doc ids we approved (audit / debug) and a short-lived opaque token the
// download.zip endpoint verifies.
type ApproveAllResult struct {
	ApprovedDocIDs []uuid.UUID `json:"approved_docs"`
	ZipToken       string      `json:"zip_token"`
}

// ApproveAll approves all three required docs + the profile in one tx and
// mints a one-shot ZIP-download token. Contract:
//   - the tx locks the three current docs FOR UPDATE, so a concurrent TA
//     re-upload can't race in between.
//   - if any of the three required kinds is missing (superseded_at IS NULL
//     count < 3), the caller sees a UserError explaining why.
//   - expires_at is set using the configured retention period for every file
//     later without the officer having to do anything.
func (s *DocsService) ApproveAll(ctx context.Context, actor, userID uuid.UUID) (*ApproveAllResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// Confirm the profile exists + is in a state we can approve. Fetch the
	// round so the immutable submission-history row updates in the same tx.
	var profStatus string
	var round int
	err = tx.QueryRow(ctx,
		`SELECT status::text, COALESCE(current_round, 1) FROM ta_profiles WHERE user_id = $1 FOR UPDATE`,
		userID,
	).Scan(&profStatus, &round)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, Invalid("ไม่พบโปรไฟล์ของ TA คนนี้")
	}
	if err != nil {
		return nil, err
	}
	if profStatus == "approved" {
		return nil, Conflict("โปรไฟล์นี้ถูกอนุมัติไปแล้ว")
	}

	// Lock the three current docs. Ordering by kind keeps the lock order
	// deterministic across concurrent officers.
	rows, err := tx.Query(ctx, `
		SELECT id, kind, status::text FROM ta_documents
		WHERE user_id = $1
		  AND kind = ANY(ta_required_doc_kinds($1))
		  AND superseded_at IS NULL
		ORDER BY kind
		FOR UPDATE`, userID)
	if err != nil {
		return nil, err
	}
	type docRow struct {
		id     uuid.UUID
		kind   string
		status string
	}
	var docs []docRow
	for rows.Next() {
		var d docRow
		if err := rows.Scan(&d.id, &d.kind, &d.status); err != nil {
			rows.Close()
			return nil, err
		}
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	required, err := requiredDocKindsOf(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	if len(docs) < len(required) {
		return nil, Invalid("เอกสารบังคับยังไม่ครบ (" + kindShortList(required) + ")")
	}

	// Same rule as Review: a document the officer rejected stays rejected
	// until the TA uploads a replacement. Approve-all must not sweep it back
	// to approved together with the other two.
	for _, d := range docs {
		if d.status == "rejected" || d.status == "needs_fix" {
			return nil, Conflict(kindLabel(d.kind) + " ถูกตีกลับแล้ว ต้องรอให้ TA อัปโหลดฉบับใหม่ก่อนจึงจะอนุมัติได้")
		}
	}

	ids := make([]uuid.UUID, 0, len(docs))
	for _, d := range docs {
		ids = append(ids, d.id)
	}

	// Approve every locked document, then start the complete set together.
	if _, err := tx.Exec(ctx, `
		UPDATE ta_documents
		SET status='approved',
		    reject_reason=NULL,
		    reviewed_at=NOW(),
		    reviewed_by=$1
		WHERE id = ANY($2)`,
		actor, ids); err != nil {
		return nil, err
	}

	if err := startDocumentRetention(ctx, tx, userID); err != nil {
		return nil, err
	}

	// Flip the profile + freeze the submission snapshot for this round.
	if _, err := tx.Exec(ctx, `
		UPDATE ta_profiles
		SET status='approved', reject_reason=NULL, verified_at=NOW(), verified_by=$1
		WHERE user_id=$2`,
		actor, userID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ta_profile_submissions
		SET status='approved', reject_reason=NULL, reviewed_at=NOW(), reviewed_by=$1
		WHERE user_id=$2 AND round=$3`,
		actor, userID, round); err != nil {
		return nil, err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_profile.approve_all", Entity: "ta_profile",
		EntityID: userID.String(), After: map[string]any{"docs": ids, "round": round}}); err != nil {
		return nil, err
	}

	verdicts, err := settledVerdicts(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.reevaluatePendingRequests(ctx, userID)
	s.notifyReviewResult(ctx, userID, verdicts, true)

	token, err := s.mintZipToken(actor, userID, ids)
	if err != nil {
		// Approve already committed; a mint failure is a soft error the FE
		// can recover from via the re-download endpoint.
		log.Printf("mint zip token failed for user %s: %v", userID, err)
		return &ApproveAllResult{ApprovedDocIDs: ids}, nil
	}
	return &ApproveAllResult{ApprovedDocIDs: ids, ZipToken: token}, nil
}

// RejectBatch rejects a per-doc list of items in one tx and flips the
// profile into needs_fix. Reasons must be non-empty; the officer picked
// which files to reject via a UI popover.
//
// Docs are NOT superseded here — supersede happens when the TA re-uploads
// (see Upload). Keeping the rejected row current makes the reject_reason
// visible in the TA's onboarding view without extra joins.
func (s *DocsService) RejectBatch(ctx context.Context, actor, userID uuid.UUID, items []RejectItem) error {
	if len(items) == 0 {
		return Invalid("ต้องเลือกอย่างน้อยหนึ่งเอกสาร")
	}
	for i := range items {
		items[i].Reason = strings.TrimSpace(items[i].Reason)
		if items[i].Reason == "" {
			return Invalid("กรุณาระบุเหตุผลการปฏิเสธของทุกไฟล์ที่เลือก")
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var round int
	err = tx.QueryRow(ctx,
		`SELECT COALESCE(current_round, 1) FROM ta_profiles WHERE user_id = $1 FOR UPDATE`, userID,
	).Scan(&round)
	if errors.Is(err, pgx.ErrNoRows) {
		return Invalid("ไม่พบโปรไฟล์ของ TA คนนี้")
	}
	if err != nil {
		return err
	}

	// Validate every submitted doc_id: must belong to this user, be a
	// required kind, be current (not superseded), and not yet approved.
	// A single tx-lock per doc prevents the officer racing themselves.
	batchID := uuid.New()
	reasons := make([]string, 0, len(items))
	for _, it := range items {
		var (
			ownerID    uuid.UUID
			kind, st   string
			superseded bool
		)
		err := tx.QueryRow(ctx, `
			SELECT user_id, kind, status::text, superseded_at IS NOT NULL
			FROM ta_documents WHERE id = $1 FOR UPDATE`, it.DocID,
		).Scan(&ownerID, &kind, &st, &superseded)
		if errors.Is(err, pgx.ErrNoRows) {
			return Invalid("ไม่พบเอกสารที่เลือก")
		}
		if err != nil {
			return err
		}
		if ownerID != userID {
			return Invalid("เอกสารที่เลือกไม่ใช่ของ TA คนนี้")
		}
		if !DocKinds[kind] {
			return Invalid("ชนิดเอกสารไม่ถูกต้อง")
		}
		if superseded {
			return Conflict("เอกสารบางรายการถูกอัปโหลดใหม่ กรุณารีเฟรช")
		}
		if st == "approved" {
			return Conflict("เอกสารบางรายการถูกอนุมัติไปแล้ว")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ta_documents
			SET status='rejected',
			    reject_reason=$1,
			    reviewed_at=NOW(),
			    reviewed_by=$2,
			    reject_batch_id=$3
			WHERE id=$4`,
			it.Reason, actor, batchID, it.DocID); err != nil {
			return err
		}
		reasons = append(reasons, kindLabel(kind)+": "+it.Reason)
	}

	// Compose a truncated summary on the profile so the TA lands on their
	// onboarding page and sees why they were bounced back.
	summary := strings.Join(reasons, "; ")
	if len(summary) > 500 {
		summary = summary[:500]
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ta_profiles
		SET status='needs_fix', reject_reason=$1, verified_at=NOW(), verified_by=$2
		WHERE user_id=$3`, summary, actor, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ta_profile_submissions
		SET status='needs_fix', reject_reason=$1, reviewed_at=NOW(), reviewed_by=$2
		WHERE user_id=$3 AND round=$4`, summary, actor, userID, round); err != nil {
		return err
	}
	if err := s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_docs.reject_batch", Entity: "ta_profile",
		EntityID: userID.String(), After: map[string]any{"batch_id": batchID, "items": items, "round": round}}); err != nil {
		return err
	}

	// The batch is usually one file (the workspace rejects a file at a time);
	// the TA hears about it once the other files have their verdicts too.
	verdicts, err := settledVerdicts(ctx, tx, userID)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.notifyReviewResult(ctx, userID, verdicts, false)
	return nil
}

// kindLabel returns the Thai display label for a doc kind. Kept close to the
// review flow so a UI rename doesn't drift out of sync silently.
func kindLabel(kind string) string {
	switch kind {
	case "national_id":
		return "สำเนาบัตรประจำตัวประชาชน"
	case "passport":
		return "สำเนา Passport"
	case "bank_book":
		return "สำเนาหน้าสมุดบัญชีธนาคาร"
	case "creditor_form":
		return "แบบฟอร์มเจ้าหนี้"
	}
	return kind
}

// kindShortList names a set of kinds briefly for an error message, in review
// order: "บัตรประชาชน/สมุดบัญชี/แบบฟอร์มเจ้าหนี้".
func kindShortList(kinds []string) string {
	short := map[string]string{
		"national_id": "บัตรประชาชน", "passport": "Passport",
		"bank_book": "สมุดบัญชี", "creditor_form": "แบบฟอร์มเจ้าหนี้",
	}
	var out []string
	for _, k := range []string{"national_id", "passport", "bank_book", "creditor_form"} {
		if slices.Contains(kinds, k) {
			out = append(out, short[k])
		}
	}
	return strings.Join(out, "/")
}

// mintZipToken records a one-shot download token bound to (actor, userID,
// docIDs). The token expires after zipTokenTTL and is deleted on consume.
func (s *DocsService) mintZipToken(actor, userID uuid.UUID, docIDs []uuid.UUID) (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	s.zipTokens.Store(token, &zipTokenEntry{
		Actor:   actor,
		UserID:  userID,
		DocIDs:  append([]uuid.UUID(nil), docIDs...),
		Expires: time.Now().Add(zipTokenTTL),
	})
	return token, nil
}

// SweepZipTokens ลบโทเคนที่หมดอายุแล้วออกจาก zipTokens
//
// zipTokenTTL ถูกเช็คตอน consume เท่านั้น ดังนั้นโทเคนที่ไม่เคยถูกใช้ (กดเตรียม
// ดาวน์โหลดแล้วเปลี่ยนหน้า, ดาวน์โหลดล้มเหลว, ปิดแท็บ) จะค้างตลอดอายุโปรเซส
// และ key เป็นค่าสุ่มใหม่ทุกครั้ง จึงไม่มีเพดานแบบที่ loginAttempts มี
//
// เรียกจาก scheduler.tick ข้าง ๆ handler.SweepReadAudit ด้วยเหตุผลเดียวกันเป๊ะ
func (s *DocsService) SweepZipTokens(now time.Time) {
	s.zipTokens.Range(func(k, v any) bool {
		if e, ok := v.(*zipTokenEntry); ok && now.After(e.Expires) {
			s.zipTokens.Delete(k)
		}
		return true
	})
}

// MintAllApprovedZipToken gates the bulk download behind the officer's TOTP code
// and resolves the documents of the TAs the caller names.
//
// userIDs is REQUIRED and comes from the review screen: the people the officer
// approved in the session they are looking at. It used to be every approved TA in
// the database, which quietly swept in hand-offs from weeks ago — people who were
// not even on the screen — and produced a file the officer could not account for.
// "ที่อนุมัติ ณ ตอนนั้น" means this session's approvals, not all history.
//
// The list is not trusted, only used to narrow: each id still has to be an
// approved profile with approved, current, undeleted documents. That makes a
// tampered list unable to reach anything the officer could not already download
// one TA at a time, and ids that no longer qualify simply drop out.
//
// Deliberately NOT subject to the per-TA download quota (maxDocDownloads). A
// bulk pull would otherwise spend one of everyone's two allowances at once, and
// two clicks would lock every TA out of individual re-download for good. The
// audit entry is what keeps it accountable instead: who pulled it, when, and
// exactly which TAs were inside.
// maxBulkUserIDs bounds one bulk-bundle request. Every named TA contributes up
// to three required documents, all of which are read fully into memory and
// merged in-process, so without a cap the bytes buffered per request grow with
// the officer's selection and nothing else — the per-document 10MB limit bounds
// each file but not the total.
const maxBulkUserIDs = 50

func (s *DocsService) MintAllApprovedZipToken(ctx context.Context, actor uuid.UUID, code string, userIDs []uuid.UUID) (string, int, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", 0, Invalid("กรุณากรอกรหัส TOTP 6 หลักเพื่อยืนยันการดาวน์โหลด")
	}
	// No implicit "everyone": an empty list must not fall back to the whole
	// database, which is exactly the behaviour being removed.
	if len(userIDs) == 0 {
		return "", 0, Invalid("ยังไม่มีใครในรายชื่อนี้ที่อนุมัติเอกสารครบทุกไฟล์")
	}
	if len(userIDs) > maxBulkUserIDs {
		return "", 0, Invalid(fmt.Sprintf("เลือกได้ไม่เกิน %d คนต่อครั้ง กรุณาแบ่งดาวน์โหลดเป็นชุดย่อย", maxBulkUserIDs))
	}
	if err := s.verifyOfficerTOTP(ctx, actor, code); err != nil {
		return "", 0, err
	}

	// Approved required documents, still on disk, belonging to the named TAs.
	// Ordered by student so the merged PDF reads like a stack of per-person
	// folders rather than an interleaved pile.
	rows, err := s.pool.Query(ctx, `
		SELECT d.id, d.user_id
		  FROM ta_documents d
		  JOIN ta_profiles p ON p.user_id = d.user_id AND p.status = 'approved'
		  JOIN users u ON u.id = d.user_id
		 WHERE d.kind = ANY(ta_required_doc_kinds(d.user_id))
		   AND d.user_id = ANY($1)
		   AND d.superseded_at IS NULL
		   AND d.status = 'approved'
		   AND d.file_deleted_at IS NULL
		 ORDER BY COALESCE(u.student_id, ''), u.first_name, d.kind`, userIDs)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var (
		ids    []uuid.UUID
		people = map[uuid.UUID]bool{}
	)
	for rows.Next() {
		var id, uid uuid.UUID
		if err := rows.Scan(&id, &uid); err != nil {
			return "", 0, err
		}
		ids = append(ids, id)
		people[uid] = true
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if len(ids) == 0 {
		return "", 0, &UserError{Status: 404, Msg: "ยังไม่มีเอกสารที่อนุมัติแล้วให้ดาวน์โหลด"}
	}

	included := make([]string, 0, len(people))
	for uid := range people {
		included = append(included, uid.String())
	}
	if err := s.aud.Log(ctx, audit.Entry{
		ActorID: &actor, Action: "ta_docs.download_all", Entity: "ta_profile",
		After: map[string]any{
			"ta_count":  len(people),
			"doc_count": len(ids),
			"ta_ids":    included,
			// Recorded alongside the resolved set so a later reader can see when
			// the two differ — a requested TA whose files were already purged, for
			// instance, is silently absent from the file and this is the only place
			// that says so.
			"requested_count": len(userIDs),
		},
	}); err != nil {
		return "", 0, err
	}

	// uuid.Nil for UserID marks the token as bulk: ConsumeZipToken's per-user
	// binding does not apply, so DownloadAllZip must be the only route that
	// accepts it (see the handler).
	token, err := s.mintZipToken(actor, uuid.Nil, ids)
	if err != nil {
		return "", 0, err
	}
	return token, len(people), nil
}

// CountTAsInDocs reports how many distinct TAs a doc set covers — used to name
// the bulk file. Returns 0 on error rather than failing the download: a wrong
// number in a filename is not worth denying the officer their documents over.
func (s *DocsService) CountTAsInDocs(ctx context.Context, docIDs []uuid.UUID) int {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(DISTINCT user_id) FROM ta_documents WHERE id = ANY($1)`, docIDs).Scan(&n); err != nil {
		return 0
	}
	return n
}

// verifyOfficerTOTP re-authenticates the officer before a download that
// carries PII. Shared by the single-TA and the bulk paths so both are gated
// identically — the bulk file is every approved TA's national ID and bank
// account in one document, so it cannot be the laxer of the two.
//
// Disabled or deleted accounts are rejected by the shared TOTP verifier.
func (s *DocsService) verifyOfficerTOTP(ctx context.Context, actor uuid.UUID, code string) error {
	return s.mfa.VerifyStepUp(ctx, actor, code)
}

// MintZipToken lets the officer re-download the ZIP later from the approved
// bucket. Fresh token every call; docs are the current non-superseded rows.
// Returns 410-style error if the physical files have all been purged.
//
// Re-download requires the officer's TOTP code because the zip contains PII
// (national ID, bank account). The initial post-approve download is a
// separate path (token minted inline in ApproveAll) and doesn't ask again,
// since the officer just proved presence by clicking approve.
func (s *DocsService) MintZipToken(ctx context.Context, actor, userID uuid.UUID, code string) (string, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", Invalid("กรุณากรอกรหัส TOTP 6 หลักเพื่อยืนยันการดาวน์โหลด")
	}
	if err := s.verifyOfficerTOTP(ctx, actor, code); err != nil {
		return "", err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id FROM ta_documents
		WHERE user_id = $1
		  AND kind = ANY(ta_required_doc_kinds($1))
		  AND superseded_at IS NULL
		  AND status = 'approved'
		  AND file_deleted_at IS NULL`, userID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "", &UserError{Status: 410, Msg: "ไฟล์ถูกลบตามระยะเวลาเก็บรักษาที่กำหนดแล้ว"}
	}
	// Check the quota here as well as at the download itself. This is the copy
	// that produces a useful message: the officer is standing at the password
	// prompt and can read it. The one at download time is the enforcement that
	// cannot be raced; hitting that one is already the unusual path.
	used, err := s.docDownloadsUsed(ctx, userID)
	if err != nil {
		return "", err
	}
	policy, err := s.DocumentPolicy(ctx)
	if err != nil {
		return "", err
	}
	if used >= policy.DownloadLimit {
		return "", quotaExceeded(used, policy.DownloadLimit)
	}
	if err := s.aud.Log(ctx, audit.Entry{ActorID: &actor, Action: "ta_docs.redownload_verify", Entity: "ta_profile",
		EntityID: userID.String(), After: map[string]any{"doc_count": len(ids), "downloads_used": used}}); err != nil {
		return "", err
	}
	return s.mintZipToken(actor, userID, ids)
}

// maxDocDownloads is the default policy value used in regression tests.
// The live limit is read from document_policy. One TA's approved bundle may be
// downloaded. The bundle holds a national ID, a bank account number and a
// signature; the password gate proves who is pulling it, this limits how many
// copies exist at all.
//
// Counted per TA for good, NOT per submission round. Approval means all three
// documents passed, and an approved TA never resubmits — so a round can only
// change if someone rejects a document on purpose. Counting per round would make
// that the loophole: reject one file, have it resubmitted and re-approved, and
// two more copies are available. There is no way to hand a spent allowance back.
//
// `round` is still recorded on each row (which document set was pulled), it just
// does not divide the allowance. See migrations 0051 and 0053.
const maxDocDownloads = 2

// docDownloadsUsed reports how many downloads of this TA's documents have been
// taken, across every round.
//
// Bulk (all-approved) pulls are recorded in the same table but excluded here:
// they are exempt from the allowance by design (see MintAllApprovedZipToken), and
// counting them would let two bulk clicks lock every TA out of individual
// re-download for good.
func (s *DocsService) docDownloadsUsed(ctx context.Context, userID uuid.UUID) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM ta_doc_downloads
		  WHERE user_id = $1 AND counts_toward_quota`, userID).Scan(&n)
	return n, err
}

// currentDocRound resolves the round the TA's current (non-superseded) approved
// documents belong to, which is what the quota is counted against. Falls back to
// the profile's round, then to 1, so a set predating rounds still gets a bucket.
func (s *DocsService) currentDocRound(ctx context.Context, userID uuid.UUID) (int, error) {
	var round *int
	if err := s.pool.QueryRow(ctx, `
		SELECT MAX(round) FROM ta_documents
		 WHERE user_id = $1 AND superseded_at IS NULL AND kind = ANY(ta_required_doc_kinds($1))`,
		userID).Scan(&round); err != nil {
		return 0, err
	}
	if round != nil {
		return *round, nil
	}
	var profileRound *int
	if err := s.pool.QueryRow(ctx,
		`SELECT current_round FROM ta_profiles WHERE user_id = $1`, userID).Scan(&profileRound); err != nil &&
		!errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if profileRound != nil {
		return *profileRound, nil
	}
	return 1, nil
}

// quotaExceeded is the shared refusal, so the message the officer sees is the
// same whether they hit the limit at the password prompt or at the download.
func quotaExceeded(used, limit int) error {
	return &UserError{
		Status: 403,
		Msg: fmt.Sprintf(
			"ดาวน์โหลดครบ %d ครั้งแล้ว (จำกัด %d ครั้งต่อ TA หนึ่งคน) ไม่สามารถดาวน์โหลดเพิ่มได้อีก โปรดใช้ไฟล์ที่ดาวน์โหลดไปแล้ว",
			used, limit),
	}
}

// recordDocDownload claims one download from the TA's allowance and returns the
// refusal if none is left.
//
// The count and the insert share a transaction guarded by an advisory lock, so
// two officers clicking at the same moment cannot both read "1 used" and both
// write — a plain check-then-insert under READ COMMITTED allows exactly that,
// and the whole point of a limit is that it cannot be raced past. The lock is
// keyed on the TA, so it never blocks work on anyone else.
func (s *DocsService) recordDocDownload(ctx context.Context, actor, userID uuid.UUID, round int) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1))`, userID.String()+"/doc-download"); err != nil {
		return err
	}
	var used int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM ta_doc_downloads
		  WHERE user_id = $1 AND counts_toward_quota`, userID).Scan(&used); err != nil {
		return err
	}
	policy, err := readDocumentPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if used >= policy.DownloadLimit {
		return quotaExceeded(used, policy.DownloadLimit)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO ta_doc_downloads (user_id, round, actor_id, counts_toward_quota)
		 VALUES ($1,$2,$3,TRUE)`,
		userID, round, actor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RecordBulkDownload logs one row per TA covered by an all-approved download,
// resolving the TA set from the documents that were actually served.
//
// No quota check and no advisory lock: these rows do not spend the allowance, so
// there is no counter to race on. What they DO establish is that this TA's
// documents have been handed off — which is what the "อย่าลืมดาวน์โหลด" reminder
// asks, and what it previously could not see, because only quota-consuming pulls
// were written here.
//
// One statement rather than a loop: a bulk pull can cover every approved TA, and
// a partial write would leave some of them still marked as never downloaded.
func (s *DocsService) RecordBulkDownload(ctx context.Context, actor uuid.UUID, docIDs []uuid.UUID) error {
	if len(docIDs) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ta_doc_downloads (user_id, round, actor_id, counts_toward_quota)
		SELECT d.user_id, COALESCE(MAX(d.round), 1), $2, FALSE
		  FROM ta_documents d
		 WHERE d.id = ANY($1)
		 GROUP BY d.user_id`, docIDs, actor)
	return err
}

// ConsumeZipToken validates + consumes a token. Returns the doc set the
// caller is authorized to download. Zero DocIDs means the token is invalid,
// expired, or already used.
func (s *DocsService) ConsumeZipToken(token string, actor, userID uuid.UUID) ([]uuid.UUID, error) {
	v, ok := s.zipTokens.Load(token)
	if !ok {
		return nil, &UserError{Status: 401, Msg: "โทเคนดาวน์โหลดไม่ถูกต้องหรือถูกใช้ไปแล้ว"}
	}
	entry := v.(*zipTokenEntry)
	// Single-use: delete regardless of validation outcome.
	s.zipTokens.Delete(token)
	if time.Now().After(entry.Expires) {
		return nil, &UserError{Status: 401, Msg: "โทเคนดาวน์โหลดหมดอายุ กรุณาลองใหม่"}
	}
	if entry.Actor != actor || entry.UserID != userID {
		return nil, &UserError{Status: 403, Msg: "โทเคนไม่ตรงกับผู้ใช้"}
	}
	return entry.DocIDs, nil
}

// ClaimZipDownload spends one of the TA's allowed downloads. Called by the
// download handler once the bytes are ready, so a build that fails costs the
// officer nothing, and returns the quota refusal when none is left.
func (s *DocsService) ClaimZipDownload(ctx context.Context, actor, userID uuid.UUID) error {
	round, err := s.currentDocRound(ctx, userID)
	if err != nil {
		return err
	}
	if err := s.recordDocDownload(ctx, actor, userID, round); err != nil {
		return err
	}
	if err := s.aud.Log(ctx, audit.Entry{ActorID: &actor, Action: "ta_docs.download", Entity: "ta_profile",
		EntityID: userID.String(), After: map[string]any{"round": round}}); err != nil {
		return err
	}
	return nil
}

// BuildDocsZip loads each doc's storage payload and packs the originals
// (unwatermarked — this is the audit copy). Filenames inside the zip carry
// the kind prefix so a later re-download stays intelligible.
// mergePDFs concatenates PDFs into one document.
//
// pdfcpu PANICS on some malformed input rather than returning an error (its
// own fault.Catch re-panics), and this runs on a request the officer triggered
// by clicking approve. A panic here would 500 the approval they just completed,
// so the recover converts it into the ZIP fallback instead.
func mergePDFs(readers []io.ReadSeeker) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("pdfcpu panicked while merging: %v", r)
		}
	}()
	conf := pdfcpuModel.NewDefaultConfiguration()
	// Officer uploads are ordinary scanner/phone output; strict validation
	// rejects PDFs that every reader opens without complaint.
	conf.ValidationMode = pdfcpuModel.ValidationRelaxed

	var buf bytes.Buffer
	if err := pdfcpuAPI.MergeRaw(readers, &buf, false, conf); err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(buf.Bytes(), []byte("%PDF")) {
		return nil, errors.New("merge produced something that is not a PDF")
	}
	return buf.Bytes(), nil
}

// imageDocumentPDF supports historical JPEG/PNG uploads in a per-person PDF.
func imageDocumentPDF(data []byte) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			out = nil
			err = fmt.Errorf("image import failed: %v", r)
		}
	}()
	var buf bytes.Buffer
	conf := pdfcpuModel.NewDefaultConfiguration()
	if err := pdfcpuAPI.ImportImages(nil, &buf, []io.Reader{bytes.NewReader(data)}, nil, conf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// setPDFDocInfo overwrites the merged PDF's Info dictionary (Title, Author,
// Subject, Creator) so "Document Properties" in a PDF reader shows something
// meaningful for this system instead of whatever the first source file (a
// Word export, in practice) happened to carry — a doc always named
// "Microsoft Word - Document1" with no author is confusing on an official
// finance record. Producer/CreationDate/ModDate are left to pdfcpu, which
// already stamps its own on every write.
func setPDFDocInfo(data []byte, title, subject string) ([]byte, error) {
	conf := pdfcpuModel.NewDefaultConfiguration()
	conf.ValidationMode = pdfcpuModel.ValidationRelaxed

	ctx, err := pdfcpuAPI.ReadValidateAndOptimize(bytes.NewReader(data), conf)
	if err != nil {
		return nil, err
	}

	d := pdfcpuTypes.NewDict()
	if ctx.Info != nil {
		if existing, derefErr := ctx.DereferenceDict(*ctx.Info); derefErr == nil && existing != nil {
			d = existing
		}
	}
	for key, val := range map[string]string{
		"Title":   title,
		"Subject": subject,
		"Author":  "ระบบจ่ายค่าตอบแทน TA (COCO TAS)",
		"Creator": "COCO TAS",
	} {
		encoded, err := pdfcpuTypes.EscapedUTF16String(val)
		if err != nil {
			continue // leave that one field as pdfcpu found it rather than fail the whole stamp
		}
		d.Update(key, pdfcpuTypes.StringLiteral(*encoded))
	}
	// Keywords carried nothing useful from the source file and could easily
	// carry stray PII from whatever template the officer's Word doc used —
	// clear it rather than pass it through.
	d.Update("Keywords", pdfcpuTypes.StringLiteral(""))

	if ctx.Info == nil {
		ir, err := ctx.IndRefForNewObject(d)
		if err != nil {
			return nil, err
		}
		ctx.Info = ir
	}

	var out bytes.Buffer
	if err := pdfcpuAPI.Write(ctx, &out, conf); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (s *DocsService) BuildDocsZip(ctx context.Context, docIDs []uuid.UUID) ([]byte, string, error) {
	return s.buildDocsBundle(ctx, docIDs, "")
}

// BuildAllApprovedBundle creates a ZIP containing one merged PDF per TA.
// The actor is taken so the hand-off can be recorded HERE rather than in the
// handler. The recording is what stops the "อย่าลืมดาวน์โหลด" reminder nagging
// about files already saved, and leaving it to the caller made it a convention
// somebody has to remember — the kind of wiring that gets dropped in a refactor
// and produces a bug with no failing test. Building the bytes and recording that
// they were handed over now happen in one place, and only after the build
// succeeds: a bundle that failed to assemble is not a download.
func (s *DocsService) BuildAllApprovedBundle(ctx context.Context, actor uuid.UUID, docIDs []uuid.UUID, taCount int) ([]byte, string, error) {
	stem := fmt.Sprintf("เอกสารเบิกจ่าย_อนุมัติแล้ว_%dคน_%s",
		taCount, timeutil.Now().Format("20060102"))
	body, name, err := s.buildPeopleZip(ctx, docIDs, stem)
	if err != nil {
		return nil, "", err
	}
	if err := s.RecordBulkDownload(ctx, actor, docIDs); err != nil {
		return nil, "", err
	}
	return body, name, nil
}

// buildPeopleZip keeps each person's documents together, without combining
// different people's private documents into the same PDF.
func (s *DocsService) buildPeopleZip(ctx context.Context, docIDs []uuid.UUID, stem string) ([]byte, string, error) {
	if len(docIDs) == 0 {
		return nil, "", Invalid("ไม่พบเอกสารที่จะดาวน์โหลด")
	}
	rows, err := s.pool.Query(ctx, `SELECT user_id, id FROM ta_documents WHERE id = ANY($1) ORDER BY user_id, id`, docIDs)
	if err != nil {
		return nil, "", err
	}
	groups := map[uuid.UUID][]uuid.UUID{}
	var order []uuid.UUID
	for rows.Next() {
		var user, doc uuid.UUID
		if err := rows.Scan(&user, &doc); err != nil {
			rows.Close()
			return nil, "", err
		}
		if _, ok := groups[user]; !ok {
			order = append(order, user)
		}
		groups[user] = append(groups[user], doc)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, "", err
	}
	if len(order) == 0 {
		return nil, "", NotFound("ไม่พบเอกสารที่จะดาวน์โหลด")
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := map[string]bool{}
	for _, user := range order {
		var complete bool
		if err := s.pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT unnest(ta_required_doc_kinds($1)) EXCEPT SELECT kind FROM ta_documents WHERE user_id=$1 AND id=ANY($2))`, user, groups[user]).Scan(&complete); err != nil {
			return nil, "", err
		}
		if !complete {
			return nil, "", Conflict("เอกสารของ TA ไม่ครบ 3 อย่าง กรุณาตรวจสอบก่อนดาวน์โหลด")
		}
		body, name, err := s.buildDocsBundle(ctx, groups[user], "")
		if err != nil {
			return nil, "", err
		}
		if !bytes.HasPrefix(body, []byte("%PDF")) {
			return nil, "", Invalid("รวมเอกสารเป็น PDF ไม่สำเร็จ กรุณาตรวจสอบไฟล์ของ TA แต่ละคน")
		}
		if names[name] {
			return nil, "", Conflict("ชื่อไฟล์ TA ซ้ำกัน กรุณาตรวจสอบรหัสนักศึกษาและชื่อก่อนส่งออก")
		}
		names[name] = true
		w, err := zw.Create(name)
		if err != nil {
			return nil, "", err
		}
		if _, err := w.Write(body); err != nil {
			return nil, "", err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), stem + ".zip", nil
}

// buildDocsBundle is the shared implementation. stemOverride names the output
// when the set is not about one person; empty means "derive from the owner".
func (s *DocsService) buildDocsBundle(ctx context.Context, docIDs []uuid.UUID, stemOverride string) ([]byte, string, error) {
	if len(docIDs) == 0 {
		return nil, "", errors.New("no docs to zip")
	}
	// Fetch metadata + owner for a suggested filename.
	// Grouped by owner first (so a multi-person bulk download stays one
	// person's documents at a time instead of interleaving everyone's ID
	// copies together), then within each person in the print order staff
	// hand-collate the physical stack in: creditor form, ID, bank book — see
	// DOC_KIND_PRINT_ORDER on the frontend, which this mirrors.
	rows, err := s.pool.Query(ctx, `
		SELECT d.id, d.kind, d.filename, d.storage_key, d.file_deleted_at,
		       u.first_name, u.last_name, COALESCE(u.student_id,'')
		FROM ta_documents d
		JOIN users u ON u.id = d.user_id
		WHERE d.id = ANY($1)
		ORDER BY u.last_name, u.first_name, u.id,
		         CASE d.kind
		           WHEN 'creditor_form' THEN 1
		           WHEN 'national_id'   THEN 2
		           WHEN 'passport'      THEN 2
		           WHEN 'bank_book'     THEN 3
		           ELSE 4
		         END`, docIDs)
	if err != nil {
		return nil, "", err
	}
	type entry struct {
		id                  uuid.UUID
		kind, filename, key string
		deletedAt           *time.Time
		first, last         string
		studentID           string
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.kind, &e.filename, &e.key, &e.deletedAt,
			&e.first, &e.last, &e.studentID); err != nil {
			rows.Close()
			return nil, "", err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, "", err
	}
	rows.Close()
	if len(entries) != len(docIDs) {
		return nil, "", NotFound("ไม่พบเอกสารที่เลือกครบทุกไฟล์")
	}
	if len(entries) == 0 {
		return nil, "", &UserError{Status: 404, Msg: "ไม่พบเอกสารที่จะดาวน์โหลด"}
	}

	// If every requested doc is already purged we can't build a meaningful
	// ZIP. Partial purge (some intact, some gone) also fails — an audit
	// copy must be complete or it isn't an audit copy.
	for _, e := range entries {
		if e.deletedAt != nil {
			return nil, "", &UserError{Status: 410, Msg: "ไฟล์ถูกลบตามระยะเวลาเก็บรักษาที่กำหนดแล้ว"}
		}
	}

	// Read every document into memory. They are capped at 2 MB each and there
	// are three of them, so this is bounded; pdfcpu's merge needs io.ReadSeeker
	// anyway, which a store stream is not.
	type loaded struct {
		entry entry
		data  []byte
	}
	files := make([]loaded, 0, len(entries))
	for _, e := range entries {
		rc, err := s.store.Open(e.key)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, "", &UserError{Status: 410, Msg: "ไฟล์ถูกลบตามระยะเวลาเก็บรักษาที่กำหนดแล้ว"}
			}
			return nil, "", err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, "", err
		}
		if !bytes.HasPrefix(data, []byte("%PDF")) {
			if converted, err := imageDocumentPDF(data); err == nil {
				data = converted
				e.filename = e.kind + ".pdf"
			}
		}
		files = append(files, loaded{entry: e, data: data})
	}

	// รหัสนักศึกษา_ชื่อ_นามสกุล — same convention as every other per-person
	// download (taFileStem). The download date used to be appended; it was
	// dropped because the officers name these by the student they belong to, and
	// a date made two pulls of the same person look like two different people.
	stem := stemOverride
	if stem == "" {
		stem = taFileStem(entries[0].studentID, entries[0].first, entries[0].last)
	}

	// One merged PDF is what the officers asked for: three separate files meant
	// three prints and three chances to mislay one. Uploads are PDF-only now
	// (see acceptedDocMIMEs), so in practice every set merges.
	//
	// Historical JPEG/PNG uploads are converted to PDF pages above. A malformed
	// source still falls back to originals for an individual download; a bulk
	// export refuses it rather than silently omit part of a person’s PDF.
	allPDF := true
	for _, f := range files {
		// Checked on bytes, not on the stored MIME column, which records only
		// what the client claimed at upload time.
		if !bytes.HasPrefix(f.data, []byte("%PDF")) {
			allPDF = false
			break
		}
	}

	if allPDF {
		readers := make([]io.ReadSeeker, 0, len(files))
		for _, f := range files {
			readers = append(readers, bytes.NewReader(f.data))
		}
		if merged, err := mergePDFs(readers); err == nil {
			// MergeRaw carries over the FIRST source file's Info dict verbatim —
			// officers were seeing "Microsoft Word - Document1" / no author,
			// whatever the uploaded creditor form happened to have. Stamp our
			// own before handing it back; a failure here is cosmetic only
			// (wrong metadata, not a broken file) so it must never block the
			// actual download.
			if stamped, err := setPDFDocInfo(merged, stem, "เอกสารประกอบการเบิกจ่ายค่าตอบแทนผู้ช่วยสอน (TA)"); err == nil {
				merged = stamped
			} else {
				log.Printf("docs bundle: could not stamp PDF metadata for %s: %v", stem, err)
			}
			return merged, stem + ".pdf", nil
		} else {
			// A malformed member must not block the download entirely — fall
			// through to the ZIP, which copies bytes without parsing them.
			log.Printf("docs merge: falling back to zip for %s: %v", stem, err)
		}
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f.entry.kind + filepath.Ext(f.entry.filename))
		if err != nil {
			return nil, "", err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, "", err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), stem + ".zip", nil
}

// LookupEmail returns the given user's email — used to compose the preview
// watermark. Falls back to a short hash of the UUID if the row somehow has
// no email, so the watermark never renders blank.
func (s *DocsService) LookupEmail(ctx context.Context, userID uuid.UUID) (string, error) {
	var email string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(email, '') FROM users WHERE id = $1`, userID).Scan(&email)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(email) == "" {
		s := userID.String()
		if len(s) > 8 {
			s = s[:8]
		}
		email = "user-" + s
	}
	return email, nil
}

// PreviewDoc is the metadata the preview handler needs to decide whether to
// serve, watermark, or return 410. Kept small so callers don't have to load
// the whole Document struct just to check flags.
type PreviewDoc struct {
	OwnerID       uuid.UUID
	Kind          string
	Filename      string
	MIME          string
	StorageKey    string
	Superseded    bool
	Round         int
	FileDeletedAt *time.Time
}

// LoadPreviewMeta returns the info the preview endpoint needs before it
// opens the file. Separated from OpenStored so the 410 check happens before
// paying the storage read cost.
func (s *DocsService) LoadPreviewMeta(ctx context.Context, docID uuid.UUID) (*PreviewDoc, error) {
	var m PreviewDoc
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, kind, filename, mime, storage_key,
		       superseded_at IS NOT NULL, COALESCE(round,1), file_deleted_at
		FROM ta_documents WHERE id = $1`, docID,
	).Scan(&m.OwnerID, &m.Kind, &m.Filename, &m.MIME, &m.StorageKey,
		&m.Superseded, &m.Round, &m.FileDeletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// OpenByKey reads the raw stored bytes for a given storage key. Used by the
// preview endpoint so LoadPreviewMeta's flags can gate access before the
// storage read.
func (s *DocsService) OpenByKey(key string) (io.ReadCloser, error) {
	return s.store.Open(key)
}

// IsFileDeleted returns true when the retention job has already scrubbed the
// physical file for the given doc id. Used by the Download handler to emit
// 410 before opening a nonexistent path.
func (s *DocsService) IsFileDeleted(ctx context.Context, docID uuid.UUID) (bool, error) {
	var deletedAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT file_deleted_at FROM ta_documents WHERE id = $1`, docID,
	).Scan(&deletedAt)
	if err != nil {
		return false, err
	}
	return deletedAt != nil, nil
}

// RunRetention loops until ctx is cancelled, sweeping expired-but-not-yet
// -purged docs every retentionSweepInterval. Wired in main.go alongside
// the announcement scheduler.
const retentionSweepInterval = 15 * time.Minute
const retentionBatchLimit = 200

func (s *DocsService) RunRetention(ctx context.Context) {
	t := time.NewTicker(retentionSweepInterval)
	defer t.Stop()
	// Kick off an immediate sweep on boot so a restarted process doesn't
	// wait 15 min before catching up on stale work.
	s.sweepExpired(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.sweepExpired(ctx)
		}
	}
}

// sweepExpired deletes the on-disk blob for docs whose expires_at has
// passed. The DB row is preserved (audit) and its file_deleted_at gets set.
// os.ErrNotExist is treated as success so retries after a partial failure
// are idempotent.
func (s *DocsService) sweepExpired(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		rows, err := s.pool.Query(ctx, `
			SELECT id, storage_key FROM ta_documents
			WHERE expires_at IS NOT NULL
			  AND expires_at <= NOW()
			  AND file_deleted_at IS NULL
			ORDER BY expires_at
			LIMIT $1`, retentionBatchLimit)
		if err != nil {
			log.Printf("retention: query failed: %v", err)
			return
		}
		type toPurge struct {
			id  uuid.UUID
			key string
		}
		var batch []toPurge
		for rows.Next() {
			var p toPurge
			if err := rows.Scan(&p.id, &p.key); err != nil {
				rows.Close()
				log.Printf("retention: scan failed: %v", err)
				return
			}
			batch = append(batch, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			log.Printf("retention: rows failed: %v", err)
			return
		}
		rows.Close()
		if len(batch) == 0 {
			return
		}
		for _, p := range batch {
			if err := s.store.Delete(p.key); err != nil && !os.IsNotExist(err) {
				// Log and skip; the next sweep will retry.
				log.Printf("retention: delete %s failed: %v", p.key, err)
				continue
			}
			// The blob is already gone from storage, so the row must be marked and
			// the expiry recorded together — a mark without a record leaves a
			// document that looks retained and has no file behind it.
			if err := writeAudited(ctx, s.pool, s.aud,
				audit.Entry{Action: "ta_doc.expire", Entity: "ta_document",
					EntityID: p.id.String(), Before: map[string]any{"storage_key": p.key}},
				func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx,
						`UPDATE ta_documents SET file_deleted_at = NOW()
						 WHERE id = $1 AND file_deleted_at IS NULL`, p.id)
					return err
				}); err != nil {
				// This is a background sweep with no caller to return to; the next
				// pass retries the same document.
				log.Printf("retention: mark deleted %s failed: %v", p.id, err)
				continue
			}
		}
		if len(batch) < retentionBatchLimit {
			return
		}
	}
}

// ScrubUserDocuments force-deletes every not-yet-purged blob belonging to
// userID, regardless of expires_at — sweepExpired only ever purges docs whose
// normal retention timer has already elapsed, and a PDPA deletion-request
// approval cannot wait on that. Same delete-then-mark shape as sweepExpired's
// inner loop, just scoped to one user and callable synchronously (it returns
// an error to its caller instead of only logging, since this runs as part of
// an explicit request a caller needs to know the outcome of).
func (s *DocsService) ScrubUserDocuments(ctx context.Context, actor, userID uuid.UUID) error {
	rows, err := s.pool.Query(ctx,
		`SELECT id, storage_key FROM ta_documents
		 WHERE user_id = $1 AND file_deleted_at IS NULL`, userID)
	if err != nil {
		return err
	}
	type toPurge struct {
		id  uuid.UUID
		key string
	}
	var batch []toPurge
	for rows.Next() {
		var p toPurge
		if err := rows.Scan(&p.id, &p.key); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		// QUAL-01 + PDPA-01: a truncated SELECT here must not read as "this
		// user has no more documents" — ScrubUserDocuments returning nil is
		// exactly the signal ReviewDeletion's caller trusts to mark the PDPA
		// erasure request scrub_completed_at. A silently partial batch would
		// leave real files on disk while the request reports done.
		return err
	}
	rows.Close()

	for _, p := range batch {
		if err := s.store.Delete(p.key); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("delete %s: %w", p.key, err)
		}
		if err := writeAudited(ctx, s.pool, s.aud,
			audit.Entry{ActorID: &actor, Action: "ta_doc.expire", Entity: "ta_document",
				EntityID: p.id.String(), Note: "pdpa deletion request",
				Before: map[string]any{"storage_key": p.key}},
			func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx,
					`UPDATE ta_documents SET file_deleted_at = NOW()
					 WHERE id = $1 AND file_deleted_at IS NULL`, p.id)
				return err
			}); err != nil {
			return err
		}
	}
	return nil
}
