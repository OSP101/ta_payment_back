package support

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"log"
	"os"
	"ta-payment-back/internal/storage"
	"time"
)

func (s *Service) AdmitUpload(ctx context.Context, user, ticket uuid.UUID) error {
	if _, err := s.Access(ctx, user, ticket); err != nil {
		return err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = takeRate(ctx, tx, user, "upload", 10); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Service) SaveAttachment(ctx context.Context, user, ticket uuid.UUID, a Attachment) error {
	if a.Size < 1 || a.Size > MaxFileBytes || a.ID == uuid.Nil {
		return ErrInvalid
	}
	if _, err := s.Access(ctx, user, ticket); err != nil {
		return err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var active bool
	if err = tx.QueryRow(ctx, `SELECT is_active AND deleted_at IS NULL FROM users WHERE id=$1 FOR UPDATE`, user).Scan(&active); err != nil {
		return err
	}
	if !active {
		return ErrForbidden
	}
	var total, pending, daily int64
	var count int
	err = tx.QueryRow(ctx, `SELECT COALESCE(sum(size_bytes) FILTER(WHERE deleted_at IS NULL),0),
 COALESCE(sum(size_bytes) FILTER(WHERE deleted_at IS NULL AND message_id IS NULL),0),
 COALESCE(sum(size_bytes) FILTER(WHERE created_at>=date_trunc('day',now())),0),
 count(*) FILTER(WHERE deleted_at IS NULL AND message_id IS NULL)
 FROM support_attachments WHERE uploader_id=$1`, user).Scan(&total, &pending, &daily, &count)
	if err != nil {
		return err
	}
	if total+a.Size > 500<<20 || pending+a.Size > 50<<20 || daily+a.Size > 100<<20 || count >= 10 {
		return ErrQuota
	}
	if _, err = tx.Exec(ctx, `INSERT INTO support_attachments(id,ticket_id,uploader_id,storage_key,filename,mime,size_bytes) VALUES($1,$2,$3,$4,$5,$6,$7)`, a.ID, ticket, user, a.Key, a.Filename, a.MIME, a.Size); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Service) DiscardAttachment(ctx context.Context, user, id uuid.UUID) error {
	// Only unclaimed drafts can be discarded; never delete a sent message's file.
	tag, err := s.Pool.Exec(ctx, `UPDATE support_attachments SET deleted_at=COALESCE(deleted_at,now()) WHERE id=$1 AND uploader_id=$2 AND message_id IS NULL`, id, user)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrForbidden
	}
	return nil
}
func (s *Service) QueueOrphan(ctx context.Context, key string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO support_file_gc(storage_key) VALUES($1) ON CONFLICT DO NOTHING`, key)
	return err
}

// SweepFiles marks expired unclaimed uploads and retries physical deletes. A
// failed delete stays in the durable queue, including rows removed by cascades.
func (s *Service) SweepFiles(ctx context.Context, store storage.Store) error {
	if store == nil {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `UPDATE support_attachments SET deleted_at=now() WHERE id IN (SELECT id FROM support_attachments WHERE message_id IS NULL AND deleted_at IS NULL AND created_at<now()-interval '24 hours' LIMIT 100)`)
	if err != nil {
		return err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT storage_key FROM support_file_gc WHERE next_attempt_at<=now() ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 20`)
	if err != nil {
		return err
	}
	keys := []string{}
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, key := range keys {
		e := store.Delete(key)
		if e == nil || errors.Is(e, os.ErrNotExist) {
			_, err = tx.Exec(ctx, `DELETE FROM support_file_gc WHERE storage_key=$1`, key)
		} else {
			_, err = tx.Exec(ctx, `UPDATE support_file_gc SET attempts=attempts+1,next_attempt_at=now()+make_interval(secs=>LEAST(3600,30*power(2,LEAST(attempts,7)))::double precision) WHERE storage_key=$1`, key)
		}
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `DELETE FROM support_rate_buckets WHERE bucket<now()-interval '2 days'`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Service) RunFileGC(ctx context.Context, store storage.Store) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		work, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := s.SweepFiles(work, store); err != nil && ctx.Err() == nil {
			log.Printf("support: file cleanup failed: %v", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// EraseUser removes chat content for an approved account-erasure operation.
// Private cases owned by the requester are scrubbed entirely; their authored
// messages in other cases are scrubbed too. Audit contains no chat bodies.
func (s *Service) EraseUser(ctx context.Context, user uuid.UUID, store storage.Store) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Lock affected conversations in a stable order, sharing the send/edit lock.
	rows, err := tx.Query(ctx, `SELECT id FROM support_tickets WHERE requester_id=$1 OR id IN(SELECT ticket_id FROM support_messages WHERE sender_id=$1) OR id IN(SELECT m.ticket_id FROM support_messages m JOIN support_reactions r ON r.message_id=m.id WHERE r.user_id=$1) ORDER BY id FOR UPDATE`, user)
	if err != nil {
		return err
	}
	tickets := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		tickets = append(tickets, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range tickets {
		var count int64
		err = tx.QueryRow(ctx, `WITH changed AS (SELECT m.id,(m.sender_id=$2 OR t.requester_id=$2) AS scrub,row_number() OVER(ORDER BY m.seq) AS n FROM support_messages m JOIN support_tickets t ON t.id=m.ticket_id WHERE m.ticket_id=$1 AND (((m.sender_id=$2 OR t.requester_id=$2) AND m.deleted_at IS NULL) OR EXISTS(SELECT 1 FROM support_reactions r WHERE r.message_id=m.id AND r.user_id=$2))), updated AS (UPDATE support_messages m SET advice_snapshot=CASE WHEN c.scrub THEN NULL ELSE m.advice_snapshot END,body=CASE WHEN c.scrub THEN 'ข้อความนี้ถูกถอนแล้ว' ELSE m.body END,deleted_at=CASE WHEN c.scrub THEN now() ELSE m.deleted_at END,revision=revision+CASE WHEN c.scrub THEN 1 ELSE 0 END,change_seq=t.change_seq+c.n FROM changed c,support_tickets t WHERE m.id=c.id AND t.id=$1 RETURNING m.id) SELECT count(*) FROM updated`, id, user).Scan(&count)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE support_tickets SET change_seq=change_seq+$2 WHERE id=$1`, id, count); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE support_attachments a SET deleted_at=COALESCE(deleted_at,now()) WHERE uploader_id=$1 OR EXISTS(SELECT 1 FROM support_tickets WHERE id=a.ticket_id AND requester_id=$1) OR EXISTS(SELECT 1 FROM support_messages WHERE id=a.message_id AND sender_id=$1)`, user); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM support_reactions WHERE user_id=$1 OR message_id IN(SELECT id FROM support_messages WHERE deleted_at IS NOT NULL)`, user); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE support_tickets SET operations_revision=operations_revision+1,cause='',resolution='',feedback='',rating=NULL,feedback_at=NULL,title=CASE WHEN requester_id=$1 THEN 'เรื่องของบัญชีที่ลบข้อมูลแล้ว' ELSE title END,context_path=CASE WHEN requester_id=$1 THEN '' ELSE context_path END,public_revision=public_revision+1,desk_revision=desk_revision+1,updated_at=now() WHERE id=ANY($2)`, user, tickets); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE support_delivery SET pending=false,lease_token=NULL,lease_until=NULL WHERE user_id=$1 OR ticket_id IN(SELECT id FROM support_tickets WHERE requester_id=$1)`, user); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM support_presence WHERE user_id=$1`, user); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if store == nil {
		return nil
	}
	rows, err = s.Pool.Query(ctx, `SELECT storage_key FROM support_attachments a WHERE a.deleted_at IS NOT NULL AND (a.uploader_id=$1 OR EXISTS(SELECT 1 FROM support_tickets WHERE id=a.ticket_id AND requester_id=$1) OR EXISTS(SELECT 1 FROM support_messages WHERE id=a.message_id AND sender_id=$1))`, user)
	if err != nil {
		return err
	}
	keys := []string{}
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err = store.Delete(key); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err = s.Pool.Exec(ctx, `DELETE FROM support_file_gc WHERE storage_key=$1`, key); err != nil {
			return err
		}
	}
	return nil
}
