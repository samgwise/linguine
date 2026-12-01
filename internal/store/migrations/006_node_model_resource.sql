-- linguine migration 006: managed inference resources. Catalog rows may now
-- record which managed resource claims the model and that resource's
-- lifecycle state, so the dashboard can distinguish always-on capabilities
-- from demand-activatable ones. Resource lifecycle state itself stays
-- in-memory on the router (volatile telemetry, like VRAM); only the
-- capability inventory is persisted. Source of truth: design/schema.dbml.
-- Statements are split on ';' by the migration runner (comment/string aware).

ALTER TABLE node_model_catalogs ADD COLUMN resource TEXT;
ALTER TABLE node_model_catalogs ADD COLUMN state TEXT;
