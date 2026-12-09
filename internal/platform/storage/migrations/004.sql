-- Short, indexed top-N reads for live state. Running/cancel_requested has its
-- own unique partial index already. Never scan old terminal rows for a queue.
CREATE INDEX web_runs_live_queue ON {{schema}}.web_runs (session_id, created_at, id) WHERE status = 'queued';
CREATE INDEX web_runs_latest_finished ON {{schema}}.web_runs (session_id, finished_at DESC, id DESC) WHERE status IN ('succeeded','failed','canceled','interrupted');
