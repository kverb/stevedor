package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/bodgit/sevenzip"
	"github.com/joamag/parchive-go/par2"
)

func recentNZB(names ...string) string {
	var b strings.Builder
	b.WriteString("<nzb>")
	for i, name := range names {
		size := 1000
		if strings.Contains(name, "sample") || strings.HasSuffix(name, ".subs.rar") || metadataFile(name) {
			size = 10
		}
		fmt.Fprintf(&b, `<file subject="&quot;%s&quot; yEnc"><segments><segment number="1" bytes="%d">%d@fixture</segment></segments></file>`, name, size, i)
	}
	return b.String() + "</nzb>"
}

func TestRecentArchiveExtras(t *testing.T) {
	for _, names := range [][]string{{"sample-episode.mp4", "show.srr", "show.nzb", "show.subs.rar", "show.rar", "show.r00"}, {"movie.sample.m4v", "movie.part01.rar", "movie.part02.rar"}} {
		m, e := parse(recentNZB(names...))
		if e != nil || len(m.volumes) != 2 || len(m.ignored) != len(names)-2 {
			t.Fatal(names, e)
		}
	}
	if _, e := parse(recentNZB("a.part01.rar", "movie.mkv")); e == nil {
		t.Fatal("accepted second feature")
	}
}

func recentIndex(t *testing.T, names []string, data [][]byte) []byte {
	t.Helper()
	for i, name := range names {
		if e := os.WriteFile(name, data[i], 0600); e != nil {
			t.Fatal(e)
		}
	}
	set, e := par2.Create(names, 64, 0, 0, "fixture")
	if e != nil {
		t.Fatal(e)
	}
	var buf bytes.Buffer
	if e = set.WriteIndex(&buf); e != nil {
		t.Fatal(e)
	}
	return buf.Bytes()
}

func TestRecentSidecars(t *testing.T) {
	fixture(t)
	data := []byte("feature")
	names := []string{"show.nfo", "show.mkv", "show.srr"}
	index := recentIndex(t, names, [][]byte{[]byte("notes"), data, []byte("metadata")})
	if e := os.WriteFile("index", index, 0600); e != nil {
		t.Fatal(e)
	}
	m, e := parse(recentNZB(append(names, "show.par2")...))
	if e != nil {
		t.Fatal(e)
	}
	for _, damaged := range []bool{false, true} {
		if damaged {
			data[0] ^= 1
		}
		if e = os.WriteFile("source", data, 0600); e != nil {
			t.Fatal(e)
		}
		p := paritySet{source: m.sourceName, extras: m.ignored}
		err := p.verifyAndRecover(".", m, func(int, *int64) (string, int64, error) { return "index", int64(len(index)), nil })
		if (err != nil) != damaged {
			t.Fatalf("damage=%v error=%v", damaged, err)
		}
	}
}

func TestRecentObfuscatedRAR(t *testing.T) {
	fixture(t)
	data := [][]byte{[]byte("first"), []byte("second"), []byte("third")}
	names := []string{"clip.rar", "clip.r00", "clip.r01"}
	index := recentIndex(t, names, data)
	for _, duplicate := range []bool{false, true} {
		m, e := parse(recentNZB("abcdef1234567890.rar", "xyzabc1234567890.rar", "zzzzzz1234567890.rar", "index.par2"))
		if e != nil || len(m.opaque) != 3 {
			t.Fatal(e)
		}
		order := []int{2, 0, 1}
		if duplicate {
			order[1] = 2
		}
		e = m.bindVolumes(archiveIndex(index), func(s segment) (part, error) {
			b := data[order[int(s.ID[0]-'0')]]
			return part{total: int64(len(b)), data: b}, nil
		})
		if duplicate {
			if e == nil {
				t.Fatal("duplicate identity")
			}
			continue
		}
		if e != nil || len(m.volumes) != 3 || m.volumes[0][0].ID != "1@fixture" || m.volumes[2][0].ID != "0@fixture" {
			t.Fatal(e, m.volumes)
		}
	}
}

func TestRecentSeven(t *testing.T) {
	fixture(t)
	// Single stored clip.mkv containing splitMedia, generated with 7za -mx=0.
	b, e := base64.StdEncoding.DecodeString("N3q8ryccAAQ6mOiRCgAAAAAAAAA+AAAAAAAAAMwwls8aRd+jNDU2Nzg5AQQGAAEJCgAHCwEAAQEADAoACAoBioCppAAABQEREwBjAGwAaQBwAC4AbQBrAHYAAAAZABUGAQAggKSBAAA=")
	if e != nil {
		t.Fatal(e)
	}
	m, e := parse(recentNZB("x.7z.002", "x.7z.001"))
	if e != nil || len(m.volumes) != 2 || m.volumes[0][0].ID != "1@fixture" {
		t.Fatal(e)
	}
	for i, chunk := range [][]byte{b[:36], b[36:]} {
		if e = os.WriteFile(archivePath("source", i+1, false, true), chunk, 0600); e != nil {
			t.Fatal(e)
		}
	}
	path, name, e := extractSeven("source.7z.001", "media", 2)
	if e != nil || name != "clip.mkv" {
		t.Fatal(name, e)
	}
	got, e := os.ReadFile(path)
	if e != nil || string(got) != splitMedia {
		t.Fatal(got, e)
	}
	for _, files := range [][]string{{"x.7z.002"}, {"x.7z.001", "x.7z.003"}, {"x.7z.001", "b.7z.002"}, {"x.7z.001", "b.mkv"}} {
		if _, e = parse(recentNZB(files...)); e == nil {
			t.Fatal(files)
		}
	}
}

func TestRecentWireLimit(t *testing.T) {
	b := make([]byte, 4<<20)
	raw := post(b, 1, 0, len(b))
	if len(raw) <= 4<<20 || len(raw) > maxWireArticle {
		t.Fatal(len(raw))
	}
	if _, e := decode(raw, 1); e != nil {
		t.Fatal(e)
	}
	if _, e := parse(strings.Replace(recentNZB("clip.mp4"), "1000", "4327920", 1)); e != nil {
		t.Fatal(e)
	}
}

func TestRecentHiddenIndex(t *testing.T) {
	fixture(t)
	data := [][]byte{[]byte("second"), []byte("first")}
	index := recentIndex(t, []string{"movie.r00", "movie.rar"}, data)
	data = append(data, index)
	c := assign()
	c.NZB = strings.ReplaceAll(recentNZB("1234567890abcdef", "abcdef1234567890", "abcdef1234567899"), "1000\">", "1000\">article-")
	accept(t, c)
	articleServer(t, func(n int) []byte { return post(data[n], 1, 0, len(data[n])) })
	m, e := parse(c.NZB)
	if e != nil || len(m.opaque) != 3 {
		t.Fatal(e)
	}
	if e = (job{id: 1}).resolveVolumes(&m); e != nil {
		t.Fatal(e)
	}
	if len(m.pars) != 1 || len(m.volumes) != 2 || m.volumes[0][0].ID != "article-1@fixture" {
		t.Fatal(m.volumes)
	}
}

func TestSevenReleaseFolder(t *testing.T) {
	fixture(t)
	// Solid archive generated with 7za: Show/clip.mkv (splitMedia),
	// Show/clip.nfo, and three JPGs in Show/Screens/.
	data, e := base64.StdEncoding.DecodeString("N3q8ryccAATpvscXvAAAAAAAAAAiAAAAAAAAAD5iYA/gACcAI10AOZjKqvtrC45xxaInA8R/S2Jf8jrESw/0MkQmnCSPTHLDAAAAAACBMweuD9C1KPyfP0dBBA9xDP0eixTlmMB2Jx0by2GRiEB1a2xb/TagJSMPcrdDrU5dkqxzCVGf8zNa6aRjKqDN68q8fAzQOk712i3wkrLScbbYjB7Bq0qDKq1a4VaSgu1EftNVFNvXGchLVf2Zk2XDPkpqP1+Bw05E58/Ft2QUJiVQ69eiEsYnnvoFzAAAABcGKwEJgJEABwsBAAEjAwEBBV0AEAAADIEyCgFAM3R0AAA=")
	if e != nil {
		t.Fatal(e)
	}
	for i := range 4 {
		if e = os.WriteFile(archivePath("source", i+1, false, true), data[i*len(data)/4:(i+1)*len(data)/4], 0600); e != nil {
			t.Fatal(e)
		}
	}
	src := "source.7z.001"
	dst, name, e := extractSeven(src, "media", 4)
	if e != nil || name != "clip.mkv" {
		t.Fatal(name, e)
	}
	got, e := os.ReadFile(dst)
	if e != nil || string(got) != splitMedia {
		t.Fatal(got, e)
	}
	if _, e = os.Stat("Show"); !os.IsNotExist(e) {
		t.Fatal("wrote member paths")
	}
	r, e := sevenzip.OpenReader(src)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	for _, extra := range []string{"Show/other.mkv", "../image.jpg", "/file.nfo", "Show\\image.jpg", "Show/file.exe"} {
		f := &sevenzip.File{FileHeader: sevenzip.FileHeader{Name: extra, UncompressedSize: 1, CRC32: 1}}
		if _, e = sevenFeature(append(r.File, f)); e == nil {
			t.Fatal("accepted", extra)
		}
	}
}
