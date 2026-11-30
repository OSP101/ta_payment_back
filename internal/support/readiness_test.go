package support

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"ta-payment-back/internal/testutil"
)

func TestSupportReplicaWakeupAndDatabaseIsolation(t *testing.T) {
	s, ctx, user := setup(t)
	ta := user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	replica := New(s.Pool)
	other := New(testutil.NewPool(t))
	wake, stop := replica.Watch()
	defer stop()
	unrelated, stopOther := other.Watch()
	defer stopOther()
	// Establish LISTEN using repeated harmless wakeups, avoiding a timing-only assertion.
	deadline := time.After(5 * time.Second)
	ready := false
	for !ready {
		if _, e := s.Pool.Exec(ctx, `SELECT pg_notify('support_changed','')`); e != nil {
			t.Fatal(e)
		}
		select {
		case <-wake:
			ready = true
		case <-time.After(30 * time.Millisecond):
		case <-deadline:
			t.Fatal("replica listener not ready")
		}
	}
	if _, e := s.Send(ctx, ta, ticket, SendInput{ClientID: uuid.New(), Body: "replicated durable message"}); e != nil {
		t.Fatal(e)
	}
	select {
	case <-wake:
	case <-time.After(3 * time.Second):
		t.Fatal("replica missed committed change")
	}
	page, e := replica.Messages(ctx, ta, ticket, 0)
	if e != nil || len(page.Messages) != 1 {
		t.Fatal("replica cannot recover durable row", e)
	}
	select {
	case <-unrelated:
		t.Fatal("isolated database received production signal")
	case <-time.After(150 * time.Millisecond):
	}
	// Typing events from another schema are not forwarded as ticket identifiers.
	for len(wake) > 0 {
		<-wake
	}
	_, e = s.Pool.Exec(ctx, `SELECT pg_notify('support_typing',json_build_object('ticket',$1::uuid,'user',$2::uuid,'scope','another_demo_schema')::text)`, ticket, ta)
	if e != nil {
		t.Fatal(e)
	}
	select {
	case signal := <-wake:
		if signal.Ticket != uuid.Nil {
			t.Fatal("cross-scope typing leaked")
		}
	case <-time.After(150 * time.Millisecond):
	}
}
func TestSupportBackupRestoreDisposableDatabase(t *testing.T) {
	container := os.Getenv("SUPPORT_BACKUP_CONTAINER")
	if container == "" {
		t.Skip("set SUPPORT_BACKUP_CONTAINER to isolated test postgres container")
	}
	if container != "ta-support-test" {
		t.Fatal("backup drill only accepts the dedicated test container")
	}
	s, ctx, user := setup(t)
	ta, admin := user("ta"), user("admin")
	id := ticketFor(t, s, ctx, ta)
	_, e := s.Send(ctx, ta, id, SendInput{ClientID: uuid.New(), Body: "synthetic restore proof"})
	if e != nil {
		t.Fatal(e)
	}
	c, e := s.Case(ctx, admin, id)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SaveCase(ctx, admin, id, CaseInput{Revision: c.Revision, Category: "technical", Priority: "high", Cause: "synthetic cause", Resolution: "synthetic solution"}); e != nil {
		t.Fatal(e)
	}
	target := testutil.NewPool(t)
	sourceName, targetName := s.Pool.Config().ConnConfig.Database, target.Config().ConnConfig.Database
	if !strings.HasPrefix(sourceName, "ta_payment_test_") || !strings.HasPrefix(targetName, "ta_payment_test_") {
		t.Fatal("refusing non-test database")
	}
	work, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	dump, e := exec.CommandContext(work, "docker", "exec", container, "pg_dump", "-U", "ta_support_test", "-d", sourceName, "--format=custom", "--no-owner", "--no-privileges").Output()
	if e != nil {
		t.Fatal(e)
	}
	file := filepath.Join(t.TempDir(), "synthetic.dump")
	if e = os.WriteFile(file, dump, 0600); e != nil {
		t.Fatal(e)
	}
	restore := exec.CommandContext(work, "docker", "exec", "-i", container, "pg_restore", "-U", "ta_support_test", "-d", targetName, "--clean", "--if-exists", "--no-owner", "--no-privileges", "--exit-on-error")
	restore.Stdin = bytes.NewReader(dump)
	if output, e := restore.CombinedOutput(); e != nil {
		t.Fatalf("restore: %v %s", e, output)
	}
	restored := New(target)
	p, e := restored.Messages(ctx, ta, id, 0)
	if e != nil || len(p.Messages) != 1 || p.Messages[0].Body != "synthetic restore proof" {
		t.Fatal("restored chat differs", e)
	}
	after, e := restored.Case(ctx, admin, id)
	if e != nil || after.Cause != "synthetic cause" || after.Priority != "high" {
		t.Fatal("restored case details differ", e)
	}
	var drafts int
	if e = target.QueryRow(ctx, `SELECT count(*) FROM support_articles WHERE published IS NULL`).Scan(&drafts); e != nil || drafts < 10 {
		t.Fatal("starter drafts not restored", e)
	}
}
