package main

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnpaddedPartCRC(t *testing.T) {
	// Exercise real 768,000-byte boundaries on both sides of segment 2048.
	b := make([]byte, 768000)
	for n := 2047; n <= 2049; n++ {
		for i := 0; ; i++ {
			copy(b, fmt.Sprintf("%04d-%08d", n, i))
			if crc32.ChecksumIEEE(b) < 1<<28 {
				break
			}
		}
		raw := post(b, n, 0, len(b))
		raw = bytes.Replace(raw, []byte("size=768000 name="), []byte("size=1970291327 name="), 1)
		raw = bytes.Replace(raw, []byte("begin=1 end=768000"), []byte(fmt.Sprintf("begin=%d end=%d", (n-1)*len(b)+1, n*len(b))), 1)
		short := fmt.Sprintf("%x", crc32.ChecksumIEEE(b))
		trailer := bytes.Index(raw, []byte("pcrc32="))
		raw = append(raw[:trailer], []byte("pcrc32="+short+"\n")...)
		p, e := decode(raw, n)
		if e != nil || !bytes.Equal(p.data, b) || p.start != int64((n-1)*len(b)) {
			t.Fatalf("part %d pcrc32=%s: %v at %d", n, short, e, p.start)
		}
		for _, bad := range []string{"", "x", "123456789", fmt.Sprintf("%x", crc32.ChecksumIEEE(b)^1)} {
			if _, e = decode(append(raw[:trailer], []byte("pcrc32="+bad+"\n")...), n); e == nil {
				t.Fatal("accepted bad checksum", bad)
			}
		}
	}
}

func largeNZB(count int) string {
	var b strings.Builder
	b.WriteString(`<nzb><file subject="test.mkv"><segments>`)
	for i := 0; i < count; i++ {
		if i == 1024 || i == 2048 {
			b.WriteString("</segments><segments>")
		}
		n := (i*2053)%count + 1
		fmt.Fprintf(&b, `<segment number="%d" bytes="128">article-%d@fixture</segment>`, n, n)
	}
	b.WriteString("</segments></file></nzb>")
	return b.String()
}
func TestLargeEnumeration(t *testing.T) {
	for _, count := range []int{2566, 3072} {
		m, e := parse(largeNZB(count))
		if e != nil || len(m.segments) != count {
			t.Fatalf("expected %d, got %d: %v", count, len(m.segments), e)
		}
		for i, s := range m.segments {
			if s.Number != (i*2053)%count+1 || s.ID != fmt.Sprintf("article-%d@fixture", s.Number) {
				t.Fatal(i, s.Number)
			}
		}
	}
}

// Article numbers identify byte ranges, independently of XML order or the
// order in which the four TLS clients finish their requests.
func articleServer(t *testing.T, body func(int) []byte) {
	t.Helper()
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	if e := os.WriteFile("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate().Raw}), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("SSL_CERT_FILE", "ca.pem")
	l, e := tls.Listen("tcp", "127.0.0.1:0", cert.TLS)
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("NNTP_ADDR", l.Addr().String())
	t.Setenv("NNTP_USER", "demo")
	t.Setenv("NNTP_PASS", "pass")
	t.Setenv("CONTROL_TOKEN", "")
	t.Setenv("CONNECTIONS", "4")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				c.SetDeadline(time.Now().Add(3 * time.Minute))
				p := textproto.NewConn(c)
				p.PrintfLine("200 fixture")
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
						var n int
						if _, e = fmt.Sscanf(line, "BODY <article-%d@fixture>", &n); e != nil {
							return
						}
						data := body(n)
						if data == nil {
							p.PrintfLine("430 missing")
							continue
						}
						p.PrintfLine("222 body")
						w := p.DotWriter()
						w.Write(data)
						w.Close()
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() { l.Close(); wg.Wait() })
}

const markerSize = 128

func markedSource(n int) []byte {
	b := make([]byte, n*markerSize)
	for i := 0; i < n; i++ {
		row := b[i*markerSize:][:markerSize]
		for k := range row {
			row[k] = byte(31*i + k)
		}
		binary.LittleEndian.PutUint64(row[8:], uint64(i+1))
	}
	return b
}

func readDownloadDetail(t *testing.T) downloadDetail {
	t.Helper()
	var raw string
	var d downloadDetail
	if e := db.QueryRow("SELECT reason FROM events WHERE kind='download_detail' AND job=1 ORDER BY seq DESC LIMIT 1").Scan(&raw); e != nil {
		t.Fatal(e)
	}
	if e := json.Unmarshal([]byte(raw), &d); e != nil {
		t.Fatal(e)
	}
	return d
}

func TestLargeDownloadRestart(t *testing.T) {
	fixture(t)
	const count = 3072
	data := markedSource(count)
	c := assign()
	c.NZB = largeNZB(count)
	accept(t, c)
	var calls atomic.Int32
	var resume atomic.Bool
	var repeated atomic.Int32
	committed := make([]bool, count+1)
	paused := make(chan struct{})
	release := make(chan struct{})
	articleServer(t, func(n int) []byte {
		if n < 1 || n > count {
			return nil
		}
		if !resume.Load() {
			if call := calls.Add(1); call > 2100 {
				if call == 2101 {
					close(paused)
				}
				<-release
				return nil
			}
		} else if committed[n] {
			repeated.Add(1)
		}
		start := (n - 1) * markerSize
		raw := post(data, n, start, start+markerSize)
		// Reproduce a poster which omits leading zeroes from part CRCs.
		crc := crc32.ChecksumIEEE(data[start : start+markerSize])
		return bytes.Replace(raw, []byte(fmt.Sprintf("pcrc32=%08x", crc)), []byte(fmt.Sprintf("pcrc32=%x", crc)), 1)
	})
	cmd := exec.Command(os.Args[0], "-test.run=^TestPipeline$")
	cmd.Env = append(os.Environ(), "STEVEDOR_FIXTURE_CHILD=yes")
	cmd.Stderr = os.Stderr
	if e := cmd.Start(); e != nil {
		t.Fatal(e)
	}
	var timeout bool
	select {
	case <-paused:
	case <-time.After(120 * time.Second):
		timeout = true
	}
	cmd.Process.Kill()
	cmd.Wait()
	close(release)
	if timeout {
		t.Fatalf("download stalled after %d requests", calls.Load())
	}
	rows, e := db.Query("SELECT num FROM parts WHERE job=1")
	if e != nil {
		t.Fatal(e)
	}
	saved := 0
	for rows.Next() {
		var n int
		if e = rows.Scan(&n); e != nil {
			t.Fatal(e)
		}
		committed[n] = true
		saved++
	}
	if e = rows.Err(); e != nil {
		t.Fatal(e)
	}
	if saved < 2048 || saved > 2100 {
		t.Fatalf("unexpected checkpoint count %d", saved)
	}
	// Force the restarted agent to revalidate one committed range.
	f, e := os.OpenFile("scratch/1/source", os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	for n, ok := range committed {
		if ok {
			if _, e = f.WriteAt([]byte{data[(n-1)*markerSize] ^ 1}, int64((n-1)*markerSize)); e != nil {
				t.Fatal(e)
			}
			committed[n] = false
			break
		}
	}
	f.Close()
	resume.Store(true)
	m, e := parse(c.NZB)
	if e != nil {
		t.Fatal(e)
	}
	src, e := (job{id: 1, dir: "scratch/1"}).acquire(m)
	if e != nil {
		t.Fatal(e)
	}
	got, e := os.ReadFile(src)
	if e != nil || !bytes.Equal(got, data) {
		t.Fatal("wrong assembly", e)
	}
	d := readDownloadDetail(t)
	if d.Expected != count || d.Resumed != saved-1 || d.Fetched != count-saved+1 || d.Decoded != int64(len(data)) || d.Missing != 0 || d.ShortCRC == 0 || repeated.Load() != 0 {
		t.Fatal(d, repeated.Load())
	}
	t.Logf("verified %d bytes, resumed %d, fetched %d", len(got), d.Resumed, d.Fetched)
}

func TestMissingArticlesStopBeforeParity(t *testing.T) {
	fixture(t)
	const count = 64
	data := markedSource(count)
	c := assign()
	c.NZB = strings.Replace(largeNZB(count), "</nzb>", `<file subject="test.par2"><segments><segment number="1" bytes="128">article-65@fixture</segment></segments></file></nzb>`, 1)
	accept(t, c)
	var parity atomic.Int32
	articleServer(t, func(n int) []byte {
		switch n {
		case 3, 21, 59:
			return nil
		case 65:
			parity.Add(1)
			return nil
		}
		return post(data, n, (n-1)*markerSize, n*markerSize)
	})
	e := next()
	if e == nil || e.Error() != "download_missing_articles" {
		t.Fatal(e)
	}
	d := readDownloadDetail(t)
	if d.File != "source" || d.Expected != count || d.Missing != 3 || d.Misses != 3 || d.Fetched != count-3 || d.Unattempted != 0 || !slices.Equal(d.Sample, []int{3, 21, 59}) {
		t.Fatal(d)
	}
	var reason string
	e = db.QueryRow(`SELECT reason FROM jobs WHERE state='failed' AND id=1 AND NOT EXISTS(SELECT 1 FROM events WHERE job=1 AND kind IN ('verify','par2_verify','package','publish'))`).Scan(&reason)
	if e != nil || reason != "download_missing_articles" || parity.Load() != 0 {
		t.Fatal(reason, e, parity.Load())
	}
}

// A complete count alone must not let a sparse assembly reach PAR2.
func TestCompleteCountWithGap(t *testing.T) {
	fixture(t)
	c := assign()
	c.NZB = strings.Replace(nzb, "</nzb>", `<file subject="test.par2"><segments><segment number="1" bytes="100">par@fixture</segment></segments></file></nzb>`, 1)
	accept(t, c)
	if e := os.MkdirAll("scratch/1", 0700); e != nil {
		t.Fatal(e)
	}
	f, e := os.Create("scratch/1/source")
	if e != nil {
		t.Fatal(e)
	}
	for i, offset := range []int64{0, 5} {
		if e = (job{id: 1}).save(f, i+1, part{start: offset, total: 9, whole: -1, data: []byte("test")}); e != nil {
			t.Fatal(e)
		}
	}
	f.Close()
	if e = next(); e == nil || e.Error() != "download_invalid_assembly" {
		t.Fatal(e)
	}
	d := readDownloadDetail(t)
	if d.Expected != 2 || d.Resumed != 2 || d.Missing != 0 || d.Decoded != 8 {
		t.Fatal(d)
	}
	var count int
	if e = db.QueryRow("SELECT count(*) FROM events WHERE job=1 AND kind IN ('verify','par2_verify')").Scan(&count); e != nil || count != 0 {
		t.Fatal(count, e)
	}
}

func TestNNTPStatusAndMissingNoRetry(t *testing.T) {
	for _, tc := range []struct {
		line string
		want error
	}{
		{"430 no such article\r\n", missing},
		{"423 bad article number\r\n", missing},
		{"451 removed by DMCA\r\n", missing},
		{"502 Too many connections\r\n", transient},
		{"502 connection limit reached\r\n", transient},
		{"502 Authentication failed\r\n", auth},
		{"481 auth required\r\n", auth},
		{"400 service temporarily unavailable\r\n", transient},
	} {
		s := &session{tp: textproto.NewConn(struct {
			io.Reader
			io.Writer
			io.Closer
		}{strings.NewReader(tc.line), io.Discard, io.NopCloser(nil)})}
		if got := s.status(222); got != tc.want {
			t.Errorf("status(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
	fixture(t)
	var calls int
	articleServer(t, func(n int) []byte {
		calls++
		return nil
	})
	accept(t, assign())
	s := &session{}
	defer s.close()
	_, err := (job{id: 1}).fetchArticle(s, segment{Number: 1, ID: "article-1@fixture"})
	if err != missing {
		t.Fatalf("expected missing, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 NNTP BODY call on 430 (no retry), got %d", calls)
	}
	if s.conn == nil {
		t.Fatalf("expected NNTP connection to remain open after 430")
	}
}

func TestYencAndNzbQuirks(t *testing.T) {
	// 1. ISO-8859-1 NZB with HTML entity, empty <file>, and duplicate segment number
	nzb := `<?xml version="1.0" encoding="iso-8859-1"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file subject="empty.nfo"><segments></segments></file>
  <file subject="Am&eacute;lie.2001.1080p.mkv (1/1)">
    <segments>
      <segment bytes="1000" number="1">a1@fixture</segment>
      <segment bytes="1000" number="1">a1-dup@fixture</segment>
    </segments>
  </file>
</nzb>`
	m, err := parse(nzb)
	if err != nil {
		t.Fatalf("parse iso-8859-1/HTML-entity/dup-seg NZB failed: %v", err)
	}
	if len(m.segments) != 1 || m.segments[0].ID != "a1@fixture" {
		t.Fatalf("unexpected segments: %+v", m.segments)
	}

	// 2. yEnc with preamble lines, inline =ypart, mismatched part=, path in name=,
	// whole-file size in =yend, and trailing signature lines after =yend
	payload := []byte("hello world yenc quirks test")
	crc := crc32.ChecksumIEEE(payload)
	var enc bytes.Buffer
	for _, b := range payload {
		v := b + 42
		if v == 0 || v == '\n' || v == '\r' || v == '=' {
			enc.WriteByte('=')
			enc.WriteByte(v + 64)
		} else {
			enc.WriteByte(v)
		}
	}
	raw := fmt.Sprintf("Preamble line 1\n\nPreamble line 2\n=ybegin part=99 line=128 size=100 name=SubDir/movie.mkv =ypart begin=1 end=%d\n%s\n=yend size=100 pcrc32=%08x\n\n-- trailing sig\n",
		len(payload), enc.String(), crc)
	p, err := decode([]byte(raw), 1)
	if err != nil {
		t.Fatalf("decode quirky yEnc failed: %v", err)
	}
	if !bytes.Equal(p.data, payload) || p.start != 0 || p.total != 100 {
		t.Fatalf("decoded mismatch: data=%q start=%d total=%d", p.data, p.start, p.total)
	}
}

func TestDualPartRarAndSubtitles(t *testing.T) {
	nzb := `<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file subject='"Movie.2024.part01.rar" yEnc (1/1)'><segments><segment bytes="500000" number="1">m1@fixture</segment></segments></file>
  <file subject='"Movie.2024.part02.rar" yEnc (1/1)'><segments><segment bytes="500000" number="1">m2@fixture</segment></segments></file>
  <file subject='"Movie.2024.Subs.part01.rar" yEnc (1/1)'><segments><segment bytes="5000" number="1">s1@fixture</segment></segments></file>
  <file subject='"Movie.2024.en.srt" yEnc (1/1)'><segments><segment bytes="2000" number="1">sub1@fixture</segment></segments></file>
</nzb>`
	m, err := parse(nzb)
	if err != nil {
		t.Fatalf("parse dual part RAR + srt failed: %v", err)
	}
	if len(m.volumes) != 2 || len(m.ignored) != 2 {
		t.Fatalf("expected 2 main volumes and 2 ignored extras, got volumes=%d ignored=%d", len(m.volumes), len(m.ignored))
	}
	for _, ext := range []string{"a.srt", "a.sub", "a.idx", "a.ass", "a.ssa", "a.sup", "a.vtt"} {
		if !metadataFile(ext) {
			t.Errorf("expected metadataFile(%q) == true", ext)
		}
	}
}

func TestNzbPasswordMetaAndCurly(t *testing.T) {
	nzb1 := `<nzb><head><meta type="password">s3cr3t!</meta></head><file subject="movie.mkv"><segments><segment bytes="100" number="1">a@b</segment></segments></file></nzb>`
	m1, err := parse(nzb1)
	if err != nil || m1.password != "s3cr3t!" {
		t.Fatalf("meta password parse failed: pw=%q err=%v", m1.password, err)
	}
	nzb2 := `<nzb><head><meta type="title">Movie.2024{{pass99}}</meta></head><file subject="movie.mkv"><segments><segment bytes="100" number="1">a@b</segment></segments></file></nzb>`
	m2, err := parse(nzb2)
	if err != nil || m2.password != "pass99" {
		t.Fatalf("curly password parse failed: pw=%q err=%v", m2.password, err)
	}
}

func TestSplitFormatsZeroIndexedAndFourDigit(t *testing.T) {
	// .mp4.000 / .mp4.001 zero-indexed raw split
	nzb1 := `<nzb>
  <file subject='"Clip.mp4.000" yEnc (1/1)'><segments><segment bytes="500" number="1">a@b</segment></segments></file>
  <file subject='"Clip.mp4.001" yEnc (1/1)'><segments><segment bytes="500" number="1">c@b</segment></segments></file>
</nzb>`
	m1, err := parse(nzb1)
	if err != nil || m1.rawStem != "Clip.mp4" || len(m1.volumes) != 2 {
		t.Fatalf("mp4.000 split failed: stem=%q vols=%d err=%v", m1.rawStem, len(m1.volumes), err)
	}
	// .7z.0001 / .7z.0002 4-digit split
	nzb2 := `<nzb>
  <file subject='"Movie.7z.0001" yEnc (1/1)'><segments><segment bytes="500" number="1">a@b</segment></segments></file>
  <file subject='"Movie.7z.0002" yEnc (1/1)'><segments><segment bytes="500" number="1">c@b</segment></segments></file>
</nzb>`
	m2, err := parse(nzb2)
	if err != nil || m2.seven != "Movie.7z" || len(m2.volumes) != 2 {
		t.Fatalf("7z.0001 split failed: seven=%q vols=%d err=%v", m2.seven, len(m2.volumes), err)
	}
}

func TestDecodeUU(t *testing.T) {
	// Standard UU-encoded "Cat" -> "#0V%T" (length 3 = '#' = 35 = 3+32)
	raw := "begin 644 test.bin\n#0V%T\n`\nend\n"
	p, err := decode([]byte(raw), 1)
	if err != nil {
		t.Fatalf("decodeUU failed: %v", err)
	}
	if string(p.data) != "Cat" || p.total != 3 || p.start != 0 {
		t.Fatalf("unexpected UU output: data=%q total=%d start=%d", p.data, p.total, p.start)
	}
}
