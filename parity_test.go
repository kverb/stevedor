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
	if slot > 0 && slot < 1024 {
		path = rawPath(path, slot)
	} else if slot != 0 {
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
			// A separate 20 MB recovery volume needs a source at least that
			// large under the source-relative budget. Add a Matroska attachment.
			if damaged {
				f, e := os.Create("padding.bin")
				if e != nil {
					t.Fatal(e)
				}
				if e = f.Truncate(21 << 20); e != nil {
					t.Fatal(e)
				}
				f.Close()
				if out, e := exec.Command("ffmpeg", "-v", "error", "-i", "sample.mkv", "-map", "0", "-c", "copy", "-attach", "padding.bin", "-metadata:s:t:0", "mimetype=application/octet-stream", "padded.mkv").CombinedOutput(); e != nil {
					t.Fatalf("%s %v", out, e)
				}
				if e = os.Rename("padded.mkv", "sample.mkv"); e != nil {
					t.Fatal(e)
				}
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
			e = checkPostedParity("index.par2", int64(index.Len()))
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
	remaining := int64(maxParityBytes - 1<<20)
	j := job{slot: 1025, parityRemaining: &remaining}
	e := j.save(nil, 1, part{total: remaining + 1})
	if d, ok := e.(*parityFailure); !ok || d.Limit != "fetched_for_repair" || d.Requested != remaining+1 {
		t.Fatal(e)
	}
}

func TestParityMultiVolumeWithSidecarNFO(t *testing.T) {
	fixture(t)
	dir := t.TempDir()
	p1 := []byte("volume one payload bytes 1234567890")
	p2 := []byte("volume two payload bytes abcdefghij")
	nfo := []byte("release info nfo")
	if e := os.WriteFile(dir+"/show.part01.rar", p1, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(dir+"/show.part02.rar", p2, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(dir+"/show.nfo", nfo, 0600); e != nil {
		t.Fatal(e)
	}
	s, e := par2.Create([]string{dir + "/show.part01.rar", dir + "/show.part02.rar", dir + "/show.nfo"}, 16, 0, 6, "test")
	if e != nil {
		t.Fatal(e)
	}
	var parBuf bytes.Buffer
	if e = s.WriteVolume(&parBuf, []uint32{0, 1, 2, 3, 4, 5}); e != nil {
		t.Fatal(e)
	}
	parPath := dir + "/0.par2"
	if e = os.WriteFile(parPath, parBuf.Bytes(), 0600); e != nil {
		t.Fatal(e)
	}
	// Work dir only has the renamed RAR volumes (part02 damaged), without the .nfo sidecar.
	work := t.TempDir()
	if e = os.WriteFile(work+"/source.part001.rar", p1, 0600); e != nil {
		t.Fatal(e)
	}
	damaged := append([]byte(nil), p2...)
	damaged[0] ^= 0xff
	if e = os.WriteFile(work+"/source.part002.rar", damaged, 0600); e != nil {
		t.Fatal(e)
	}
	ps := paritySet{
		volumes: 2,
		extras:  []mediaFile{{Name: "show.nfo"}},
	}
	defer ps.close()
	if e = ps.load(parPath); e != nil {
		t.Fatalf("load failed on multi-volume PAR2 with sidecar NFO: %v", e)
	}
	needed, e := ps.inspect(work)
	if e != nil {
		t.Fatalf("inspect failed: %v", e)
	}
	if needed < 1 {
		t.Fatalf("expected >=1 damaged slice, got %d", needed)
	}
	if e = ps.restore(work); e != nil {
		t.Fatalf("restore failed: %v", e)
	}
	got, e := os.ReadFile(work + "/source.part002.rar")
	if e != nil || !bytes.Equal(got, p2) {
		t.Fatalf("repaired volume mismatch: %v", e)
	}
}

func TestParitySkipsUnrelatedSamplePar2Set(t *testing.T) {
	fixture(t)
	dir := t.TempDir()
	sample := []byte("tiny sample")
	p1 := []byte("volume one payload bytes 1234567890")
	p2 := []byte("volume two payload bytes abcdefghij")
	for name, b := range map[string][]byte{
		"sample.mkv":      sample,
		"show.part01.rar": p1,
		"show.part02.rar": p2,
	} {
		if e := os.WriteFile(dir+"/"+name, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	// Smaller sample.par2 comes first in parityOrder()
	sSample, e := par2.Create([]string{dir + "/sample.mkv"}, 16, 0, 2, "test")
	if e != nil {
		t.Fatal(e)
	}
	var samplePar bytes.Buffer
	if e = sSample.WriteVolume(&samplePar, []uint32{0, 1}); e != nil {
		t.Fatal(e)
	}
	// Main release PAR2 comes second
	sMain, e := par2.Create([]string{dir + "/show.part01.rar", dir + "/show.part02.rar"}, 16, 0, 4, "test")
	if e != nil {
		t.Fatal(e)
	}
	var mainPar bytes.Buffer
	if e = sMain.WriteVolume(&mainPar, []uint32{0, 1, 2, 3}); e != nil {
		t.Fatal(e)
	}
	parFiles := [][]byte{samplePar.Bytes(), mainPar.Bytes()}
	work := t.TempDir()
	if e = os.WriteFile(work+"/source.part001.rar", p1, 0600); e != nil {
		t.Fatal(e)
	}
	damaged := append([]byte(nil), p2...)
	damaged[0] ^= 0xff
	if e = os.WriteFile(work+"/source.part002.rar", damaged, 0600); e != nil {
		t.Fatal(e)
	}
	m := manifest{
		parityIndexes: 2,
		pars: [][]segment{
			{{Number: 1, Bytes: len(parFiles[0])}},
			{{Number: 1, Bytes: len(parFiles[1])}},
		},
	}
	ps := &paritySet{volumes: 2}
	err := ps.verifyAndRecover(work, m, func(slot int, _ *int64) (string, int64, error) {
		p := fmt.Sprintf("%s/%d.par2", work, slot)
		if e := os.WriteFile(p, parFiles[slot], 0600); e != nil {
			return "", 0, e
		}
		return p, int64(len(parFiles[slot])), nil
	})
	if err != nil {
		t.Fatalf("expected unrelated sample.par2 to be skipped and main set repaired, got: %v", err)
	}
	got, e := os.ReadFile(work + "/source.part002.rar")
	if e != nil || !bytes.Equal(got, p2) {
		t.Fatalf("repaired volume mismatch: %v", e)
	}
}

func TestParityFetchesSkippedSampleSidecarOnDemand(t *testing.T) {
	fixture(t)
	dir := t.TempDir()
	p1 := []byte("volume one payload bytes 1234567890")
	p2 := []byte("volume two payload bytes abcdefghij")
	sample := []byte("sample video bytes 0123456789abcdef0123456789abcdef")
	if e := os.MkdirAll(dir+"/Sample", 0700); e != nil {
		t.Fatal(e)
	}
	for rel, b := range map[string][]byte{
		"show.part01.rar":   p1,
		"show.part02.rar":   p2,
		"Sample/sample.mkv": sample,
	} {
		if e := os.WriteFile(dir+"/"+rel, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	// Only 1 recovery block — NOT enough if sample.mkv (4 slices) were missing!
	s, e := par2.Create([]string{dir + "/show.part01.rar", dir + "/show.part02.rar", dir + "/Sample/sample.mkv"}, 16, 0, 1, "test")
	if e != nil {
		t.Fatal(e)
	}
	var parBuf bytes.Buffer
	if e = s.WriteVolume(&parBuf, []uint32{0}); e != nil {
		t.Fatal(e)
	}
	parPath := dir + "/0.par2"
	if e = os.WriteFile(parPath, parBuf.Bytes(), 0600); e != nil {
		t.Fatal(e)
	}
	work := t.TempDir()
	if e = os.WriteFile(work+"/source.part001.rar", p1, 0600); e != nil {
		t.Fatal(e)
	}
	damaged := append([]byte(nil), p2...)
	damaged[0] ^= 0xff
	if e = os.WriteFile(work+"/source.part002.rar", damaged, 0600); e != nil {
		t.Fatal(e)
	}
	fetched := false
	ps := paritySet{
		volumes: 2,
		extras:  []mediaFile{{Name: "sample.mkv"}},
		fetchExtra: func(k int, path string) {
			if k == 0 {
				fetched = true
				_ = os.WriteFile(path, sample, 0600)
			}
		},
	}
	defer ps.close()
	if e = ps.load(parPath); e != nil {
		t.Fatalf("load failed on PAR2 with Sample/sample.mkv: %v", e)
	}
	needed, e := ps.inspect(work)
	if e != nil {
		t.Fatalf("inspect failed: %v", e)
	}
	if !fetched || needed != 1 {
		t.Fatalf("expected on-demand sidecar fetch and needed=1, got fetched=%v needed=%d", fetched, needed)
	}
	if e = ps.restore(work); e != nil {
		t.Fatalf("restore failed: %v", e)
	}
	got, e := os.ReadFile(work + "/source.part002.rar")
	if e != nil || !bytes.Equal(got, p2) {
		t.Fatalf("repaired volume mismatch: %v", e)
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
	if e = checkPostedParity("large.par2", st.Size()); e != nil {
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
		{4, 4, 1, maxRecoveryPackets + 1, "recovery_packets"},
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

func checkPostedParity(path string, size int64) error {
	return verifyAndRecover(".", manifest{pars: [][]segment{{}}}, func(int, *int64) (string, int64, error) { return path, size, nil })
}
func describeParity(s *par2.Set) parityFailure {
	d := parityFailure{SliceSize: s.SliceSize, Files: len(s.Files), Packets: len(s.Recovery)}
	if len(s.Files) == 1 {
		d.FileSize = s.Files[0].Size
		d.Slices = len(s.Files[0].Slices)
	}
	return d
}

// Exercise the same guards and solver on library-generated in-memory sets.
func repair(dir string, s *par2.Set) error {
	p := paritySet{set: s, detail: describeParity(s)}
	needed, e := p.inspect(dir)
	if e != nil || needed == 0 {
		return e
	}
	if len(s.Recovery) < needed {
		return insufficient
	}
	return p.restore(dir)
}

func TestParityVolSelectionAndPartialSalvage(t *testing.T) {
	// 1. Smart .volXX+YY selection picks +4 directly when 3 blocks are needed
	// instead of downloading +1 and +2 first.
	m := manifest{
		parityIndexes: 1,
		parBlocks:     []int{0, 1, 2, 4, 8},
		pars:          make([][]segment, 5),
	}
	rem := []int{1, 2, 3, 4}
	if pos := pickNextParity(rem, m, 3); rem[pos] != 3 {
		t.Fatalf("expected slot 3 (+4 blocks) for need=3, got slot %d", rem[pos])
	}
	if pos := pickNextParity(rem, m, 10); rem[pos] != 4 {
		t.Fatalf("expected largest slot 4 (+8 blocks) for need=10, got slot %d", rem[pos])
	}

	// 2. Salvage intact recovery packet from a partially downloaded .vol file (err=missing)
	fixture(t)
	dir := t.TempDir()
	good := bytes.Repeat([]byte("0123456789abcdef"), 256) // 4 KiB
	if e := os.WriteFile(dir+"/source", good, 0600); e != nil {
		t.Fatal(e)
	}
	s, e := par2.Create([]string{dir + "/source"}, 256, 0, 2, "test")
	if e != nil {
		t.Fatal(e)
	}
	var idxBuf, volBuf bytes.Buffer
	if e = s.WriteVolume(&idxBuf, nil); e != nil {
		t.Fatal(e)
	}
	if e = s.WriteVolume(&volBuf, []uint32{0, 1}); e != nil {
		t.Fatal(e)
	}
	// Truncate the tail of volBuf to simulate a missing last article while packet 0 is intact
	partialVol := append([]byte(nil), volBuf.Bytes()[:len(volBuf.Bytes())-10]...)
	work := t.TempDir()
	damaged := append([]byte(nil), good...)
	damaged[0] ^= 0xff
	if e = os.WriteFile(work+"/source", damaged, 0600); e != nil {
		t.Fatal(e)
	}
	m2 := manifest{
		parityIndexes: 1,
		parBlocks:     []int{0, 2},
		pars: [][]segment{
			{{Number: 1, Bytes: idxBuf.Len()}},
			{{Number: 1, Bytes: len(partialVol)}},
		},
	}
	ps := &paritySet{}
	err := ps.verifyAndRecover(work, m2, func(slot int, _ *int64) (string, int64, error) {
		p := fmt.Sprintf("%s/%d.par2", work, slot)
		if slot == 0 {
			_ = os.WriteFile(p, idxBuf.Bytes(), 0600)
			return p, int64(idxBuf.Len()), nil
		}
		_ = os.WriteFile(p, partialVol, 0600)
		return p, int64(len(partialVol)), missing
	})
	if err != nil {
		t.Fatalf("expected partial .vol salvage to repair 1 damaged slice, got: %v", err)
	}
	got, e := os.ReadFile(work + "/source")
	if e != nil || !bytes.Equal(got, good) {
		t.Fatalf("salvaged repair mismatch: %v", e)
	}
}
