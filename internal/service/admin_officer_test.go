package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
)

func TestAdminOfficerInputValidation(t *testing.T) {
	s := &AdminOfficerService{}
	for _, in := range []AdminOfficer{
		{Title: "   "},
		{Title: strings.Repeat("ก", 256)},
		{Title: "รองคณบดี", IsActive: true},
	} {
		if _, err := s.Upsert(t.Context(), uuid.New(), in); err == nil {
			t.Fatal("invalid input accepted")
		}
	}
}

func TestAdminOfficerCRUD(t *testing.T) {
	f, _ := newCertFixture(t)
	s := &AdminOfficerService{pool: f.pool, aud: audit.New(f.pool)}
	o, err := s.Upsert(f.ctx, f.actor, AdminOfficer{Title: "  ตำแหน่งใหม่  ", FullName: "untrusted"})
	if err != nil {
		t.Fatal(err)
	}
	if o.ID == uuid.Nil || o.Title != "ตำแหน่งใหม่" || o.FullName != "" || o.UserID != uuid.Nil {
		t.Fatalf("unexpected vacant seat: %+v", o)
	}
	o.Title, o.UserID, o.IsActive = "คณบดีทดสอบ", f.actor, true
	o.FullName, o.AcademicPrefix = "untrusted", "untrusted"
	o, err = s.Upsert(f.ctx, f.actor, *o)
	if err != nil {
		t.Fatal(err)
	}
	if o.FullName != "เจ้าหน้าที่ ทดสอบ" || o.AcademicPrefix != "" || !o.IsDean || !o.CanSignForDean {
		t.Fatalf("unexpected linked seat: %+v", o)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE academic_terms SET certifier_officer_id=$1 WHERE id=$2`, o.ID, f.term); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(f.ctx, f.actor, o.ID); err == nil || !strings.Contains(err.Error(), "เอกสารอ้างอิง") {
		t.Fatalf("referenced seat delete = %v", err)
	}
	// Deactivation remains available when a document references the seat.
	o.IsActive = false
	if _, err := s.Upsert(f.ctx, f.actor, *o); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE academic_terms SET certifier_officer_id=NULL WHERE id=$1`, f.term); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(f.ctx, f.actor, o.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(f.ctx, f.actor, o.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing seat delete = %v", err)
	}
	if _, err := s.Upsert(f.ctx, f.actor, *o); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing seat update = %v", err)
	}
	var count int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE entity_id=$1 AND action LIKE 'admin_officer.%'`, o.ID.String()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Fatalf("audit entries = %d, want 4", count)
	}
}

func TestAdminOfficerActiveHolderAndVisibility(t *testing.T) {
	f, _ := newCertFixture(t)
	s := &AdminOfficerService{pool: f.pool, aud: audit.New(f.pool)}
	a, err := s.Upsert(f.ctx, f.actor, AdminOfficer{Title: "รองคณบดีทดสอบ", UserID: f.actor, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Upsert(f.ctx, f.actor, AdminOfficer{Title: "อีกตำแหน่ง", UserID: f.actor, IsActive: true}); err == nil {
		t.Fatal("duplicate active holder accepted")
	}
	rows, err := s.List(f.ctx, true, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.LinkedEmail != nil || row.LinkedActive != nil {
			t.Fatal("account details leaked")
		}
		if row.ID == a.ID {
			found = true
			if !row.IsActive || !row.CanSignForDean {
				t.Fatalf("wrong active position: %+v", row)
			}
		}
	}
	if !found {
		t.Fatal("new position missing from list")
	}
	a.IsActive = false
	if _, err = s.Upsert(f.ctx, f.actor, *a); err != nil {
		t.Fatal(err)
	}
	rows, err = s.List(f.ctx, false, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == a.ID {
			t.Fatal("inactive position in signer list")
		}
	}
	// Deactivation releases the account for another active position.
	if _, err = s.Upsert(f.ctx, f.actor, AdminOfficer{Title: "ผู้ช่วยคณบดีใหม่", UserID: f.actor, IsActive: true}); err != nil {
		t.Fatal(err)
	}
}
