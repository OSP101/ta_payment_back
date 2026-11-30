package support

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func notificationSession(t *testing.T, s *Service, ctx context.Context, user uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, e := s.Pool.Exec(ctx, `INSERT INTO sessions(id,user_id,expires_at) VALUES($1,$2,now()+interval '1 hour')`, id, user); e != nil {
		t.Fatal(e)
	}
	return id
}
func dueNotifications(t *testing.T, s *Service, ctx context.Context) {
	t.Helper()
	if _, e := s.Pool.Exec(ctx, `UPDATE support_delivery SET available_at=now()-interval '1 second'`); e != nil {
		t.Fatal(e)
	}
}
func TestSupportNewCaseEmailRecipientsAndCoalescing(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin, staff, outsider := user("ta"), user("admin"), user("staff"), user("staff")
	if e := s.SetAgent(ctx, admin, staff, true); e != nil {
		t.Fatal(e)
	}
	ticket := ticketFor(t, s, ctx, ta)
	var n int
	if e := s.Pool.QueryRow(ctx, `SELECT count(*) FROM support_delivery WHERE ticket_id=$1`, ticket).Scan(&n); e != nil || n != 2 {
		t.Fatal("new case did not notify authorized desk only", n, e)
	}
	in := SendInput{ClientID: uuid.New(), Body: "PRIVATE_BODY_NOT_FOR_MAIL"}
	if _, e := s.Send(ctx, ta, ticket, in); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Send(ctx, ta, ticket, in); e != nil {
		t.Fatal(e)
	}
	var generation int
	if e := s.Pool.QueryRow(ctx, `SELECT generation FROM support_delivery WHERE user_id=$1 AND ticket_id=$2`, admin, ticket).Scan(&generation); e != nil || generation != 2 {
		t.Fatal("retry created duplicate notice", generation, e)
	}
	// First case mail is sent even when the desk browser is ready for sound.
	session := notificationSession(t, s, ctx, admin)
	if _, e := s.Attention(ctx, admin, session, uuid.New(), true); e != nil {
		t.Fatal(e)
	}
	got := map[uuid.UUID]bool{}
	send := func(_ context.Context, u uuid.UUID, title, body, link string) error {
		if strings.Contains(title+body, "PRIVATE_BODY") || !strings.HasSuffix(link, ticket.String()) {
			t.Fatal("mail exposed chat or wrong link")
		}
		got[u] = true
		return nil
	}
	dueNotifications(t, s, ctx)
	for i := 0; i < 3; i++ {
		if e := s.ProcessEmail(ctx, send); e != nil {
			t.Fatal(e)
		}
	}
	if len(got) != 2 || !got[admin] || !got[staff] || got[outsider] || got[ta] {
		t.Fatalf("wrong recipients: %+v", got)
	}
	if _, e := s.Send(ctx, staff, ticket, SendInput{ClientID: uuid.New(), Body: "internal secret", Internal: true}); e != nil {
		t.Fatal(e)
	}
	var pending bool
	if e := s.Pool.QueryRow(ctx, `SELECT bool_or(pending) FROM support_delivery WHERE ticket_id=$1`, ticket).Scan(&pending); e != nil || pending {
		t.Fatal("internal note queued mail", e)
	}
}
func TestSupportOfflineEmailPresenceReadAndRevocation(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin := user("ta"), user("admin")
	ticket := ticketFor(t, s, ctx, ta)
	if _, e := s.Pool.Exec(ctx, `UPDATE support_delivery SET pending=false,first_contact=false`); e != nil {
		t.Fatal(e)
	}
	message, e := s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "reply"})
	if e != nil {
		t.Fatal(e)
	}
	session := notificationSession(t, s, ctx, ta)
	client := uuid.New()
	page, e := s.Attention(ctx, ta, session, client, true)
	if e != nil || !page.SoundLeader || len(page.Alerts) != 1 {
		t.Fatal("online attention", page, e)
	}
	sent := 0
	send := func(context.Context, uuid.UUID, string, string, string) error { sent++; return nil }
	dueNotifications(t, s, ctx)
	if e = s.ProcessEmail(ctx, send); e != nil || sent != 0 {
		t.Fatal("emailed online recipient", e)
	}
	// Muted/blocked audio falls back to mail even with the website open.
	if _, e = s.Attention(ctx, ta, session, client, false); e != nil {
		t.Fatal(e)
	}
	dueNotifications(t, s, ctx)
	if e = s.ProcessEmail(ctx, send); e != nil || sent != 1 {
		t.Fatal("offline fallback", sent, e)
	}
	if _, e = s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "second"}); e != nil {
		t.Fatal(e)
	}
	var cooled bool
	if e = s.Pool.QueryRow(ctx, `SELECT available_at>=last_sent_at+interval '5 minutes' FROM support_delivery WHERE user_id=$1 AND ticket_id=$2`, ta, ticket).Scan(&cooled); e != nil || !cooled {
		t.Fatal("mail flood cooldown missing", e)
	}
	newest, e := s.Messages(ctx, ta, ticket, 0)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Read(ctx, ta, ticket, newest.Messages[len(newest.Messages)-1].Seq); e != nil {
		t.Fatal(e)
	}
	dueNotifications(t, s, ctx)
	if e = s.ProcessEmail(ctx, send); e != nil || sent != 1 {
		t.Fatal("emailed read messages", sent, e)
	}
	if _, e = s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "after read"}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Attention(ctx, ta, session, client, true); e != nil {
		t.Fatal(e)
	}
	// A closed tab expires, and a revoked session never suppresses delivery.
	if _, e = s.Pool.Exec(ctx, `UPDATE support_presence SET last_seen_at=now()-interval '76 seconds' WHERE user_id=$1`, ta); e != nil {
		t.Fatal(e)
	}
	dueNotifications(t, s, ctx)
	if e = s.ProcessEmail(ctx, send); e != nil || sent != 2 {
		t.Fatal("stale browser prevented mail", sent, e)
	}
	if _, e = s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "revoked"}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Attention(ctx, ta, session, client, true); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Pool.Exec(ctx, `UPDATE sessions SET revoked_at=now() WHERE id=$1`, session); e != nil {
		t.Fatal(e)
	}
	dueNotifications(t, s, ctx)
	if e = s.ProcessEmail(ctx, send); e != nil || sent != 3 {
		t.Fatal("revoked session prevented mail", sent, e)
	}
	if message.Seq != 1 {
		t.Fatal("unexpected fixture")
	}
}
func TestSupportEmailRetryLeaseAndConcurrentNewMessage(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin := user("ta"), user("admin")
	ticket := ticketFor(t, s, ctx, ta)
	dueNotifications(t, s, ctx)
	if e := s.ProcessEmail(ctx, func(context.Context, uuid.UUID, string, string, string) error {
		return errors.New("synthetic SMTP failure")
	}); e != nil {
		t.Fatal(e)
	}
	var attempts int
	var pending bool
	if e := s.Pool.QueryRow(ctx, `SELECT attempts,pending FROM support_delivery WHERE user_id=$1`, admin).Scan(&attempts, &pending); e != nil || attempts != 1 || !pending {
		t.Fatal("SMTP failure not retained", attempts, pending, e)
	}
	dueNotifications(t, s, ctx)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	var mu sync.Mutex
	count := 0
	send := func(context.Context, uuid.UUID, string, string, string) error {
		mu.Lock()
		count++
		mu.Unlock()
		close(started)
		<-release
		return nil
	}
	go func() { done <- s.ProcessEmail(ctx, send) }()
	<-started
	if e := s.ProcessEmail(ctx, func(context.Context, uuid.UUID, string, string, string) error {
		t.Error("double lease delivered")
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Send(ctx, ta, ticket, SendInput{ClientID: uuid.New(), Body: "arrived during SMTP"}); e != nil {
		t.Fatal(e)
	}
	close(release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if e := s.Pool.QueryRow(ctx, `SELECT pending FROM support_delivery WHERE user_id=$1`, admin).Scan(&pending); e != nil || !pending {
		t.Fatal("new generation lost while sending", e)
	}
	mu.Lock()
	defer mu.Unlock()
	if count != 1 {
		t.Fatal("concurrent duplicate", count)
	}
}
func TestSupportRevokedAgentAndDisabledMailAreNotDelivered(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin, staff := user("ta"), user("admin"), user("staff")
	if e := s.SetAgent(ctx, admin, staff, true); e != nil {
		t.Fatal(e)
	}
	_ = ticketFor(t, s, ctx, ta)
	if e := s.SetAgent(ctx, admin, staff, false); e != nil {
		t.Fatal(e)
	}
	dueNotifications(t, s, ctx)
	calls := 0
	for i := 0; i < 2; i++ {
		if e := s.ProcessEmail(ctx, func(_ context.Context, u uuid.UUID, _, _, _ string) error {
			if u == staff {
				t.Error("revoked agent received mail")
			}
			calls++
			return ErrEmailUnavailable
		}); e != nil {
			t.Fatal(e)
		}
	}
	var attempts int
	var pending bool
	if e := s.Pool.QueryRow(ctx, `SELECT attempts,pending FROM support_delivery WHERE user_id=$1`, admin).Scan(&attempts, &pending); e != nil || attempts != 0 || !pending || calls != 1 {
		t.Fatal("disabled mail consumed retry or marked delivered", attempts, pending, calls, e)
	}
}

func TestSupportAttentionKeepsIncomingEventAfterReadAndReleasesLeader(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin := user("ta"), user("admin")
	ticket := ticketFor(t, s, ctx, ta)
	m, e := s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "already visible"})
	if e != nil {
		t.Fatal(e)
	}
	session := notificationSession(t, s, ctx, ta)
	first := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	second := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	page, e := s.Attention(ctx, ta, session, first, true)
	if e != nil || !page.SoundLeader {
		t.Fatal("first leader", e)
	}
	page, e = s.Attention(ctx, ta, session, second, true)
	if e != nil || page.SoundLeader {
		t.Fatal("second tab also leader", e)
	}
	if e = s.Read(ctx, ta, ticket, m.Seq); e != nil {
		t.Fatal(e)
	}
	page, e = s.Attention(ctx, ta, session, second, true)
	if e != nil || len(page.Alerts) != 1 || page.Alerts[0].Unread {
		t.Fatal("read marker consumed new-message sound event", page, e)
	}
	if _, e = s.Attention(ctx, ta, session, first, false); e != nil {
		t.Fatal(e)
	}
	page, e = s.Attention(ctx, ta, session, second, true)
	if e != nil || !page.SoundLeader {
		t.Fatal("closing/muting leader did not hand over", e)
	}
}
