-- linguine migration 011: capability profiles — the registry behind the
-- ingress's requirements-based routing (vision.md §5). A client sends either
-- `model` (exact) or `requirements`; a profile maps that request to an
-- ordered candidate model list, and the §3 balancer picks the cheapest node
-- across the union of nodes claiming any candidate. `candidates` is a JSON
-- array (order is the tie-break preference); `capabilities` is a JSON object
-- of capability flags (e.g. {"coding": true, "vision": false}) that
-- flag-shaped requirements match against — the first profile (creation
-- order) whose capabilities agree with every requested key wins;
-- `constraints` is a JSON object reserved for candidate-side filtering
-- (e.g. min_context) once the catalog carries model metadata. Rows are
-- operator-authored (admin CLI now, dashboard later). Source of truth:
-- design/schema.dbml. Statements are split on ';' by the migration runner.

CREATE TABLE capability_profiles (
    profile      TEXT PRIMARY KEY NOT NULL,
    candidates   TEXT NOT NULL,
    capabilities TEXT NOT NULL DEFAULT '{}',
    constraints  TEXT NOT NULL DEFAULT '{}',
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
