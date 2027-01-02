package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"sync"
	"syscall"
	"time"
)

type job struct {
	incomplete                     []*downloadFailure // rebuilt from validated checkpoints on each acquisition
	progress                       *attemptProgress
	contentBytes                   int64
	decoded                        *int64
	volumes                        int
	remote                         bool
	parityRemaining                *int64 // decoded bytes left for this repair volume, nil for metadata
	slot                           int
	id, gen                        int
	attempt, acq, nzb, dir, prefix string
	sourceName, originalLanguage   string
	password                       string
}

var stopped = errors.New("control_stop")
var low = errors.New("waiting_disk")

func (j job) active() error {
	var state string
	if e := db.QueryRow("SELECT state FROM jobs WHERE id=?", j.id).Scan(&state); e != nil {
		return e
	}
	if state == "paused" || state == "cancelled" || state == "complete" {
		return stopped
	}
	return nil
}
func (j job) stage(name string) error {
	r, e := db.Exec("UPDATE jobs SET state=?,reason='' WHERE id=? AND state NOT IN ('paused','cancelled','complete')", name, j.id)
	if e != nil {
		return e
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return stopped
	}
	return nil
}
func next() error {
	j, e := pick(nil, "")
	if e != nil {
		return e
	}
	return j.execute()
}
func (j job) execute() error {
	j.dir = fmt.Sprintf("scratch/%d", j.id)
	j.prefix = fmt.Sprintf("native/%s/%d/", j.attempt, j.gen)
	e := j.run()
	if e == nil || e == stopped {
		return nil
	}
	state := "failed"
	if e == low {
		state = "waiting"
	}
	err := j.fail(state, e)
	if err != nil {
		return err
	}
	return e
}
func (j job) run() error {
	m, e := parse(j.nzb)
	if e != nil {
		return e
	}
	if e = os.MkdirAll(j.dir, 0700); e != nil {
		return e
	}
	_, cached, e := j.cached()
	if e != nil {
		return e
	}
	if !cached && len(m.opaque) > 0 {
		if e = j.resolveVolumes(&m); e != nil {
			return e
		}
	}
	j.sourceName = m.sourceName
	if len(m.ignored) > 0 {
		detail, err := json.Marshal(m.ignored)
		if err != nil {
			return err
		}
		if _, e = db.Exec(`INSERT INTO events(job,kind,reason)
			SELECT ?,'ignored_files',? WHERE NOT EXISTS
			(SELECT 1 FROM events WHERE job=? AND kind='ignored_files')`, j.id, string(detail), j.id); e != nil {
			return e
		}
	}
	var source string
	if !cached {
		j.volumes = len(m.volumes)
		j.contentBytes = m.contentBytes
		j.password = m.password
		var member string
		if j.volumes > 1 {
			defer os.RemoveAll(j.dir + "/source.ordered")
		}
		source, member, e = j.acquireMember(m)
		if e != nil {
			return e
		}
		if member != "" {
			j.sourceName = member
		}
	}
	packaging.Lock()
	defer packaging.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
	defer cancel()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				// Only cancel on an explicit pause/cancel/complete transition;
				// a transient SQLite busy/lock error must not abort an active upload.
				if errors.Is(j.active(), stopped) {
					cancel()
					return
				}
			}
		}
	}()
	manifest, e := j.media(ctx, source)
	if e != nil {
		return e
	}
	if j.remote {
		return j.stage("committing")
	}
	if e = j.stage("publish"); e != nil {
		return e
	}
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.Exec("INSERT INTO library SELECT acquisition,id,?,? FROM jobs WHERE id=? AND state='publish' AND generation=?", j.prefix, manifest, j.id, j.gen)
	if e != nil {
		return e
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return stopped
	}
	if _, e = tx.Exec("UPDATE jobs SET state='complete' WHERE id=?", j.id); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE events SET acked=1 WHERE job=?", j.id); e != nil {
		return e
	}
	return tx.Commit()
}
func disk(need int64) error {
	var stat syscall.Statfs_t
	if e := syscall.Statfs(".", &stat); e != nil {
		return e
	}
	floor := number(os.Getenv("FREE_BYTES"))
	if floor < 0 {
		floor = 1 << 30
	}
	if int64(stat.Bavail)*stat.Bsize-floor < need {
		return low
	}
	return nil
}
func (j job) fetchArticle(local *session, a segment) (part, error) {
	var p part
	var e error
	idleReused := false
	for k := 0; k < 3; k++ {
		if k > 0 {
			time.Sleep((200<<k)*time.Millisecond + time.Duration(rand.IntN(100))*time.Millisecond)
			if e = j.active(); e != nil {
				break
			}
		}
		s := local
		if gateway != nil {
			s, e = gateway.take(j.id)
			if e != nil {
				break
			}
			if e = j.active(); e != nil {
				gateway.free <- s
				break
			}
		}
		reused := s.conn != nil
		s.bytes = 0
		p, e = s.body(a)
		var parity int64
		if j.slot >= 1024 {
			parity = s.bytes
		}
		wire := s.bytes
		if e != nil && e != missing {
			s.close()
		}
		if gateway != nil {
			gateway.free <- s
		}
		// A server-closed idle pooled socket produces 0 wire bytes before failing.
		// Reconnect immediately without burning a retry or backoff slot.
		if reused && !idleReused && e == transient && wire == 0 {
			idleReused = true
			k--
			continue
		}
		if _, err := db.Exec(`INSERT INTO counters VALUES(?,?,?,?,?,?) ON CONFLICT(job) DO UPDATE SET
 wire=wire+excluded.wire,retries=retries+excluded.retries,missing=missing+excluded.missing,
 corrupt=corrupt+excluded.corrupt,parity_bytes=parity_bytes+excluded.parity_bytes`, j.id, wire, k > 0, e == missing, e == corrupt, parity); err != nil {
			e = err
			break
		}

		if e == nil || e == missing || e == auth || errors.Is(e, unsupported) {
			break
		}
	}
	return p, e
}
func (j job) transfer(segments []segment, f *os.File, stats *downloadDetail) error {
	var todo []segment
	var estimate int64
	for _, a := range segments {
		var start, end, crc int64
		e := db.QueryRow("SELECT start,end,crc FROM parts WHERE job=? AND num=?", j.fileID(), a.Number).Scan(&start, &end, &crc)
		if e == nil {
			h := crc32.NewIEEE()
			n, e := io.Copy(h, io.NewSectionReader(f, start, end-start))
			if e == nil && n == end-start && int64(h.Sum32()) == crc {
				stats.Resumed++
				stats.Decoded += n
				j.downloadProgress(n)
				continue
			}
			if _, e = db.Exec("DELETE FROM parts WHERE job=? AND num=?", j.fileID(), a.Number); e != nil {
				return e
			}
		} else if e != sql.ErrNoRows {
			return e
		}
		todo = append(todo, a)
		estimate += int64(a.Bytes)
	}
	if len(todo) == 0 {
		return nil
	}
	if e := disk(estimate * 2); e != nil {
		return e
	}
	count := connections()
	var mu sync.Mutex
	var failure error
	var wg sync.WaitGroup
	// Serialize checkpoint validation and writes. Network reads run in parallel.
	for range min(int(count), len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local session
			defer local.close()
			for {
				mu.Lock()
				if failure != nil || len(todo) == 0 {
					mu.Unlock()
					return
				}
				if e := j.active(); e != nil {
					failure = e
					mu.Unlock()
					return
				}
				a := todo[0]
				todo = todo[1:]
				mu.Unlock()
				p, e := j.fetchArticle(&local, a)
				mu.Lock()
				// Count final article outcomes, not failed attempts. Drain the
				// payload queue on individual misses so the report is exact.
				if e == nil {
					e = j.save(f, a.Number, p)
					if e == nil {
						stats.Fetched++
						stats.Decoded += int64(len(p.data))
						j.downloadProgress(int64(len(p.data)))
						if p.shortCRC {
							stats.ShortCRC++
						}
					}
				}
				if e != nil {
					stats.failed(a.Number, e)
					if failure == nil && (j.slot >= 1024 || e != missing && e != corrupt) {
						failure = e
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if failure == nil {
		if stats.Misses > 0 {
			return missing
		}
		if stats.Corrupt > 0 {
			return corrupt
		}
	}
	return failure
}
func (j job) save(f *os.File, num int, p part) error {
	if j.parityRemaining != nil && p.total > *j.parityRemaining {
		return &parityFailure{Limit: "fetched_for_repair", Requested: p.total}
	}
	var bad int
	end := p.start + int64(len(p.data))
	if e := db.QueryRow("SELECT EXISTS(SELECT 1 FROM parts WHERE job=? AND start<? ORDER BY start DESC LIMIT 1)", j.fileID(), end).Scan(&bad); e != nil {
		return e
	}
	if bad != 0 {
		var prev int64
		if e := db.QueryRow("SELECT end FROM parts WHERE job=? AND start<? ORDER BY start DESC LIMIT 1", j.fileID(), end).Scan(&prev); e != nil {
			return e
		}
		if prev > p.start {
			return corrupt
		}
	}
	if e := disk(int64(len(p.data))); e != nil {
		return e
	}
	if _, e := f.WriteAt(p.data, p.start); e != nil {
		return e
	}
	if e := f.Sync(); e != nil {
		return e
	}
	_, e := db.Exec("INSERT INTO parts VALUES(?,?,?,?,?,?,?)", j.fileID(), num, p.start, end, p.total, crc32.ChecksumIEEE(p.data), p.whole)
	return e
}
func (j job) verify(f *os.File, count int) error {
	rows, e := db.Query("SELECT start,end,total,whole FROM parts WHERE job=? ORDER BY start", j.fileID())
	if e != nil {
		return e
	}
	defer rows.Close()
	var pos, size int64
	var expected int64 = -1
	for rows.Next() {
		var start, end, total, whole int64
		if e = rows.Scan(&start, &end, &total, &whole); e != nil {
			return e
		}
		if start != pos || (size != 0 && size != total) || (whole >= 0 && expected >= 0 && whole != expected) {
			return corrupt
		}
		if whole >= 0 {
			expected = whole
		}
		size = total
		pos = end
		count--
	}
	if e = rows.Err(); e != nil {
		return e
	}
	info, e := f.Stat()
	if e != nil {
		return e
	}
	if pos != size || info.Size() != size || count != 0 {
		return corrupt
	}
	// Only a fully assembled payload can enter whole-file verification.
	// Rutter cannot go back to downloading after the first RAR volume.
	if j.slot < 1024 && (!j.remote || j.slot >= j.volumes) {
		j.progress.update(verifying, 0, 1)
		if e = j.stage("verify"); e != nil {
			return e
		}
	}
	if expected >= 0 {
		h := crc32.NewIEEE()
		if _, e = io.Copy(h, io.NewSectionReader(f, 0, size)); e != nil {
			return e
		}
		if int64(h.Sum32()) != expected {
			return corrupt
		}
	}
	return nil
}
