ALTER TABLE support_tickets ADD COLUMN change_seq bigint NOT NULL DEFAULT 0,
 ADD COLUMN public_revision bigint NOT NULL DEFAULT 0, ADD COLUMN desk_revision bigint NOT NULL DEFAULT 0;
ALTER TABLE support_messages ADD COLUMN reply_to_id uuid REFERENCES support_messages(id) ON DELETE SET NULL,
 ADD COLUMN edited_at timestamptz, ADD COLUMN deleted_at timestamptz,
 ADD COLUMN revision integer NOT NULL DEFAULT 1, ADD COLUMN change_seq bigint NOT NULL DEFAULT 0,
 ADD COLUMN request_hash bytea;
-- Existing messages get a per-conversation sync position without changing their order.
UPDATE support_messages SET change_seq=seq;
UPDATE support_tickets SET change_seq=next_seq;
CREATE INDEX support_messages_changes ON support_messages(ticket_id,change_seq);
CREATE TABLE support_reactions (
 message_id uuid NOT NULL REFERENCES support_messages(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 emoji text NOT NULL CHECK(emoji IN ('👍','❤️','😂','😮','😢','🙏')),
 PRIMARY KEY(message_id,user_id)
);
ALTER TABLE support_attachments ADD COLUMN deleted_at timestamptz;
CREATE INDEX support_attachments_owner ON support_attachments(uploader_id,created_at);
CREATE TABLE support_file_gc (
 storage_key text PRIMARY KEY, created_at timestamptz NOT NULL DEFAULT now(),
 next_attempt_at timestamptz NOT NULL DEFAULT now(), attempts integer NOT NULL DEFAULT 0
);
CREATE FUNCTION support_queue_file_gc() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO support_file_gc(storage_key) VALUES(OLD.storage_key) ON CONFLICT DO NOTHING;
 RETURN OLD;
END $$;
CREATE TRIGGER support_attachment_delete_gc BEFORE DELETE ON support_attachments FOR EACH ROW EXECUTE FUNCTION support_queue_file_gc();
CREATE FUNCTION support_mark_file_gc() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.deleted_at IS NOT NULL AND OLD.deleted_at IS NULL THEN
   INSERT INTO support_file_gc(storage_key) VALUES(NEW.storage_key) ON CONFLICT DO NOTHING;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER support_attachment_mark_gc AFTER UPDATE OF deleted_at ON support_attachments FOR EACH ROW EXECUTE FUNCTION support_mark_file_gc();
DROP TRIGGER support_message_wakeup ON support_messages;
CREATE TRIGGER support_message_wakeup AFTER INSERT OR UPDATE ON support_messages FOR EACH STATEMENT EXECUTE FUNCTION support_wakeup();
CREATE TABLE support_rate_buckets (
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 kind text NOT NULL, bucket timestamptz NOT NULL, count integer NOT NULL,
 PRIMARY KEY(user_id,kind,bucket)
);
