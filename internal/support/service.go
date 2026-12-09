// Package support owns the help-center boundary; it never changes TA or payment data.
package support

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"ta-payment-back/internal/audit"
)

var (
	ErrForbidden = errors.New("ไม่มีสิทธิ์เข้าถึงเรื่องนี้")
	ErrInvalid   = errors.New("ข้อมูลไม่ถูกต้อง กรุณาตรวจสอบแล้วลองใหม่")
	ErrConflict  = errors.New("ข้อมูลเปลี่ยนแล้ว กรุณาโหลดใหม่ หรือตรวจสอบข้อความที่ส่งไว้")
)

type Service struct {
	Pool     *pgxpool.Pool
	mu       sync.Mutex
	watchers map[chan Signal]struct{}
	cancel   context.CancelFunc
	sockets  map[uuid.UUID]int
}

func New(pool *pgxpool.Pool) *Service {
	return &Service{Pool: pool, watchers: make(map[chan Signal]struct{}), sockets: make(map[uuid.UUID]int)}
}

type Meta struct {
	Desk  bool `json:"desk"`
	Admin bool `json:"admin"`
}

func (s *Service) Meta(ctx context.Context, user uuid.UUID) (Meta, error) {
	var m Meta
	err := s.Pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM user_roles WHERE user_id=$1 AND role='admin'),
 EXISTS(SELECT 1 FROM user_roles WHERE user_id=$1 AND role='admin') OR
 (EXISTS(SELECT 1 FROM support_agents WHERE user_id=$1) AND EXISTS(SELECT 1 FROM user_roles WHERE user_id=$1 AND role='staff'))
 FROM users WHERE id=$1 AND is_active AND deleted_at IS NULL`, user).Scan(&m.Admin, &m.Desk)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrForbidden
	}
	return m, err
}

type Ticket struct {
	Category    string     `json:"category"`
	Priority    string     `json:"priority"`
	ID          uuid.UUID  `json:"id"`
	RequesterID uuid.UUID  `json:"requester_id"`
	Requester   string     `json:"requester"`
	Title       string     `json:"title"`
	ContextPath string     `json:"context_path"`
	Status      string     `json:"status"`
	AssigneeID  *uuid.UUID `json:"assignee_id"`
	Assignee    string     `json:"assignee"`
	UpdatedAt   time.Time  `json:"updated_at"`
	Preview     string     `json:"preview"`
	Unread      int        `json:"unread"`
}
type Attachment struct {
	ID       uuid.UUID `json:"id"`
	Filename string    `json:"filename"`
	MIME     string    `json:"mime"`
	Size     int64     `json:"size"`
	Key      string    `json:"-"`
}
type Message struct {
	Advice      *Advice      `json:"advice,omitempty"`
	ID          uuid.UUID    `json:"id"`
	TicketID    uuid.UUID    `json:"ticket_id"`
	SenderID    uuid.UUID    `json:"sender_id"`
	Sender      string       `json:"sender"`
	ClientID    uuid.UUID    `json:"client_id"`
	Seq         int64        `json:"seq"`
	Body        string       `json:"body"`
	Internal    bool         `json:"internal"`
	CreatedAt   time.Time    `json:"created_at"`
	Attachments []Attachment `json:"attachments"`
	ReplyToID   *uuid.UUID   `json:"reply_to_id,omitempty"`
	Reply       *Reply       `json:"reply,omitempty"`
	EditedAt    *time.Time   `json:"edited_at,omitempty"`
	DeletedAt   *time.Time   `json:"deleted_at,omitempty"`
	Revision    int          `json:"revision"`
	ChangeSeq   int64        `json:"change_seq"`
	Reactions   []Reaction   `json:"reactions"`
}
type Reply struct {
	ID      uuid.UUID `json:"id"`
	Sender  string    `json:"sender"`
	Body    string    `json:"body"`
	Deleted bool      `json:"deleted"`
}
type Reaction struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
	Mine  bool   `json:"mine"`
}
type Page struct {
	Messages   []Message `json:"messages"`
	HasMore    bool      `json:"has_more"`
	PeerRead   int64     `json:"peer_read"`
	SyncCursor int64     `json:"sync_cursor"`
}

func (s *Service) Access(ctx context.Context, user, ticket uuid.UUID) (Meta, error) {
	m, err := s.Meta(ctx, user)
	if err != nil {
		return m, err
	}
	var ok bool
	err = s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM support_tickets WHERE id=$1 AND (requester_id=$2 OR $3))`, ticket, user, m.Desk).Scan(&ok)
	if err != nil {
		return m, err
	}
	if !ok {
		return m, ErrForbidden
	}
	return m, nil
}
func (s *Service) List(ctx context.Context, user uuid.UUID, desk bool) ([]Ticket, error) {
	p, e := s.TicketPage(ctx, user, TicketQuery{Desk: desk})
	return p.Tickets, e
}
func validPath(p string) bool {
	return p == "" || (strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && !strings.ContainsAny(p, "?#\\\r\n") && len(p) <= 300)
}
func (s *Service) Create(ctx context.Context, user, client uuid.UUID, title, path string) (uuid.UUID, error) {
	title = strings.TrimSpace(title)
	if title == "" || utf8.RuneCountInString(title) > 160 || client == uuid.Nil || !validPath(path) {
		return uuid.Nil, ErrInvalid
	}
	if _, err := s.Meta(ctx, user); err != nil {
		return uuid.Nil, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)
	// Serialize duplicate creates and the per-user creation budget.
	var locked uuid.UUID
	if err = tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR UPDATE`, user).Scan(&locked); err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	var oldTitle, oldPath string
	err = tx.QueryRow(ctx, `SELECT id,title,context_path FROM support_tickets WHERE requester_id=$1 AND client_id=$2`, user, client).Scan(&id, &oldTitle, &oldPath)
	if err == nil {
		if oldTitle != title || oldPath != path {
			return uuid.Nil, ErrConflict
		}
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}
	if err = takeRate(ctx, tx, user, "create", 10); err != nil {
		return uuid.Nil, err
	}
	id = uuid.New()
	if _, err = tx.Exec(ctx, `INSERT INTO support_tickets(id,requester_id,client_id,title,context_path) VALUES($1,$2,$3,$4,$5)`, id, user, client, title, path); err != nil {
		return uuid.Nil, err
	}
	if err = queueAttention(ctx, tx, id, user, 0, true); err != nil {
		return uuid.Nil, err
	}
	return id, tx.Commit(ctx)
}
func (s *Service) Messages(ctx context.Context, user, ticket uuid.UUID, before int64) (Page, error) {
	return s.LoadMessages(ctx, user, ticket, MessageQuery{Before: before})
}

type SendInput struct {
	ProblemReport  bool        `json:"problem_report,omitempty"`
	ArticleID      *uuid.UUID  `json:"article_id,omitempty"`
	ArticleVersion int         `json:"article_version,omitempty"`
	ClientID       uuid.UUID   `json:"client_id"`
	Body           string      `json:"body"`
	Internal       bool        `json:"internal"`
	Attachments    []uuid.UUID `json:"attachments"`
	ReplyToID      *uuid.UUID  `json:"reply_to_id,omitempty"`
}

func (s *Service) Send(ctx context.Context, user, ticket uuid.UUID, in SendInput) (Message, error) {
	var out Message
	in.Body = strings.TrimSpace(in.Body)
	if in.ClientID == uuid.Nil || in.Body == "" || utf8.RuneCountInString(in.Body) > 8000 || len(in.Attachments) > 5 {
		return out, ErrInvalid
	}
	if in.ProblemReport && (in.Internal || !validProblemReport(in.Body)) {
		return out, ErrInvalid
	}
	meta, err := s.Access(ctx, user, ticket)
	if err != nil {
		return out, err
	}
	if in.Internal && !meta.Desk {
		return out, ErrForbidden
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	ids := append([]uuid.UUID{}, in.Attachments...)
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	raw, _ := json.Marshal(struct {
		Body           string
		Internal       bool
		Reply          *uuid.UUID
		Attachments    []uuid.UUID
		ArticleID      *uuid.UUID `json:",omitempty"`
		ArticleVersion int        `json:",omitempty"`
		ProblemReport  bool       `json:",omitempty"`
	}{in.Body, in.Internal, in.ReplyToID, ids, in.ArticleID, in.ArticleVersion, in.ProblemReport})
	hash := sha256.Sum256(raw)
	var seq int64
	if err = tx.QueryRow(ctx, `SELECT next_seq FROM support_tickets WHERE id=$1 FOR UPDATE`, ticket).Scan(&seq); err != nil {
		return out, err
	}
	var oldBody string
	var oldInternal bool
	var oldHash []byte
	err = tx.QueryRow(ctx, `SELECT id,body,internal,request_hash FROM support_messages WHERE ticket_id=$1 AND sender_id=$2 AND client_id=$3`, ticket, user, in.ClientID).Scan(&out.ID, &oldBody, &oldInternal, &oldHash)
	if err == nil {
		if len(oldHash) > 0 && !slices.Equal(oldHash, hash[:]) || len(oldHash) == 0 && (oldBody != in.Body || oldInternal != in.Internal || in.ReplyToID != nil || in.ArticleID != nil) {
			return out, ErrConflict
		}
		var oldIDs []uuid.UUID
		ar, e := tx.Query(ctx, `SELECT id FROM support_attachments WHERE message_id=$1 ORDER BY id`, out.ID)
		if e != nil {
			return out, e
		}
		for ar.Next() {
			var id uuid.UUID
			if e = ar.Scan(&id); e != nil {
				ar.Close()
				return out, e
			}
			oldIDs = append(oldIDs, id)
		}
		e = ar.Err()
		ar.Close()
		if e != nil {
			return out, e
		}
		if !sameIDs(oldIDs, in.Attachments) {
			return out, ErrConflict
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
		if err = takeRate(ctx, tx, user, "message", 120); err != nil {
			return out, err
		}
		if in.ReplyToID != nil {
			var private bool
			var replyTicket uuid.UUID
			if e := tx.QueryRow(ctx, `SELECT ticket_id,internal FROM support_messages WHERE id=$1`, in.ReplyToID).Scan(&replyTicket, &private); e != nil || replyTicket != ticket || private && !in.Internal {
				return out, ErrForbidden
			}
		}
		if in.ArticleID != nil {
			out.Advice, err = adviceForSend(ctx, tx, *in.ArticleID, in.ArticleVersion, in.Internal, meta.Desk)
			if err != nil {
				return out, err
			}
		} else if in.ArticleVersion != 0 {
			return out, ErrInvalid
		}
		out.ID = uuid.New()
		seq++
		var change int64
		if err = tx.QueryRow(ctx, `UPDATE support_tickets SET change_seq=change_seq+1,desk_revision=desk_revision+1,public_revision=public_revision+CASE WHEN $2 THEN 0 ELSE 1 END WHERE id=$1 RETURNING change_seq`, ticket, in.Internal).Scan(&change); err != nil {
			return out, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO support_messages(id,ticket_id,sender_id,client_id,seq,body,internal,reply_to_id,request_hash,change_seq,advice_snapshot) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, out.ID, ticket, user, in.ClientID, seq, in.Body, in.Internal, in.ReplyToID, hash[:], change, out.Advice)
		if err != nil {
			return out, err
		}
		seen := map[uuid.UUID]bool{}
		for _, id := range in.Attachments {
			if seen[id] {
				return out, ErrInvalid
			}
			seen[id] = true
			tag, e := tx.Exec(ctx, `UPDATE support_attachments SET message_id=$1 WHERE id=$2 AND ticket_id=$3 AND uploader_id=$4 AND message_id IS NULL AND deleted_at IS NULL AND created_at>now()-interval '24 hours'`, out.ID, id, ticket, user)
			if e != nil {
				return out, e
			}
			if tag.RowsAffected() != 1 {
				return out, ErrForbidden
			}
		}
		var total int64
		if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(size_bytes),0) FROM support_attachments WHERE message_id=$1`, out.ID).Scan(&total); err != nil {
			return out, err
		}
		if total > MaxMessageFileBytes {
			return out, ErrQuota
		}
		_, err = tx.Exec(ctx, `UPDATE support_tickets SET next_seq=$2,updated_at=CASE WHEN $3 THEN updated_at ELSE now() END,
		operations_revision=operations_revision+CASE WHEN NOT $3 AND requester_id=$4 AND status IN ('resolved','closed') THEN 1 ELSE 0 END,closed_at=CASE WHEN NOT $3 AND requester_id=$4 AND status IN ('resolved','closed') THEN NULL ELSE closed_at END,status=CASE WHEN NOT $3 AND requester_id=$4 AND status IN ('resolved','closed') THEN 'working' ELSE status END WHERE id=$1`, ticket, seq, in.Internal, user)
		if err != nil {
			return out, err
		}
		if err = audit.New(s.Pool).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.message.sent", Entity: "support_ticket", EntityID: ticket.String(), After: map[string]any{"message_id": out.ID, "internal": in.Internal}}); err != nil {
			return out, err
		}
		if in.ProblemReport {
			if err = takeRate(ctx, tx, user, "problem-report", 10); err != nil {
				return out, err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO support_problem_report_email(message_id,ticket_id) VALUES($1,$2)`, out.ID, ticket); err != nil {
				return out, err
			}
		}
		if !in.Internal {
			if err = queueAttention(ctx, tx, ticket, user, seq, false); err != nil {
				return out, err
			}
		}
	} else {
		return out, err
	}
	if err = tx.Commit(ctx); err != nil {
		return out, err
	}
	return s.Message(ctx, user, ticket, out.ID)
}
func sameIDs(a, b []uuid.UUID) bool {
	if len(a) != len(b) {
		return false
	}
	set := map[uuid.UUID]bool{}
	for _, id := range a {
		set[id] = true
	}
	for _, id := range b {
		if !set[id] {
			return false
		}
		delete(set, id)
	}
	return len(set) == 0
}
func (s *Service) Read(ctx context.Context, user, ticket uuid.UUID, seq int64) error {
	meta, err := s.Access(ctx, user, ticket)
	if err != nil {
		return err
	}
	if seq < 0 {
		return ErrInvalid
	}
	// A client may only acknowledge a visible message, never arbitrary future positions.
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `INSERT INTO support_reads(ticket_id,user_id,seq)
 SELECT $1,$2,seq FROM support_messages WHERE ticket_id=$1 AND seq=$3 AND (NOT internal OR $4)
 ON CONFLICT(ticket_id,user_id) DO UPDATE SET seq=GREATEST(support_reads.seq,EXCLUDED.seq) WHERE support_reads.seq<EXCLUDED.seq`, ticket, user, seq, meta.Desk)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		_, err = tx.Exec(ctx, `UPDATE notifications SET read_at=now() WHERE user_id=$1 AND channel='in_app' AND read_at IS NULL AND link=$2
	 AND NOT EXISTS(SELECT 1 FROM support_messages WHERE ticket_id=$3 AND NOT internal AND sender_id<>$1 AND seq>$4)`, user, "/support/tickets/"+ticket.String(), ticket, seq)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func (s *Service) Update(ctx context.Context, user, ticket uuid.UUID, status string, claim bool) error {
	meta, err := s.Access(ctx, user, ticket)
	if err != nil {
		return err
	}
	if claim {
		if !meta.Desk {
			return ErrForbidden
		}
		status = "working"
	}
	switch status {
	case "new", "working", "waiting", "resolved", "closed":
	default:
		return ErrInvalid
	}
	if !meta.Desk && status != "closed" && status != "working" {
		return ErrForbidden
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var previous string
	var owner *uuid.UUID
	if err = tx.QueryRow(ctx, `SELECT status,assignee_id FROM support_tickets WHERE id=$1 FOR UPDATE`, ticket).Scan(&previous, &owner); err != nil {
		return err
	}
	if status == "resolved" || status == "closed" {
		var pending bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_schedule_change_requests WHERE ticket_id=$1 AND status='pending')`, ticket).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return ErrConflict
		}
	}
	if claim && owner != nil && *owner != user {
		return ErrConflict
	}
	if !meta.Desk && status == "working" && previous != "resolved" && previous != "closed" {
		return ErrConflict
	}
	if claim {
		owner = &user
	}
	if _, err = tx.Exec(ctx, `UPDATE support_tickets SET status=$2,assignee_id=$3,updated_at=now(),operations_revision=operations_revision+1,closed_at=CASE WHEN $2 IN ('closed','resolved') THEN COALESCE(closed_at,now()) ELSE NULL END WHERE id=$1`, ticket, status, owner); err != nil {
		return err
	}
	if err = caseActivity(ctx, tx, user, ticket, "status:"+status); err != nil {
		return err
	}
	if err = audit.New(s.Pool).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.ticket.updated", Entity: "support_ticket", EntityID: ticket.String(), Before: map[string]any{"status": previous}, After: map[string]any{"status": status, "assignee_id": owner}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type Agent struct {
	ID      uuid.UUID `json:"id"`
	Name    string    `json:"name"`
	Enabled bool      `json:"enabled"`
}

func (s *Service) Agents(ctx context.Context, user uuid.UUID) ([]Agent, error) {
	m, err := s.Meta(ctx, user)
	if err != nil {
		return nil, err
	}
	if !m.Admin {
		return nil, ErrForbidden
	}
	rows, err := s.Pool.Query(ctx, `SELECT u.id,trim(u.first_name||' '||u.last_name),EXISTS(SELECT 1 FROM support_agents WHERE user_id=u.id) FROM users u WHERE u.is_active AND u.deleted_at IS NULL AND EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='staff') ORDER BY u.first_name,u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Agent{}
	for rows.Next() {
		var a Agent
		if err = rows.Scan(&a.ID, &a.Name, &a.Enabled); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (s *Service) SetAgent(ctx context.Context, user, target uuid.UUID, enabled bool) error {
	m, err := s.Meta(ctx, user)
	if err != nil {
		return err
	}
	if !m.Admin {
		return ErrForbidden
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize eligibility checks with assignment without blocking FK key-share locks.
	var lockedTarget uuid.UUID
	if err = tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE`, target).Scan(&lockedTarget); err != nil {
		return ErrInvalid
	}
	if enabled {
		tag, e := tx.Exec(ctx, `INSERT INTO support_agents(user_id,granted_by) SELECT u.id,$2 FROM users u WHERE u.id=$1 AND is_active AND deleted_at IS NULL AND EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='staff') ON CONFLICT DO NOTHING`, target, user)
		if e != nil {
			return e
		}
		if tag.RowsAffected() == 0 {
			return ErrConflict
		}
	} else {
		if _, err = tx.Exec(ctx, `DELETE FROM support_agents WHERE user_id=$1`, target); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE support_tickets SET operations_revision=operations_revision+1,assignee_id=NULL,status=CASE WHEN status='working' THEN 'new' ELSE status END,updated_at=now() WHERE assignee_id=$1`, target); err != nil {
			return err
		}
	}
	if err = audit.New(s.Pool).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.agent.updated", Entity: "user", EntityID: target.String(), After: map[string]any{"enabled": enabled}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Service) Attachment(ctx context.Context, user, id uuid.UUID) (Attachment, error) {
	var a Attachment
	var ticket, uploader uuid.UUID
	var internal bool
	var message *uuid.UUID
	err := s.Pool.QueryRow(ctx, `SELECT a.id,a.ticket_id,a.uploader_id,a.message_id,a.storage_key,a.filename,a.mime,a.size_bytes,COALESCE(m.internal,false) FROM support_attachments a LEFT JOIN support_messages m ON m.id=a.message_id WHERE a.id=$1 AND a.deleted_at IS NULL AND (a.message_id IS NOT NULL OR a.created_at>now()-interval '24 hours') AND m.deleted_at IS NULL`, id).Scan(&a.ID, &ticket, &uploader, &message, &a.Key, &a.Filename, &a.MIME, &a.Size, &internal)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrForbidden
	}
	if err != nil {
		return a, err
	}
	meta, err := s.Access(ctx, user, ticket)
	if err != nil {
		return a, err
	}
	if internal && !meta.Desk || message == nil && uploader != user {
		return a, ErrForbidden
	}
	return a, nil
}

// Version hashes only visible state. Internal notes do not change requester previews/unread/version.
func (s *Service) Version(ctx context.Context, user uuid.UUID) (string, error) {
	m, err := s.Meta(ctx, user)
	if err != nil {
		return "", err
	}
	var version string
	err = s.Pool.QueryRow(ctx, `SELECT md5(COALESCE(string_agg(v,'|' ORDER BY id),'')) FROM (
 SELECT t.id,t.id::text||t.status||COALESCE(t.assignee_id::text,'')||t.updated_at::text||CASE WHEN $2 THEN t.desk_revision ELSE t.public_revision END::text||
 COALESCE((SELECT max(seq)::text FROM support_messages WHERE ticket_id=t.id AND (NOT internal OR $2)),'')||
 COALESCE((SELECT max(m.seq)::text FROM support_reads r JOIN support_messages m ON m.ticket_id=r.ticket_id AND m.seq<=r.seq AND (NOT m.internal OR $2) WHERE r.ticket_id=t.id AND r.user_id=$1),'0')||':'||
 COALESCE((SELECT max(m.seq)::text FROM support_reads r JOIN support_messages m ON m.ticket_id=r.ticket_id AND m.seq<=r.seq AND NOT m.internal WHERE r.ticket_id=t.id AND r.user_id<>$1),'0') AS v
 FROM support_tickets t WHERE t.requester_id=$1 OR $2) q`, user, m.Desk).Scan(&version)
	return fmt.Sprintf("%t:%s", m.Desk, version), err
}
