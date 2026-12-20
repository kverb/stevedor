package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

// One in-memory Worker attempt for offline use. Restart to reset it.
type simulatedWorker struct {
	mu      sync.Mutex
	token   string
	offer   assignment
	state   string
	reports []agentReport
}

func simulateWorker() error {
	s := &simulatedWorker{token: os.Getenv("RUTTER_AGENT_TOKEN")}
	if s.token == "" {
		return errors.New("set RUTTER_AGENT_TOKEN")
	}
	if e := json.NewDecoder(io.LimitReader(os.Stdin, 50<<20)).Decode(&s.offer); e != nil {
		return e
	}
	if s.offer.Attempt == "" || s.offer.Generation < 1 || s.offer.Request < 1 || s.offer.XML == "" {
		return errors.New("invalid assignment")
	}
	server := http.Server{Addr: "127.0.0.1:8766", Handler: s, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	log.Print("Worker simulator listening on ", server.Addr)
	return server.ListenAndServe()
}

func (s *simulatedWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.token == "" || subtle.ConstantTimeCompare([]byte(s.token), []byte(r.Header.Get(agentHeader))) != 1 {
		w.WriteHeader(401)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	route := r.Method + " " + r.URL.Path
	if route == "GET /api/agent/assignments" {
		offers := []assignment{}
		if s.state == "" {
			offers = append(offers, s.offer)
		}
		enc.Encode(map[string]any{"assignments": offers})
		return
	}
	if route != "POST /api/agent/claim" && route != "POST /api/agent/report" {
		w.WriteHeader(404)
		return
	}
	var b agentReport
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&b) != nil {
		w.WriteHeader(400)
		return
	}
	if b.Attempt != s.offer.Attempt {
		w.WriteHeader(404)
		return
	}
	if b.Generation != s.offer.Generation {
		w.WriteHeader(409)
		return
	}
	ack := map[string]any{"ok": true}
	switch {
	case route == "POST /api/agent/claim":
		if s.state != "" {
			w.WriteHeader(409)
			return
		}
		s.state = "claimed"
		ack["attempt_id"], ack["request_id"], ack["generation"], ack["state"] = b.Attempt, s.offer.Request, b.Generation, s.state
	case s.state == "":
		w.WriteHeader(409)
		return
	case b.Commit != nil:
		var probe struct{ Streams []json.RawMessage }
		m := b.Commit.Manifest
		if b.Commit.Prefix == "" || len(m.Files) == 0 || json.Unmarshal(m.Probe, &probe) != nil || probe.Streams == nil {
			w.WriteHeader(400)
			return
		}
		if s.state == "failed" {
			w.WriteHeader(409)
			return
		}
		if s.state == "complete" {
			ack["replay"] = true
		}
		s.state = "complete"
	case s.state == "failed" || s.state == "complete":
		ack["ignored"] = true
	case b.State == "failed":
		s.state = "failed"
	case slices.Index(agentStages[:], b.State) < slices.Index(agentStages[:], s.state):
		w.WriteHeader(409)
		return
	default:
		if b.Progress != nil && (*b.Progress < 0 || *b.Progress > 100) {
			w.WriteHeader(400)
			return
		}
		s.reports = append(s.reports, b)
		s.state = b.State
	}
	log.Printf("Worker simulator %q generation %d: %s", b.Attempt, b.Generation, s.state)
	enc.Encode(ack)
}
