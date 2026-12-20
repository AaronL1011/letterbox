ALTER TABLE messages ADD COLUMN defer_until TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN defer_label TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN sender_review_state TEXT NOT NULL DEFAULT 'none';
