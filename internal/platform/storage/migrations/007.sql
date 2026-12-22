-- No cleanup on upgrade. A NULL marker always requires the original interval.
ALTER TABLE {{schema}}.web_business_budgets
    ADD COLUMN archived_at timestamptz,
    ADD COLUMN archived_head bigint,
    ADD COLUMN purge_after timestamptz,
    ADD CHECK ((archived_at IS NULL AND archived_head IS NULL AND purge_after IS NULL) OR
        (archived_at IS NOT NULL AND archived_head IS NOT NULL AND archived_head >= 1 AND purge_after IS NOT NULL));
CREATE INDEX web_business_hot ON {{schema}}.web_business_budgets(deployment_id,tenant_id,user_id) WHERE archived_at IS NULL;

CREATE TABLE {{schema}}.web_business_usage (
    session_id text NOT NULL REFERENCES {{schema}}.web_business_budgets(session_id),
    run_id text PRIMARY KEY,
    run_version bigint NOT NULL CHECK (run_version > 0),
    before_seq bigint, start_seq bigint, end_seq bigint,
    completeness text NOT NULL CHECK (completeness IN ('unknown','partial')),
    prompt_tokens bigint, completion_tokens bigint,
    FOREIGN KEY (session_id,run_id) REFERENCES {{schema}}.web_runs(session_id,id),
    CHECK ((completeness='unknown' AND prompt_tokens IS NULL AND completion_tokens IS NULL) OR
           (completeness='partial' AND prompt_tokens IS NOT NULL AND prompt_tokens >= 0
            AND completion_tokens IS NOT NULL AND completion_tokens >= 0))
);

-- v6 cards cannot be used as preparation inputs. Only the trusted verifier
-- may supply a new snapshot in the original publication transaction.
ALTER TABLE {{schema}}.web_business_results ADD COLUMN preparation_v1 bytea,
    ADD CHECK (preparation_v1 IS NULL OR (business_stage=2 AND octet_length(preparation_v1) BETWEEN 2 AND 4096));

-- Old run requests are bound to a never-reused session ID. Creation keys
-- need a separate fence once their session is purged.
CREATE TABLE {{schema}}.web_business_retired (
    tenant_id text NOT NULL, user_id text NOT NULL,
    idempotency_key text NOT NULL, fingerprint bytea NOT NULL CHECK (octet_length(fingerprint)=32),
    deployment_id text NOT NULL REFERENCES {{schema}}.web_deployments(deployment_id),
    session_id text UNIQUE NOT NULL, expires_at timestamptz NOT NULL,
    PRIMARY KEY (tenant_id,user_id,idempotency_key)
);
CREATE INDEX web_business_retired_expiry ON {{schema}}.web_business_retired(deployment_id,expires_at);
