CREATE TABLE {{schema}}.web_sessions (
    id text PRIMARY KEY,
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    created_at timestamptz NOT NULL,
    workdir text NOT NULL,
    model text NOT NULL,
    journal bytea NOT NULL,
    corpus_id text NOT NULL,
    corpus_version text NOT NULL,
    corpus_sha256 text NOT NULL,
    recovery_required boolean NOT NULL DEFAULT false,
    restart_from_run_id text,
    head_seq bigint NOT NULL CHECK (head_seq >= 1)
);
CREATE INDEX web_sessions_owner_page ON {{schema}}.web_sessions (tenant_id, user_id, created_at DESC, id DESC);

-- The execution/queue state machine is wired by step 5. These columns let the
-- storage adapter verify the bound executor on EVERY committed append.
CREATE TABLE {{schema}}.web_runs (
    id text PRIMARY KEY,
    session_id text NOT NULL REFERENCES {{schema}}.web_sessions(id),
    created_at timestamptz NOT NULL,
    status text NOT NULL CHECK (status IN ('queued','running','cancel_requested','succeeded','failed','canceled','interrupted')),
    version bigint NOT NULL CHECK (version >= 1),
    deployment_id text,
    instance_id text,
    generation text,
    before_seq bigint CHECK (before_seq >= 1),
    start_seq bigint CHECK (start_seq >= 2),
    end_seq bigint CHECK (end_seq >= 2),
    UNIQUE (session_id, id),
    CHECK ((start_seq IS NULL AND end_seq IS NULL) OR
           (before_seq IS NOT NULL AND start_seq IS NOT NULL AND end_seq IS NOT NULL
            AND start_seq > before_seq AND start_seq - before_seq = 1 AND end_seq >= start_seq)),
    CHECK (status <> 'queued' OR (before_seq IS NULL AND start_seq IS NULL AND end_seq IS NULL)),
    CHECK (status NOT IN ('running','cancel_requested') OR
           (deployment_id IS NOT NULL AND instance_id IS NOT NULL AND generation IS NOT NULL AND before_seq IS NOT NULL))
);
CREATE UNIQUE INDEX web_one_active_run ON {{schema}}.web_runs (session_id) WHERE status IN ('running','cancel_requested');
CREATE INDEX web_runs_session_page ON {{schema}}.web_runs (session_id, created_at DESC, id DESC);

CREATE TABLE {{schema}}.web_events (
    session_id text NOT NULL REFERENCES {{schema}}.web_sessions(id),
    seq bigint NOT NULL CHECK (seq >= 1),
    event_type text NOT NULL,
    ts timestamptz NOT NULL,
    data bytea NOT NULL,
    run_id text,
    PRIMARY KEY (session_id, seq),
    FOREIGN KEY (session_id, run_id) REFERENCES {{schema}}.web_runs(session_id, id),
    CHECK ((seq = 1 AND event_type = 'session/start' AND run_id IS NULL) OR
           (seq > 1 AND event_type <> 'session/start' AND run_id IS NOT NULL))
);

-- Pending records never expire into another creator automatically. Recovery
-- after the old process is confirmed stopped resolves them explicitly.
CREATE TABLE {{schema}}.web_session_creations (
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    idempotency_key text NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    token text NOT NULL,
    journal bytea,
    session_id text REFERENCES {{schema}}.web_sessions(id),
    response bytea,
    accepted_at timestamptz,
    PRIMARY KEY (tenant_id, user_id, idempotency_key),
    CHECK ((session_id IS NULL AND response IS NULL AND accepted_at IS NULL) OR
           (session_id IS NOT NULL AND response IS NOT NULL AND accepted_at IS NOT NULL AND journal IS NOT NULL))
);
