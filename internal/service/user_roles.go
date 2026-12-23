package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"ta-payment-back/internal/audit"
)

const lastAdminMessage = "บัญชีนี้เป็นผู้ดูแลระบบที่ใช้งานอยู่คนสุดท้าย ไม่สามารถถอดสิทธิ์ ปิดใช้งาน หรือลบได้ กรุณาเพิ่มผู้ดูแลระบบอีกคนก่อน"

// All application paths that remove an administrator take this lock BEFORE
// reading roles or locking a user row. The count and the mutation must share
// one transaction; a count on the pool permits two concurrent last removals.
func lockUserAdministration(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(180, 1)`)
	return err
}

// Duty creation holds a shared user-row lock until commit. ChangeRoles takes
// FOR UPDATE on that row before inspecting duties. A duty cannot be inserted
// from an old role check just after that role has been removed.
func lockRoleAccounts(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT id FROM users WHERE id=ANY($1) ORDER BY id FOR SHARE`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func requireLiveAdmin(ctx context.Context, tx pgx.Tx, actor uuid.UUID) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id
	 WHERE u.id=$1 AND u.is_active AND u.deleted_at IS NULL AND r.role='admin')`, actor).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return Forbidden("เฉพาะผู้ดูแลระบบที่ใช้งานอยู่เท่านั้นที่เปลี่ยนสิทธิ์ได้")
	}
	return nil
}

func protectLastAdmin(ctx context.Context, tx pgx.Tx, target uuid.UUID) error {
	var last bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id
	 WHERE u.id=$1 AND u.is_active AND u.deleted_at IS NULL AND r.role='admin')
	 AND NOT EXISTS(SELECT 1 FROM users u JOIN user_roles r ON r.user_id=u.id
	 WHERE u.id<>$1 AND u.is_active AND u.deleted_at IS NULL AND r.role='admin')`, target).Scan(&last); err != nil {
		return err
	}
	if last {
		return Conflict(lastAdminMessage)
	}
	return nil
}

type RoleChangeContext struct {
	Roles            []string            `json:"roles"`
	IsActive         bool                `json:"is_active"`
	ActiveAdminCount int                 `json:"active_admin_count"`
	Blockers         map[string][]string `json:"blockers"`
}

// Removal is conservative: finish or transfer current duties first. Keeping
// the old role while adding another is allowed and preserves all history.
func roleRemovalBlockers(ctx context.Context, tx pgx.Tx, id uuid.UUID) (map[string][]string, error) {
	out := map[string][]string{}
	var ta, lecturer bool
	err := tx.QueryRow(ctx, `SELECT
	 EXISTS(SELECT 1 FROM ta_request_assignments a
	 JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id
	 JOIN academic_terms trm ON trm.id=tc.term_id
	 WHERE a.ta_id=$1 AND r.status IN ('draft','submitted','approved')
	 AND ((a.state<>'dropped' AND (trm.ends_on>=CURRENT_DATE OR r.status IN ('draft','submitted')))
	 OR EXISTS(SELECT 1 FROM work_logs wl WHERE wl.assignment_id=a.id AND `+outstandingRowSQL("wl")+`)
	 OR EXISTS(SELECT 1 FROM work_logs wl WHERE wl.assignment_id=a.id AND wl.status='approved'
	 AND NOT EXISTS(SELECT 1 FROM submission_period_status st JOIN submission_periods sp ON sp.id=st.submission_period_id
	 WHERE st.ta_id=$1 AND st.teaching_course_id=tc.id AND st.status IN ('exported','finance_sent')
	 AND `+workLogInPeriodSQL("wl", "trm", "sp")+`))
	 OR EXISTS(SELECT 1 FROM submission_period_status st WHERE st.ta_id=$1 AND st.teaching_course_id=tc.id
	 AND st.status NOT IN ('exported','finance_sent','skipped')))),
	 EXISTS(SELECT 1 FROM teaching_lecturers tl JOIN teaching_courses tc ON tc.id=tl.teaching_course_id
	 JOIN academic_terms trm ON trm.id=tc.term_id WHERE tl.lecturer_id=$1 AND
	 (trm.ends_on>=CURRENT_DATE OR EXISTS(SELECT 1 FROM ta_requests r WHERE r.teaching_course_id=tc.id
	 AND (r.status IN ('draft','submitted') OR EXISTS(SELECT 1 FROM ta_request_assignments a
	 JOIN work_logs wl ON wl.assignment_id=a.id WHERE a.request_id=r.id AND wl.status='submitted')))))
	 OR EXISTS(SELECT 1 FROM ta_requests WHERE lecturer_id=$1 AND status IN ('draft','submitted'))`, id).Scan(&ta, &lecturer)
	if ta {
		out["ta"] = []string{"ยังมีงานผู้ช่วยสอนหรือรายการเบิกจ่ายค้าง กรุณาปิดงานหรือถอนการมอบหมายให้เรียบร้อยก่อนถอดสิทธิ์"}
	}
	if lecturer {
		out["lecturer"] = []string{"ยังมีรายวิชาที่รับผิดชอบหรือคำขอรอดำเนินการ กรุณาโอนงานหรือปิดงานก่อนถอดสิทธิ์อาจารย์"}
	}
	return out, err
}

func (s *UserService) RoleChangeContext(ctx context.Context, actor, id uuid.UUID) (*RoleChangeContext, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = lockUserAdministration(ctx, tx); err != nil {
		return nil, err
	}
	if err = requireLiveAdmin(ctx, tx, actor); err != nil {
		return nil, err
	}
	out := &RoleChangeContext{}
	if err = tx.QueryRow(ctx, `SELECT is_active, ARRAY(SELECT role::text FROM user_roles WHERE user_id=u.id ORDER BY role::text)
	 FROM users u WHERE u.id=$1 AND u.deleted_at IS NULL`, id).Scan(&out.IsActive, &out.Roles); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM users u JOIN user_roles r ON r.user_id=u.id
	 WHERE u.is_active AND u.deleted_at IS NULL AND r.role='admin'`).Scan(&out.ActiveAdminCount); err != nil {
		return nil, err
	}
	out.Blockers, err = roleRemovalBlockers(ctx, tx, id)
	return out, err
}

type ChangeUserRolesInput struct {
	Roles         []string `json:"roles"`
	ExpectedRoles []string `json:"expected_roles"`
	Reason        string   `json:"reason"`
	Code          string   `json:"code"`
}

func normalizedRoles(roles []string) ([]string, error) {
	if len(roles) == 0 || len(roles) > 4 {
		return nil, Invalid("ต้องเลือกบทบาทอย่างน้อย 1 บทบาท และไม่เกิน 4 บทบาท")
	}
	if err := validateRoles(roles); err != nil {
		return nil, err
	}
	out := slices.Clone(roles)
	slices.Sort(out)
	if len(slices.Compact(slices.Clone(out))) != len(out) {
		return nil, Invalid("เลือกบทบาทซ้ำไม่ได้")
	}
	return out, nil
}

func (s *UserService) ChangeRoles(ctx context.Context, actor, id uuid.UUID, in ChangeUserRolesInput) (*User, error) {
	roles, err := normalizedRoles(in.Roles)
	if err != nil {
		return nil, err
	}
	expected, err := normalizedRoles(in.ExpectedRoles)
	if err != nil {
		return nil, Invalid("กรุณาโหลดสิทธิ์ปัจจุบันก่อนเปลี่ยนสิทธิ์")
	}
	reason := strings.TrimSpace(in.Reason)
	if utf8.RuneCountInString(reason) < 5 || utf8.RuneCountInString(reason) > 1000 {
		return nil, Invalid("กรุณาระบุเหตุผล 5–1,000 ตัวอักษร")
	}
	// Check live authority before consuming an authenticator code. Rechecked
	// under the administration lock after step-up in case authority changed.
	view, err := s.RoleChangeContext(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if view.IsActive && containsRole(view.Roles, "admin") && !containsRole(roles, "admin") && view.ActiveAdminCount == 1 {
		return nil, Conflict(lastAdminMessage)
	}
	if actor == id {
		return nil, Forbidden("ไม่สามารถเปลี่ยนสิทธิ์ของตนเองได้ กรุณาให้ผู้ดูแลระบบอีกคนดำเนินการ")
	}
	if err = s.mfa.VerifyStepUp(ctx, actor, in.Code); err != nil {
		return nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = lockUserAdministration(ctx, tx); err != nil {
		return nil, err
	}
	if err = requireLiveAdmin(ctx, tx, actor); err != nil {
		return nil, err
	}
	before, err := userSnapshotWithRoles(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	var active bool
	var current []string
	if err = tx.QueryRow(ctx, `SELECT is_active, ARRAY(SELECT role::text FROM user_roles WHERE user_id=u.id ORDER BY role::text)
	 FROM users u WHERE u.id=$1 AND u.deleted_at IS NULL`, id).Scan(&active, &current); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if !active {
		return nil, Conflict("กรุณาเปิดใช้งานบัญชีก่อนเปลี่ยนสิทธิ์")
	}
	if !slices.Equal(current, expected) {
		return nil, Conflict("สิทธิ์ของบัญชีเปลี่ยนไปแล้ว กรุณาปิดหน้าต่างและโหลดข้อมูลใหม่")
	}
	if slices.Equal(current, roles) {
		return nil, Invalid("สิทธิ์ใหม่ต้องแตกต่างจากสิทธิ์ปัจจุบัน")
	}
	if !containsRole(roles, "admin") {
		if err = protectLastAdmin(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	blockers, err := roleRemovalBlockers(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	for _, old := range current {
		if !containsRole(roles, old) && len(blockers[old]) > 0 {
			return nil, Conflict(strings.Join(blockers[old], " "))
		}
	}
	// Insert additions before removals. No temporary loss of existing roles.
	for _, role := range roles {
		if _, err = tx.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code) ON CONFLICT DO NOTHING`, id, role); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec(ctx, `DELETE FROM user_roles WHERE user_id=$1 AND NOT(role::text=ANY($2::text[]))`, id, roles); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `UPDATE users SET updated_at=NOW() WHERE id=$1`, id); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `UPDATE sessions SET revoked_at=NOW(),revoke_reason='roles_changed' WHERE user_id=$1 AND revoked_at IS NULL`, id); err != nil {
		return nil, err
	}
	after, err := userSnapshotWithRoles(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	entry := audit.Entry{ActorID: &actor, Action: "user.roles.update", Entity: "user", EntityID: id.String(), Note: reason}
	setAuditDiff(&entry, before, after)
	if err = s.aud.LogTx(ctx, tx, entry); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}
