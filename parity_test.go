package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/joamag/parchive-go/par2"
)

// Seed durable article checkpoints as if NNTP had already delivered the post.
// Each range has a valid CRC even when the posted payload itself is damaged.
func seedPostedFile(t *testing.T, slot int, name string, data []byte) string {
	t.Helper()
	j := job{id: 1, slot: slot}
	path := "scratch/1/source"
	if slot != 0 {
		path = fmt.Sprintf("scratch/1/%d.par2", slot-1024)
	}
	f, e := os.Create(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	var xml strings.Builder
	fmt.Fprintf(&xml, `<file subject="%s"><segments>`, name)
	for start, num := 0, 1; start < len(data); num++ {
		end := min(start+(2<<20), len(data))
		if e = j.save(f, num, part{start: int64(start), total: int64(len(data)), whole: -1, data: data[start:end]}); e != nil {
			t.Fatal(e)
		}
		fmt.Fprintf(&xml, `<segment number="%d" bytes="%d">%d.%d@fixture</segment>`, num, end-start, slot, num)
		start = end
	}
	return xml.String() + "</segments></file>"
}

func TestParityToPublication(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, e := exec.LookPath(bin); e != nil {
			t.Skip(bin + " required")
		}
	}
	for _, damaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged=%t", damaged), func(t *testing.T) {
			fixture(t)
			t.Setenv("S3_ENDPOINT", "")
			makeMedia(t, "libx264", "aac", "subrip", false, true, false)
			if e := os.MkdirAll("scratch/1", 0700); e != nil {
				t.Fatal(e)
			}
			s, e := par2.Create([]string{"sample.mkv"}, 10_000_000, 0, 2, "test")
			if e != nil {
				t.Fatal(e)
			}
			var index, volume bytes.Buffer
			if e = s.WriteIndex(&index); e != nil {
				t.Fatal(e)
			}
			b, e := os.ReadFile("sample.mkv")
			if e != nil {
				t.Fatal(e)
			}
			if damaged {
				b[0] ^= 0xff
			}
			c := assign()
			c.NZB = "<nzb>" + seedPostedFile(t, 0, "sample.mkv", b) + seedPostedFile(t, 1024, "sample.par2", index.Bytes())
			if damaged {
				// One corrupt source slice. Two recovery packets in the same volume
				// exercise both of the former 16 MiB guards.
				if e = s.WriteVolume(&volume, []uint32{0, 1}); e != nil {
					t.Fatal(e)
				}
				c.NZB += seedPostedFile(t, 1025, "sample.vol0+2.par2", volume.Bytes())
			}
			c.NZB += "</nzb>"
			accept(t, c)
			if e = next(); e != nil {
				t.Fatal(e)
			}
			var manifest string
			if e = db.QueryRow("SELECT manifest FROM library WHERE job=1 AND EXISTS(SELECT 1 FROM events WHERE job=1 AND kind='par2_verify')").Scan(&manifest); e != nil {
				t.Fatal(e)
			}
			var m output
			if json.Unmarshal([]byte(manifest), &m) != nil || len(m.Streams.Sidecars) != 2 {
				t.Fatal("expected two sidecars after publication")
			}
		})
	}
}

func TestParityEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name          string
		size          uint64
		multi, damage bool
		limit         string
	}{
		{"large-intact", maxRepairSlice + 4, false, false, ""},
		{"large-damaged", maxRepairSlice + 4, false, true, "repair_slice_size"},
		{"multiple-files", 16, true, false, "file_count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture(t)
			accept(t, assign())
			data := []byte("test")
			if e := os.WriteFile("source", data, 0600); e != nil {
				t.Fatal(e)
			}
			paths := []string{"source"}
			if tc.multi {
				if e := os.WriteFile("other", data, 0600); e != nil {
					t.Fatal(e)
				}
				paths = append(paths, "other")
			}
			s, e := par2.Create(paths, tc.size, 0, 0, "test")
			if e != nil {
				t.Fatal(e)
			}
			var index bytes.Buffer
			if e = s.WriteIndex(&index); e != nil {
				t.Fatal(e)
			}
			if tc.damage {
				if e = os.WriteFile("source", []byte("oops"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			if e = os.WriteFile("index.par2", index.Bytes(), 0600); e != nil {
				t.Fatal(e)
			}
			e = checkParity(".", []string{"index.par2"}, &parityFailure{Bytes: int64(index.Len())})
			if tc.limit == "" {
				if e != nil {
					t.Fatal(e)
				}
				return
			}
			if e == nil || e.Error() != "par2_unsupported" {
				t.Fatal(e)
			}
			if e = (job{id: 1, acq: "a"}).fail("failed", e); e != nil {
				t.Fatal(e)
			}
			var raw, reason string
			if e = db.QueryRow("SELECT jobs.reason,events.reason FROM jobs JOIN events ON jobs.id=events.job WHERE kind='par2_detail'").Scan(&reason, &raw); e != nil {
				t.Fatal(e)
			}
			var d parityFailure
			if reason != "par2_unsupported" || json.Unmarshal([]byte(raw), &d) != nil || d.Limit != tc.limit || d.SliceSize != tc.size || d.Files != len(paths) || d.Bytes != int64(index.Len()) {
				t.Fatal(reason, raw)
			}
		})
	}
}

func TestParityBudget(t *testing.T) {
	j := job{slot: 1025, parityBytes: 1 << 20}
	e := j.save(nil, 1, part{total: maxParityBytes - j.parityBytes + 1})
	if d, ok := e.(*parityFailure); !ok || d.Limit != "cumulative_bytes" || d.Bytes != maxParityBytes+1 {
		t.Fatal(e)
	}
}

func TestMaxRepairSlice(t *testing.T) {
	fixture(t)
	good := []byte("one slice padded to the maximum repair size")
	if e := os.WriteFile("source", good, 0600); e != nil {
		t.Fatal(e)
	}
	s, e := par2.Create([]string{"source"}, maxRepairSlice, 0, 1, "test")
	if e != nil {
		t.Fatal(e)
	}
	volume, e := os.Create("large.par2")
	if e != nil {
		t.Fatal(e)
	}
	if e = s.WriteVolume(volume, []uint32{0}); e != nil {
		t.Fatal(e)
	}
	if e = volume.Close(); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat("large.par2")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile("source", make([]byte, len(good)), 0600); e != nil {
		t.Fatal(e)
	}
	if e = checkParity(".", []string{"large.par2"}, &parityFailure{Bytes: st.Size()}); e != nil {
		t.Fatal(e)
	}
	got, e := os.ReadFile("source")
	if e != nil || !bytes.Equal(got, good) {
		t.Fatal("failed exact-boundary repair", e)
	}
}

func TestParityInvalidMetadata(t *testing.T) {
	for _, tc := range []struct {
		size, length   uint64
		count, packets int
		limit          string
	}{
		{0, 4, 1, 0, "slice_alignment"},
		{6, 4, 1, 0, "slice_alignment"},
		{4, 5, 1, 0, "slice_count"},
		{4, 4 * 32769, 32769, 0, "slice_count"},
		{4, 4, 1, 257, "recovery_packets"},
		{4, 0, 1, 0, "file_size"},
		{4, 256<<30 + 1, 1, 0, "file_size"},
	} {
		s := &par2.Set{SliceSize: tc.size, Files: []*par2.FileDesc{{Size: tc.length, Slices: make([]par2.SliceHash, tc.count)}}, Recovery: map[uint32][]byte{}}
		for i := range tc.packets {
			s.Recovery[uint32(i)] = make([]byte, 4)
		}
		e := repair(t.TempDir(), s)
		if d, ok := e.(*parityFailure); !ok || d.Limit != tc.limit {
			t.Errorf("%+v: got %v", tc, e)
		}
	}
}

// Match the trial's exact source length, including its partial final slice.
// The sparse file contains no release data.
func TestTrialParityGeometry(t *testing.T) {
	if testing.Short() {
		t.Skip("streams a 314 MB fixture")
	}
	fixture(t)
	f, e := os.Create("source")
	if e != nil {
		t.Fatal(e)
	}
	if e = f.Truncate(314_232_897); e != nil {
		t.Fatal(e)
	}
	if e = f.Close(); e != nil {
		t.Fatal(e)
	}
	s, e := par2.Create([]string{"source"}, 10_000_000, 0, 0, "trial geometry")
	if e != nil {
		t.Fatal(e)
	}
	if len(s.Files[0].Slices) != 32 {
		t.Fatal("wrong slice count")
	}
	if e = repair(".", s); e != nil {
		t.Fatal(e)
	}
}
