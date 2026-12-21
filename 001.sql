PRAGMA journal_mode=WAL;
CREATE TABLE IF NOT EXISTS jobs(
 id INTEGER PRIMARY KEY, acquisition TEXT NOT NULL, attempt TEXT NOT NULL, generation INTEGER NOT NULL,
 revision INTEGER NOT NULL, priority INTEGER NOT NULL, fingerprint TEXT NOT NULL, parity TEXT NOT NULL,
 nzb BLOB NOT NULL, state TEXT DEFAULT 'queued', reason TEXT DEFAULT '', created INTEGER DEFAULT(unixepoch()),
 UNIQUE(attempt,generation));
CREATE TABLE IF NOT EXISTS commands(token TEXT PRIMARY KEY,result TEXT);
CREATE TABLE IF NOT EXISTS parts(job INTEGER,num INTEGER,start INTEGER,end INTEGER,total INTEGER,crc INTEGER,whole INTEGER,PRIMARY KEY(job,num));
CREATE INDEX IF NOT EXISTS ranges ON parts(job,start);
CREATE TABLE IF NOT EXISTS receipts(job INTEGER,name TEXT,digest TEXT,bytes INTEGER,PRIMARY KEY(job,name));
CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY,job INTEGER,utc INTEGER DEFAULT(unixepoch()),kind TEXT,reason TEXT,acked INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS library(acquisition TEXT PRIMARY KEY,job INTEGER UNIQUE,prefix TEXT,manifest TEXT);
CREATE TRIGGER IF NOT EXISTS transition AFTER UPDATE OF state ON jobs BEGIN
 INSERT INTO events(job,kind,reason) VALUES(new.id,new.state,new.reason);
END;
CREATE VIEW IF NOT EXISTS snapshot AS SELECT id,acquisition,attempt,generation,revision,priority,state,reason,fingerprint,created,
 (SELECT sum(end-start) FROM parts WHERE job=id OR job BETWEEN -(id*2048+1000) AND -(id*2048+1)) decoded,
 (SELECT sum(bytes) FROM receipts WHERE job=id) uploaded FROM jobs;
CREATE UNIQUE INDEX IF NOT EXISTS active_acquisition ON jobs(acquisition) WHERE state NOT IN ('failed','cancelled');
CREATE TABLE IF NOT EXISTS decisions(
 acquisition TEXT, rank INTEGER, attempt TEXT UNIQUE, indexer TEXT, features TEXT, rejection TEXT,
 fingerprint TEXT, parity TEXT, nzb BLOB, shadow REAL, PRIMARY KEY(acquisition,rank));
CREATE TABLE IF NOT EXISTS counters(job INTEGER PRIMARY KEY, wire INTEGER DEFAULT 0,retries INTEGER DEFAULT 0,
 missing INTEGER DEFAULT 0, corrupt INTEGER DEFAULT 0, parity_bytes INTEGER DEFAULT 0);
CREATE VIEW IF NOT EXISTS history AS
 SELECT d.acquisition,d.rank,d.attempt,d.indexer,d.features,d.rejection,d.fingerprint,d.parity,d.shadow,
 j.generation,j.state,j.reason,j.created,c.wire,c.retries,c.missing,c.corrupt,c.parity_bytes
 FROM decisions d LEFT JOIN jobs j ON j.attempt=d.attempt LEFT JOIN counters c ON c.job=j.id;
CREATE VIEW IF NOT EXISTS report AS
 WITH a AS (SELECT acquisition,min(id) first,min(created) requested,max(id) last,
 sum(CASE WHEN state='failed' THEN coalesce(wire,0) ELSE 0 END) wasted
 FROM jobs LEFT JOIN counters ON job=id GROUP BY acquisition)
 SELECT a.acquisition,requested,f.state='complete' first_success,l.state='complete' eventual_success,
 l.state,l.reason,wasted,(SELECT max(utc) FROM events WHERE job=l.id AND kind='complete')-requested playable_seconds
 FROM a JOIN jobs f ON f.id=a.first JOIN jobs l ON l.id=a.last;
CREATE TABLE IF NOT EXISTS legacy(attempt TEXT PRIMARY KEY, acquisition TEXT, result TEXT);
CREATE TRIGGER IF NOT EXISTS guard_native BEFORE INSERT ON jobs
 WHEN EXISTS(SELECT 1 FROM legacy WHERE attempt=new.attempt OR acquisition=new.acquisition)
 BEGIN SELECT RAISE(ABORT,'legacy dispatch exists'); END;
CREATE TRIGGER IF NOT EXISTS guard_legacy BEFORE INSERT ON legacy
 WHEN EXISTS(SELECT 1 FROM decisions WHERE attempt=new.attempt OR acquisition=new.acquisition)
 BEGIN SELECT RAISE(ABORT,'native dispatch exists'); END;
CREATE TABLE IF NOT EXISTS packaged(job INTEGER PRIMARY KEY, manifest TEXT NOT NULL);
CREATE VIEW IF NOT EXISTS stages AS
 SELECT job,kind,utc,lead(utc) OVER(PARTITION BY job ORDER BY seq)-utc seconds,reason FROM events;
CREATE VIEW IF NOT EXISTS summary AS
 WITH times AS (SELECT playable_seconds, row_number() OVER(ORDER BY playable_seconds) AS idx,
 count(*) OVER() AS total FROM report WHERE eventual_success=1)
 SELECT count(*) acquisitions,coalesce(sum(first_success),0) first_successes,
 coalesce(sum(eventual_success),0) eventual_successes,
 count(*) FILTER(WHERE state='cancelled') cancelled,
 count(*) FILTER(WHERE state NOT IN ('failed','complete','cancelled')) unresolved,
 count(*) FILTER(WHERE state='failed' AND reason IN ('gateway_unavailable','authentication_failed','throttled','upload_failed')) infrastructure,
 count(*) FILTER(WHERE state='failed') failed,
 sum(wasted)/1e9/nullif(sum(eventual_success),0) wasted_gb_per_success,
 (SELECT min(playable_seconds) FROM times WHERE idx*2>=total) p50_seconds,
 (SELECT min(playable_seconds) FROM times WHERE idx*20>=19*total) p95_seconds
 FROM report;
CREATE INDEX IF NOT EXISTS job_events ON events(job,kind,seq);
