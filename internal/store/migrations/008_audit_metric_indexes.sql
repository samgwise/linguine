-- linguine migration 008: metrics aggregation indexes. Source of truth:
-- design/schema.dbml. Covers the per-model and per-API-key group-by queries
-- the admin metrics page runs over request_audit_logs.

CREATE INDEX idx_audit_logs_model ON request_audit_logs(model_served, created_at);
CREATE INDEX idx_audit_logs_api_key ON request_audit_logs(api_key_id, created_at);
