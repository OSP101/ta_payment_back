DROP TRIGGER IF EXISTS support_attachment_mark_gc ON support_attachments;
DROP TRIGGER IF EXISTS support_attachment_delete_gc ON support_attachments;
DROP FUNCTION IF EXISTS support_mark_file_gc(),support_queue_file_gc();
DROP TABLE IF EXISTS support_file_gc,support_reactions,support_rate_buckets;
ALTER TABLE support_attachments DROP COLUMN deleted_at;
ALTER TABLE support_messages DROP COLUMN reply_to_id,DROP COLUMN edited_at,DROP COLUMN deleted_at,DROP COLUMN revision,DROP COLUMN change_seq,DROP COLUMN request_hash;
ALTER TABLE support_tickets DROP COLUMN change_seq,DROP COLUMN public_revision,DROP COLUMN desk_revision;
DROP TRIGGER support_message_wakeup ON support_messages;
CREATE TRIGGER support_message_wakeup AFTER INSERT ON support_messages FOR EACH STATEMENT EXECUTE FUNCTION support_wakeup();
