-- Source evidence can retire independently of a pending submission.
CREATE TABLE {{schema}}.web_mock_workflows (
    run_id text PRIMARY KEY,
    deployment_id text NOT NULL,
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    capability text NOT NULL,
    workflow_id text NOT NULL UNIQUE,
    payload bytea NOT NULL CHECK (octet_length(payload) BETWEEN 2 AND 4096),
    metadata bytea NOT NULL CHECK (octet_length(metadata) BETWEEN 2 AND 8192),
    status text NOT NULL,
    intent_id text UNIQUE,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((status='awaiting_confirmation' AND intent_id IS NULL) OR
           (status IN ('confirmed','submission_unknown','mock_booked') AND intent_id IS NOT NULL))
);
CREATE INDEX web_mock_owner ON {{schema}}.web_mock_workflows(deployment_id,tenant_id,user_id);

-- Simulated supplier: a distinct commit, keyed by the original intent.
CREATE TABLE {{schema}}.web_mock_receipts (
    intent_id text PRIMARY KEY REFERENCES {{schema}}.web_mock_workflows(intent_id) ON DELETE CASCADE,
    workflow_id text NOT NULL,
    payload bytea NOT NULL CHECK (octet_length(payload) BETWEEN 2 AND 4096),
    receipt bytea NOT NULL CHECK (octet_length(receipt) BETWEEN 2 AND 2048),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
