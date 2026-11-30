CREATE TABLE support_agents (
    user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    granted_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE support_tickets (
    id uuid PRIMARY KEY,
    requester_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id uuid NOT NULL,
    title text NOT NULL CHECK (char_length(title) BETWEEN 1 AND 160),
    context_path text NOT NULL DEFAULT '',
    status text NOT NULL DEFAULT 'new' CHECK (status IN ('new','working','waiting','resolved','closed')),
    assignee_id uuid REFERENCES users(id) ON DELETE SET NULL,
    next_seq bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(requester_id,client_id)
);
CREATE INDEX support_tickets_requester ON support_tickets(requester_id,updated_at DESC);
CREATE INDEX support_tickets_queue ON support_tickets(status,updated_at DESC);
CREATE TABLE support_messages (
    id uuid PRIMARY KEY,
    ticket_id uuid NOT NULL REFERENCES support_tickets(id) ON DELETE CASCADE,
    sender_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id uuid NOT NULL,
    seq bigint NOT NULL,
    body text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 8000),
    internal boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(ticket_id,seq),
    UNIQUE(ticket_id,sender_id,client_id)
);
CREATE TABLE support_reads (
    ticket_id uuid NOT NULL REFERENCES support_tickets(id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    seq bigint NOT NULL DEFAULT 0,
    PRIMARY KEY(ticket_id,user_id)
);
CREATE TABLE support_attachments (
    id uuid PRIMARY KEY,
    ticket_id uuid NOT NULL REFERENCES support_tickets(id) ON DELETE CASCADE,
    uploader_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    message_id uuid REFERENCES support_messages(id) ON DELETE CASCADE,
    storage_key text NOT NULL,
    filename text NOT NULL,
    mime text NOT NULL,
    size_bytes bigint NOT NULL CHECK(size_bytes BETWEEN 1 AND 10485760),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX support_attachments_message ON support_attachments(message_id);
-- Notification is a wakeup only. Clients always recover from durable rows.
CREATE FUNCTION support_wakeup() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('support_changed','');
    RETURN NULL;
END $$;
CREATE TRIGGER support_ticket_wakeup AFTER INSERT OR UPDATE OR DELETE ON support_tickets FOR EACH STATEMENT EXECUTE FUNCTION support_wakeup();
CREATE TRIGGER support_message_wakeup AFTER INSERT ON support_messages FOR EACH STATEMENT EXECUTE FUNCTION support_wakeup();
CREATE TRIGGER support_read_wakeup AFTER INSERT OR UPDATE ON support_reads FOR EACH STATEMENT EXECUTE FUNCTION support_wakeup();
CREATE TRIGGER support_agent_wakeup AFTER INSERT OR DELETE ON support_agents FOR EACH STATEMENT EXECUTE FUNCTION support_wakeup();
