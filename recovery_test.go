package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"github.com/joamag/parchive-go/par2"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"testing"
)

func TestRepair(t *testing.T) {
	fixture(t)
	b := []byte("first---second--third---fourth--")
	if e := os.WriteFile("source", b, 0600); e != nil {
		t.Fatal(e)
	}
	s, e := par2.Create([]string{"source"}, 8, 0, 2, "fixture")
	if e != nil {
		t.Fatal(e)
	}
	f, e := os.Create("test.par2")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.WriteVolume(f, []uint32{0, 1}); e != nil {
		t.Fatal(e)
	}
	f.Close()
	s, e = par2.Parse("test.par2")
	if e != nil {
		t.Fatal(e)
	}
	for _, n := range []int{3, 2, 1} {
		bad := bytes.Clone(b)
		clear(bad[:n*8])
		if e = os.WriteFile("source", bad, 0600); e != nil {
			t.Fatal(e)
		}
		e = repair(".", s)
		if n == 3 {
			if e != insufficient {
				t.Fatal(e)
			}
			continue
		}
		got, _ := os.ReadFile("source")
		if e != nil || !bytes.Equal(got, b) {
			t.Fatal(n, e)
		}
	}
}

const splitMedia = "\x1a\x45\xdf\xa3" + "456789"

// Minimal RAR4 store block with header and file CRCs.
func archive(name string, data []byte, flags uint16) []byte {
	var buf bytes.Buffer
	buf.WriteString("Rar!\x1a\x07\x00")
	header := func(kind byte, flags uint16, body []byte) {
		h := []byte{kind}
		h = binary.LittleEndian.AppendUint16(h, flags)
		h = binary.LittleEndian.AppendUint16(h, uint16(7+len(body)))
		h = append(h, body...)
		binary.Write(&buf, binary.LittleEndian, uint16(crc32.ChecksumIEEE(h)))
		buf.Write(h)
	}
	var main uint16
	if flags&3 != 0 {
		main = 0x11
		if flags == 2 {
			main |= 0x100
		}
	}
	header(0x73, main, make([]byte, 6))
	size := uint32(len(data))
	body := binary.LittleEndian.AppendUint32(nil, size)
	if flags&3 != 0 {
		size *= 2
	}
	body = binary.LittleEndian.AppendUint32(body, size)
	body = append(body, 2)
	hash := crc32.ChecksumIEEE(data)
	if flags == 1 {
		hash = crc32.ChecksumIEEE([]byte(splitMedia))
	}
	body = binary.LittleEndian.AppendUint32(body, hash)
	body = append(body, 0, 0, 0, 0, 20, 0x30)
	body = binary.LittleEndian.AppendUint16(body, uint16(len(name)))
	body = append(body, 0, 0, 0, 0)
	body = append(body, name...)
	header(0x74, 0x8000|flags, body)
	buf.Write(data)
	header(0x7b, flags>>1&1, nil)
	return buf.Bytes()
}
func TestRAR(t *testing.T) {
	fixture(t)
	for _, c := range []struct {
		name string
		flag uint16
		want error
	}{{"video.mkv", 0, nil}, {"../escape", 0, unsupported}, {"video", 4, password}} {
		if e := os.WriteFile("test.rar", archive(c.name, []byte("video"), c.flag), 0600); e != nil {
			t.Fatal(e)
		}
		path, e := extract("test.rar", "fixed", 1)
		if !errors.Is(e, c.want) {
			t.Fatal(c.name, e)
		}
		if e == nil {
			b, _ := os.ReadFile(path)
			if string(b) != "video" {
				t.Fatal("bad data")
			}
		}
	}
}
func TestVirtual(t *testing.T) {
	fixture(t)
	if e := os.WriteFile("a.part002.rar", archive("a.mkv", []byte(splitMedia[5:]), 1), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile("a.part001.rar", archive("a.mkv", []byte(splitMedia[:5]), 2), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := extract("a.part001.rar", "", 2); e != nil {
		t.Fatal(e)
	}
	url, _, close, e := virtual("a.part001.rar")
	if e != nil {
		t.Fatal(e)
	}
	defer close()
	for _, c := range []struct {
		method, r string
		status    int
		body      string
	}{{"HEAD", "", 200, ""}, {"GET", "bytes=2-5", 206, splitMedia[2:6]}, {"GET", "bytes=12-", 416, ""}} {
		req, _ := http.NewRequest(c.method, url, nil)
		req.Header.Set("Range", c.r)
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.status || c.status != 416 && string(b) != c.body {
			t.Fatal(resp.StatusCode, string(b))
		}
	}
}

func TestRARExtras(t *testing.T) {
	fixture(t)
	feature := bytes.Repeat([]byte("feature"), 100)
	// Each fixture has a seven-byte signature, thirteen-byte main header
	// and seven-byte end marker. Concatenate only the file records.
	build := func(entries ...[]byte) []byte {
		b := append([]byte{}, entries[0][:20]...)
		for _, entry := range entries {
			b = append(b, entry[20:len(entry)-7]...)
		}
		return append(b, entries[0][len(entries[0])-7:]...)
	}
	video := archive("film.mkv", feature, 0)
	nfo := archive("film.nfo", []byte("info"), 0)
	sample := archive("film-sample.mkv", []byte("preview"), 0)
	for _, tc := range []struct {
		ok   bool
		data []byte
	}{
		{true, build(video, nfo, sample)}, {true, build(nfo, sample, video)}, {true, build(sample, nfo, video)},
		{false, build(video, video)}, {false, build(video, archive("../bad.nfo", []byte("bad"), 0))},
		{false, build(sample, nfo)}, {false, build(video, archive("film-sample.mkv", feature, 0))},
		{false, build(video, archive("extra.exe", []byte("x"), 0))},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/f.rar", tc.data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := extract(dir+"/f.rar", "", 1); !errors.Is(err, unsupported) {
			t.Fatalf("unexpected virtual result %v", err)
		}
		path, name, err := extractMember(dir+"/f.rar", dir+"/out", 1, "film.rar")
		if tc.ok {
			data, readErr := os.ReadFile(path)
			if err != nil || readErr != nil || name != "film.mkv" || !bytes.Equal(data, feature) {
				t.Fatalf("%s %v %v", name, err, readErr)
			}
		} else if _, stat := os.Stat(dir + "/out"); err == nil || !os.IsNotExist(stat) {
			t.Fatal("unsafe archive", err)
		}
		if _, stat := os.Stat(dir + "/out.tmp"); !os.IsNotExist(stat) {
			t.Fatal("left partial output")
		}
	}
}
