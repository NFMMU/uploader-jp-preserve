-- Soft-delete artifacts so a removed work disappears from the catalog while its
-- audit trail and history stay intact.
ALTER TABLE artifacts ADD COLUMN deleted_at timestamptz;
CREATE INDEX artifacts_deleted_at_idx ON artifacts (deleted_at);

-- The uploader-root uniqueness only applies to live rows, so a deleted work can
-- be registered again from the same uploader page.
DROP INDEX artifacts_getuploader_source_path_uidx;
CREATE UNIQUE INDEX artifacts_getuploader_source_path_uidx
	ON artifacts (source_url)
	WHERE source_url LIKE '/%' AND deleted_at IS NULL;
