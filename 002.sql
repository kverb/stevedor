CREATE TABLE IF NOT EXISTS rutter_attempts(
 id INTEGER PRIMARY KEY, origin TEXT NOT NULL, attempt TEXT NOT NULL, generation INTEGER NOT NULL,
 request_id INTEGER NOT NULL, original_language TEXT NOT NULL DEFAULT '', nzb TEXT, phase TEXT NOT NULL DEFAULT 'claim',
 job INTEGER UNIQUE REFERENCES jobs(id), reason TEXT NOT NULL DEFAULT '',
 reached INTEGER NOT NULL DEFAULT 0, sent INTEGER NOT NULL DEFAULT 0,
 retries INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL DEFAULT 0,
 UNIQUE(origin,attempt,generation));
CREATE INDEX IF NOT EXISTS rutter_due ON rutter_attempts(origin,due)
 WHERE phase NOT IN ('done','fenced');

-- Persist progress in the same transaction as the job event. Reopening
-- scratch or resuming a paused job can revisit earlier pipeline stages.
CREATE TRIGGER IF NOT EXISTS rutter_progress AFTER UPDATE OF state ON jobs BEGIN
 UPDATE rutter_attempts SET reached=max(reached, CASE new.state
  WHEN 'download' THEN 1 WHEN 'verify' THEN 2 WHEN 'par2_verify' THEN 2
  WHEN 'extract' THEN 2 WHEN 'package' THEN 3 WHEN 'upload' THEN 4
  WHEN 'committing' THEN 5 ELSE 0 END)
 WHERE job=new.id;
END;

CREATE TABLE IF NOT EXISTS queue_control(
 remote_id INTEGER PRIMARY KEY REFERENCES rutter_attempts(id) ON DELETE CASCADE,
 version INTEGER NOT NULL, rank INTEGER NOT NULL, paused INTEGER NOT NULL,
 immediate INTEGER NOT NULL);
