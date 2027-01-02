package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestRemoteQueuePreemption(t *testing.T) {
	fixture(t)
	var control queueControl
	r := remoteFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/agent/queue" || req.Header.Get(agentHeader) != "fixture" {
			w.WriteHeader(403)
			return
		}
		var payload struct{ Jobs []queueStatus }
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || len(payload.Jobs) != 2 {
			w.WriteHeader(400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"controls": []queueControl{control}})
	}))
	for _, name := range []string{"first", "second"} {
		c := assign()
		c.CommandID, c.Acquisition, c.Attempt = name, name, name
		accept(t, c)
		_, err := db.Exec(`INSERT INTO rutter_attempts(origin,attempt,generation,request_id,job,phase)
 SELECT ?,attempt,1,id,id,'active' FROM jobs WHERE attempt=?`, r.origin, name)
		mustRemote(t, err)
	}
	running := map[int]bool{1: true}
	first := job{id: 1}
	mustRemote(t, first.stage("download"))
	sync := func(version int64, paused, immediate bool) {
		t.Helper()
		control = queueControl{attemptKey: attemptKey{"second", 1}, Version: version, Rank: version, Paused: paused, Immediate: immediate}
		mustRemote(t, r.queueSync())
		mustRemote(t, reconcileQueue(r.origin, running, 1))
	}
	sync(1, false, false)
	if first.active() != nil {
		t.Fatal("front interrupted a download")
	}
	sync(2, false, true)
	if first.active() != stopped {
		t.Fatal("urgent job did not interrupt download")
	}
	delete(running, 1)
	mustRemote(t, reconcileQueue(r.origin, running, 1))
	j, err := pick(running, r.origin)
	mustRemote(t, err)
	if j.id != 2 || first.active() != nil {
		t.Fatal("incorrect next job or stranded displaced download")
	}
	running[2] = true
	mustRemote(t, j.stage("download"))
	// A pause can arrive after reconciliation but before the next pick.
	control = queueControl{attemptKey: attemptKey{"second", 1}, Version: 3, Rank: 3, Paused: true}
	mustRemote(t, r.queueSync())
	eligible, err := pick(nil, r.origin)
	mustRemote(t, err)
	if eligible.id != 1 {
		t.Fatal("picked a job with an outstanding pause")
	}
	mustRemote(t, reconcileQueue(r.origin, running, 1))
	sync(2, false, true)
	if j.active() != stopped {
		t.Fatal("stale command resumed a paused job")
	}
	delete(running, 2)
	mustRemote(t, reconcileQueue(r.origin, running, 1))
	next, err := pick(nil, r.origin)
	mustRemote(t, err)
	if next.id != 1 {
		t.Fatal("operator pause lost")
	}
	running[1] = true
	mustRemote(t, first.stage("package"))
	sync(4, false, true)
	if first.active() != nil || j.active() != nil {
		t.Fatal("packaging interrupted or resume lost")
	}
}

func TestSlotGatedClaimingAndWorkerID(t *testing.T) {
	fixture(t)
	t.Setenv("STEVEDOR_WORKER", "stevedor-test-node")
	t.Setenv("ACTIVE_JOBS", "1")
	var claimed []string
	var reportedWorker string
	r := remoteFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/agent/assignments":
			json.NewEncoder(w).Encode(map[string]any{
				"assignments": []assignment{
					{attemptKey: attemptKey{"att-1", 1}, Request: 1, XML: "<nzb/>"},
					{attemptKey: attemptKey{"att-2", 1}, Request: 2, XML: "<nzb/>"},
					{attemptKey: attemptKey{"att-3", 1}, Request: 3, XML: "<nzb/>"},
				},
			})
		case "/api/agent/claim":
			var body agentReport
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				w.WriteHeader(400)
				return
			}
			claimed = append(claimed, body.Attempt)
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "attempt_id": body.Attempt, "generation": body.Generation,
				"request_id": len(claimed), "state": "claimed",
			})
		case "/api/agent/queue":
			var body struct {
				Worker string `json:"worker"`
				Slots  int    `json:"slots"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				w.WriteHeader(400)
				return
			}
			reportedWorker = body.Worker
			json.NewEncoder(w).Encode(map[string]any{"controls": []queueControl{}})
		default:
			w.WriteHeader(404)
		}
	}))
	r.sinkReady = true
	mustRemote(t, r.poll())
	mustRemote(t, r.sync())
	if len(claimed) != 1 || claimed[0] != "att-1" {
		t.Fatalf("expected exactly 1 claimed job for 1 slot, got %v", claimed)
	}
	// Polling & syncing again while att-1 is still claimed must not claim att-2
	mustRemote(t, r.poll())
	mustRemote(t, r.sync())
	if len(claimed) != 1 {
		t.Fatalf("expected no additional claims while slot is full, got %v", claimed)
	}
	mustRemote(t, r.queueSync())
	if reportedWorker != "stevedor-test-node" {
		t.Fatalf("expected worker id stevedor-test-node, got %q", reportedWorker)
	}
}

func TestQueuePreviewHeartbeat(t *testing.T) {
	fixture(t)
	var snapshot struct{ Jobs []queueStatus }
	r := remoteFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := json.NewDecoder(req.Body).Decode(&snapshot); err != nil {
			t.Error(err)
		}
		json.NewEncoder(w).Encode(map[string]any{"controls": []queueControl{}})
	}))
	accept(t, assign())
	_, err := db.Exec("INSERT INTO rutter_attempts(origin,attempt,generation,request_id,job,phase) VALUES(?, 'opaque',1,1,1,'active')", r.origin)
	mustRemote(t, err)
	j, err := pick(nil, r.origin)
	mustRemote(t, err)
	defer liveProgress.Delete(j.attempt)
	mustRemote(t, j.stage("upload"))
	want := preview{Prefix: "native/rutter-test/1/", Ready: 10, Total: 12}
	j.progress.preview.Store(&want)
	mustRemote(t, r.queueSync())
	if len(snapshot.Jobs) != 1 || snapshot.Jobs[0].Attempt != "opaque" || snapshot.Jobs[0].Preview == nil || *snapshot.Jobs[0].Preview != want {
		t.Fatal("preview missing from remote attempt")
	}
	mustRemote(t, j.stage("failed"))
	snapshot.Jobs = nil
	mustRemote(t, r.queueSync())
	if len(snapshot.Jobs) != 1 || snapshot.Jobs[0].Preview != nil {
		t.Fatal("published after failure")
	}
}
