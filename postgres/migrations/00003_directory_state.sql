-- +goose Up
CREATE TABLE IF NOT EXISTS groups.directory_state (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  revision bigint NOT NULL DEFAULT 1
);
INSERT INTO groups.directory_state(singleton, revision)
VALUES (true, 1)
ON CONFLICT (singleton) DO NOTHING;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION groups.bump_directory_state()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
  UPDATE groups.directory_state SET revision = revision + 1 WHERE singleton;
  RETURN NULL;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION groups.bump_directory_state() FROM PUBLIC;

DROP TRIGGER IF EXISTS groups_directory_state_upsert ON groups.records;
CREATE TRIGGER groups_directory_state_upsert
  AFTER INSERT OR UPDATE ON groups.records
  FOR EACH ROW
  WHEN (NEW.bucket = 'config' OR right(NEW.bucket, 8) = '/members' OR right(NEW.bucket, 10) = '/blacklist')
  EXECUTE FUNCTION groups.bump_directory_state();

DROP TRIGGER IF EXISTS groups_directory_state_delete ON groups.records;
CREATE TRIGGER groups_directory_state_delete
  AFTER DELETE ON groups.records
  FOR EACH ROW
  WHEN (OLD.bucket = 'config' OR right(OLD.bucket, 8) = '/members' OR right(OLD.bucket, 10) = '/blacklist')
  EXECUTE FUNCTION groups.bump_directory_state();

REVOKE ALL ON TABLE groups.directory_state FROM PUBLIC;
