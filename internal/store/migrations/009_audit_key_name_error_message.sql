-- linguine migration 009: audit diagnostics — the human-readable key name
-- and the per-request failure reason. Source of truth: design/schema.dbml.
-- Statements are split on ';' by the migration runner (comment/string aware).
--
-- api_key_name is captured at request time from the already-authenticated
-- key (point-in-time truth; the dashboard reads "sciwand", not an 8-char
-- id). error_message carries the failure reason for 4xx/5xx rows — the same
-- text the client received — so an audit row explains its own status.
-- Both are nullable: success rows and rows predating this migration.

ALTER TABLE request_audit_logs ADD COLUMN api_key_name TEXT;

ALTER TABLE request_audit_logs ADD COLUMN error_message TEXT;
