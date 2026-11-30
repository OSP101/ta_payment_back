package support

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"sync"
	"ta-payment-back/internal/testutil"
	"testing"
)

func setup(t *testing.T) (*Service, context.Context, func(string) uuid.UUID) {
	t.Helper()
	pool := testutil.NewPool(t)
	ctx := context.Background()
	s := New(pool)
	user := func(role string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, e := pool.Exec(ctx, `INSERT INTO users(id,email,first_name,last_name) VALUES($1,$2,'Support','Test')`, id, id.String()+"@example.test")
		if e != nil {
			t.Fatal(e)
		}
		_, e = pool.Exec(ctx, `INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, role)
		if e != nil {
			t.Fatal(e)
		}
		return id
	}
	return s, ctx, user
}
func ticketFor(t *testing.T, s *Service, ctx context.Context, user uuid.UUID) uuid.UUID {
	t.Helper()
	id, e := s.Create(ctx, user, uuid.New(), "ส่งบันทึกเวลาไม่ได้", "/ta")
	if e != nil {
		t.Fatal(e)
	}
	return id
}
func TestSupportPermissionsAndInternalIsolation(t *testing.T) {
	s, ctx, user := setup(t)
	ta, other, staff, admin := user("ta"), user("lecturer"), user("staff"), user("admin")
	ticket := ticketFor(t, s, ctx, ta)
	for _, u := range []uuid.UUID{other, staff} {
		if _, e := s.Messages(ctx, u, ticket, 0); !errors.Is(e, ErrForbidden) {
			t.Fatalf("uninvited reader: %v", e)
		}
	}
	if e := s.SetAgent(ctx, staff, staff, true); !errors.Is(e, ErrForbidden) {
		t.Fatal("staff self granted access")
	}
	if e := s.SetAgent(ctx, admin, staff, true); e != nil {
		t.Fatal(e)
	}
	_, e := s.Send(ctx, ta, ticket, SendInput{ClientID: uuid.New(), Body: "private", Internal: true})
	if !errors.Is(e, ErrForbidden) {
		t.Fatal("requester wrote internal note")
	}
	before, e := s.Version(ctx, ta)
	if e != nil {
		t.Fatal(e)
	}
	msg, e := s.Send(ctx, staff, ticket, SendInput{ClientID: uuid.New(), Body: "staff secret", Internal: true})
	if e != nil {
		t.Fatal(e)
	}
	after, e := s.Version(ctx, ta)
	if e != nil {
		t.Fatal(e)
	}
	if before != after {
		t.Fatal("internal note changed requester realtime version")
	}
	page, e := s.Messages(ctx, ta, ticket, 0)
	if e != nil || len(page.Messages) != 0 {
		t.Fatal("internal note leaked", e)
	}
	list, e := s.List(ctx, ta, false)
	if e != nil || list[0].Unread != 0 || list[0].Preview != "" {
		t.Fatal("internal note leaked to inbox", e)
	}
	if e = s.Read(ctx, staff, ticket, msg.Seq); e != nil {
		t.Fatal(e)
	}
	after, e = s.Version(ctx, ta)
	if e != nil {
		t.Fatal(e)
	}
	if before != after {
		t.Fatal("internal read changed requester realtime version")
	}
	if e = s.SetAgent(ctx, admin, staff, false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Messages(ctx, staff, ticket, 0); !errors.Is(e, ErrForbidden) {
		t.Fatal("revoked agent retained access")
	}
}
func TestSupportConcurrentRetriesAndClaim(t *testing.T) {
	s, ctx, user := setup(t)
	ta, a, b := user("ta"), user("admin"), user("admin")
	ticket := ticketFor(t, s, ctx, ta)
	client := uuid.New()
	var wg sync.WaitGroup
	ids := make(chan uuid.UUID, 12)
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, e := s.Send(ctx, ta, ticket, SendInput{ClientID: client, Body: "same message"})
			ids <- m.ID
			errs <- e
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	var first uuid.UUID
	for id := range ids {
		if first == uuid.Nil {
			first = id
		}
		if first != id {
			t.Fatal("duplicate canonical message")
		}
	}
	page, e := s.Messages(ctx, ta, ticket, 0)
	if e != nil || len(page.Messages) != 1 {
		t.Fatal("retry duplicated row", e)
	}
	if _, e = s.Send(ctx, ta, ticket, SendInput{ClientID: client, Body: "different"}); !errors.Is(e, ErrConflict) {
		t.Fatal("accepted conflicting retry")
	}
	successes := make(chan bool, 2)
	for _, u := range []uuid.UUID{a, b} {
		wg.Add(1)
		go func(u uuid.UUID) { defer wg.Done(); successes <- s.Update(ctx, u, ticket, "", true) == nil }(u)
	}
	wg.Wait()
	close(successes)
	n := 0
	for ok := range successes {
		if ok {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("claim successes=%d", n)
	}
}
func TestSupportHistoryReadAndAttachmentAuthorization(t *testing.T) {
	s, ctx, user := setup(t)
	ta, other, admin := user("ta"), user("ta"), user("admin")
	ticket := ticketFor(t, s, ctx, ta)
	attachment := Attachment{ID: uuid.New(), Filename: "proof.png", MIME: "image/png", Size: 10, Key: "private/key"}
	if e := s.SaveAttachment(ctx, ta, ticket, attachment); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Attachment(ctx, admin, attachment.ID); !errors.Is(e, ErrForbidden) {
		t.Fatal("pending attachment exposed to others")
	}
	in := SendInput{ClientID: uuid.New(), Body: "proof", Attachments: []uuid.UUID{attachment.ID}}
	if _, e := s.Send(ctx, ta, ticket, in); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Send(ctx, ta, ticket, in); e != nil {
		t.Fatal("attachment retry failed", e)
	}
	if _, e := s.Attachment(ctx, other, attachment.ID); !errors.Is(e, ErrForbidden) {
		t.Fatal("attachment crossed ticket boundary")
	}
	if _, e := s.Attachment(ctx, admin, attachment.ID); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 34; i++ {
		if _, e := s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "reply"}); e != nil {
			t.Fatal(e)
		}
	}
	page, e := s.Messages(ctx, ta, ticket, 0)
	if e != nil || len(page.Messages) != 30 || !page.HasMore {
		t.Fatal("newest page", e)
	}
	old, e := s.Messages(ctx, ta, ticket, page.Messages[0].Seq)
	if e != nil || len(old.Messages) != 5 || old.HasMore || len(old.Messages[0].Attachments) != 1 {
		t.Fatal("older page", e)
	}
	if e = s.Read(ctx, ta, ticket, 99999); e != nil {
		t.Fatal(e)
	}
	list, e := s.List(ctx, ta, false)
	if e != nil || list[0].Unread != 34 {
		t.Fatal("future read cleared unread", e)
	}
	if e = s.Read(ctx, ta, ticket, page.Messages[len(page.Messages)-1].Seq); e != nil {
		t.Fatal(e)
	}
	if e = s.Read(ctx, ta, ticket, 2); e != nil {
		t.Fatal(e)
	}
	list, e = s.List(ctx, ta, false)
	if e != nil || list[0].Unread != 0 {
		t.Fatal("read pointer regressed", e)
	}
}
func TestSupportContextAndCreateRetry(t *testing.T) {
	s, ctx, user := setup(t)
	ta := user("ta")
	id := uuid.New()
	a, e := s.Create(ctx, ta, id, "test", "/ta")
	if e != nil {
		t.Fatal(e)
	}
	b, e := s.Create(ctx, ta, id, "test", "/ta")
	if e != nil || a != b {
		t.Fatal("duplicate ticket", e)
	}
	for _, p := range []string{"//example.test", "https://example.test", "/p/secret?token=123", "/ta\\evil", "/ta\nfoo"} {
		if _, e = s.Create(ctx, ta, uuid.New(), "test", p); !errors.Is(e, ErrInvalid) {
			t.Fatalf("unsafe path accepted %q", p)
		}
	}
}

func TestSupportFollowUpReopensClosedTicket(t *testing.T) {
	s, ctx, user := setup(t)
	ta := user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	if e := s.Update(ctx, ta, ticket, "closed", false); e != nil {
		t.Fatal(e)
	}
	in := SendInput{ClientID: uuid.New(), Body: "ยังพบปัญหา"}
	if _, e := s.Send(ctx, ta, ticket, in); e != nil {
		t.Fatal(e)
	}
	list, e := s.List(ctx, ta, false)
	if e != nil || list[0].Status != "working" {
		t.Fatal("follow-up did not reopen request", e)
	}
	if e := s.Update(ctx, ta, ticket, "closed", false); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Send(ctx, ta, ticket, in); e != nil {
		t.Fatal(e)
	}
	list, e = s.List(ctx, ta, false)
	if e != nil || list[0].Status != "closed" {
		t.Fatal("retry reopened an already handled message", e)
	}
}
