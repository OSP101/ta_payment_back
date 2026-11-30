DROP TABLE support_incidents;
DROP TABLE support_activity;
DROP INDEX support_ticket_page;
ALTER TABLE support_tickets DROP COLUMN derived_article_id,DROP COLUMN feedback_at,DROP COLUMN feedback,DROP COLUMN rating,DROP COLUMN closed_at,DROP COLUMN cause,DROP COLUMN resolution,DROP COLUMN operations_revision,DROP COLUMN priority,DROP COLUMN category;
