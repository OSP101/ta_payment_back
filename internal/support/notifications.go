package support

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Only active, authorized desk users may receive an unassigned case.
const deskRecipient = `EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='admin') OR
 (EXISTS(SELECT 1 FROM support_agents WHERE user_id=u.id) AND EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='staff'))`

func queueAttention(ctx context.Context, tx pgx.Tx, ticket, sender uuid.UUID, seq int64, first bool, only ...uuid.UUID) error {
	var recipient *uuid.UUID
	if len(only) > 0 {
		recipient = &only[0]
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT u.id FROM support_tickets t JOIN users u ON
 CASE WHEN $3 THEN (`+deskRecipient+`) ELSE
 (u.id=t.requester_id OR t.assignee_id=u.id OR (t.requester_id=$2 AND t.assignee_id IS NULL AND (`+deskRecipient+`))) END
 WHERE t.id=$1 AND u.id<>$2 AND u.is_active AND u.deleted_at IS NULL AND ($4::uuid IS NULL OR u.id=$4)`, ticket, sender, first, recipient)
	if err != nil {
		return err
	}
	recipients := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		recipients = append(recipients, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, user := range recipients {
		_, err = tx.Exec(ctx, `INSERT INTO support_delivery(user_id,ticket_id,seq,first_contact,available_at) VALUES($1,$2,$3,$4,now()+CASE WHEN $4 THEN interval '15 seconds' ELSE interval '60 seconds' END)
  ON CONFLICT(user_id,ticket_id) DO UPDATE SET seq=GREATEST(support_delivery.seq,EXCLUDED.seq),generation=support_delivery.generation+1,pending=true,attempts=0,updated_at=now(),
  available_at=CASE WHEN support_delivery.pending THEN support_delivery.available_at ELSE GREATEST(now()+interval '60 seconds',COALESCE(support_delivery.last_sent_at+interval '5 minutes',now())) END`, user, ticket, seq, first)
		if err != nil {
			return err
		}
		title := "ข้อความใหม่จากศูนย์ช่วยเหลือ"
		if first {
			title = "มีเรื่องใหม่ในศูนย์ช่วยเหลือ"
		}
		link := "/support/tickets/" + ticket.String()
		tag, e := tx.Exec(ctx, `UPDATE notifications SET created_at=now(),title=$3 WHERE user_id=$1 AND channel='in_app' AND read_at IS NULL AND link=$2`, user, link, title)
		if e != nil {
			return e
		}
		if tag.RowsAffected() == 0 {
			if _, err = tx.Exec(ctx, `INSERT INTO notifications(id,user_id,channel,title,body,link) VALUES(gen_random_uuid(),$1,'in_app',$2,'เปิดศูนย์ช่วยเหลือเพื่ออ่านและตอบกลับ',$3)`, user, title, link); err != nil {
				return err
			}
		}
	}
	return nil
}

type Attention struct {
	Ticket     uuid.UUID `json:"ticket_id"`
	Seq        int64     `json:"seq"`
	Generation int64     `json:"generation"`
	Unread     bool      `json:"unread"`
}
type AttentionPage struct {
	Alerts      []Attention `json:"alerts"`
	SoundLeader bool        `json:"sound_leader"`
}

// All presence checks also check session expiry/revocation, including during SMTP retries.
const livePresence = `p.last_seen_at>now()-interval '75 seconds' AND p.sound_ready AND s.revoked_at IS NULL AND s.expires_at>now() AND s.last_activity_at>now()-interval '15 minutes'`

func (s *Service) Attention(ctx context.Context, user, session, client uuid.UUID, sound bool) (AttentionPage, error) {
	out := AttentionPage{Alerts: []Attention{}}
	if client == uuid.Nil || session == uuid.Nil {
		return out, ErrInvalid
	}
	if _, err := s.Meta(ctx, user); err != nil {
		return out, err
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO support_presence(user_id,session_id,client_id,sound_ready)
 SELECT $1,$2,$3,$4 FROM sessions WHERE id=$2 AND user_id=$1 AND revoked_at IS NULL AND expires_at>now()
 ON CONFLICT(user_id,session_id,client_id) DO UPDATE SET sound_ready=EXCLUDED.sound_ready,last_seen_at=now()`, user, session, client, sound)
	if err != nil {
		return out, err
	}
	var leader uuid.UUID
	err = s.Pool.QueryRow(ctx, `SELECT p.client_id FROM support_presence p JOIN sessions s ON s.id=p.session_id WHERE p.user_id=$1 AND `+livePresence+` ORDER BY p.client_id LIMIT 1`, user).Scan(&leader)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	out.SoundLeader = leader == client
	rows, err := s.Pool.Query(ctx, `SELECT d.ticket_id,d.seq,d.generation,d.seq>COALESCE((SELECT seq FROM support_reads WHERE user_id=$1 AND ticket_id=d.ticket_id),-1) FROM support_delivery d JOIN support_tickets t ON t.id=d.ticket_id JOIN users u ON u.id=d.user_id
 WHERE d.user_id=$1
 AND (u.id=t.requester_id OR ((t.assignee_id IS NULL OR t.assignee_id=u.id) AND (`+deskRecipient+`))) ORDER BY d.updated_at DESC,d.ticket_id LIMIT 100`, user)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var a Attention
		if err = rows.Scan(&a.Ticket, &a.Seq, &a.Generation, &a.Unread); err != nil {
			return out, err
		}
		out.Alerts = append(out.Alerts, a)
	}
	return out, rows.Err()
}

var ErrEmailUnavailable = errors.New("support email transport unavailable")

type SendSupportEmail func(context.Context, uuid.UUID, string, string, string) error

// ProcessEmail leases one coalesced notice. SMTP is at-least-once: acceptance
// immediately followed by a process crash can still produce a duplicate.
func (s *Service) ProcessEmail(ctx context.Context, send SendSupportEmail) error {
	if send == nil {
		return ErrInvalid
	}
	token := uuid.New()
	var user, ticket uuid.UUID
	var seq, generation int64
	var first bool
	var attempt int
	err := s.Pool.QueryRow(ctx, `WITH due AS(SELECT user_id,ticket_id FROM support_delivery WHERE pending AND attempts<5 AND available_at<=now() AND (lease_until IS NULL OR lease_until<now()) ORDER BY available_at LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE support_delivery d SET lease_token=$1,lease_until=now()+interval '2 minutes',attempts=attempts+1 FROM due WHERE d.user_id=due.user_id AND d.ticket_id=due.ticket_id RETURNING d.user_id,d.ticket_id,d.seq,d.generation,d.first_contact,d.attempts`, token).Scan(&user, &ticket, &seq, &generation, &first, &attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	finish := func(sent, skip bool, deliveryErr error) error {
		// Finalize after shutdown too; do not retain an already delivered lease.
		done, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, e := s.Pool.Exec(done, `UPDATE support_delivery SET
   pending=CASE WHEN generation<>$4 THEN true WHEN $5 OR $6 THEN false ELSE true END,
   first_contact=CASE WHEN $5 THEN false ELSE first_contact END,
   last_sent_at=CASE WHEN $5 THEN now() ELSE last_sent_at END,
   attempts=CASE WHEN $5 OR $6 OR generation<>$4 OR $8 THEN 0 ELSE attempts END,
   available_at=now()+CASE WHEN $5 THEN interval '5 minutes' WHEN $8 THEN interval '30 seconds' ELSE ($7::int*$7::int)*interval '1 minute' END,
   lease_token=NULL,lease_until=NULL WHERE user_id=$1 AND ticket_id=$2 AND lease_token=$3`, user, ticket, token, generation, sent, skip, attempt, deliveryErr == nil)
		if deliveryErr != nil {
			slog.Warn("support email delivery retry", "ticket_id", ticket, "attempt", attempt)
		}
		return e
	}
	meta, err := s.Access(ctx, user, ticket)
	if errors.Is(err, ErrForbidden) {
		return finish(false, true, nil)
	}
	if err != nil {
		return finish(false, false, err)
	}
	var requester uuid.UUID
	var assignee *uuid.UUID
	var read int64
	err = s.Pool.QueryRow(ctx, `SELECT requester_id,assignee_id,COALESCE((SELECT seq FROM support_reads WHERE ticket_id=$1 AND user_id=$2),-1) FROM support_tickets WHERE id=$1`, ticket, user).Scan(&requester, &assignee, &read)
	if err != nil {
		return finish(false, false, err)
	}
	if user != requester && (!meta.Desk || (assignee != nil && *assignee != user)) {
		return finish(false, true, nil)
	}
	if !first && read >= seq {
		return finish(false, true, nil)
	}
	var online bool
	if !first {
		if err = s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM support_presence p JOIN sessions s ON s.id=p.session_id WHERE p.user_id=$1 AND `+livePresence+`)`, user).Scan(&online); err != nil {
			return finish(false, false, err)
		}
		if online {
			return finish(false, false, nil)
		}
	}
	title := "มีข้อความที่ยังไม่ได้อ่านในศูนย์ช่วยเหลือ"
	body := "มีข้อความใหม่รอคุณอยู่ กรุณาเปิดศูนย์ช่วยเหลือเพื่ออ่านและตอบกลับ"
	if first {
		title = "มีเรื่องใหม่ในศูนย์ช่วยเหลือ"
		body = "มีผู้เปิดเรื่องใหม่ กรุณาเข้าศูนย์ช่วยเหลือเพื่อตรวจสอบและรับเรื่อง"
	}
	deliveryCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err = send(deliveryCtx, user, title, body, "/support/tickets/"+ticket.String()); err != nil {
		if errors.Is(err, ErrEmailUnavailable) {
			return finish(false, false, nil)
		}
		return finish(false, false, err)
	}
	return finish(true, false, nil)
}
func (s *Service) RunEmails(ctx context.Context, send SendSupportEmail) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	clean := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.ProcessEmail(ctx, send); err != nil && ctx.Err() == nil {
				slog.Error("support notification worker failed")
			}
			clean++
			if clean%1800 == 0 {
				_, _ = s.Pool.Exec(ctx, `DELETE FROM support_presence WHERE last_seen_at<now()-interval '5 minutes'`)
			}
		}
	}
}
