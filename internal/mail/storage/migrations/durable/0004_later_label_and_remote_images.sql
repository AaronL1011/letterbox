ALTER TABLE workflow_overrides ADD COLUMN defer_label TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_overrides ADD COLUMN allow_remote_images INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_workflow_defer_due ON workflow_overrides(view, defer_until);
