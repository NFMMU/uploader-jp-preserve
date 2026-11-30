ALTER TABLE artifacts ADD COLUMN published_at timestamptz;

CREATE INDEX artifacts_published_at_idx ON artifacts (published_at);
