-- Hints, not an event log: delivery occurs on COMMIT; duplicate (channel, SID)
-- pairs within a transaction are folded by PostgreSQL. Never publish a row.
CREATE FUNCTION {{schema}}.web_replay_hint() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    PERFORM pg_catalog.pg_notify('{{replay_channel}}', NEW.session_id);
    RETURN NULL;
END;
$$;

CREATE TRIGGER web_event_replay_hint AFTER INSERT ON {{schema}}.web_events
FOR EACH ROW EXECUTE FUNCTION {{schema}}.web_replay_hint();
CREATE TRIGGER web_run_replay_hint AFTER INSERT OR UPDATE OF version ON {{schema}}.web_runs
FOR EACH ROW EXECUTE FUNCTION {{schema}}.web_replay_hint();
