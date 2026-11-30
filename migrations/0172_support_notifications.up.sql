-- Presence is a short-lived lease from a live, authenticated browser, not a login cookie.
CREATE TABLE support_presence (
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 client_id uuid NOT NULL,
 sound_ready boolean NOT NULL DEFAULT false,
 last_seen_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(user_id,session_id,client_id)
);
CREATE INDEX support_presence_recent ON support_presence(user_id,last_seen_at);
-- Routing metadata only. Chat bodies and attachment names never enter this queue.
CREATE TABLE support_delivery (
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 ticket_id uuid NOT NULL REFERENCES support_tickets(id) ON DELETE CASCADE,
 seq bigint NOT NULL DEFAULT 0,
 generation bigint NOT NULL DEFAULT 1,
 updated_at timestamptz NOT NULL DEFAULT now(),
 first_contact boolean NOT NULL DEFAULT true,
 pending boolean NOT NULL DEFAULT true,
 available_at timestamptz NOT NULL DEFAULT now()+interval '15 seconds',
 last_sent_at timestamptz,
 attempts integer NOT NULL DEFAULT 0,
 lease_token uuid,
 lease_until timestamptz,
 PRIMARY KEY(user_id,ticket_id)
);
CREATE INDEX support_delivery_due ON support_delivery(available_at) WHERE pending;
