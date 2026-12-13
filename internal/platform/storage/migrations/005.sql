-- Persisted cross-medium deletion intent. The row remains until the workspace
-- files are removed and the owning session rows can be deleted atomically.
CREATE TABLE {{schema}}.web_session_deletions (
    session_id text PRIMARY KEY REFERENCES {{schema}}.web_sessions(id),
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    journal bytea NOT NULL,
    created_at timestamptz NOT NULL
);
CREATE INDEX web_session_deletions_owner ON {{schema}}.web_session_deletions (tenant_id, user_id, session_id);
