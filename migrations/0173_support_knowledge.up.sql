CREATE TABLE support_articles (
 id uuid PRIMARY KEY,
 draft jsonb NOT NULL,
 published jsonb,
 revision integer NOT NULL DEFAULT 1,
 published_revision integer,
 published_at timestamptz,
 archived_at timestamptz,
 created_by uuid REFERENCES users(id) ON DELETE SET NULL,
 updated_by uuid REFERENCES users(id) ON DELETE SET NULL,
 updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK(revision>0),
 CHECK((published IS NULL AND published_revision IS NULL AND published_at IS NULL) OR (published IS NOT NULL AND published_revision IS NOT NULL AND published_revision>0 AND published_revision<=revision AND published_at IS NOT NULL)),
 CHECK(jsonb_typeof(draft)='object'),
 CHECK(published IS NULL OR jsonb_typeof(published)='object')
);
CREATE INDEX support_articles_published ON support_articles(published_at DESC,id DESC) WHERE published IS NOT NULL AND archived_at IS NULL;
ALTER TABLE support_messages ADD COLUMN advice_snapshot jsonb;
ALTER TABLE support_messages ADD CONSTRAINT support_advice_visibility CHECK(advice_snapshot IS NULL OR (jsonb_typeof(advice_snapshot)='object' AND COALESCE(advice_snapshot->>'audience' IN ('public','desk'),false) AND (internal OR advice_snapshot->>'audience'='public')));
