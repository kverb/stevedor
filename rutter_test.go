package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mustRemote(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func remoteFixture(t *testing.T, h http.Handler) *rutterClient {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	t.Setenv("S3_ENDPOINT", "")
	t.Setenv("RUTTER_URL", s.URL+"/")
	t.Setenv("RUTTER_AGENT_TOKEN", "fixture")
	t.Setenv("RUTTER_POLL_SECONDS", "1")
	r, e := configuredRutter()
	mustRemote(t, e)
	if r.interval != 10*time.Second {
		t.Fatal(r.interval)
	}
	return r
}
func workerFixture(xml string) *simulatedWorker {
	return &simulatedWorker{token: "fixture", offer: assignment{attemptKey{"opaque/id", 7}, 42, "fixture.nzb", xml, "ja", false}}
}
func remoteCheck(t *testing.T, q, want string) {
	t.Helper()
	var got string
	mustRemote(t, db.QueryRow(q).Scan(&got))
	if got != want {
		t.Fatalf("%s got %q want %q", q, got, want)
	}
}

func TestRutterLoop(t *testing.T) {
	fixture(t)
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, e := exec.LookPath(name); e != nil {
			t.Skip(name)
		}
	}
	makeMedia(t, "libx265", "aac", "ass", false, true, false)
	data, e := os.ReadFile("sample.mkv")
	mustRemote(t, e)
	articleServer(t, func(n int) []byte { return post(data, n, 0, len(data)) })
	w := workerFixture(largeNZB(1))
	var commits, claims atomic.Int32
	bodies := make(chan []byte, 12)
	r := remoteFixture(t, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Rutter-Agent-Token") != "fixture" {
			t.Error("missing token")
		}
		if req.Method == "GET" {
			// Deliberately re-offer even after claim and completion.
			json.NewEncoder(out).Encode(map[string]any{"assignments": []assignment{w.offer}})
			return
		}
		raw, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(raw))
		if req.URL.Path == "/api/agent/claim" {
			claims.Add(1)
		}
		bodies <- raw
		if bytes.Contains(raw, []byte(`"commit":`)) && commits.Add(1) == 1 {
			recorder := httptest.NewRecorder()
			w.ServeHTTP(recorder, req)
			if recorder.Code != 200 {
				t.Error(recorder.Code)
			}
			// Worker committed, but the TCP connection dies before the ACK.
			panic(http.ErrAbortHandler)
		}
		w.ServeHTTP(out, req)
	}))
	mustRemote(t, r.poll())
	remoteCheck(t, "SELECT count(*) FROM jobs", "0")
	mustRemote(t, r.sync())
	remoteCheck(t, "SELECT phase FROM rutter_attempts", "claimed")
	mustRemote(t, db.Close())
	mustRemote(t, open())
	mustRemote(t, r.poll())
	mustRemote(t, r.sync())
	if _, e = pick(nil, ""); e != sql.ErrNoRows {
		t.Fatal("once picked remote job", e)
	}
	j, e := pick(nil, r.origin)
	mustRemote(t, e)
	if j.originalLanguage != "ja" {
		t.Fatal("lost original language on restart", j.originalLanguage)
	}
	mustRemote(t, j.stage("download"))
	mustRemote(t, r.sync())
	j.progress.update(downloading, 43, 100)
	mustRemote(t, r.sync())
	if len(bodies) != 2 {
		t.Fatal("progress sent inside throttle interval")
	}
	j.progress.next = time.Time{}
	j.progress.update(downloading, 20, 100)
	mustRemote(t, r.sync())
	mustRemote(t, db.Close())
	mustRemote(t, open())
	mustRemote(t, r.poll())
	resumed, e := pick(nil, r.origin)
	mustRemote(t, e)
	if resumed.id != j.id || resumed.gen != 7 || resumed.nzb != w.offer.XML {
		t.Fatal("wrong resume")
	}
	mustRemote(t, resumed.execute())
	for range 5 {
		mustRemote(t, r.sync())
	}
	remoteCheck(t, "SELECT state FROM jobs", "committing")
	remoteCheck(t, "SELECT retries FROM rutter_attempts", "1")
	if _, e = pick(nil, r.origin); e != sql.ErrNoRows {
		t.Fatal("restarted upload", e)
	}
	mustRemote(t, db.Close())
	mustRemote(t, open())
	_, e = db.Exec("UPDATE rutter_attempts SET due=0")
	mustRemote(t, e)
	mustRemote(t, r.sync())
	mustRemote(t, r.poll())
	mustRemote(t, r.sync())
	remoteCheck(t, "SELECT state FROM jobs", "complete")
	remoteCheck(t, "SELECT count(*) FROM jobs", "1")
	remoteCheck(t, "SELECT count(*) FROM library", "0")
	if claims.Load() != 1 || commits.Load() != 2 || len(bodies) != 9 {
		t.Fatal(claims.Load(), commits.Load(), len(bodies))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.reports) != 6 {
		t.Fatal(w.reports)
	}
	for i, report := range w.reports {
		if report.State == "committing" {
			if report.Progress != nil {
				t.Fatal("unexpected commit progress")
			}
			continue
		}
		if report.Progress == nil || *report.Progress < 0 || *report.Progress >= 100 {
			t.Fatalf("invalid progress for %s: %v", report.State, report.Progress)
		}
		if i > 0 && w.reports[i-1].State == report.State && *w.reports[i-1].Progress > *report.Progress {
			t.Fatal("progress regressed")
		}
	}
	if *w.reports[0].Progress != 0 || *w.reports[1].Progress != 43 || *w.reports[4].Progress != 99 {
		t.Fatal("wrong download or upload progress")
	}
	var previous []byte
	for _, want := range []string{"", "downloading", "downloading", "verifying", "packaging", "uploading", "committing", "", ""} {
		raw := <-bodies
		var msg struct {
			ID         string `json:"attempt_id"`
			Generation int
			State      string
			Commit     *struct {
				Prefix   string
				Manifest struct {
					Files, Sidecars []struct {
						Path, Digest, Language string
						Size                   int64
					}
					Probe  json.RawMessage
					Format string
					Size   int64 `json:"size_bytes"`
				}
			}
		}
		mustRemote(t, json.Unmarshal(raw, &msg))
		if msg.ID != "opaque/id" || msg.Generation != 7 || msg.State != want {
			t.Fatal(string(raw))
		}
		if msg.Commit == nil {
			continue
		}
		if previous != nil && !bytes.Equal(previous, raw) {
			t.Fatal("replay changed")
		}
		previous = raw
		m := msg.Commit.Manifest
		if msg.Commit.Prefix != "native/"+j.attempt+"/7/" || m.Format != "cmaf" {
			t.Fatal(string(raw))
		}
		root := "objects/" + msg.Commit.Prefix
		entries, e := os.ReadDir(root)
		mustRemote(t, e)
		if len(entries) != len(m.Files) || len(m.Sidecars) != 1 {
			t.Fatal(string(raw))
		}
		var total int64
		seen := map[string]bool{}
		for _, f := range m.Files {
			content, e := os.ReadFile(root + f.Path)
			mustRemote(t, e)
			if seen[f.Path] || f.Digest != sha256Hex(content) || f.Size != int64(len(content)) {
				t.Fatal(f)
			}
			total += f.Size
			seen[f.Path] = true
			if strings.HasSuffix(f.Path, ".vtt") {
				f.Language = "eng"
				if m.Sidecars[0] != f {
					t.Fatal(m.Sidecars)
				}
			}
		}
		if !seen["playlist.m3u8"] || !seen["package.json"] || !seen[m.Sidecars[0].Path] || total != m.Size {
			t.Fatal(string(raw))
		}
		meta, e := os.ReadFile(root + "package.json")
		mustRemote(t, e)
		var pkg struct{ Probe json.RawMessage }
		mustRemote(t, json.Unmarshal(meta, &pkg))
		var probe struct{ Streams []struct{ Codec string } }
		mustRemote(t, json.Unmarshal(m.Probe, &probe))
		if !reflect.DeepEqual(pkg.Probe, m.Probe) || len(probe.Streams) != 2 || probe.Streams[0].Codec != "hevc" || probe.Streams[1].Codec != "aac" {
			t.Fatal(string(m.Probe))
		}
	}
}

func TestRutterFence(t *testing.T) {
	fixture(t)
	w := workerFixture(largeNZB(1))
	var reports atomic.Int32
	r := remoteFixture(t, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/agent/report" {
			reports.Add(1)
			out.WriteHeader(409)
			return
		}
		w.ServeHTTP(out, req)
	}))
	mustRemote(t, r.poll())
	for range 2 {
		mustRemote(t, r.sync())
	}
	j, e := pick(nil, r.origin)
	mustRemote(t, e)
	mustRemote(t, j.stage("download"))
	for range 3 {
		mustRemote(t, r.sync())
	}
	if reports.Load() != 1 || j.active() != stopped {
		t.Fatal("fence failed")
	}
	remoteCheck(t, "SELECT phase FROM rutter_attempts", "fenced")
}

func TestRutterOutageAndFailure(t *testing.T) {
	fixture(t)
	_, e := apply(command{Op: "assign", CommandID: "local", Attempt: "t", Acquisition: "a", Revision: 1, Generation: 1, NZB: largeNZB(1)})
	mustRemote(t, e)
	w := workerFixture("not xml")
	reason := make(chan string, 1)
	r := remoteFixture(t, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/agent/report" {
			var b struct{ State, Reason string }
			json.NewDecoder(req.Body).Decode(&b)
			reason <- b.State + "/" + b.Reason
			io.WriteString(out, `{"ok":true}`)
			return
		}
		w.ServeHTTP(out, req)
	}))
	origin := r.origin
	r.origin = "http://127.0.0.1:0"
	if r.poll() == nil {
		t.Fatal("unexpected success")
	}
	remoteCheck(t, "SELECT count(*) FROM rutter_attempts", "0")
	remoteCheck(t, "SELECT state FROM jobs", "queued")
	r.origin = origin
	mustRemote(t, r.poll())
	for range 3 {
		mustRemote(t, r.sync())
	}
	remoteCheck(t, "SELECT phase FROM rutter_attempts", "done")
	if len(reason) != 1 || <-reason != "failed/invalid_nzb" {
		t.Fatal("wrong reason")
	}
	remoteCheck(t, "SELECT count(*) FROM jobs", "1")
}

func TestRutterOptIn(t *testing.T) {
	for _, pair := range [][2]string{{"", ""}, {"", "fixture"}, {"http://localhost", ""}} {
		t.Setenv("RUTTER_URL", pair[0])
		t.Setenv("RUTTER_AGENT_TOKEN", pair[1])
		if r, e := configuredRutter(); r != nil || e != nil {
			t.Fatal("unexpected activation")
		}
	}
	t.Setenv("RUTTER_AGENT_TOKEN", "fixture")
	t.Setenv("RUTTER_POLL_SECONDS", "")
	r, e := configuredRutter()
	mustRemote(t, e)
	if r.interval != 30*time.Second {
		t.Fatal(r.interval)
	}
}

func TestRutterClaimFence(t *testing.T) {
	fixture(t)
	w := workerFixture(largeNZB(1))
	var claims atomic.Int32
	r := remoteFixture(t, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/agent/claim" {
			claims.Add(1)
			out.WriteHeader(409)
			return
		}
		w.ServeHTTP(out, req)
	}))
	for range 3 {
		mustRemote(t, r.poll())
		mustRemote(t, r.sync())
	}
	if claims.Load() != 1 {
		t.Fatal("retried stale claim")
	}
	remoteCheck(t, "SELECT count(*) FROM jobs", "0")
	remoteCheck(t, "SELECT phase FROM rutter_attempts", "fenced")
}

func TestRutterDaemonFailure(t *testing.T) {
	fixture(t)
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, e := exec.LookPath(name); e != nil {
			t.Skip(name)
		}
	}
	makeMedia(t, "libvpx-vp9", "libopus", "", false, false, false)
	data, e := os.ReadFile("sample.mkv")
	mustRemote(t, e)
	articleServer(t, func(n int) []byte { return post(data, n, 0, len(data)) })
	w := workerFixture(largeNZB(1))
	var downloading atomic.Int32
	failed := make(chan string, 1)
	remoteFixture(t, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/agent/report" {
			raw, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(raw))
			var b struct{ State, Reason string }
			if json.Unmarshal(raw, &b) != nil {
				out.WriteHeader(400)
				return
			}
			if b.State == "downloading" && downloading.Add(1) == 1 {
				out.WriteHeader(503)
				return
			}
			if b.State == "failed" {
				failed <- b.Reason
			}
		}
		w.ServeHTTP(out, req)
	}))
	cmd := exec.Command(os.Args[0], "-test.run=^TestPipeline$")
	cmd.Env = append(os.Environ(), "STEVEDOR_FIXTURE_CHILD=yes")
	cmd.Stderr = os.Stderr
	mustRemote(t, cmd.Start())
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	select {
	case reason := <-failed:
		if reason != "unsupported_video_codec" || downloading.Load() != 2 {
			t.Fatal(reason, downloading.Load())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no failure report")
	}
	remoteCheck(t, "SELECT reason FROM jobs", "unsupported_video_codec")
}

func TestRutterProgressRetryAndUnknownStage(t *testing.T) {
	fixture(t)
	w := workerFixture(largeNZB(1))
	var reject atomic.Bool
	r := remoteFixture(t, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if reject.Swap(false) {
			out.WriteHeader(503)
			return
		}
		w.ServeHTTP(out, req)
	}))
	mustRemote(t, r.poll())
	for range 2 {
		mustRemote(t, r.sync())
	}
	j, e := pick(nil, r.origin)
	mustRemote(t, e)
	mustRemote(t, j.stage("download"))
	mustRemote(t, r.sync())
	j.progress.update(downloading, 1, 2)
	j.progress.next = time.Time{}
	reject.Store(true)
	mustRemote(t, r.sync())
	remoteCheck(t, "SELECT retries FROM rutter_attempts", "1")
	_, e = db.Exec("UPDATE rutter_attempts SET due=0")
	mustRemote(t, e)
	j.progress.next = time.Time{}
	mustRemote(t, r.sync())
	remoteCheck(t, "SELECT sent FROM rutter_attempts", "1")
	remoteCheck(t, "SELECT retries FROM rutter_attempts", "0")
	// Catch up through stages with no measurements, then finish the failed job.
	mustRemote(t, j.stage("package"))
	mustRemote(t, j.fail("failed", processing))
	for range 3 {
		mustRemote(t, r.sync())
	}
	remoteCheck(t, "SELECT phase FROM rutter_attempts", "done")
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state != "failed" || len(w.reports) != 4 || w.reports[1].Progress == nil || *w.reports[1].Progress != 50 ||
		w.reports[2].Progress != nil || w.reports[3].Progress != nil {
		t.Fatal(w.state, w.reports)
	}
}

func TestProgressMeasurements(t *testing.T) {
	fixture(t)
	xml := `<nzb><file subject="a.part01.rar"><segments><segment number="1" bytes="30">article-1@fixture</segment></segments></file>
 <file subject="a.part02.rar"><segments><segment number="2" bytes="70">article-2@fixture</segment></segments></file>
 <file subject="a.par2"><segments><segment number="1" bytes="200">c@x</segment></segments></file></nzb>`
	w := workerFixture(xml)
	r := remoteFixture(t, w)
	mustRemote(t, r.poll())
	for range 2 {
		mustRemote(t, r.sync())
	}
	j, e := pick(nil, r.origin)
	mustRemote(t, e)
	defer liveProgress.Delete(j.attempt)
	j.dir = "scratch/1"
	mustRemote(t, os.MkdirAll(j.dir, 0700))
	m, e := parse(xml)
	mustRemote(t, e)
	p := j.progress
	articleServer(t, func(n int) []byte {
		size := 30
		if n == 2 {
			size = 15
			var reached int
			if err := db.QueryRow("SELECT reached FROM rutter_attempts").Scan(&reached); err != nil || reached != downloading {
				t.Errorf("advanced before last volume: %d, %v", reached, err)
			}
		}
		return post(make([]byte, size), n, 0, size)
	})
	// Both volumes verify, then the fixture fails the archive signature check.
	if _, e = j.acquire(m); !errors.Is(e, unsupported) {
		t.Fatal(e)
	}
	remoteCheck(t, "SELECT reached FROM rutter_attempts", "2")
	if got := p.sample(downloading, 1); got == nil || *got != 45 {
		t.Fatal(got)
	}
	if got := p.sample(verifying, 1); got == nil || *got != 66 {
		t.Fatal(got)
	}
	mustRemote(t, os.MkdirAll("scratch/1/building", 0700))
	for _, name := range []string{"init.mp4", "seg00000.m4s", "seg00001.m4s"} {
		mustRemote(t, os.WriteFile("scratch/1/building/"+name, nil, 0600))
	}
	p.segments.Store(5)
	if got := p.sample(packagingStage, 1); got == nil || *got != 40 {
		t.Fatal(got)
	}
}

func TestLanguageUpgrade(t *testing.T) {
	fixture(t)
	_, err := db.Exec("ALTER TABLE rutter_attempts DROP COLUMN original_language")
	mustRemote(t, err)
	_, err = db.Exec("INSERT INTO rutter_attempts(origin,attempt,generation,request_id,nzb) VALUES ('fixture','claimed',1,42,'payload')")
	mustRemote(t, err)
	mustRemote(t, db.Close())
	mustRemote(t, open())
	remoteCheck(t, "SELECT nzb||original_language FROM rutter_attempts", "payload")
}
