package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func recordedFailure(t *testing.T, reason string) failureDetail {
	t.Helper()
	var count int
	var got, raw string
	mustRemote(t, db.QueryRow(`SELECT count(*),j.reason,e.reason FROM jobs j JOIN events e ON e.job=j.id
 WHERE j.id=1 AND j.state='failed' AND e.kind='failure_detail'`).Scan(&count, &got, &raw))
	var d failureDetail
	mustRemote(t, json.Unmarshal([]byte(raw), &d))
	if count != 1 || got != reason || d.Reason != reason || len(raw) > 4096 {
		t.Fatalf("count=%d job=%q detail=%s", count, got, raw)
	}
	return d
}

func TestAmbiguousFailure(t *testing.T) {
	fixture(t)
	accept(t, assign())
	// Exercise worker re-parsing of an existing job, independently of admission.
	xml := strings.Replace(withExtra("second.mkv", 1999), "movie", "first.mkv", 1)
	_, err := db.Exec("UPDATE jobs SET nzb=? WHERE id=1", xml)
	mustRemote(t, err)
	if err = next(); err == nil || err.Error() != "ambiguous_media" {
		t.Fatal(err)
	}
	d := recordedFailure(t, "ambiguous_media")
	if d.Total != 2 || len(d.Candidates) != 2 || d.Candidates[0] != (candidateFile{"second.mkv", 1999, false, true}) || d.Candidates[1] != (candidateFile{"first.mkv", 2000, true, false}) {
		t.Fatal(d.Candidates)
	}
}

func TestRemoteParseFailure(t *testing.T) {
	for _, tc := range []struct{ name, reason, site string }{
		{"second.mkv", "ambiguous_media", "selectFeature"},
		{"a.part01.rar", "unsupported_format", "parse.archive_extra"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			fixture(t)
			w := workerFixture(strings.Replace(withExtra(tc.name, 1999), "movie", "first.mkv", 1))
			reports := make(chan agentReport, 1)
			r := remoteFixture(t, http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/api/agent/report" {
					var b agentReport
					json.NewDecoder(req.Body).Decode(&b)
					reports <- b
					out.Write([]byte(`{"ok":true}`))
					return
				}
				w.ServeHTTP(out, req)
			}))
			mustRemote(t, r.poll())
			for range 3 {
				mustRemote(t, r.sync())
			}
			remoteCheck(t, "SELECT count(*) FROM jobs", "0")
			remoteCheck(t, "SELECT reason FROM rutter_attempts", tc.reason)
			var raw string
			mustRemote(t, db.QueryRow("SELECT reason FROM events WHERE kind='failure_detail' AND job IS NULL").Scan(&raw))
			var d failureDetail
			mustRemote(t, json.Unmarshal([]byte(raw), &d))
			if d.RemoteID != 1 || d.Generation != 7 || d.Site != tc.site || d.Reason != tc.reason {
				t.Fatal(raw)
			}
			if tc.reason == "unsupported_format" && (d.Name != "first.mkv" || d.Extension != ".mkv") {
				t.Fatal(raw)
			}
			if len(reports) != 1 || (<-reports).Reason != tc.reason {
				t.Fatal("missing or incorrect failure report")
			}
		})
	}
}

func TestVolumeSignatureFailure(t *testing.T) {
	fixture(t)
	c := assign()
	c.NZB = strings.Replace(largeNZB(1), "test.mkv", "film.part01.rar", 1)
	accept(t, c)
	articleServer(t, func(n int) []byte { return post([]byte("PK\x03\x04test"), n, 0, 8) })
	if err := next(); !errors.Is(err, unsupported) {
		t.Fatal(err)
	}
	d := recordedFailure(t, "unsupported_format")
	if d.Site != "acquire.volume_signature" || d.FirstBytes != "504b0304" || d.Name != "film.part01.rar" || d.Extension != ".rar" {
		t.Fatal(d)
	}
}

func TestFailureBounds(t *testing.T) {
	files := make([]mediaFile, 50)
	for i := range files {
		files[i].Name = strings.Repeat("<", 300)
	}
	d := ambiguous(files, 49, 48).(*failureDetail)
	raw := d.json()
	var got failureDetail
	mustRemote(t, json.Unmarshal([]byte(raw), &got))
	if len(raw) > 4096 || !got.Truncated || got.Total != 50 || len(got.Candidates) > 32 || !got.Candidates[len(got.Candidates)-1].Feature || !got.Candidates[len(got.Candidates)-2].Trigger {
		t.Fatal(raw)
	}
}

func TestUploadFailure(t *testing.T) {
	fixture(t)
	accept(t, assign())
	data := []byte("segment")
	mustRemote(t, os.MkdirAll("scratch/1/package", 0700))
	mustRemote(t, os.WriteFile("scratch/1/package/test.m4s", data, 0600))
	cached, err := json.Marshal(output{Prefix: "native/t/1/", Files: []object{{"test.m4s", sha256Hex(data), int64(len(data))}}})
	mustRemote(t, err)
	_, err = db.Exec("INSERT INTO packaged VALUES(1,?)", string(cached))
	mustRemote(t, err)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Authorization: secret https://example/?X-Amz-Signature=hidden</Message></Error>`))
	}))
	defer server.Close()
	original := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	defer func() { http.DefaultTransport = original }()
	t.Setenv("S3_ENDPOINT", server.URL)
	t.Setenv("S3_BUCKET", "bucket")
	t.Setenv("S3_KEY", "access")
	t.Setenv("S3_SECRET", "secret")
	if err = next(); !errors.Is(err, upload) {
		t.Fatal(err)
	}
	d := recordedFailure(t, "upload_failed")
	if d.Message != "S3 PUT -> 403: AccessDenied [redacted]" {
		t.Fatal(d.Message)
	}
}

func TestArchiveFailure(t *testing.T) {
	for _, tc := range []struct {
		site, name string
		data       []byte
	}{
		{"extract.open", "film.rar", []byte("Rar!broken")},
		{"extract.entry", "../film.mkv", archive("../film.mkv", []byte("video"), 0)},
	} {
		t.Run(tc.site, func(t *testing.T) {
			fixture(t)
			c := assign()
			c.NZB = strings.Replace(largeNZB(1), "test.mkv", "film.rar", 1)
			accept(t, c)
			articleServer(t, func(n int) []byte { return post(tc.data, n, 0, len(tc.data)) })
			if err := next(); !errors.Is(err, unsupported) {
				t.Fatal(err)
			}
			d := recordedFailure(t, "unsupported_format")
			if d.Site != tc.site || d.Name != tc.name {
				t.Fatal(d)
			}
		})
	}
}

func TestExtractedMemberAttribution(t *testing.T) {
	fixture(t)
	c := assign()
	c.NZB = strings.Replace(largeNZB(1), "test.mkv", "movie.part01.rar", 1)
	accept(t, c)
	data := archive("movie.avi", []byte("RIFF1234"), 0)
	articleServer(t, func(n int) []byte { return post(data, n, 0, len(data)) })
	if err := next(); !errors.Is(err, unsupported) {
		t.Fatal(err)
	}
	d := recordedFailure(t, "unsupported_format")
	if d.Name != "movie.avi" || d.Extension != ".avi" || d.FirstBytes != "5249464631323334" {
		t.Fatalf("expected member attribution, got %+v", d)
	}
}

func TestLocalParseFailureIdempotentOnReplay(t *testing.T) {
	fixture(t)
	c := assign()
	c.NZB = strings.Replace(withExtra("second.mkv", 1999), "movie", "first.mkv", 1)
	for i := range 2 {
		if _, err := apply(c); err == nil || err.Error() != "ambiguous_media" {
			t.Fatalf("call %d: expected ambiguous_media, got %v", i+1, err)
		}
	}
	var count int
	mustRemote(t, db.QueryRow("SELECT count(*) FROM events WHERE job IS NULL AND kind='failure_detail'").Scan(&count))
	if count != 1 {
		t.Fatalf("expected 1 jobless failure_detail row on replay, got %d", count)
	}
}

func TestDurationDetail(t *testing.T) {
	fixture(t)
	accept(t, assign())
	b := []byte("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:10.5,\nseg00000.m4s\n#EXT-X-ENDLIST\n")
	mustRemote(t, os.WriteFile("playlist.m3u8", b, 0600))
	_, err := files(".", 20)
	if !errors.Is(err, processing) {
		t.Fatal(err)
	}
	mustRemote(t, (job{id: 1}).fail("failed", err))
	d := recordedFailure(t, "media_processing")
	if d.Site != "playlist.duration" || d.PlaylistSeconds != 10.5 || d.ExpectedSeconds != 20 || d.Segments != 1 {
		t.Fatal(d)
	}
}
func TestMuxDetailRedaction(t *testing.T) {
	msg := muxDiagnostic("http://127.0.0.1/private/secret: Invalid data found when processing input")
	detail := processingAt(msg.site())
	if detail.Site != "mux.invalid_input" || strings.Contains(detail.json(), "secret") {
		t.Fatal(detail)
	}
}
func TestRARReadDetail(t *testing.T) {
	fixture(t)
	accept(t, assign())
	b := archive("film.mkv", []byte("example"), 0)
	b[len(b)-8] ^= 1
	mustRemote(t, os.WriteFile("test.rar", b, 0600))
	_, err := extract("test.rar", "out", 1)
	if !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
	mustRemote(t, (job{id: 1}).fail("failed", err))
	d := recordedFailure(t, "integrity_failure")
	if d.Site != "extract.member_read" || d.ExpectedBytes != 7 || d.Volume != 1 {
		t.Fatal(d)
	}
}
