package support

import (
	"context"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// OpenRequestTx keeps a structured request, its scanned evidence, and the desk
// notification in the business operation's transaction. It never changes TA data.
func OpenRequestTx(ctx context.Context, tx pgx.Tx, user, client uuid.UUID, title, path, body string, a Attachment) (uuid.UUID, error) {
	if a.ID == uuid.Nil || a.MIME != "application/pdf" || a.Size < 1 || a.Size > MaxFileBytes {
		return uuid.Nil, ErrInvalid
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT is_active AND deleted_at IS NULL FROM users WHERE id=$1 FOR UPDATE`, user).Scan(&active); err != nil {
		return uuid.Nil, err
	}
	if !active {
		return uuid.Nil, ErrForbidden
	}
	for _, v := range []struct {
		kind  string
		limit int
	}{{"create", 10}, {"upload", 10}} {
		if err := takeRate(ctx, tx, user, v.kind, v.limit); err != nil {
			return uuid.Nil, err
		}
	}
	var total, daily int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(size_bytes) FILTER(WHERE deleted_at IS NULL),0),COALESCE(sum(size_bytes) FILTER(WHERE created_at>=date_trunc('day',now())),0) FROM support_attachments WHERE uploader_id=$1`, user).Scan(&total, &daily); err != nil {
		return uuid.Nil, err
	}
	if total+a.Size > 500<<20 || daily+a.Size > 100<<20 {
		return uuid.Nil, ErrQuota
	}
	ticket, message := uuid.New(), uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO support_tickets(id,requester_id,client_id,title,context_path,next_seq,change_seq,public_revision,desk_revision) VALUES($1,$2,$3,$4,$5,1,1,1,1)`, ticket, user, client, title, path); err != nil {
		return uuid.Nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO support_messages(id,ticket_id,sender_id,client_id,seq,body,change_seq) VALUES($1,$2,$3,$4,1,$5,1)`, message, ticket, user, client, body); err != nil {
		return uuid.Nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO support_attachments(id,ticket_id,uploader_id,message_id,storage_key,filename,mime,size_bytes) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.ID, ticket, user, message, a.Key, a.Filename, a.MIME, a.Size); err != nil {
		return uuid.Nil, err
	}
	if err := queueAttention(ctx, tx, ticket, user, 1, true); err != nil {
		return uuid.Nil, err
	}
	return ticket, nil
}

func RequestDecisionTx(ctx context.Context, tx pgx.Tx, actor, ticket uuid.UUID, body string) error {
	var seq, change int64
	if err := tx.QueryRow(ctx, `UPDATE support_tickets SET next_seq=next_seq+1,change_seq=change_seq+1,public_revision=public_revision+1,desk_revision=desk_revision+1,status='resolved',updated_at=now(),closed_at=now(),operations_revision=operations_revision+1,resolution=$2 WHERE id=$1 RETURNING next_seq,change_seq`, ticket, body).Scan(&seq, &change); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO support_messages(id,ticket_id,sender_id,client_id,seq,body,change_seq) VALUES(gen_random_uuid(),$1,$2,gen_random_uuid(),$3,$4,$5)`, ticket, actor, seq, body, change); err != nil {
		return err
	}
	return queueAttention(ctx, tx, ticket, actor, seq, false)
}
