package support

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/google/uuid"
	"ta-payment-back/internal/storage"
)

func syntheticPDF(extra string) []byte {
	objects := []string{"<< /Type /Catalog /Pages 2 0 R " + extra + " >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << >> /Contents 4 0 R >>", "<< /Length 0 >>\nstream\n\nendstream"}
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	offsets := []int{0}
	for i, obj := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 5\n0000000000 65535 f \n")
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return b.Bytes()
}
func TestValidateSupportFiles(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 10, 10))); err != nil {
		t.Fatal(err)
	}
	imageBytes := b.Bytes()
	payload := append(append([]byte{}, imageBytes...), []byte("untrusted trailing data")...)
	_, mime, clean, err := ValidateFile("ภาพ.png", payload)
	if err != nil || mime != "image/png" || bytes.Contains(clean, []byte("untrusted")) {
		t.Fatalf("canonical image: %s %v", mime, err)
	}
	if _, _, _, err = ValidateFile("document.pdf", syntheticPDF("")); err != nil {
		t.Fatalf("ordinary PDF rejected: %v", err)
	}
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"../x.png", imageBytes}, {"x.js.png", imageBytes}, {"x\u202E.png", imageBytes}, {"x.pdf", imageBytes}, {"x.svg", []byte("<svg/>")}, {"x.pdf", []byte("%PDF-broken\n%%EOF")},
		{"action.pdf", syntheticPDF("/OpenAction << /S /JavaScript /JS (SYNTHETIC_SENTINEL) >>")}, {"extra.pdf", append(syntheticPDF(""), []byte("extra")...)}, {"big.png", make([]byte, MaxFileBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, e := ValidateFile(tc.name, tc.body); !errors.Is(e, ErrFile) {
				t.Fatalf("unsafe input accepted: %v", e)
			}
		})
	}
}
func TestSupportReplyEditReactionWithdrawAndSync(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin, other := user("ta"), user("admin"), user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	original := SendInput{ClientID: uuid.New(), Body: "first"}
	m, e := s.Send(ctx, ta, ticket, original)
	if e != nil {
		t.Fatal(e)
	}
	page, e := s.Messages(ctx, ta, ticket, 0)
	if e != nil {
		t.Fatal(e)
	}
	cursor := page.SyncCursor
	reply, e := s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "answer", ReplyToID: &m.ID})
	if e != nil || reply.Reply == nil || reply.Reply.Body != "first" {
		t.Fatalf("reply: %+v %v", reply, e)
	}
	edited, e := s.Mutate(ctx, ta, ticket, m.ID, "edit", "corrected", "", m.Revision)
	if e != nil || edited.Revision != m.Revision+1 {
		t.Fatal("edit", e)
	}
	if _, e = s.Mutate(ctx, admin, ticket, m.ID, "edit", "oops", "", edited.Revision); !errors.Is(e, ErrForbidden) {
		t.Fatal("other author edit", e)
	}
	if _, e = s.Mutate(ctx, ta, ticket, m.ID, "edit", "stale", "", m.Revision); !errors.Is(e, ErrConflict) {
		t.Fatal("stale edit", e)
	}
	retried, e := s.Send(ctx, ta, ticket, original)
	if e != nil || retried.Body != "corrected" {
		t.Fatal("retry after edit", e)
	}
	reacted, e := s.Mutate(ctx, admin, ticket, m.ID, "react", "", "👍", 0)
	if e != nil || len(reacted.Reactions) != 1 || !reacted.Reactions[0].Mine {
		t.Fatal("reaction", e)
	}
	if _, e = s.Mutate(ctx, other, ticket, m.ID, "react", "", "👍", 0); !errors.Is(e, ErrForbidden) {
		t.Fatal("outsider reaction", e)
	}
	synced, e := s.LoadMessages(ctx, ta, ticket, MessageQuery{Since: &cursor})
	if e != nil || len(synced.Messages) != 2 {
		t.Fatal("sync changes", e)
	}
	note, e := s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "secret", Internal: true})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "leak", ReplyToID: &note.ID}); !errors.Is(e, ErrForbidden) {
		t.Fatal("internal quote escaped", e)
	}
	hidden, e := s.LoadMessages(ctx, ta, ticket, MessageQuery{Search: "secret"})
	if e != nil || len(hidden.Messages) != 0 {
		t.Fatal("internal search leak", e)
	}
	withdrawn, e := s.Mutate(ctx, ta, ticket, m.ID, "withdraw", "", "", edited.Revision)
	if e != nil || withdrawn.DeletedAt == nil || len(withdrawn.Reactions) > 0 {
		t.Fatal("withdraw", e)
	}
	retried, e = s.Send(ctx, ta, ticket, original)
	if e != nil || retried.DeletedAt == nil {
		t.Fatal("retry resurrected withdrawn message", e)
	}
	quote, e := s.Message(ctx, ta, ticket, reply.ID)
	if e != nil || quote.Reply == nil || !quote.Reply.Deleted || strings.Contains(quote.Reply.Body, "corrected") {
		t.Fatal("withdrawn quote retained body", e)
	}
}
func TestSupportAttachmentCleanupAndErasure(t *testing.T) {
	s, ctx, user := setup(t)
	ta := user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	key, size, e := store.Save("support", "proof.png", strings.NewReader("synthetic"))
	if e != nil {
		t.Fatal(e)
	}
	a := Attachment{ID: uuid.New(), Filename: "proof.png", MIME: "image/png", Size: size, Key: key}
	if e = s.SaveAttachment(ctx, ta, ticket, a); e != nil {
		t.Fatal(e)
	}
	if e = s.DiscardAttachment(ctx, ta, a.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Attachment(ctx, ta, a.ID); !errors.Is(e, ErrForbidden) {
		t.Fatal("discard still downloadable", e)
	}
	if e = s.SweepFiles(ctx, store); e != nil {
		t.Fatal(e)
	}
	if f, e := store.Open(key); e == nil {
		f.Close()
		t.Fatal("discard remains on disk")
	}
	m, e := s.Send(ctx, ta, ticket, SendInput{ClientID: uuid.New(), Body: "erase me"})
	if e != nil {
		t.Fatal(e)
	}
	cursor := m.ChangeSeq
	if e = s.EraseUser(ctx, ta, store); e != nil {
		t.Fatal(e)
	}
	page, e := s.LoadMessages(ctx, ta, ticket, MessageQuery{Since: &cursor})
	if e != nil || len(page.Messages) != 1 || page.Messages[0].DeletedAt == nil {
		t.Fatal("erasure did not sync", e)
	}
}

func TestSupportSyncDrainsReconnectGap(t *testing.T) {
	s, ctx, user := setup(t)
	ta := user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	first, e := s.Send(ctx, ta, ticket, SendInput{ClientID: uuid.New(), Body: "before disconnect"})
	if e != nil {
		t.Fatal(e)
	}
	cursor := first.ChangeSeq
	for i := 0; i < 105; i++ {
		if _, e = s.Send(ctx, ta, ticket, SendInput{ClientID: uuid.New(), Body: fmt.Sprintf("gap %d", i)}); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = s.Mutate(ctx, ta, ticket, first.ID, "edit", "old message changed while offline", "", first.Revision); e != nil {
		t.Fatal(e)
	}
	seen := map[uuid.UUID]bool{}
	pages := 0
	for {
		page, e := s.LoadMessages(ctx, ta, ticket, MessageQuery{Since: &cursor})
		if e != nil {
			t.Fatal(e)
		}
		pages++
		for _, m := range page.Messages {
			if seen[m.ID] {
				t.Fatal("duplicate sync row")
			}
			seen[m.ID] = true
		}
		if page.SyncCursor <= cursor {
			t.Fatal("cursor did not advance")
		}
		cursor = page.SyncCursor
		if !page.HasMore {
			break
		}
		if pages > 3 {
			t.Fatal("sync did not terminate")
		}
	}
	if pages != 2 || len(seen) != 106 || !seen[first.ID] {
		t.Fatalf("gap incomplete: pages=%d rows=%d", pages, len(seen))
	}
}
func TestSupportUploadQuotaSerializesConcurrentReservations(t *testing.T) {
	s, ctx, user := setup(t)
	ta := user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	save := func() error {
		return s.SaveAttachment(ctx, ta, ticket, Attachment{ID: uuid.New(), Filename: "proof.png", MIME: "image/png", Size: 1, Key: uuid.NewString()})
	}
	for i := 0; i < 9; i++ {
		if e := save(); e != nil {
			t.Fatal(e)
		}
	}
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { errs <- save() }()
	}
	ok, quota := 0, 0
	for i := 0; i < 2; i++ {
		e := <-errs
		if e == nil {
			ok++
		} else if errors.Is(e, ErrQuota) {
			quota++
		} else {
			t.Fatal(e)
		}
	}
	if ok != 1 || quota != 1 {
		t.Fatalf("quota overbooked: %d successful %d refused", ok, quota)
	}
}

func TestSupportErasureSynchronizesReactionOnlyConversations(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin := user("ta"), user("admin")
	ticket := ticketFor(t, s, ctx, ta)
	m, e := s.Send(ctx, ta, ticket, SendInput{ClientID: uuid.New(), Body: "keep this message"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Mutate(ctx, admin, ticket, m.ID, "react", "", "👍", 0); e != nil {
		t.Fatal(e)
	}
	before, e := s.Messages(ctx, ta, ticket, 0)
	if e != nil {
		t.Fatal(e)
	}
	version, e := s.Version(ctx, ta)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.EraseUser(ctx, admin, nil); e != nil {
		t.Fatal(e)
	}
	page, e := s.LoadMessages(ctx, ta, ticket, MessageQuery{Since: &before.SyncCursor})
	if e != nil || len(page.Messages) != 1 || page.Messages[0].Body != "keep this message" || len(page.Messages[0].Reactions) != 0 {
		t.Fatal("reaction erasure did not sync", e)
	}
	after, e := s.Version(ctx, ta)
	if e != nil || version == after {
		t.Fatal("erasure did not invalidate visible state", e)
	}
}
