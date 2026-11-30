package support

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

func articleFixture(title, audience string) ArticleContent {
	return ArticleContent{Title: title, Summary: "ตรวจรายการในหน้าระบบก่อนส่งอีกครั้ง", Category: "บันทึกเวลา", Audience: audience, Steps: []AdviceStep{{Title: "เปิดรายการ", Body: "ตรวจวัน เวลา และข้อความแจ้งเตือนในรายการ", Path: "/ta"}}, GuidePath: "/docs/ta", Owner: "ทีมทดสอบ", ReviewOn: "2027-12-31", Verification: "ตรวจสถานะล่าสุด", Escalation: "ส่งหมายเลขอ้างอิงให้เจ้าหน้าที่"}
}
func TestSupportKnowledgeDraftReviewAndPermissions(t *testing.T) {
	s, ctx, user := setup(t)
	admin, agent, ta, staff := user("admin"), user("staff"), user("ta"), user("staff")
	if e := s.SetAgent(ctx, admin, agent, true); e != nil {
		t.Fatal(e)
	}
	content := articleFixture("วิธีตรวจบันทึกเวลา", "public")
	for _, u := range []uuid.UUID{ta, staff} {
		if _, e := s.SaveArticle(ctx, u, uuid.Nil, 0, content); !errors.Is(e, ErrForbidden) {
			t.Fatal("uninvited editor", e)
		}
	}
	a, e := s.SaveArticle(ctx, agent, uuid.Nil, 0, content)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Article(ctx, ta, a.ID, false); !errors.Is(e, ErrForbidden) {
		t.Fatal("unpublished draft exposed", e)
	}
	if _, e = s.ArticleState(ctx, agent, a.ID, a.Revision, "publish"); !errors.Is(e, ErrForbidden) {
		t.Fatal("agent bypassed review", e)
	}
	a, e = s.ArticleState(ctx, admin, a.ID, a.Revision, "publish")
	if e != nil {
		t.Fatal(e)
	}
	publishedRevision := *a.PublishedRevision
	content.Title = "PRIVATE_UNREVIEWED_TITLE"
	a, e = s.SaveArticle(ctx, agent, a.ID, a.Revision, content)
	if e != nil {
		t.Fatal(e)
	}
	public, e := s.Article(ctx, ta, a.ID, false)
	if e != nil || public.Content.Title == content.Title || public.HasDraft || public.Revision != publishedRevision {
		t.Fatal("draft overwrote approved content", public, e)
	}
	page, e := s.Articles(ctx, ta, ArticleQuery{Search: "PRIVATE_UNREVIEWED_TITLE"})
	if e != nil || len(page.Articles) != 0 {
		t.Fatal("draft search leak", e)
	}
	if _, e = s.SaveArticle(ctx, agent, a.ID, a.Revision-1, content); !errors.Is(e, ErrConflict) {
		t.Fatal("stale editor overwrote newer draft", e)
	}
	a, e = s.ArticleState(ctx, admin, a.ID, a.Revision, "publish")
	if e != nil {
		t.Fatal(e)
	}
	public, e = s.Article(ctx, ta, a.ID, false)
	if e != nil || public.Content.Title != content.Title {
		t.Fatal("published revision unavailable", e)
	}
	a, e = s.ArticleState(ctx, admin, a.ID, a.Revision, "archive")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Article(ctx, ta, a.ID, false); !errors.Is(e, ErrForbidden) {
		t.Fatal("archive exposed", e)
	}
	a, e = s.ArticleState(ctx, admin, a.ID, a.Revision, "restore")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Article(ctx, ta, a.ID, false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Articles(ctx, ta, ArticleQuery{Manage: true}); !errors.Is(e, ErrForbidden) {
		t.Fatal("management leaked", e)
	}
}
func TestSupportAdviceSnapshotAndPrivateIsolation(t *testing.T) {
	s, ctx, user := setup(t)
	admin, ta := user("admin"), user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	publish := func(audience string) Article {
		t.Helper()
		a, e := s.SaveArticle(ctx, admin, uuid.Nil, 0, articleFixture("วิธีตรวจรายการ", audience))
		if e != nil {
			t.Fatal(e)
		}
		a, e = s.ArticleState(ctx, admin, a.ID, a.Revision, "publish")
		if e != nil {
			t.Fatal(e)
		}
		return a
	}
	pub, private := publish("public"), publish("desk")
	if _, e := s.Article(ctx, ta, private.ID, false); !errors.Is(e, ErrForbidden) {
		t.Fatal("private detail leak", e)
	}
	if _, e := s.Articles(ctx, ta, ArticleQuery{Audience: "desk"}); !errors.Is(e, ErrForbidden) {
		t.Fatal("private search leak", e)
	}
	in := SendInput{ClientID: uuid.New(), Body: "คำแนะนำ", ArticleID: &private.ID, ArticleVersion: *private.PublishedRevision}
	if _, e := s.Send(ctx, admin, ticket, in); !errors.Is(e, ErrForbidden) {
		t.Fatal("private advice in public message", e)
	}
	in.Internal = true
	if _, e := s.Send(ctx, admin, ticket, in); e != nil {
		t.Fatal(e)
	}
	page, e := s.Messages(ctx, ta, ticket, 0)
	if e != nil || len(page.Messages) != 0 {
		t.Fatal("internal card leaked", e)
	}
	in = SendInput{ClientID: uuid.New(), Body: "ลองตรวจรายการ", ArticleID: &pub.ID, ArticleVersion: *pub.PublishedRevision}
	if _, e = s.Send(ctx, ta, ticket, in); !errors.Is(e, ErrForbidden) {
		t.Fatal("requester forged staff advice", e)
	}
	m, e := s.Send(ctx, admin, ticket, in)
	if e != nil || m.Advice == nil || m.Advice.Title != pub.Content.Title {
		t.Fatal("canonical card missing", m, e)
	}
	search, e := s.LoadMessages(ctx, ta, ticket, MessageQuery{Search: pub.Content.Title})
	if e != nil || len(search.Messages) != 1 || search.Messages[0].ID != m.ID {
		t.Fatal("advice not searchable in chat", e)
	}
	content := pub.Content
	content.Steps[0].Body = "ฉบับที่เปลี่ยนแปลงแล้ว"
	updated, e := s.SaveArticle(ctx, admin, pub.ID, pub.Revision, content)
	if e != nil {
		t.Fatal(e)
	}
	updated, e = s.ArticleState(ctx, admin, pub.ID, updated.Revision, "publish")
	if e != nil {
		t.Fatal(e)
	}
	retried, e := s.Send(ctx, admin, ticket, in)
	if e != nil || retried.ID != m.ID || retried.Advice.Steps[0].Body == content.Steps[0].Body {
		t.Fatal("historical card changed on retry", e)
	}
	in.ClientID = uuid.New()
	if _, e = s.Send(ctx, admin, ticket, in); !errors.Is(e, ErrConflict) {
		t.Fatal("stale selected version sent", e)
	}
	withdrawn, e := s.Mutate(ctx, admin, ticket, m.ID, "withdraw", "", "", m.Revision)
	if e != nil || withdrawn.Advice != nil {
		t.Fatal("withdraw retained advice content", e)
	}
}
func TestSupportKnowledgeSearchPaginationAndValidation(t *testing.T) {
	s, ctx, user := setup(t)
	ta := user("ta")
	for i := 0; i < 33; i++ {
		c := articleFixture(fmt.Sprintf("วิธีค้นหา %02d", i), "public")
		if _, e := s.Pool.Exec(ctx, `INSERT INTO support_articles(id,draft,published,revision,published_revision,published_at) VALUES($1,$2,$2,2,2,now())`, uuid.New(), c); e != nil {
			t.Fatal(e)
		}
	}
	first, e := s.Articles(ctx, ta, ArticleQuery{Search: "วิธีค้นหา"})
	if e != nil || len(first.Articles) != 30 || first.Next == "" {
		t.Fatal("first page", e)
	}
	next, e := s.Articles(ctx, ta, ArticleQuery{Search: "วิธีค้นหา", Cursor: first.Next})
	if e != nil || len(next.Articles) != 3 || next.Next != "" {
		t.Fatal("next page", e)
	}
	seen := map[uuid.UUID]bool{}
	for _, a := range append(first.Articles, next.Articles...) {
		if seen[a.ID] {
			t.Fatal("duplicate across page boundary")
		}
		seen[a.ID] = true
	}
	literal, e := s.Articles(ctx, ta, ArticleQuery{Search: "%"})
	if e != nil || len(literal.Articles) != 0 {
		t.Fatal("search treated wildcard as SQL", e)
	}
	if _, e = s.Articles(ctx, ta, ArticleQuery{Cursor: "invalid"}); !errors.Is(e, ErrInvalid) {
		t.Fatal("invalid cursor accepted", e)
	}
	for _, path := range []string{"https://example.test", "//example.test", "/ta?token=secret", "/ta\\evil", "/%2f%2fevil"} {
		c := articleFixture("unsafe", "public")
		c.Steps[0].Path = path
		if _, e = normalizeArticle(c, true); !errors.Is(e, ErrInvalid) {
			t.Fatalf("unsafe action path %q: %v", path, e)
		}
	}
	c := articleFixture("review incomplete", "public")
	c.Owner = ""
	if _, e = normalizeArticle(c, true); !errors.Is(e, ErrInvalid) {
		t.Fatal("published without owner", e)
	}
	if _, e = normalizeArticle(c, false); e != nil {
		t.Fatal("partial draft rejected", e)
	}
}
func TestSupportAdviceErasureAndLegacySendHash(t *testing.T) {
	s, ctx, user := setup(t)
	admin, ta := user("admin"), user("ta")
	ticket := ticketFor(t, s, ctx, ta)
	in := SendInput{ClientID: uuid.New(), Body: "legacy retry"}
	m, e := s.Send(ctx, ta, ticket, in)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(struct {
		Body        string
		Internal    bool
		Reply       *uuid.UUID
		Attachments []uuid.UUID
	}{in.Body, false, nil, []uuid.UUID{}})
	hash := sha256.Sum256(raw)
	if _, e = s.Pool.Exec(ctx, `UPDATE support_messages SET request_hash=$2 WHERE id=$1`, m.ID, hash[:]); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Send(ctx, ta, ticket, in); e != nil {
		t.Fatal("legacy retry hash changed", e)
	}
	a, e := s.SaveArticle(ctx, admin, uuid.Nil, 0, articleFixture("erase card", "public"))
	if e != nil {
		t.Fatal(e)
	}
	a, e = s.ArticleState(ctx, admin, a.ID, a.Revision, "publish")
	if e != nil {
		t.Fatal(e)
	}
	m, e = s.Send(ctx, admin, ticket, SendInput{ClientID: uuid.New(), Body: "card", ArticleID: &a.ID, ArticleVersion: *a.PublishedRevision})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.EraseUser(ctx, ta, nil); e != nil {
		t.Fatal(e)
	}
	result, e := s.Message(ctx, admin, ticket, m.ID)
	if e != nil || result.Advice != nil || result.DeletedAt == nil {
		t.Fatal("erasure retained card", e)
	}
}
