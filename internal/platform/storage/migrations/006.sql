-- Explicit upgrade only. Existing workspace and Run rows retain chat semantics.
CREATE TABLE {{schema}}.web_business_conversations (
    id text PRIMARY KEY,
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    created_at timestamptz NOT NULL,
    UNIQUE (tenant_id, user_id, id)
);

ALTER TABLE {{schema}}.web_sessions
    ADD COLUMN kind text NOT NULL DEFAULT 'chat',
    ADD COLUMN conversation_id text,
    ADD COLUMN business_workdir text,
    ALTER COLUMN workdir DROP NOT NULL,
    ALTER COLUMN journal DROP NOT NULL,
    ALTER COLUMN corpus_id DROP NOT NULL,
    ALTER COLUMN corpus_version DROP NOT NULL,
    ALTER COLUMN corpus_sha256 DROP NOT NULL,
    ADD UNIQUE (id, kind),
    ADD UNIQUE (tenant_id, user_id, id, conversation_id),
    ADD FOREIGN KEY (tenant_id, user_id, conversation_id)
        REFERENCES {{schema}}.web_business_conversations (tenant_id, user_id, id),
    ADD CHECK (
        (kind='chat' AND conversation_id IS NULL AND business_workdir IS NULL AND workdir IS NOT NULL
         AND journal IS NOT NULL AND corpus_id IS NOT NULL AND corpus_version IS NOT NULL AND corpus_sha256 IS NOT NULL)
        OR
        (kind='business' AND conversation_id IS NOT NULL AND business_workdir IS NOT NULL AND workdir IS NULL
         AND journal IS NULL AND corpus_id IS NULL AND corpus_version IS NULL AND corpus_sha256 IS NULL AND restart_from_run_id IS NULL)
    );
CREATE INDEX web_chat_startup ON {{schema}}.web_sessions (id) WHERE kind='chat';
CREATE INDEX web_business_session_page ON {{schema}}.web_sessions
    (tenant_id,user_id,conversation_id,created_at DESC,id DESC) WHERE kind='business';

CREATE TABLE {{schema}}.web_business_budgets (
    session_id text PRIMARY KEY,
    session_kind text NOT NULL DEFAULT 'business' CHECK (session_kind='business'),
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    conversation_id text NOT NULL,
    deployment_id text NOT NULL REFERENCES {{schema}}.web_deployments(deployment_id),
    accepted_at timestamptz,
    deadline timestamptz,
    root_tokens integer NOT NULL CHECK (root_tokens BETWEEN 4 AND 360000),
    route_tokens integer NOT NULL CHECK (route_tokens BETWEEN 2 AND 120000),
    readonly_tokens integer NOT NULL CHECK (readonly_tokens BETWEEN 2 AND 240000),
    root_calls integer NOT NULL CHECK (root_calls BETWEEN 2 AND 3),
    route_calls integer NOT NULL CHECK (route_calls=1),
    readonly_calls integer NOT NULL CHECK (readonly_calls BETWEEN 1 AND 2),
    reserved_bytes integer NOT NULL DEFAULT 4194304 CHECK (reserved_bytes=4194304),
    UNIQUE (session_id, deployment_id),
    FOREIGN KEY (session_id,session_kind) REFERENCES {{schema}}.web_sessions(id,kind),
    FOREIGN KEY (tenant_id,user_id,session_id,conversation_id)
        REFERENCES {{schema}}.web_sessions(tenant_id,user_id,id,conversation_id),
    CHECK (readonly_tokens <= root_tokens-route_tokens AND readonly_calls <= root_calls-route_calls),
    CHECK ((accepted_at IS NULL AND deadline IS NULL) OR
           (accepted_at IS NOT NULL AND deadline IS NOT NULL AND deadline > accepted_at AND deadline <= accepted_at+interval '5 minutes'))
);
CREATE INDEX web_business_reservation ON {{schema}}.web_business_budgets(deployment_id,tenant_id,user_id);

ALTER TABLE {{schema}}.web_runs
    ADD COLUMN session_kind text NOT NULL DEFAULT 'chat',
    ADD COLUMN business_stage smallint NOT NULL DEFAULT 0,
    ADD COLUMN business_budget_session text,
    ADD COLUMN parent_run_id text,
    ADD COLUMN parent_stage smallint,
    ADD COLUMN capability text,
    ADD COLUMN capability_version bigint,
    ADD COLUMN business_binding bytea,
    ADD COLUMN business_draft bytea,
    ADD COLUMN selection_requested boolean NOT NULL DEFAULT false,
    ADD COLUMN business_resource_key text,
    ADD COLUMN business_grant_version bigint,
    ADD COLUMN business_resource_version text,
    ADD COLUMN business_policy_version text,
    ADD COLUMN business_deadline timestamptz,
    ADD UNIQUE (session_id,id,business_stage),
    ADD UNIQUE (session_id,id,deployment_id,instance_id,generation),
    ADD FOREIGN KEY (session_id,session_kind) REFERENCES {{schema}}.web_sessions(id,kind),
    ADD FOREIGN KEY (business_budget_session,deployment_id) REFERENCES {{schema}}.web_business_budgets(session_id,deployment_id),
    ADD FOREIGN KEY (session_id,parent_run_id,parent_stage) REFERENCES {{schema}}.web_runs(session_id,id,business_stage),
    ADD CHECK (
        (session_kind='chat' AND business_stage=0 AND business_budget_session IS NULL AND business_deadline IS NULL
         AND parent_run_id IS NULL AND parent_stage IS NULL AND capability IS NULL AND capability_version IS NULL
         AND business_binding IS NULL AND business_draft IS NULL AND NOT selection_requested)
        OR
        (session_kind='business' AND business_budget_session IS NOT NULL AND business_budget_session=session_id
         AND deployment_id IS NOT NULL AND business_deadline IS NOT NULL AND
         ((business_stage=1 AND parent_run_id IS NULL AND parent_stage IS NULL AND business_binding IS NULL)
          OR (business_stage=2 AND parent_run_id IS NOT NULL AND parent_stage IS NOT NULL AND parent_stage=1
              AND capability IS NOT NULL AND business_binding IS NOT NULL AND business_draft IS NULL)))
    ),
    ADD CHECK ((capability IS NULL AND capability_version IS NULL) OR
        (capability IS NOT NULL AND capability ~ '^[a-z][a-z0-9_]{0,63}$'
         AND capability_version IS NOT NULL AND capability_version BETWEEN 1 AND 4294967295)),
    ADD CHECK (octet_length(business_binding) <= 4096 AND octet_length(business_draft) <= 2048),
    ADD CHECK ((business_resource_key IS NULL AND business_grant_version IS NULL AND business_resource_version IS NULL AND business_policy_version IS NULL)
        OR (selection_requested AND capability IS NOT NULL AND business_resource_key IS NOT NULL AND business_resource_key ~ '^[A-Za-z0-9_.-]{1,128}$'
            AND business_grant_version IS NOT NULL AND business_grant_version>0 AND business_resource_version IS NOT NULL
            AND business_resource_version ~ '^[A-Za-z0-9_.-]{1,128}$' AND business_policy_version IS NOT NULL
            AND business_policy_version ~ '^[A-Za-z0-9_.-]{1,128}$'));
CREATE UNIQUE INDEX web_business_one_stage ON {{schema}}.web_runs(session_id,business_stage) WHERE business_stage<>0;
CREATE INDEX web_business_active ON {{schema}}.web_runs(deployment_id,id)
    WHERE session_kind='business' AND status IN ('queued','running','cancel_requested');
CREATE INDEX web_business_expiry ON {{schema}}.web_runs(deployment_id,business_deadline,id)
    WHERE session_kind='business' AND status='queued';

CREATE TABLE {{schema}}.web_business_creations (
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    idempotency_key text NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint)=32),
    session_id text NOT NULL,
    conversation_id text NOT NULL,
    PRIMARY KEY (tenant_id,user_id,idempotency_key),
    UNIQUE (session_id),
    FOREIGN KEY (tenant_id,user_id,session_id,conversation_id)
        REFERENCES {{schema}}.web_sessions(tenant_id,user_id,id,conversation_id),
    FOREIGN KEY (session_id) REFERENCES {{schema}}.web_business_budgets(session_id)
);

CREATE TABLE {{schema}}.web_business_drafts (
    version text PRIMARY KEY,
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    conversation_id text NOT NULL,
    session_id text NOT NULL UNIQUE,
    capability text NOT NULL CHECK (capability ~ '^[a-z][a-z0-9_]{0,63}$'),
    capability_version bigint NOT NULL CHECK (capability_version BETWEEN 1 AND 4294967295),
    data bytea NOT NULL CHECK (octet_length(data) BETWEEN 2 AND 2048),
    consumed_by text UNIQUE,
    FOREIGN KEY (tenant_id,user_id,session_id,conversation_id)
        REFERENCES {{schema}}.web_sessions(tenant_id,user_id,id,conversation_id),
    FOREIGN KEY (tenant_id,user_id,consumed_by,conversation_id)
        REFERENCES {{schema}}.web_sessions(tenant_id,user_id,id,conversation_id),
    FOREIGN KEY (session_id) REFERENCES {{schema}}.web_business_budgets(session_id),
    FOREIGN KEY (consumed_by) REFERENCES {{schema}}.web_business_budgets(session_id),
    CHECK (consumed_by IS NULL OR consumed_by<>session_id)
);

CREATE TABLE {{schema}}.web_business_grants (
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    capability text NOT NULL CHECK (capability ~ '^[a-z][a-z0-9_]{0,63}$'),
    resource_key text NOT NULL CHECK (resource_key ~ '^[A-Za-z0-9_.-]{1,128}$'),
    allowed boolean NOT NULL,
    grant_version bigint NOT NULL CHECK (grant_version>0),
    resource_version text NOT NULL CHECK (resource_version ~ '^[A-Za-z0-9_.-]{1,128}$'),
    policy_version text NOT NULL CHECK (policy_version ~ '^[A-Za-z0-9_.-]{1,128}$'),
    PRIMARY KEY (tenant_id,user_id,capability,resource_key)
);

CREATE FUNCTION {{schema}}.web_business_grant_monotone() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN RAISE EXCEPTION 'business grants cannot be deleted'; END IF;
    IF (NEW.tenant_id,NEW.user_id,NEW.capability,NEW.resource_key) IS DISTINCT FROM
       (OLD.tenant_id,OLD.user_id,OLD.capability,OLD.resource_key) OR NEW.grant_version<=OLD.grant_version THEN
        RAISE EXCEPTION 'business grant key or version is invalid';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER web_business_grant_monotone BEFORE UPDATE OR DELETE ON {{schema}}.web_business_grants
    FOR EACH ROW EXECUTE FUNCTION {{schema}}.web_business_grant_monotone();

CREATE TABLE {{schema}}.web_business_results (
    session_id text NOT NULL,
    run_id text PRIMARY KEY,
    business_stage smallint NOT NULL CHECK (business_stage IN (1,2)),
    result bytea NOT NULL CHECK (octet_length(result) BETWEEN 2 AND 8192),
    FOREIGN KEY (session_id,run_id,business_stage) REFERENCES {{schema}}.web_runs(session_id,id,business_stage)
);

CREATE TABLE {{schema}}.web_business_allocations (
    id text PRIMARY KEY,
    session_id text NOT NULL,
    run_id text NOT NULL UNIQUE,
    deployment_id text NOT NULL,
    instance_id text NOT NULL,
    generation text NOT NULL,
    FOREIGN KEY (session_id,run_id,deployment_id,instance_id,generation)
        REFERENCES {{schema}}.web_runs(session_id,id,deployment_id,instance_id,generation)
);
CREATE INDEX web_business_allocations_deployment ON {{schema}}.web_business_allocations(deployment_id,id);
