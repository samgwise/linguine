-- linguine migration 005: provider attribution for node model catalogs.
-- A worker may run several engines (e.g. Ollama and whisper.cpp); each
-- catalog row now records which configured engine claims the model.
-- Source of truth: design/schema.dbml. Statements are split on ';' by the
-- migration runner (comment/string aware).

ALTER TABLE node_model_catalogs ADD COLUMN provider TEXT NOT NULL DEFAULT '';

DROP INDEX IF EXISTS idx_node_model_catalogs_unique;
CREATE UNIQUE INDEX idx_node_model_catalogs_unique ON node_model_catalogs(node_id, provider, model_name);
