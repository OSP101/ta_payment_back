package support

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"ta-payment-back/internal/audit"
)

const messageColumns = `m.id,m.ticket_id,m.sender_id,trim(u.first_name||' '||u.last_name),m.client_id,m.seq,m.body,m.internal,m.created_at,m.reply_to_id,m.edited_at,m.deleted_at,m.revision,m.change_seq,m.advice_snapshot`

func scanMessage(row pgx.Row) (Message, error) {
	var m Message
	m.Attachments = []Attachment{}
	m.Reactions = []Reaction{}
	err := row.Scan(&m.ID, &m.TicketID, &m.SenderID, &m.Sender, &m.ClientID, &m.Seq, &m.Body, &m.Internal, &m.CreatedAt, &m.ReplyToID, &m.EditedAt, &m.DeletedAt, &m.Revision, &m.ChangeSeq, &m.Advice)
	return m, err
}

type MessageQuery struct {
	Before int64
	Since  *int64
	Search string
	Around *uuid.UUID
}

func (s *Service) LoadMessages(ctx context.Context, user, ticket uuid.UUID, q MessageQuery) (Page, error) {
	out := Page{Messages: []Message{}}
	meta, err := s.Access(ctx, user, ticket)
	if err != nil {
		return out, err
	}
	q.Search = strings.TrimSpace(q.Search)
	if q.Before < 0 || utf8.RuneCountInString(q.Search) > 120 || q.Since != nil && *q.Since < 0 {
		return out, ErrInvalid
	}
	// Capture high water BEFORE fetching rows: changes committed during the read
	// are replayed on the next sync, never skipped by an advanced cursor.
	if err = s.Pool.QueryRow(ctx, `SELECT change_seq FROM support_tickets WHERE id=$1`, ticket).Scan(&out.SyncCursor); err != nil {
		return out, err
	}
	var since, center int64
	syncing := q.Since != nil
	if syncing {
		since = *q.Since
		if since > out.SyncCursor {
			return out, ErrInvalid
		}
	}
	if q.Around != nil {
		if err = s.Pool.QueryRow(ctx, `SELECT seq FROM support_messages WHERE id=$1 AND ticket_id=$2 AND (NOT internal OR $3)`, q.Around, ticket, meta.Desk).Scan(&center); err != nil {
			return out, ErrForbidden
		}
	}
	limit := 30
	order := "m.seq DESC"
	if syncing {
		limit = 100
		order = "m.change_seq ASC"
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+messageColumns+` FROM support_messages m JOIN users u ON u.id=m.sender_id
 WHERE m.ticket_id=$1 AND (NOT m.internal OR $2) AND ($3::bigint=0 OR m.seq<$3)
 AND (NOT $4 OR (m.change_seq>$5 AND m.change_seq<=$6))
 AND ($7='' OR (m.deleted_at IS NULL AND strpos(lower(m.body||' '||COALESCE(m.advice_snapshot::text,'')),lower($7))>0))
 AND ($8::bigint=0 OR m.seq BETWEEN $8-15 AND $8+15) ORDER BY `+order+` LIMIT $9`, ticket, meta.Desk, q.Before, syncing, since, out.SyncCursor, q.Search, center, limit+1)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		m, e := scanMessage(rows)
		if e != nil {
			rows.Close()
			return out, e
		}
		out.Messages = append(out.Messages, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if len(out.Messages) > limit {
		out.HasMore = true
		out.Messages = out.Messages[:limit]
		if syncing {
			out.SyncCursor = out.Messages[len(out.Messages)-1].ChangeSeq
		}
	}
	if !syncing {
		for i, j := 0, len(out.Messages)-1; i < j; i, j = i+1, j-1 {
			out.Messages[i], out.Messages[j] = out.Messages[j], out.Messages[i]
		}
	}
	if center > 0 && len(out.Messages) > 0 {
		if err = s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM support_messages WHERE ticket_id=$1 AND seq<$2 AND (NOT internal OR $3))`, ticket, out.Messages[0].Seq, meta.Desk).Scan(&out.HasMore); err != nil {
			return out, err
		}
	}
	if err = s.decorate(ctx, user, out.Messages); err != nil {
		return out, err
	}
	err = s.Pool.QueryRow(ctx, `SELECT COALESCE(max(r.seq),0) FROM support_reads r JOIN support_tickets t ON t.id=r.ticket_id WHERE r.ticket_id=$1 AND r.user_id<>$2
 AND (r.user_id=t.requester_id OR EXISTS(SELECT 1 FROM user_roles WHERE user_id=r.user_id AND role='admin')
 OR (EXISTS(SELECT 1 FROM support_agents WHERE user_id=r.user_id) AND EXISTS(SELECT 1 FROM user_roles WHERE user_id=r.user_id AND role='staff')))`, ticket, user).Scan(&out.PeerRead)
	return out, err
}
func (s *Service) Message(ctx context.Context, user, ticket, id uuid.UUID) (Message, error) {
	meta, err := s.Access(ctx, user, ticket)
	if err != nil {
		return Message{}, err
	}
	m, err := scanMessage(s.Pool.QueryRow(ctx, `SELECT `+messageColumns+` FROM support_messages m JOIN users u ON u.id=m.sender_id WHERE m.id=$1 AND m.ticket_id=$2 AND (NOT m.internal OR $3)`, id, ticket, meta.Desk))
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrForbidden
	}
	if err != nil {
		return m, err
	}
	list := []Message{m}
	err = s.decorate(ctx, user, list)
	return list[0], err
}
func (s *Service) decorate(ctx context.Context, user uuid.UUID, list []Message) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(list))
	index := map[uuid.UUID]int{}
	for i, m := range list {
		ids = append(ids, m.ID)
		index[m.ID] = i
	}
	rows, err := s.Pool.Query(ctx, `SELECT a.id,a.message_id,a.filename,a.mime,a.size_bytes FROM support_attachments a JOIN support_messages m ON m.id=a.message_id WHERE a.message_id=ANY($1) AND a.deleted_at IS NULL AND m.deleted_at IS NULL ORDER BY a.created_at,a.id`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var a Attachment
		var id uuid.UUID
		if err = rows.Scan(&a.ID, &id, &a.Filename, &a.MIME, &a.Size); err != nil {
			rows.Close()
			return err
		}
		i := index[id]
		list[i].Attachments = append(list[i].Attachments, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = s.Pool.Query(ctx, `SELECT m.id,r.id,trim(u.first_name||' '||u.last_name),left(r.body,240),r.deleted_at IS NOT NULL FROM support_messages m JOIN support_messages r ON r.id=m.reply_to_id AND r.ticket_id=m.ticket_id JOIN users u ON u.id=r.sender_id WHERE m.id=ANY($1) AND (m.internal OR NOT r.internal)`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id uuid.UUID
		var r Reply
		if err = rows.Scan(&id, &r.ID, &r.Sender, &r.Body, &r.Deleted); err != nil {
			rows.Close()
			return err
		}
		list[index[id]].Reply = &r
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = s.Pool.Query(ctx, `SELECT r.message_id,r.emoji,count(*),bool_or(r.user_id=$2) FROM support_reactions r JOIN support_messages m ON m.id=r.message_id WHERE r.message_id=ANY($1) AND m.deleted_at IS NULL GROUP BY r.message_id,r.emoji ORDER BY r.emoji`, ids, user)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var r Reaction
		if err = rows.Scan(&id, &r.Emoji, &r.Count, &r.Mine); err != nil {
			return err
		}
		i := index[id]
		list[i].Reactions = append(list[i].Reactions, r)
	}
	return rows.Err()
}
func takeRate(ctx context.Context, tx pgx.Tx, user uuid.UUID, kind string, limit int) error {
	var count int
	err := tx.QueryRow(ctx, `INSERT INTO support_rate_buckets(user_id,kind,bucket,count) VALUES($1,$2,date_trunc('minute',now()),1)
 ON CONFLICT(user_id,kind,bucket) DO UPDATE SET count=support_rate_buckets.count+1 WHERE support_rate_buckets.count<$3 RETURNING count`, user, kind, limit).Scan(&count)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRate
	}
	return err
}

// Mutate is serialized with sends on the ticket row. Revision checks protect
// edits from overwriting newer edits; only the author can edit/withdraw.
func (s *Service) Mutate(ctx context.Context, user, ticket, id uuid.UUID, action, body, emoji string, revision int) (Message, error) {
	meta, err := s.Access(ctx, user, ticket)
	if err != nil {
		return Message{}, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback(ctx)
	var lock uuid.UUID
	if err = tx.QueryRow(ctx, `SELECT id FROM support_tickets WHERE id=$1 FOR UPDATE`, ticket).Scan(&lock); err != nil {
		return Message{}, err
	}
	if action == "edit" || action == "withdraw" {
		var evidence bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_schedule_change_requests r JOIN support_attachments a ON a.id=r.evidence_id WHERE r.ticket_id=$1 AND a.message_id=$2)`, ticket, id).Scan(&evidence); err != nil {
			return Message{}, err
		}
		if evidence {
			return Message{}, ErrForbidden
		}
	}
	var sender uuid.UUID
	var private bool
	var created time.Time
	var deleted *time.Time
	var current int
	err = tx.QueryRow(ctx, `SELECT sender_id,internal,created_at,deleted_at,revision FROM support_messages WHERE id=$1 AND ticket_id=$2`, id, ticket).Scan(&sender, &private, &created, &deleted, &current)
	if errors.Is(err, pgx.ErrNoRows) || private && !meta.Desk {
		return Message{}, ErrForbidden
	}
	if err != nil {
		return Message{}, err
	}
	if deleted != nil {
		if action == "withdraw" && sender == user {
			_ = tx.Rollback(ctx)
			return s.Message(ctx, user, ticket, id)
		}
		return Message{}, ErrConflict
	}
	if err = takeRate(ctx, tx, user, "action", 120); err != nil {
		return Message{}, err
	}
	switch action {
	case "edit", "withdraw":
		if sender != user {
			return Message{}, ErrForbidden
		}
		if revision != current || time.Since(created) > 15*time.Minute {
			return Message{}, ErrConflict
		}
		if action == "edit" {
			body = strings.TrimSpace(body)
			if body == "" || utf8.RuneCountInString(body) > 8000 {
				return Message{}, ErrInvalid
			}
			_, err = tx.Exec(ctx, `UPDATE support_messages SET body=$2,edited_at=now(),revision=revision+1 WHERE id=$1`, id, body)
		} else {
			_, err = tx.Exec(ctx, `UPDATE support_messages SET body='ข้อความนี้ถูกถอนแล้ว',advice_snapshot=NULL,deleted_at=now(),revision=revision+1 WHERE id=$1`, id)
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE support_attachments SET deleted_at=now() WHERE message_id=$1 AND deleted_at IS NULL`, id)
			}
			if err == nil {
				_, err = tx.Exec(ctx, `DELETE FROM support_reactions WHERE message_id=$1`, id)
			}
		}
	case "react":
		allowed := map[string]bool{"👍": true, "❤️": true, "😂": true, "😮": true, "😢": true, "🙏": true}
		if emoji != "" && !allowed[emoji] {
			return Message{}, ErrInvalid
		}
		if emoji == "" {
			_, err = tx.Exec(ctx, `DELETE FROM support_reactions WHERE message_id=$1 AND user_id=$2`, id, user)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO support_reactions(message_id,user_id,emoji) VALUES($1,$2,$3) ON CONFLICT(message_id,user_id) DO UPDATE SET emoji=EXCLUDED.emoji`, id, user, emoji)
		}
	default:
		return Message{}, ErrInvalid
	}
	if err != nil {
		return Message{}, err
	}
	var change int64
	err = tx.QueryRow(ctx, `UPDATE support_tickets SET change_seq=change_seq+1,desk_revision=desk_revision+1,public_revision=public_revision+CASE WHEN $2 THEN 0 ELSE 1 END,updated_at=CASE WHEN $2 THEN updated_at ELSE now() END WHERE id=$1 RETURNING change_seq`, ticket, private).Scan(&change)
	if err != nil {
		return Message{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE support_messages SET change_seq=$2 WHERE id=$1`, id, change); err != nil {
		return Message{}, err
	}
	if err = audit.New(s.Pool).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.message." + action, Entity: "support_ticket", EntityID: ticket.String(), After: map[string]any{"message_id": id, "internal": private}}); err != nil {
		return Message{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Message{}, err
	}
	return s.Message(ctx, user, ticket, id)
}
