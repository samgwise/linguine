-- linguine migration 007: model aliases — router-owned public names for
-- fleet models. Engines like llama-server expose models by filesystem path;
-- an alias gives clients a short, privacy-preserving name to call. The
-- mapping is operator-owned (CLI + dashboard): a worker can neither mint an
-- alias nor influence what one means. The target is an advertised model
-- name (not a table row), so there is no foreign key. Source of truth:
-- design/schema.dbml. Statements are split on ';' by the migration runner
-- (comment/string aware).

CREATE TABLE model_aliases (
    alias      TEXT PRIMARY KEY NOT NULL,
    model      TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX idx_model_aliases_model ON model_aliases(model);
