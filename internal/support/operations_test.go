package support

import (
	"errors"
	"github.com/google/uuid"
	"testing"
)

func TestCaseOperationsAuthorizationRevisionAndPrivacy(t *testing.T) {
	s, ctx, user := setup(t)
	ta, other, admin, staff := user("ta"), user("ta"), user("admin"), user("staff")
	id := ticketFor(t, s, ctx, ta)
	if _, e := s.Case(ctx, other, id); !errors.Is(e, ErrForbidden) {
		t.Fatal("other requester accessed case", e)
	}
	c, e := s.Case(ctx, admin, id)
	if e != nil {
		t.Fatal(e)
	}
	in := CaseInput{Revision: c.Revision, Category: "worklog", Priority: "urgent", AssigneeID: &staff, Cause: "private cause", Resolution: "public solution"}
	if e = s.SaveCase(ctx, admin, id, in); !errors.Is(e, ErrInvalid) {
		t.Fatal("ineligible assignee", e)
	}
	if e = s.SetAgent(ctx, admin, staff, true); e != nil {
		t.Fatal(e)
	}
	if e = s.SaveCase(ctx, ta, id, in); !errors.Is(e, ErrForbidden) {
		t.Fatal("requester wrote details", e)
	}
	if e = s.SaveCase(ctx, admin, id, in); e != nil {
		t.Fatal(e)
	}
	if e = s.SaveCase(ctx, staff, id, in); !errors.Is(e, ErrConflict) {
		t.Fatal("stale overwrite", e)
	}
	public, e := s.Case(ctx, ta, id)
	if e != nil || public.Cause != "" || public.Resolution != "public solution" || public.Priority != "urgent" {
		t.Fatalf("case visibility %#v %v", public, e)
	}
	if e = s.Feedback(ctx, ta, id, 5, "thanks"); !errors.Is(e, ErrConflict) {
		t.Fatal("feedback before resolution", e)
	}
	if e = s.Update(ctx, admin, id, "resolved", false); e != nil {
		t.Fatal(e)
	}
	if e = s.Feedback(ctx, admin, id, 5, ""); !errors.Is(e, ErrConflict) {
		t.Fatal("agent rated another user's case", e)
	}
	if e = s.Feedback(ctx, ta, id, 5, "thanks"); e != nil {
		t.Fatal(e)
	}
	article, e := s.DraftFromCase(ctx, admin, id)
	if e != nil {
		t.Fatal(e)
	}
	again, e := s.DraftFromCase(ctx, staff, id)
	if e != nil || article != again {
		t.Fatal("FAQ retry duplicated", e)
	}
	a, e := s.Article(ctx, admin, article, true)
	if e != nil || a.Content.Audience != "desk" || a.PublishedAt != nil || a.Content.Summary != "" {
		t.Fatal("FAQ exposed case material", e)
	}
	report, e := s.Report(ctx, admin, 30)
	if e != nil || report.Total != 1 || report.Rated != 1 || report.AverageRating != 5 || report.MedianCloseSeconds == nil {
		t.Fatalf("report %#v %v", report, e)
	}
	if _, e = s.Report(ctx, ta, 30); !errors.Is(e, ErrForbidden) {
		t.Fatal("requester read reports", e)
	}
	if e = s.SetAgent(ctx, admin, staff, false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Case(ctx, staff, id); !errors.Is(e, ErrForbidden) {
		t.Fatal("revocation", e)
	}
}
func TestCasePaginationFiltersAndDirectOldLink(t *testing.T) {
	s, ctx, user := setup(t)
	ta, other, admin := user("ta"), user("ta"), user("admin")
	_, e := s.Pool.Exec(ctx, `INSERT INTO support_tickets(id,requester_id,client_id,title,category) SELECT gen_random_uuid(),$1,gen_random_uuid(),'page '||g,CASE WHEN g%2=0 THEN 'worklog' ELSE 'general' END FROM generate_series(1,121) g`, ta)
	if e != nil {
		t.Fatal(e)
	}
	cursor := ""
	seen := map[uuid.UUID]bool{}
	var old uuid.UUID
	for i := 0; i < 3; i++ {
		p, e := s.TicketPage(ctx, ta, TicketQuery{Cursor: cursor})
		if e != nil {
			t.Fatal(e)
		}
		for _, v := range p.Tickets {
			if seen[v.ID] {
				t.Fatal("duplicate cursor")
			}
			seen[v.ID] = true
			old = v.ID
		}
		cursor = p.Next
	}
	if len(seen) != 121 || cursor != "" {
		t.Fatal("pagination lost tickets", len(seen))
	}
	if c, e := s.Case(ctx, ta, old); e != nil || c.Ticket.ID != old {
		t.Fatal("old direct link", e)
	}
	p, e := s.TicketPage(ctx, admin, TicketQuery{Desk: true, Category: "worklog", Owner: "unassigned"})
	if e != nil || len(p.Tickets) != 50 || p.Next == "" {
		t.Fatal("filters", e)
	}
	p, e = s.TicketPage(ctx, other, TicketQuery{})
	if e != nil || len(p.Tickets) != 0 {
		t.Fatal("list isolation", e)
	}
	for _, q := range []TicketQuery{{Cursor: "broken"}, {Status: "wrong"}, {Priority: "wrong"}, {Owner: "wrong"}} {
		if _, e = s.TicketPage(ctx, admin, q); !errors.Is(e, ErrInvalid) {
			t.Fatal("invalid filter", e)
		}
	}
}
func TestIncidentsRequireAdminAndRevision(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin := user("ta"), user("admin")
	in := Incident{Title: "Testing", Body: "Public status", Status: "investigating"}
	if _, e := s.SaveIncident(ctx, ta, in); !errors.Is(e, ErrForbidden) {
		t.Fatal(e)
	}
	id, e := s.SaveIncident(ctx, admin, in)
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.Incidents(ctx, ta)
	if e != nil || len(p) != 1 {
		t.Fatal(e)
	}
	in.ID = id
	in.Revision = 1
	in.Status = "resolved"
	if _, e = s.SaveIncident(ctx, admin, in); e != nil {
		t.Fatal(e)
	}
	if _, e = s.SaveIncident(ctx, admin, in); !errors.Is(e, ErrConflict) {
		t.Fatal("stale incident", e)
	}
}

func TestCaseTransferConcurrentRevocation(t *testing.T) {
	s, ctx, user := setup(t)
	ta, admin, staff := user("ta"), user("admin"), user("staff")
	id := ticketFor(t, s, ctx, ta)
	for n := 0; n < 8; n++ {
		if e := s.SetAgent(ctx, admin, staff, true); e != nil {
			t.Fatal(e)
		}
		c, e := s.Case(ctx, admin, id)
		if e != nil {
			t.Fatal(e)
		}
		done := make(chan error, 2)
		go func() {
			done <- s.SaveCase(ctx, admin, id, CaseInput{Revision: c.Revision, Category: "general", Priority: "normal", AssigneeID: &staff})
		}()
		go func() { done <- s.SetAgent(ctx, admin, staff, false) }()
		for i := 0; i < 2; i++ {
			e := <-done
			if e != nil && !errors.Is(e, ErrInvalid) && !errors.Is(e, ErrConflict) {
				t.Fatal(e)
			}
		}
		after, e := s.Case(ctx, admin, id)
		if e != nil || after.Ticket.AssigneeID != nil {
			t.Fatal("revoked agent remained assigned", e)
		}
	}
}
