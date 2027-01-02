package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPackageUploads(t *testing.T) {
	fixture(t)
	accept(t, assign())
	j := job{id: 1, prefix: "native/t/1/", progress: &attemptProgress{}}
	const segments = 48
	var files []object
	for i := range segments + 2 {
		name := fmt.Sprintf("seg%05d.m4s", i)
		if i == segments {
			name = "playlist.m3u8"
		}
		if i == segments+1 {
			name = "package.json"
		}
		data := []byte(name)
		mustRemote(t, os.WriteFile(name, data, 0600))
		files = append(files, object{name, sha256Hex(data), int64(len(data))})
	}
	for _, scenario := range []struct {
		name           string
		workers        int
		precheck, fail bool
	}{
		{"serial-precheck", 1, true, false},
		{"parallel", 8, false, false},
		{"failure", 4, false, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			_, err := db.Exec("DELETE FROM receipts")
			mustRemote(t, err)
			var stored sync.Map
			var inflight, peak, verified, puts, heads, metadata atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				current := inflight.Add(1)
				defer inflight.Add(-1)
				for p := peak.Load(); p < current; p = peak.Load() {
					if peak.CompareAndSwap(p, current) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				name := filepath.Base(r.URL.Path)
				if r.Method == "PUT" {
					puts.Add(1)
					if scenario.fail && name == files[0].Name {
						w.WriteHeader(403)
						return
					}
					if name == "playlist.m3u8" || name == "package.json" {
						metadata.Add(1)
						if verified.Load() < segments {
							t.Error("premature manifest")
						}
					}
					b, err := io.ReadAll(r.Body)
					if err != nil {
						return
					}
					stored.Store(name, sha256Hex(b))
					return
				}
				heads.Add(1)
				h, ok := stored.Load(name)
				if !ok {
					w.WriteHeader(404)
					return
				}
				verified.Add(1)
				w.Header().Set("Content-Length", fmt.Sprint(len(name)))
				w.Header().Set("x-amz-meta-sha256", h.(string))
			}))
			defer srv.Close()
			send := func(resume bool) error {
				return j.uploadPackage(context.Background(), testS3Client(srv), ".", files, scenario.workers, resume)
			}
			start := time.Now()
			err = send(scenario.precheck)
			t.Logf("50 objects in %v, peak %d, PUT %d, HEAD %d", time.Since(start), peak.Load(), puts.Load(), heads.Load())
			if scenario.fail {
				if !errors.Is(err, upload) || metadata.Load() != 0 {
					t.Fatalf("failure did not prevent publication: %v", err)
				}
				return
			}
			mustRemote(t, err)
			if peak.Load() > int32(scenario.workers) || scenario.workers > 1 && peak.Load() < 2 {
				t.Fatal("incorrect concurrency")
			}
			var count int
			mustRemote(t, db.QueryRow("SELECT count(*) FROM receipts WHERE job=1").Scan(&count))
			want := int32(len(files))
			wantHeads := want
			if scenario.precheck {
				wantHeads *= 2
			}
			if count != len(files) || puts.Load() != want || heads.Load() != wantHeads || verified.Load() != want {
				t.Fatal("missing verification or extra requests")
			}
			stored.Delete(files[1].Name)
			mustRemote(t, send(true))
			if puts.Load() != want+1 {
				t.Fatal("resume should only PUT missing segment")
			}
		})
	}
}

func TestEarlyPlaybackWatermark(t *testing.T) {
	fixture(t)
	accept(t, assign())
	j := job{id: 1, prefix: "native/t/1/", remote: true, progress: &attemptProgress{}}
	var files []object
	names := []string{"init.mp4"}
	for i := range 12 {
		names = append(names, fmt.Sprintf("seg%05d.m4s", i))
	}
	names = append(names, "playlist.m3u8", "package.json")
	for _, name := range names {
		data := []byte(name)
		mustRemote(t, os.WriteFile(name, data, 0600))
		files = append(files, object{name, sha256Hex(data), int64(len(data))})
	}
	for _, fail := range []bool{false, true} {
		j.progress.preview.Store(nil)
		gap := make(chan struct{})
		release := make(chan struct{})
		var verified atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name := filepath.Base(r.URL.Path)
			if r.Method == "PUT" {
				io.Copy(io.Discard, r.Body)
				if name == "seg00010.m4s" {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					if fail {
						w.WriteHeader(403)
					}
				}
				return
			}
			if name == "package.json" || name == "playlist.m3u8" {
				if verified.Load() != 11 || j.progress.preview.Load() != nil {
					t.Error("preview before opening batch was verified")
				}
			} else {
				verified.Add(1)
			}
			if name == "seg00011.m4s" {
				close(gap)
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(name)))
			w.Header().Set("x-amz-meta-sha256", sha256Hex([]byte(name)))
		}))
		done := make(chan error, 1)
		go func() { done <- j.uploadPackage(t.Context(), testS3Client(srv), ".", files, 4, false) }()
		select {
		case <-gap:
			p := j.progress.preview.Load()
			if p == nil || p.Ready != 10 || p.Total != 12 || p.Prefix != j.prefix {
				t.Errorf("unsafe range: %+v", p)
			}
		case <-time.After(3 * time.Second):
			t.Error("never reached gap")
		}
		close(release)
		err := <-done
		srv.Close()
		p := j.progress.preview.Load()
		if fail {
			if !errors.Is(err, upload) || p != nil {
				t.Fatal("failed upload left a preview")
			}
		} else if err != nil || p == nil || p.Ready != 12 {
			t.Fatalf("lost final range: %+v %v", p, err)
		}
	}
}
