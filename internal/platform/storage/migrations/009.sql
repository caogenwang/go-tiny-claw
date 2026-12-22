-- v8 rows are unselected workflows. A selected workflow retains its original
-- grant independently of source retirement, never a refreshed grant.
ALTER TABLE {{schema}}.web_mock_workflows
    ADD COLUMN grant_binding bytea CHECK (octet_length(grant_binding) BETWEEN 2 AND 1024),
    DROP CONSTRAINT web_mock_workflows_check,
    ADD CONSTRAINT web_mock_workflow_state CHECK (
        (status='awaiting_confirmation' AND intent_id IS NULL) OR
        (intent_id IS NOT NULL AND (
            status IN ('confirmed','submission_unknown') OR
            (status='mock_booked' AND grant_binding IS NULL) OR
            (status='mock_submitted' AND grant_binding IS NOT NULL))));

-- No raw material, grant, or receipt. A second precheck of a previously
-- submitted revision must not acquire another send even after workflow GC.
CREATE TABLE {{schema}}.web_mock_submission_keys (
    fingerprint bytea PRIMARY KEY CHECK (octet_length(fingerprint)=32)
);
