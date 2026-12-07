-- Step 5 is additive. Never edit the already committed migration 001.
ALTER TABLE {{schema}}.web_runs
    ADD COLUMN prompt bytea,
    ADD COLUMN reason text CHECK (reason IS NULL OR reason IN ('model_stopped','max_turns','token_budget','duration_budget','budget','execution_error','user_canceled','executor_lost','persistence_unconfirmed')),
    ADD COLUMN started_at timestamptz,
    ADD COLUMN finished_at timestamptz;

CREATE TABLE {{schema}}.web_run_acceptances (
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    session_id text NOT NULL REFERENCES {{schema}}.web_sessions(id),
    idempotency_key text NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    run_id text NOT NULL,
    response bytea NOT NULL,
    accepted_at timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, user_id, session_id, idempotency_key),
    FOREIGN KEY (session_id, run_id) REFERENCES {{schema}}.web_runs(session_id, id)
);

-- This row serializes only bounded queue mutations, never model execution.
CREATE TABLE {{schema}}.web_queue_guard (
    singleton boolean PRIMARY KEY CHECK (singleton),
    turn bigint NOT NULL CHECK (turn >= 0)
);
INSERT INTO {{schema}}.web_queue_guard VALUES (true, 0);

CREATE TABLE {{schema}}.web_deployments (
    deployment_id text PRIMARY KEY,
    machine_id text NOT NULL,
    lock_id text NOT NULL,
    instance_id text NOT NULL,
    generation text NOT NULL,
    started_at timestamptz NOT NULL
);
CREATE TABLE {{schema}}.web_tenant_turns (
    deployment_id text NOT NULL REFERENCES {{schema}}.web_deployments(deployment_id),
    tenant_id text NOT NULL,
    last_served bigint NOT NULL CHECK (last_served >= 1),
    PRIMARY KEY (deployment_id, tenant_id)
);
CREATE INDEX web_runs_queue ON {{schema}}.web_runs (deployment_id, created_at, id) WHERE status = 'queued';
