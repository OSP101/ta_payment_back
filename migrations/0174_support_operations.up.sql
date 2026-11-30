ALTER TABLE support_tickets
 ADD COLUMN category text NOT NULL DEFAULT 'general' CHECK(category IN ('general','account','request','worklog','payment','technical')),
 ADD COLUMN priority text NOT NULL DEFAULT 'normal' CHECK(priority IN ('normal','high','urgent')),
 ADD COLUMN operations_revision integer NOT NULL DEFAULT 1,
 ADD COLUMN resolution text NOT NULL DEFAULT '' CHECK(char_length(resolution)<=3000),
 ADD COLUMN cause text NOT NULL DEFAULT '' CHECK(char_length(cause)<=1200),
 ADD COLUMN closed_at timestamptz,
 ADD COLUMN rating integer CHECK(rating BETWEEN 1 AND 5),
 ADD COLUMN feedback text NOT NULL DEFAULT '' CHECK(char_length(feedback)<=1000),
 ADD COLUMN feedback_at timestamptz,
 ADD COLUMN derived_article_id uuid REFERENCES support_articles(id) ON DELETE SET NULL;
CREATE INDEX support_ticket_page ON support_tickets(updated_at DESC,id DESC);
CREATE TABLE support_activity (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 ticket_id uuid NOT NULL REFERENCES support_tickets(id) ON DELETE CASCADE,
 actor_id uuid REFERENCES users(id) ON DELETE SET NULL,
 action text NOT NULL,
 at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX support_activity_ticket ON support_activity(ticket_id,id DESC);
CREATE TABLE support_incidents (
 id uuid PRIMARY KEY,
 title text NOT NULL CHECK(char_length(title) BETWEEN 1 AND 160),
 body text NOT NULL CHECK(char_length(body) BETWEEN 1 AND 3000),
 status text NOT NULL CHECK(status IN ('investigating','monitoring','resolved')),
 revision integer NOT NULL DEFAULT 1,
 created_by uuid REFERENCES users(id) ON DELETE SET NULL,
 updated_at timestamptz NOT NULL DEFAULT now(),
 created_at timestamptz NOT NULL DEFAULT now()
);
