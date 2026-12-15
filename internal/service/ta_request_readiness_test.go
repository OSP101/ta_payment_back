package service

import (
	"context"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"ta-payment-back/internal/audit"
	"testing"
)

func approveReadinessFixture(t *testing.T, pool *pgxpool.Pool, user uuid.UUID) {
	t.Helper()
	for _, sql := range []string{
		`INSERT INTO ta_profiles(user_id,status) VALUES($1,'approved') ON CONFLICT(user_id) DO UPDATE SET status='approved'`,
		`INSERT INTO ta_documents(user_id,kind,filename,mime,size_bytes,storage_key,status) SELECT $1,required.kind,required.kind||'.pdf','application/pdf',1,'fixture/'||required.kind,'approved' FROM unnest(ta_required_doc_kinds($1)) required(kind) WHERE NOT EXISTS(SELECT 1 FROM ta_documents d WHERE d.user_id=$1 AND d.kind=required.kind AND d.superseded_at IS NULL)`,
	} {
		if _, err := pool.Exec(context.Background(), sql, user); err != nil {
			t.Fatal(err)
		}
	}
}
func TestRequestReadiness_WaitsForAllCurrentDocuments(t *testing.T) {
	for _, missing := range []string{"profile", "creditor_form", "bank_book", "national_id"} {
		t.Run(missing, func(t *testing.T) {
			f := newRequestFixture(t, fixtureOpts{})
			f.addTAClass(2, "09:00", "10:00")
			if missing == "profile" {
				f.exec(`UPDATE ta_profiles SET status='submitted' WHERE user_id=$1`, f.TAID)
			} else {
				f.exec(`UPDATE ta_documents SET status='submitted' WHERE user_id=$1 AND kind=$2`, f.TAID, missing)
			}
			res, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != "submitted" {
				t.Fatalf("unreviewed %s: %s", missing, res.Status)
			}
			if _, err = f.Req.SweepPendingRequests(f.ctx); err != nil {
				t.Fatal(err)
			}
			if f.status(res.ID) != "submitted" {
				t.Fatal("sweep bypassed documents")
			}
			// Profile approval alone must not bypass a missing/current unapproved document.
			f.exec(`UPDATE ta_profiles SET status='approved' WHERE user_id=$1`, f.TAID)
			if missing != "profile" {
				f.exec(`UPDATE ta_documents SET status='approved',superseded_at=NOW() WHERE user_id=$1 AND kind=$2`, f.TAID, missing)
				if _, err = f.Req.SweepPendingRequests(f.ctx); err != nil {
					t.Fatal(err)
				}
				if f.status(res.ID) != "submitted" {
					t.Fatal("superseded document used")
				}
				f.exec(`UPDATE ta_documents SET superseded_at=NULL WHERE user_id=$1 AND kind=$2`, f.TAID, missing)
			}
			if _, err = f.Req.SweepPendingRequests(f.ctx); err != nil {
				t.Fatal(err)
			}
			if f.status(res.ID) != "approved" {
				t.Fatalf("ready request: %s", f.status(res.ID))
			}
		})
	}
}
func TestRequestReadiness_FinalDocumentReviewTriggersDecision(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.addTAClass(2, "09:00", "10:00")
	f.exec(`UPDATE ta_profiles SET status='submitted',current_round=1 WHERE user_id=$1`, f.TAID)
	f.exec(`INSERT INTO ta_profile_submissions(user_id,round,status) VALUES($1,1,'submitted')`, f.TAID)
	f.exec(`UPDATE ta_documents SET status='submitted',round=1 WHERE user_id=$1`, f.TAID)
	res, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	rows, err := f.Pool.Query(f.ctx, `SELECT id FROM ta_documents WHERE user_id=$1 ORDER BY kind`, f.TAID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	docs := &DocsService{pool: f.Pool, aud: audit.New(f.Pool), requests: f.Req}
	for i, id := range ids {
		if err := docs.Review(f.ctx, f.StaffID, id, true, ""); err != nil {
			t.Fatal(err)
		}
		want := "submitted"
		if i == len(ids)-1 {
			want = "approved"
		}
		if got := f.status(res.ID); got != want {
			t.Fatalf("review %d: %s want %s", i, got, want)
		}
	}
}
func TestAppointmentReadiness_HidesPreviouslyApprovedUnreadyTA(t *testing.T) {
	f := newApptFixture(t)
	_, ta := f.addCourseWithTA("CP123456", "Unreviewed", "approved")
	if n, err := f.svc.PendingCount(f.ctx, f.term); err != nil || n != 1 {
		t.Fatalf("ready count %d %v", n, err)
	}
	for _, kind := range []string{"creditor_form", "bank_book", "national_id"} {
		if _, err := f.svc.pool.Exec(f.ctx, `UPDATE ta_documents SET status='submitted' WHERE user_id=$1 AND kind=$2`, ta, kind); err != nil {
			t.Fatal(err)
		}
		if n, err := f.svc.PendingCount(f.ctx, f.term); err != nil || n != 0 {
			t.Fatalf("unreviewed count %d %v", n, err)
		}
		if _, _, err := f.svc.Build(f.ctx, uuid.Nil, f.in); err == nil {
			t.Fatal("built order with unreviewed TA")
		}
		if _, err := f.svc.pool.Exec(f.ctx, `UPDATE ta_documents SET status='approved' WHERE user_id=$1`, ta); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRequestReadiness_DocumentsFirstStillWaitsForTimetable(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	res, err := f.Req.Create(f.ctx, f.LecturerID, f.createInput())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "submitted" {
		t.Fatal(res.Status)
	}
	if _, err := f.Req.SweepPendingRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(res.ID) != "submitted" {
		t.Fatal("approved without timetable")
	}
	f.addTAClass(2, "09:00", "10:00")
	if err := f.Req.ReevaluateForTA(f.ctx, f.TAID, f.TermID); err != nil {
		t.Fatal(err)
	}
	if f.status(res.ID) != "approved" {
		t.Fatal("did not approve after both prerequisites")
	}
}
func TestRequestReadiness_GraduateStillNeedsApprovedDocuments(t *testing.T) {
	f := newRequestFixture(t, fixtureOpts{})
	f.exec(`UPDATE users SET study_level='master' WHERE id=$1`, f.TAID)
	f.exec(`UPDATE ta_profiles SET status='submitted' WHERE user_id=$1`, f.TAID)
	in := f.createInput()
	in.Assignments[0].Level = "master"
	in.Assignments[0].Workload = WorkloadInput{LabHrs: 2}
	res, err := f.Req.Create(f.ctx, f.LecturerID, in)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "submitted" {
		t.Fatalf("graduate without approved documents: %s", res.Status)
	}
	for _, c := range res.Checks {
		if c.Rule == "schedule" {
			t.Fatal("lost existing graduate timetable exemption")
		}
	}
	approveReadinessFixture(t, f.Pool, f.TAID)
	if _, err := f.Req.SweepPendingRequests(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.status(res.ID) != "approved" {
		t.Fatalf("graduate readiness: %s", f.status(res.ID))
	}
}
