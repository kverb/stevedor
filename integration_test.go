package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func fixture(t *testing.T) {
	t.Setenv("RUTTER_URL", "")
	t.Setenv("RUTTER_AGENT_TOKEN", "")
	t.Helper()
	t.Chdir(t.TempDir())
	if e := open(); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
}
func post(b []byte, n, start, end int) []byte {
	var raw bytes.Buffer
	fmt.Fprintf(&raw, "=ybegin part=%d line=128 size=%d name=test.mkv\n=ypart begin=%d end=%d\n", n, len(b), start+1, end)
	for i, x := range b[start:end] {
		if i != 0 && i%120 == 0 {
			raw.WriteByte('\n')
		}
		x += 42
		switch x {
		case 0, 10, 13, 61:
			raw.WriteByte('=')
			x += 64
		}
		raw.WriteByte(x)
	}
	fmt.Fprintf(&raw, "\n=yend size=%d pcrc32=%08x crc32=%08x\n", end-start, crc32.ChecksumIEEE(b[start:end]), crc32.ChecksumIEEE(b))
	return raw.Bytes()
}
func TestDecode(t *testing.T) {
	b := []byte{4, 19, 214, 215, 224, 227}
	raw := post(b, 1, 0, len(b))
	p, e := decode(raw, 1)
	if e != nil || !bytes.Equal(p.data, b) {
		t.Fatal(e)
	}
	for _, bad := range [][]byte{raw[:len(raw)-40], bytes.Replace(raw, []byte("name=test"), []byte("name=../test"), 1), bytes.Replace(raw, []byte("pcrc32="), []byte("pcrc32=0"), 1)} {
		if _, e = decode(bad, 1); e == nil {
			t.Fatal("accepted corrupt part")
		}
	}
}

const nzb = `<nzb><file subject="movie"><segments><segment bytes="1000" number="2">Two@host</segment><segment bytes="1000" number="1">One@host</segment></segments></file></nzb>`

func assign() command {
	return command{CommandID: "first", Acquisition: "a", Attempt: "t", Generation: 1, Revision: 1, Op: "assign", NZB: nzb}
}
func accept(t *testing.T, c command) {
	t.Helper()
	r, e := apply(c)
	if e != nil || r != "accepted" {
		t.Fatal(r, e)
	}
}
func TestControl(t *testing.T) {
	fixture(t)
	c := assign()
	accept(t, c)
	accept(t, c)
	c.CommandID = "pause"
	c.Op = "pause"
	c.Revision++
	accept(t, c)
	c.CommandID = "old"
	c.Op = "resume"
	if r, _ := apply(c); r != "rejected" {
		t.Fatal(r)
	}
	c = assign()
	c.Generation++
	c.Revision = 3
	c.CommandID = "new"
	accept(t, c)
	if (job{id: 1}).active() != stopped {
		t.Fatal("old generation active")
	}
	c.CommandID = "cancel"
	c.Revision++
	c.Op = "cancel"
	accept(t, c)
	if (job{id: 2}).active() != stopped {
		t.Fatal("cancel")
	}
}
func TestPipeline(t *testing.T) {
	if os.Getenv("STEVEDOR_FIXTURE_CHILD") == "yes" {
		os.Args = []string{"stevedor", "daemon"}
		main()
		return
	}

	for _, extra := range []string{"", "sample.mkv", "Movie.TRAILER.mp4"} {
		t.Run("feature_"+extra, func(t *testing.T) { testPipeline(t, extra) })
	}
}

func testPipeline(t *testing.T, extra string) {
	fixture(t)
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, e := exec.LookPath(bin); e != nil {
			t.Skip(bin + " required")
		}
	}
	if out, e := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "13", "-c:v", "libx264", "-threads", "2", "-g", "48", "-c:a", "aac", "test.mkv").CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
	b, e := os.ReadFile("test.mkv")
	if e != nil {
		t.Fatal(e)
	}
	parts := map[string][]byte{"BODY <One@host>": post(b, 1, 0, len(b)/2), "BODY <Two@host>": post(b, 2, len(b)/2, len(b))}
	paused := make(chan string, 2)
	var holdUpload atomic.Bool
	holdUpload.Store(true)
	var fail atomic.Bool
	fail.Store(true)
	cert := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=test/") {
			w.WriteHeader(403)
			return
		}
		dst := "objects/" + strings.TrimPrefix(r.URL.Path, "/bucket/")
		if r.Method == "PUT" {
			if strings.HasSuffix(dst, "playlist.m3u8") && fail.Load() {
				if holdUpload.CompareAndSwap(true, false) {
					io.Copy(io.Discard, r.Body)
					paused <- "upload"
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}
					return
				}
				w.WriteHeader(503)
				io.WriteString(w, `<Error><Code>SlowDown</Code><Message>retry later</Message><Request>Authorization: local https://example/?signed</Request></Error>`)
				return
			}
			b, e := io.ReadAll(r.Body)
			if e != nil || sha256Hex(b) != r.Header.Get("x-amz-content-sha256") {
				w.WriteHeader(400)
				return
			}
			if os.MkdirAll(filepath.Dir(dst), 0700) != nil || os.WriteFile(dst, b, 0600) != nil {
				w.WriteHeader(500)
			}
			return
		}
		hash, n, e := fileSHA256(dst)
		if e != nil {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		w.Header().Set("x-amz-meta-sha256", hash)
	}))
	defer cert.Close()
	if e = os.WriteFile("test.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate().Raw}), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("SSL_CERT_FILE", "test.pem")
	l, e := tls.Listen("tcp", "127.0.0.1:0", cert.TLS)
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	var calls atomic.Int32
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				p := textproto.NewConn(c)
				p.PrintfLine("200 test")
				for {
					line, e := p.ReadLine()
					if e != nil {
						return
					}
					switch line {
					case "AUTHINFO USER demo":
						p.PrintfLine("381 password")
					case "AUTHINFO PASS pass":
						p.PrintfLine("281 ok")
					default:
						raw, ok := parts[line]
						if !ok {
							return
						}
						if calls.Add(1) == 2 {
							paused <- "download"
							p.ReadLine()
							return
						}
						p.PrintfLine("222 body")
						w := p.DotWriter()
						w.Write(raw)
						w.Close()
					}
				}
			}(c)
		}
	}()
	t.Setenv("NNTP_ADDR", l.Addr().String())
	t.Setenv("NNTP_USER", "demo")
	t.Setenv("NNTP_PASS", "pass")
	c := assign()
	if extra != "" {
		c.NZB = withExtra(extra, 900)
	}
	accept(t, c)
	t.Setenv("S3_ENDPOINT", cert.URL)
	t.Setenv("S3_BUCKET", "bucket")
	t.Setenv("S3_KEY", "test")
	t.Setenv("S3_SECRET", "local")
	t.Setenv("CONNECTIONS", "1")
	t.Setenv("CONTROL_TOKEN", "")
	start := time.Now()
	for _, stage := range []string{"download", "upload"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPipeline$")
		cmd.Env = append(os.Environ(), "STEVEDOR_FIXTURE_CHILD=yes")
		cmd.Stderr = os.Stderr
		if e = cmd.Start(); e != nil {
			t.Fatal(e)
		}
		var got string
		select {
		case got = <-paused:
		case <-time.After(10 * time.Second):
		}
		cmd.Process.Kill()
		cmd.Wait()
		if got != stage {
			t.Fatalf("expected %s saw %s", stage, got)
		}
	}

	if e = next(); !errors.Is(e, upload) {
		t.Fatal(e)
	}
	if d := recordedFailure(t, "upload_failed"); d.Message != "S3 PUT -> 503: SlowDown retry later" || d.Attempts != maxUploadAttempts || d.Site != "upload.put" {
		t.Fatalf("unexpected upload failure detail: %+v", d)
	}
	var scratch int64
	filepath.Walk("scratch", func(_ string, i os.FileInfo, e error) error {
		if e == nil && !i.IsDir() {
			scratch += i.Size()
		}
		return e
	})
	t.Logf("scratch at upload %d", scratch)
	src, e := os.ReadFile("scratch/1/source")
	if e != nil || !bytes.Equal(src, b) {
		t.Fatal("source mismatch", e)
	}
	db.Close()
	if e = open(); e != nil {
		t.Fatal(e)
	}
	c.Op = "retry_stage"
	c.CommandID = "again"
	c.Revision++
	accept(t, c)
	fail.Store(false)
	if e = next(); e != nil {
		t.Fatal(e)
	}
	if calls.Load() != 3 {
		t.Fatal("redownload", calls.Load())
	}
	if extra != "" {
		var count int
		var name string
		var size int
		if e = db.QueryRow(`SELECT count(*),json_extract(reason,'$[0].name'),json_extract(reason,'$[0].bytes')
			FROM events WHERE job=1 AND kind='ignored_files'`).Scan(&count, &name, &size); e != nil || count != 1 || name != extra || size != 900 {
			t.Fatalf("ignored_files count=%d name=%q bytes=%d err=%v", count, name, size, e)
		}
	}
	var count, uploaded int
	if e = db.QueryRow("SELECT count(*) FROM library").Scan(&count); e != nil || count != 1 {
		t.Fatal(count, e)
	}
	db.QueryRow("SELECT uploaded FROM snapshot").Scan(&uploaded)
	var usage syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
	t.Logf("source %d output %d elapsed %v test MaxRSS %d KiB", len(b), uploaded, time.Since(start), usage.Maxrss)
	frames, e := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames", "-show_entries", "stream=nb_read_frames", "-of", "csv=p=0", "objects/native/t/1/playlist.m3u8").CombinedOutput()
	if e != nil || !strings.Contains(string(frames), "312") {
		t.Fatalf("frames %s %v", frames, e)
	}
	if out, e := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", "objects/native/t/1/playlist.m3u8", "-max_muxing_queue_size", "4096", "-f", "null", "-").CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
}
func TestInvalid(t *testing.T) {
	for _, s := range []string{"bad\r\nid@foo", "<bad>", "A B@x"} {
		if _, e := parse(strings.Replace(nzb, "Two@host", s, 1)); e == nil {
			t.Fatal(s)
		}
	}
}

func TestFallback(t *testing.T) {
	fixture(t)
	c := assign()
	c.Alternatives = []candidate{{Attempt: "B", Eligible: true, NZB: nzb}, {Attempt: "bad", NZB: nzb}, {Attempt: "C", Eligible: true, NZB: strings.ReplaceAll(nzb, "host", "other")}}
	accept(t, c)
	if e := (job{id: 1, acq: "a"}).fail("failed", password); e != nil {
		t.Fatal(e)
	}
	var a, b string
	if e := db.QueryRow("SELECT attempt FROM jobs WHERE state='queued'").Scan(&a); e != nil || a != "C" {
		t.Fatal(a, e)
	}
	if e := db.QueryRow("SELECT rejection FROM history WHERE attempt='B'").Scan(&b); e != nil || b != "duplicate_payload" {
		t.Fatal(b, e)
	}
	if e := query(os.Stdout, "SELECT * FROM report"); e != nil {
		t.Fatal(e)
	}
}
func TestBackend(t *testing.T) {
	fixture(t)
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct{ Params []any }
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Params) != 11 || body.Params[6] != "t" {
			t.Error("wrong append")
		}
		fmt.Fprint(w, `{"result":42}`)
	}))
	defer srv.Close()
	if e := os.WriteFile("test.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("SSL_CERT_FILE", "test.pem")
	t.Setenv("BACKEND", "nzbget")
	t.Setenv("NZBGET_URL", srv.URL)
	t.Setenv("NZBGET_USER", "user")
	t.Setenv("NZBGET_PASS", "password")
	c := assign()
	c.Name = "release"
	c.Category = "test"
	for range 2 {
		if r, e := dispatch(c); r != "42" || e != nil {
			t.Fatal(r, e)
		}
	}
	t.Setenv("BACKEND", "native")
	if _, e := dispatch(c); e == nil || calls.Load() != 1 {
		t.Fatal("double dispatch")
	}
}
func TestBounds(t *testing.T) {
	fixture(t)
	accept(t, assign())
	j := job{id: 1}
	f, e := os.Create("test")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	p := part{total: 6, whole: -1, data: []byte("abc")}
	if e = j.save(f, 1, p); e != nil {
		t.Fatal(e)
	}
	p.start = 2
	if e = j.save(f, 2, p); e != corrupt {
		t.Fatal("overlap", e)
	}
	if e = j.verify(f, 1); e != corrupt {
		t.Fatal("hole", e)
	}
	t.Setenv("FREE_BYTES", "9223372036854775807")
	if e = next(); e != low {
		t.Fatal(e)
	}
	if e = query(io.Discard, "SELECT * FROM summary"); e != nil {
		t.Fatal(e)
	}
}
func TestPool(t *testing.T) {
	p := newPool(1)
	defer close(p.done)
	s := <-p.free
	var order []waiter
	for _, id := range []int{1, 2, 1, 1, 1, 1} {
		w := waiter{id, 3, make(chan *session, 1)}
		order = append(order, w)
		p.waiting <- w
	}
	for _, i := range []int{0, 2, 3, 1, 4, 5} {
		p.free <- s
		select {
		case s = <-order[i].ready:
		case <-time.After(time.Second):
			t.Fatal(i)
		}
	}
}

func withExtra(name string, size int) string {
	extra := fmt.Sprintf(`<file subject="release &quot;%s&quot; yEnc (1/1)"><segments><segment bytes="%d" number="1">extra@host</segment></segments></file>`, name, size)
	return strings.Replace(nzb, "<nzb>", "<nzb>"+extra, 1)
}

func TestFeatureSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int
		ambiguous bool
	}{
		{"episode2.mkv", 2000, true}, {"episode2.mkv", 200, true}, {"episode2.mkv", 199, false},
		{"movie_Extras.mkv", 1500, false}, {"Resampled.mkv", 500, true},
	} {
		m, err := parse(withExtra(tc.name, tc.size))
		if tc.ambiguous {
			if err == nil || err.Error() != "ambiguous_media" {
				t.Errorf("%v: %v", tc, err)
			}
		} else if err != nil || m.contentBytes != 2000 || len(m.segments) != 2 || len(m.ignored) != 1 || m.ignored[0].Name != tc.name {
			t.Errorf("%v: %+v %v", tc, m, err)
		}
	}
}

func TestDecodeBlankPrefix(t *testing.T) {
	data := []byte("payload")
	raw := post(data, 1, 0, len(data))
	for prefix, valid := range map[string]bool{
		"\n":                        true,
		"\r\n\r\n":                  true,
		"\n\n\n\n":                  true,
		"\n\n\n\n\n":                true,
		"\ntext\n":                  true,
		" \n":                       true,
		strings.Repeat("x\n", 70):   false,
	} {
		p, err := decode(append([]byte(prefix), raw...), 1)
		if valid {
			if err != nil || !bytes.Equal(p.data, data) {
				t.Fatal(prefix, err)
			}
		} else if err == nil {
			t.Errorf("accepted prefix %q", prefix)
		}
	}
	bad := bytes.Replace(raw, []byte("pcrc32="), []byte("pcrc32=f"), 1)
	if _, err := decode(append([]byte("\n"), bad...), 1); err == nil {
		t.Fatal("accepted bad CRC")
	}
}
