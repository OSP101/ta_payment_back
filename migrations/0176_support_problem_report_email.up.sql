-- Routing metadata only: never copy report bodies or attachment contents into mail jobs.
CREATE TABLE support_problem_report_email (
 message_id uuid PRIMARY KEY REFERENCES support_messages(id) ON DELETE CASCADE,
 ticket_id uuid NOT NULL REFERENCES support_tickets(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now(),
 available_at timestamptz NOT NULL DEFAULT now(),
 attempts integer NOT NULL DEFAULT 0,
 sent_at timestamptz,
 lease_token uuid,
 lease_until timestamptz
);
CREATE INDEX support_problem_report_email_due ON support_problem_report_email(available_at) WHERE sent_at IS NULL;
