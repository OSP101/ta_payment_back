package support

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"ta-payment-back/internal/audit"
)

type TicketQuery struct {
	Desk                                              bool
	Search, Status, Category, Priority, Owner, Cursor string
	ID                                                *uuid.UUID
}
type TicketPage struct {
	Tickets []Ticket `json:"tickets"`
	Next    string   `json:"next"`
}

func (s *Service) TicketPage(ctx context.Context, user uuid.UUID, q TicketQuery) (TicketPage, error) {
	out := TicketPage{Tickets: []Ticket{}}
	m, e := s.Meta(ctx, user)
	if e != nil {
		return out, e
	}
	if q.Desk && !m.Desk {
		return out, ErrForbidden
	}
	if utf8.RuneCountInString(q.Search) > 120 || !oneOf(q.Status, "", "new", "working", "waiting", "resolved", "closed") || !oneOf(q.Category, "", "general", "account", "request", "worklog", "payment", "technical") || !oneOf(q.Priority, "", "normal", "high", "urgent") || !oneOf(q.Owner, "", "mine", "unassigned") {
		return out, ErrInvalid
	}
	var c articleCursor
	if q.Cursor != "" {
		if len(q.Cursor) > 256 {
			return out, ErrInvalid
		}
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err != nil || json.Unmarshal(raw, &c) != nil || c.ID == uuid.Nil || c.At.IsZero() {
			return out, ErrInvalid
		}
	}
	rows, e := s.Pool.Query(ctx, `SELECT t.id,t.requester_id,trim(u.first_name||' '||u.last_name),t.title,t.context_path,t.status,t.assignee_id,
 COALESCE(trim(a.first_name||' '||a.last_name),''),t.updated_at,
 COALESCE((SELECT left(body,160) FROM support_messages WHERE ticket_id=t.id AND (NOT internal OR $3) ORDER BY seq DESC LIMIT 1),''),
 (SELECT count(*) FROM support_messages WHERE ticket_id=t.id AND sender_id<>$1 AND (NOT internal OR $3) AND seq>COALESCE((SELECT seq FROM support_reads WHERE ticket_id=t.id AND user_id=$1),0)),t.category,t.priority
 FROM support_tickets t JOIN users u ON u.id=t.requester_id LEFT JOIN users a ON a.id=t.assignee_id
 WHERE ($2 OR t.requester_id=$1) AND ($4='' OR strpos(lower(t.title||' '||u.first_name||' '||u.last_name),lower($4))>0)
 AND ($5='' OR t.status=$5) AND ($6='' OR t.category=$6) AND ($7='' OR t.priority=$7)
 AND ($8='' OR ($8='mine' AND t.assignee_id=$1) OR ($8='unassigned' AND t.assignee_id IS NULL))
 AND ($9::uuid IS NULL OR t.id=$9) AND ($10 OR (t.updated_at,t.id)<($11,$12)) ORDER BY t.updated_at DESC,t.id DESC LIMIT 51`, user, q.Desk, m.Desk, q.Search, q.Status, q.Category, q.Priority, q.Owner, q.ID, q.Cursor == "", c.At, c.ID)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		var t Ticket
		if e = rows.Scan(&t.ID, &t.RequesterID, &t.Requester, &t.Title, &t.ContextPath, &t.Status, &t.AssigneeID, &t.Assignee, &t.UpdatedAt, &t.Preview, &t.Unread, &t.Category, &t.Priority); e != nil {
			return out, e
		}
		out.Tickets = append(out.Tickets, t)
	}
	if e = rows.Err(); e != nil {
		return out, e
	}
	if len(out.Tickets) > 50 {
		out.Tickets = out.Tickets[:50]
		t := out.Tickets[49]
		raw, _ := json.Marshal(articleCursor{t.UpdatedAt, t.ID})
		out.Next = base64.RawURLEncoding.EncodeToString(raw)
	}
	return out, nil
}
func oneOf(v string, values ...string) bool {
	for _, s := range values {
		if v == s {
			return true
		}
	}
	return false
}

type CaseDetails struct {
	Ticket     Ticket     `json:"ticket"`
	Revision   int        `json:"revision"`
	Category   string     `json:"category"`
	Priority   string     `json:"priority"`
	Cause      string     `json:"cause"`
	Resolution string     `json:"resolution"`
	ClosedAt   *time.Time `json:"closed_at"`
	Rating     *int       `json:"rating"`
	Feedback   string     `json:"feedback"`
	ArticleID  *uuid.UUID `json:"article_id"`
	Activity   []Activity `json:"activity"`
}
type Activity struct {
	ID     int64     `json:"id"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	At     time.Time `json:"at"`
}

func (s *Service) Case(ctx context.Context, user, id uuid.UUID) (CaseDetails, error) {
	out := CaseDetails{Activity: []Activity{}}
	m, e := s.Access(ctx, user, id)
	if e != nil {
		return out, e
	}
	p, e := s.TicketPage(ctx, user, TicketQuery{Desk: m.Desk, ID: &id})
	if e != nil {
		return out, e
	}
	if len(p.Tickets) != 1 {
		return out, ErrForbidden
	}
	out.Ticket = p.Tickets[0]
	e = s.Pool.QueryRow(ctx, `SELECT operations_revision,category,priority,cause,resolution,closed_at,rating,feedback,derived_article_id FROM support_tickets WHERE id=$1`, id).Scan(&out.Revision, &out.Category, &out.Priority, &out.Cause, &out.Resolution, &out.ClosedAt, &out.Rating, &out.Feedback, &out.ArticleID)
	if e != nil {
		return out, e
	}
	if !m.Desk {
		out.Cause = ""
		out.ArticleID = nil
	}
	rows, e := s.Pool.Query(ctx, `SELECT a.id,COALESCE(trim(u.first_name||' '||u.last_name),''),a.action,a.at FROM support_activity a LEFT JOIN users u ON u.id=a.actor_id WHERE ticket_id=$1 ORDER BY a.id DESC LIMIT 50`, id)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		var a Activity
		if e = rows.Scan(&a.ID, &a.Actor, &a.Action, &a.At); e != nil {
			return out, e
		}
		out.Activity = append(out.Activity, a)
	}
	return out, rows.Err()
}

type CaseInput struct {
	Revision   int        `json:"revision"`
	Category   string     `json:"category"`
	Priority   string     `json:"priority"`
	AssigneeID *uuid.UUID `json:"assignee_id"`
	Cause      string     `json:"cause"`
	Resolution string     `json:"resolution"`
}

func (s *Service) SaveCase(ctx context.Context, user, id uuid.UUID, in CaseInput) error {
	m, e := s.Access(ctx, user, id)
	if e != nil {
		return e
	}
	if !m.Desk {
		return ErrForbidden
	}
	in.Cause = strings.TrimSpace(in.Cause)
	in.Resolution = strings.TrimSpace(in.Resolution)
	if !oneOf(in.Category, "general", "account", "request", "worklog", "payment", "technical") || !oneOf(in.Priority, "normal", "high", "urgent") || utf8.RuneCountInString(in.Cause) > 1200 || utf8.RuneCountInString(in.Resolution) > 3000 {
		return ErrInvalid
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = takeRate(ctx, tx, user, "operations", 60); e != nil {
		return e
	}
	// Lock the selected account while validating eligibility; revocation remains authoritative at delivery.
	if in.AssigneeID != nil {
		var locked uuid.UUID
		if e = tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR SHARE`, in.AssigneeID).Scan(&locked); errors.Is(e, pgx.ErrNoRows) {
			return ErrInvalid
		} else if e != nil {
			return e
		}
		// A separate statement gets a fresh READ COMMITTED snapshot after any
		// concurrent revocation has released its account lock.
		var allowed bool
		e = tx.QueryRow(ctx, `SELECT is_active AND deleted_at IS NULL AND (EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='admin') OR (EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='staff') AND EXISTS(SELECT 1 FROM support_agents WHERE user_id=u.id))) FROM users u WHERE id=$1`, in.AssigneeID).Scan(&allowed)
		if errors.Is(e, pgx.ErrNoRows) || e == nil && !allowed {
			return ErrInvalid
		}
		if e != nil {
			return e
		}
	}
	var oldOwner *uuid.UUID
	var currentRevision int
	if e = tx.QueryRow(ctx, `SELECT assignee_id,operations_revision FROM support_tickets WHERE id=$1 FOR UPDATE`, id).Scan(&oldOwner, &currentRevision); e != nil {
		return e
	}
	if currentRevision != in.Revision {
		return ErrConflict
	}
	tag, e := tx.Exec(ctx, `UPDATE support_tickets SET category=$3,priority=$4,assignee_id=$5,cause=$6,resolution=$7,operations_revision=operations_revision+1,updated_at=now() WHERE id=$1 AND operations_revision=$2`, id, in.Revision, in.Category, in.Priority, in.AssigneeID, in.Cause, in.Resolution)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	if e = caseActivity(ctx, tx, user, id, "details"); e != nil {
		return e
	}
	// Assignment should alert the new owner even when there is no new chat message.
	var seq int64
	if e = tx.QueryRow(ctx, `SELECT next_seq FROM support_tickets WHERE id=$1`, id).Scan(&seq); e != nil {
		return e
	}
	if in.AssigneeID != nil && (oldOwner == nil || *oldOwner != *in.AssigneeID) {
		if e = queueAttention(ctx, tx, id, user, seq, true, *in.AssigneeID); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}
func caseActivity(ctx context.Context, tx pgx.Tx, user, id uuid.UUID, action string) error {
	if _, e := tx.Exec(ctx, `INSERT INTO support_activity(ticket_id,actor_id,action) VALUES($1,$2,$3)`, id, user, action); e != nil {
		return e
	}
	return audit.New(nil).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.case." + action, Entity: "support_ticket", EntityID: id.String()})
}
func (s *Service) EligibleAgents(ctx context.Context, user uuid.UUID) ([]Agent, error) {
	m, e := s.Meta(ctx, user)
	if e != nil {
		return nil, e
	}
	if !m.Desk {
		return nil, ErrForbidden
	}
	rows, e := s.Pool.Query(ctx, `SELECT u.id,trim(u.first_name||' '||u.last_name) FROM users u WHERE is_active AND deleted_at IS NULL AND (EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='admin') OR (EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='staff') AND EXISTS(SELECT 1 FROM support_agents WHERE user_id=u.id))) ORDER BY u.first_name,u.id`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Agent{}
	for rows.Next() {
		a := Agent{Enabled: true}
		if e = rows.Scan(&a.ID, &a.Name); e != nil {
			return nil, e
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (s *Service) Feedback(ctx context.Context, user, id uuid.UUID, rating int, body string) error {
	if _, e := s.Access(ctx, user, id); e != nil {
		return e
	}
	body = strings.TrimSpace(body)
	if rating < 1 || rating > 5 || utf8.RuneCountInString(body) > 1000 {
		return ErrInvalid
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = takeRate(ctx, tx, user, "feedback", 10); e != nil {
		return e
	}
	tag, e := tx.Exec(ctx, `UPDATE support_tickets SET rating=$3,feedback=$4,feedback_at=now(),operations_revision=operations_revision+1,updated_at=now() WHERE id=$1 AND requester_id=$2 AND status IN ('resolved','closed')`, id, user, rating, body)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	if e = caseActivity(ctx, tx, user, id, "feedback"); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

// Explicit draft text only: private chat, requester names and attachments are never copied into a FAQ.
func (s *Service) DraftFromCase(ctx context.Context, user, id uuid.UUID) (uuid.UUID, error) {
	m, e := s.Access(ctx, user, id)
	if e != nil {
		return uuid.Nil, e
	}
	if !m.Desk {
		return uuid.Nil, ErrForbidden
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return uuid.Nil, e
	}
	defer tx.Rollback(ctx)
	var status string
	var old *uuid.UUID
	if e = tx.QueryRow(ctx, `SELECT status,derived_article_id FROM support_tickets WHERE id=$1 FOR UPDATE`, id).Scan(&status, &old); e != nil {
		return uuid.Nil, e
	}
	if old != nil {
		return *old, nil
	}
	if status != "resolved" && status != "closed" {
		return uuid.Nil, ErrConflict
	}
	article := uuid.New()
	content := ArticleContent{Title: "ร่างวิธีแก้ปัญหา", Audience: "desk", Steps: []AdviceStep{}}
	if _, e = tx.Exec(ctx, `INSERT INTO support_articles(id,draft,created_by,updated_by) VALUES($1,$2,$3,$3)`, article, content, user); e != nil {
		return uuid.Nil, e
	}
	if _, e = tx.Exec(ctx, `UPDATE support_tickets SET derived_article_id=$2,operations_revision=operations_revision+1,updated_at=now() WHERE id=$1`, id, article); e != nil {
		return uuid.Nil, e
	}
	if e = caseActivity(ctx, tx, user, id, "faq_draft"); e != nil {
		return uuid.Nil, e
	}
	return article, tx.Commit(ctx)
}

type Incident struct {
	ID        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Status    string    `json:"status"`
	Revision  int       `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Service) Incidents(ctx context.Context, user uuid.UUID) ([]Incident, error) {
	if _, e := s.Meta(ctx, user); e != nil {
		return nil, e
	}
	rows, e := s.Pool.Query(ctx, `SELECT id,title,body,status,revision,updated_at FROM support_incidents WHERE status<>'resolved' OR updated_at>now()-interval '7 days' ORDER BY updated_at DESC,id DESC LIMIT 30`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Incident{}
	for rows.Next() {
		var v Incident
		if e = rows.Scan(&v.ID, &v.Title, &v.Body, &v.Status, &v.Revision, &v.UpdatedAt); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Service) SaveIncident(ctx context.Context, user uuid.UUID, in Incident) (uuid.UUID, error) {
	m, e := s.Meta(ctx, user)
	if e != nil {
		return uuid.Nil, e
	}
	if !m.Admin {
		return uuid.Nil, ErrForbidden
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Body = strings.TrimSpace(in.Body)
	if in.Title == "" || in.Body == "" || utf8.RuneCountInString(in.Title) > 160 || utf8.RuneCountInString(in.Body) > 3000 || !oneOf(in.Status, "investigating", "monitoring", "resolved") {
		return uuid.Nil, ErrInvalid
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return uuid.Nil, e
	}
	defer tx.Rollback(ctx)
	if e = takeRate(ctx, tx, user, "incident", 20); e != nil {
		return uuid.Nil, e
	}
	if in.ID == uuid.Nil {
		if in.Revision != 0 {
			return uuid.Nil, ErrInvalid
		}
		in.ID = uuid.New()
		_, e = tx.Exec(ctx, `INSERT INTO support_incidents(id,title,body,status,created_by) VALUES($1,$2,$3,$4,$5)`, in.ID, in.Title, in.Body, in.Status, user)
	} else {
		tag, err := tx.Exec(ctx, `UPDATE support_incidents SET title=$3,body=$4,status=$5,revision=revision+1,updated_at=now() WHERE id=$1 AND revision=$2`, in.ID, in.Revision, in.Title, in.Body, in.Status)
		e = err
		if e == nil && tag.RowsAffected() != 1 {
			return uuid.Nil, ErrConflict
		}
	}
	if e != nil {
		return uuid.Nil, e
	}
	if e = audit.New(s.Pool).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.incident.updated", Entity: "support_incident", EntityID: in.ID.String()}); e != nil {
		return uuid.Nil, e
	}
	return in.ID, tx.Commit(ctx)
}

type ReportBucket struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}
type Report struct {
	Total              int            `json:"total"`
	Open               int            `json:"open"`
	Unassigned         int            `json:"unassigned"`
	Rated              int            `json:"rated"`
	AverageRating      float64        `json:"average_rating"`
	MedianReplySeconds *float64       `json:"median_reply_seconds"`
	MedianCloseSeconds *float64       `json:"median_close_seconds"`
	Statuses           []ReportBucket `json:"statuses"`
	Categories         []ReportBucket `json:"categories"`
}

func (s *Service) Report(ctx context.Context, user uuid.UUID, days int) (Report, error) {
	out := Report{Statuses: []ReportBucket{}, Categories: []ReportBucket{}}
	m, e := s.Meta(ctx, user)
	if e != nil {
		return out, e
	}
	if !m.Desk {
		return out, ErrForbidden
	}
	if days < 1 || days > 365 {
		return out, ErrInvalid
	}
	e = s.Pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE status NOT IN ('closed','resolved')),count(*) FILTER(WHERE assignee_id IS NULL AND status NOT IN ('closed','resolved')),count(rating),COALESCE(avg(rating),0),percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM ((SELECT min(created_at) FROM support_messages WHERE ticket_id=t.id AND sender_id<>t.requester_id AND NOT internal)-t.created_at))),percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM (closed_at-created_at))) FROM support_tickets t WHERE created_at>=now()-make_interval(days=>$1)`, days).Scan(&out.Total, &out.Open, &out.Unassigned, &out.Rated, &out.AverageRating, &out.MedianReplySeconds, &out.MedianCloseSeconds)
	if e != nil {
		return out, e
	}
	for _, field := range []string{"status", "category"} {
		rows, err := s.Pool.Query(ctx, `SELECT `+field+`,count(*) FROM support_tickets WHERE created_at>=now()-make_interval(days=>$1) GROUP BY `+field+` ORDER BY count(*) DESC,`+field, days)
		if err != nil {
			return out, err
		}
		bucket := []ReportBucket{}
		for rows.Next() {
			var v ReportBucket
			if err = rows.Scan(&v.Name, &v.Count); err != nil {
				rows.Close()
				return out, err
			}
			bucket = append(bucket, v)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, err
		}
		if field == "status" {
			out.Statuses = bucket
		} else {
			out.Categories = bucket
		}
	}
	return out, nil
}
