package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
)

func roleUsers(t *testing.T, f *annFixture) *UserService {
	t.Helper()
	return &UserService{pool: f.svc.pool, aud: audit.New(f.svc.pool), mfa: newTestMFAService(t, f.svc.pool)}
}

func roleInput(t *testing.T, s *UserService, actor uuid.UUID, old, next []string) ChangeUserRolesInput {
	t.Helper()
	return ChangeUserRolesInput{Roles: next, ExpectedRoles: old, Reason: "เปลี่ยนหน้าที่ตามคำสั่งหน่วยงาน", Code: setTestTOTP(t, s.mfa, actor)}
}

func wantUserError(t *testing.T, err error, status int) {
	t.Helper()
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != status {
		t.Fatalf("error=%v, want status %d", err, status)
	}
}

func activeAdmins(t *testing.T, f *annFixture) int {
	t.Helper()
	var n int
	if err := f.svc.pool.QueryRow(f.ctx, `SELECT count(*) FROM users u JOIN user_roles r ON r.user_id=u.id WHERE u.is_active AND u.deleted_at IS NULL AND r.role='admin'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestChangeRoles_ValidationAndAuthority(t *testing.T) {
	f := newAnnFixture(t)
	s := roleUsers(t, f)
	admin, staff, target := f.user("admin", "admin"), f.user("staff", "staff"), f.user("ta", "target")
	f.user("admin", "second-admin")
	base := ChangeUserRolesInput{Roles: []string{"staff"}, ExpectedRoles: []string{"ta"}, Reason: "เปลี่ยนหน้าที่รับผิดชอบ", Code: "123456"}
	for _, actor := range []uuid.UUID{staff, target, uuid.New()} {
		_, err := s.ChangeRoles(f.ctx, actor, target, base)
		wantUserError(t, err, 403)
	}
	_, err := s.ChangeRoles(f.ctx, admin, admin, ChangeUserRolesInput{Roles: []string{"staff"}, ExpectedRoles: []string{"admin"}, Reason: base.Reason})
	wantUserError(t, err, 403)
	for _, invalid := range []ChangeUserRolesInput{
		{Roles: []string{}, ExpectedRoles: base.ExpectedRoles, Reason: base.Reason},
		{Roles: []string{"root"}, ExpectedRoles: base.ExpectedRoles, Reason: base.Reason},
		{Roles: []string{"staff", "staff"}, ExpectedRoles: base.ExpectedRoles, Reason: base.Reason},
		{Roles: base.Roles, ExpectedRoles: base.ExpectedRoles, Reason: "    "},
		{Roles: base.Roles, ExpectedRoles: base.ExpectedRoles, Reason: strings.Repeat("ก", 1001)},
		{Roles: base.Roles, Reason: base.Reason},
	} {
		_, err := s.ChangeRoles(f.ctx, admin, target, invalid)
		wantUserError(t, err, 400)
	}
	// The legacy profile endpoint cannot bypass TOTP/reason/last-admin rules.
	_, err = s.Update(f.ctx, admin, target, UpdateUserInput{Roles: &base.Roles})
	wantUserError(t, err, 400)
	// A fresh role check rejects disabled/deleted actors even with admin roles.
	for _, sql := range []string{`UPDATE users SET is_active=false WHERE id=$1`, `UPDATE users SET is_active=true,deleted_at=NOW() WHERE id=$1`} {
		f.exec(sql, admin)
		_, err = s.ChangeRoles(f.ctx, admin, target, base)
		wantUserError(t, err, 403)
	}
}

func TestChangeRoles_TOTPStaleAndInactive(t *testing.T) {
	f := newAnnFixture(t)
	s := roleUsers(t, f)
	admin, target := f.user("admin", "admin"), f.user("ta", "target")
	in := ChangeUserRolesInput{Roles: []string{"staff"}, ExpectedRoles: []string{"ta"}, Reason: "เปลี่ยนหน้าที่รับผิดชอบ"}
	_, err := s.ChangeRoles(f.ctx, admin, target, in)
	wantUserError(t, err, 400)
	in.Code = "not-a-code"
	_, err = s.ChangeRoles(f.ctx, admin, target, in)
	wantUserError(t, err, 403) // unenrolled
	in = roleInput(t, s, admin, []string{"ta"}, []string{"staff"})
	valid := in.Code
	in.Code = "bad"
	_, err = s.ChangeRoles(f.ctx, admin, target, in)
	wantUserError(t, err, 401)
	in.Code = valid
	in.ExpectedRoles = []string{"lecturer"}
	_, err = s.ChangeRoles(f.ctx, admin, target, in)
	wantUserError(t, err, 409)
	// Even a failed business check consumed this action's authenticator code.
	in.ExpectedRoles = []string{"ta"}
	_, err = s.ChangeRoles(f.ctx, admin, target, in)
	wantUserError(t, err, 401)
	f.exec(`UPDATE users SET is_active=false WHERE id=$1`, target)
	in = roleInput(t, s, admin, []string{"ta"}, []string{"staff"})
	_, err = s.ChangeRoles(f.ctx, admin, target, in)
	wantUserError(t, err, 409)
	f.exec(`UPDATE users SET is_active=true WHERE id=$1`, target)
	in = roleInput(t, s, admin, []string{"ta"}, []string{"ta"})
	_, err = s.ChangeRoles(f.ctx, admin, target, in)
	wantUserError(t, err, 400)
}

func TestChangeRoles_GrantAndRemoveAdminPreservesIdentityAndHistory(t *testing.T) {
	f := newAnnFixture(t)
	s := roleUsers(t, f)
	admin, target := f.user("admin", "admin"), f.user("ta", "target")
	sessions := &SessionService{pool: f.svc.pool}
	sid, err := sessions.CreateAndSupersede(f.ctx, target, time.Hour, "127.0.0.1", "roles-test")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ChangeRoles(f.ctx, admin, target, roleInput(t, s, admin, []string{"ta"}, []string{"ta", "admin"}))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != target || !slices.Contains(got.Roles, "ta") || !slices.Contains(got.Roles, "admin") {
		t.Fatalf("account=%+v", got)
	}
	var revoked bool
	var reason string
	if err = f.svc.pool.QueryRow(f.ctx, `SELECT revoked_at IS NOT NULL,revoke_reason FROM sessions WHERE id=$1`, sid).Scan(&revoked, &reason); err != nil || !revoked || reason != "roles_changed" {
		t.Fatalf("session: %v %s %v", revoked, reason, err)
	}
	_, err = s.ChangeRoles(f.ctx, admin, target, roleInput(t, s, admin, []string{"admin", "ta"}, []string{"ta"}))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err = f.svc.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE entity_id=$1 AND action='user.roles.update' AND actor_id=$2 AND note=$3 AND before->'roles' IS NOT NULL AND after->'roles' IS NOT NULL`, target.String(), admin, "เปลี่ยนหน้าที่ตามคำสั่งหน่วยงาน").Scan(&n); err != nil || n != 2 {
		t.Fatalf("audit count=%d err=%v", n, err)
	}
	if activeAdmins(t, f) != 1 {
		t.Fatal("admin count after removal")
	}
}

func TestRoleRemoval_PendingDutiesAndAddingRoles(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	admin := f.insertUser("admin", "admin")
	s := f.users()
	s.mfa = newTestMFAService(t, f.Pool)
	// Use future end dates so this test is independent of the calendar.
	f.exec(`UPDATE academic_terms SET ends_on=CURRENT_DATE+30 WHERE id=$1`, f.TermID)
	for _, target := range []struct {
		id   uuid.UUID
		role string
	}{{f.TAID, "ta"}, {f.LecturerID, "lecturer"}} {
		ctx, err := s.RoleChangeContext(f.ctx, admin, target.id)
		if err != nil {
			t.Fatal(err)
		}
		if len(ctx.Blockers[target.role]) == 0 {
			t.Fatalf("no %s blockers", target.role)
		}
		_, err = s.ChangeRoles(f.ctx, admin, target.id, roleInput(t, s, admin, []string{target.role}, []string{"staff"}))
		wantUserError(t, err, 409)
		if _, err = s.ChangeRoles(f.ctx, admin, target.id, roleInput(t, s, admin, []string{target.role}, []string{target.role, "staff"})); err != nil {
			t.Fatalf("adding a role: %v", err)
		}
	}
}

func TestLastAdmin_CountExcludesInactiveAndDeleted(t *testing.T) {
	f := newAnnFixture(t)
	s := roleUsers(t, f)
	admin := f.user("admin", "last")
	inactive, deleted := f.user("admin", "inactive"), f.user("admin", "deleted")
	f.exec(`UPDATE users SET is_active=false WHERE id=$1`, inactive)
	f.exec(`UPDATE users SET deleted_at=NOW() WHERE id=$1`, deleted)
	view, err := s.RoleChangeContext(f.ctx, admin, admin)
	if err != nil || view.ActiveAdminCount != 1 {
		t.Fatalf("context=%+v err=%v", view, err)
	}
	_, err = s.ChangeRoles(f.ctx, admin, admin, ChangeUserRolesInput{Roles: []string{"staff"}, ExpectedRoles: []string{"admin"}, Reason: "ทดสอบผู้ดูแลคนสุดท้าย"})
	wantUserError(t, err, 409)
	wantUserError(t, s.Deactivate(f.ctx, admin, admin), 409)
	tx, err := s.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = lockUserAdministration(f.ctx, tx); err != nil {
		t.Fatal(err)
	}
	wantUserError(t, protectLastAdmin(f.ctx, tx, admin), 409)
	// Removing an already inactive admin does not reduce the live count.
	if err = protectLastAdmin(f.ctx, tx, inactive); err != nil {
		t.Fatal(err)
	}
}

func TestRoleRemoval_ApprovedUnpaidWorkBlocksButExportedHistoryDoesNot(t *testing.T) {
	f := newFixture(t, fixtureOpts{TermStart: "2026-06-01", TermEnd: "2026-10-31"})
	admin := f.insertUser("admin", "admin")
	s := f.users()
	s.mfa = newTestMFAService(t, f.Pool)
	f.exec(`UPDATE academic_terms SET ends_on=CURRENT_DATE-1 WHERE id=$1`, f.TermID)
	wl := uuid.New()
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status)
	 VALUES($1,$2,'2026-06-01','09:00','10:00',1,'review','approved')`, wl, f.AssignmentID)
	_, err := s.ChangeRoles(f.ctx, admin, f.TAID, roleInput(t, s, admin, []string{"ta"}, []string{"staff"}))
	wantUserError(t, err, 409)
	f.exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status,exported_at)
	 SELECT gen_random_uuid(),id,$2,$3,'exported',NOW() FROM submission_periods WHERE term_id=$1
	 ON CONFLICT(submission_period_id,ta_id,teaching_course_id) DO UPDATE SET status='exported',exported_at=NOW()`, f.TermID, f.TAID, f.CourseID)
	if _, err = s.ChangeRoles(f.ctx, admin, f.TAID, roleInput(t, s, admin, []string{"ta"}, []string{"staff"})); err != nil {
		t.Fatal("completed history must not prevent a role change:", err)
	}
	var status string
	if err = f.Pool.QueryRow(f.ctx, `SELECT status::text FROM work_logs WHERE id=$1`, wl).Scan(&status); err != nil || status != "approved" {
		t.Fatal("role change damaged work history", err)
	}
}

func TestRoleRemoval_ClosedUnclaimedDraftDoesNotBlock(t *testing.T) {
	f := newFixture(t, fixtureOpts{TermStart: "2026-06-01", TermEnd: "2026-10-31"})
	admin := f.insertUser("admin", "admin")
	s := f.users()
	s.mfa = newTestMFAService(t, f.Pool)
	f.exec(`UPDATE academic_terms SET ends_on=CURRENT_DATE-1 WHERE id=$1`, f.TermID)
	f.exec(`UPDATE submission_periods SET is_closed=true WHERE term_id=$1`, f.TermID)
	f.exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status)
	 VALUES(gen_random_uuid(),$1,'2026-06-01','09:00','10:00',1,'review','draft')`, f.AssignmentID)
	if _, err := s.ChangeRoles(f.ctx, admin, f.TAID, roleInput(t, s, admin, []string{"ta"}, []string{"staff"})); err != nil {
		t.Fatal("forfeited draft must not permanently trap the old role:", err)
	}
}

func TestRoleRemoval_ConcurrentDutyCreationIsSeenBeforeRemoval(t *testing.T) {
	for _, role := range []string{"ta", "lecturer"} {
		t.Run(role, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{})
			admin, target := f.insertUser("admin", "admin"), f.insertUser(role, "target")
			s := f.users()
			s.mfa = newTestMFAService(t, f.Pool)
			in := roleInput(t, s, admin, []string{role}, []string{"staff"})
			f.exec(`UPDATE academic_terms SET ends_on=CURRENT_DATE+30 WHERE id=$1`, f.TermID)
			ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
			defer cancel()
			tx, err := f.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if err = lockRoleAccounts(ctx, tx, []uuid.UUID{target}); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { _, e := s.ChangeRoles(ctx, admin, target, in); result <- e }()
			select {
			case e := <-result:
				t.Fatalf("role change did not wait for duty transaction: %v", e)
			case <-time.After(100 * time.Millisecond):
			}
			if role == "ta" {
				_, err = tx.Exec(ctx, `INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level)
				 VALUES(gen_random_uuid(),$1,$2,$3,'undergrad')`, f.RequestID, f.SectionID, target)
			} else {
				_, err = tx.Exec(ctx, `INSERT INTO teaching_lecturers(teaching_course_id,lecturer_id) VALUES($1,$2)`, f.CourseID, target)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			wantUserError(t, <-result, 409)
			got, err := s.Get(ctx, target)
			if err != nil || !slices.Contains(got.Roles, role) {
				t.Fatalf("duty owner lost role: %+v %v", got, err)
			}
		})
	}
}

func TestLastAdmin_ConcurrentDeletionKeepsOneAdministrator(t *testing.T) {
	f := newAnnFixture(t)
	a, b := f.user("admin", "a"), f.user("admin", "b")
	s := newDeletionSvc(t, f.svc.pool)
	requests := make([]uuid.UUID, 2)
	for i, id := range []uuid.UUID{a, b} {
		if err := s.RequestDeletion(f.ctx, id, "ทดสอบคำขอลบ"); err != nil {
			t.Fatal(err)
		}
		if err := s.pool.QueryRow(f.ctx, `SELECT id FROM data_deletion_requests WHERE user_id=$1`, id).Scan(&requests[i]); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() { <-start; results <- s.ReviewDeletion(ctx, a, requests[1], true, "ทดสอบ") }()
	go func() { <-start; results <- s.ReviewDeletion(ctx, b, requests[0], true, "ทดสอบ") }()
	close(start)
	wins := 0
	for range 2 {
		if err := <-results; err == nil {
			wins++
		} else {
			wantUserError(t, err, 409)
		}
	}
	if wins != 1 || activeAdmins(t, f) != 1 {
		t.Fatalf("deletion wins=%d admins=%d", wins, activeAdmins(t, f))
	}
}

func TestLastAdmin_DeletionRefusedBeforeAnyScrub(t *testing.T) {
	f := newAnnFixture(t)
	admin := f.user("admin", "last")
	s := newDeletionSvc(t, f.svc.pool)
	if err := s.RequestDeletion(f.ctx, admin, "ทดสอบป้องกันผู้ดูแลคนสุดท้าย"); err != nil {
		t.Fatal(err)
	}
	var req uuid.UUID
	if err := s.pool.QueryRow(f.ctx, `SELECT id FROM data_deletion_requests WHERE user_id=$1`, admin).Scan(&req); err != nil {
		t.Fatal(err)
	}
	wantUserError(t, s.ReviewDeletion(f.ctx, admin, req, true, ""), 409)
	var state string
	var active bool
	if err := s.pool.QueryRow(f.ctx, `SELECT status FROM data_deletion_requests WHERE id=$1`, req).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(f.ctx, `SELECT is_active FROM users WHERE id=$1`, admin).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || !active {
		t.Fatal("refused deletion mutated account or request")
	}
}

func TestLastAdmin_ConcurrentChanges(t *testing.T) {
	for _, mode := range []string{"roles", "deactivate", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			f := newAnnFixture(t)
			s := roleUsers(t, f)
			a, b := f.user("admin", "a"), f.user("admin", "b")
			inA := roleInput(t, s, a, []string{"admin"}, []string{"staff"})
			inB := roleInput(t, s, b, []string{"admin"}, []string{"staff"})
			ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
			defer cancel()
			start := make(chan struct{})
			results := make(chan error, 2)
			go func() {
				<-start
				if mode == "deactivate" {
					results <- s.Deactivate(ctx, a, b)
				} else {
					_, err := s.ChangeRoles(ctx, a, b, inA)
					results <- err
				}
			}()
			go func() {
				<-start
				if mode == "roles" {
					_, err := s.ChangeRoles(ctx, b, a, inB)
					results <- err
				} else {
					results <- s.Deactivate(ctx, b, a)
				}
			}()
			close(start)
			wins := 0
			for range 2 {
				if err := <-results; err == nil {
					wins++
				} else {
					var ue *UserError
					if !errors.As(err, &ue) {
						t.Fatal(err)
					}
				}
			}
			if wins != 1 || activeAdmins(t, f) != 1 {
				t.Fatalf("wins=%d admins=%d", wins, activeAdmins(t, f))
			}
		})
	}
}

func TestDeactivate_NonLastAdminRevokesSessionsAndRollsBackAuditFailure(t *testing.T) {
	f := newAnnFixture(t)
	s := roleUsers(t, f)
	admin, target := f.user("admin", "admin"), f.user("admin", "target")
	sessions := &SessionService{pool: s.pool}
	sid, err := sessions.CreateAndSupersede(f.ctx, target, time.Hour, "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`ALTER TABLE audit_logs ADD CONSTRAINT fail_deactivate_audit CHECK(action<>'user.deactivate')`)
	if err = s.Deactivate(f.ctx, admin, target); err == nil {
		t.Fatal("expected audit error")
	}
	if activeAdmins(t, f) != 2 {
		t.Fatal("deactivation committed without audit")
	}
	var revoked bool
	if err = s.pool.QueryRow(f.ctx, `SELECT revoked_at IS NOT NULL FROM sessions WHERE id=$1`, sid).Scan(&revoked); err != nil || revoked {
		t.Fatal("session revoked on rollback", err)
	}
	f.exec(`ALTER TABLE audit_logs DROP CONSTRAINT fail_deactivate_audit`)
	if err = s.Deactivate(f.ctx, admin, target); err != nil {
		t.Fatal(err)
	}
	if err = s.pool.QueryRow(f.ctx, `SELECT revoked_at IS NOT NULL FROM sessions WHERE id=$1`, sid).Scan(&revoked); err != nil || !revoked {
		t.Fatal("session not revoked", err)
	}
	wantUserError(t, s.Deactivate(f.ctx, admin, admin), 409)
}
