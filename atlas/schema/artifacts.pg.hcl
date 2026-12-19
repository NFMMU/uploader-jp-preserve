table "artifacts" {
  schema = schema.public
  column "id" {
    type = uuid
    null = false
    default = sql("gen_random_uuid()")
  }
  column "title" {
    type = varchar(500)
    null = false
    collate = collation.case_insensitive
  }
  column "creator_name" {
    type = varchar(255)
    null = true
    collate = collation.case_insensitive
  }
  column "source_url" {
    type = text
    null = false
  }
  column "description" {
    type = text
    null = true
    collate = collation.case_insensitive
  }
  column "created_at" {
    type = timestamptz
    null = false
    default = sql("now()")
  }
  column "updated_at" {
    type = timestamptz
    null = false
    default = sql("now()")
  }
  column "deleted_at" {
    type = timestamptz
    null = true
  }
  column "published_at" {
    type = timestamptz
    null = true
  }
  column "rights_holder_ng" {
    type = boolean
    null = false
    default = false
  }
  primary_key {
    columns = [column.id]
  }
  index "artifacts_title_idx" {
    columns = [column.title]
  }
  index "artifacts_creator_name_idx" {
    columns = [column.creator_name]
  }
  index "artifacts_getuploader_source_path_uidx" {
    unique = true
    where = "source_url LIKE '/%' AND deleted_at IS NULL"
    columns = [column.source_url]
  }
  index "artifacts_deleted_at_idx" {
    columns = [column.deleted_at]
  }
  index "artifacts_published_at_idx" {
    columns = [column.published_at]
  }
}