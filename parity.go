package main

import (
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/joamag/parchive-go/par2"
)

// The metadata file is exempt. Additional volumes are limited to
// min(source size, 512 MiB) of decoded files. Retained repair payload is
// bounded by those bytes; any recovery in the metadata file is separate.
// Read-only mappings avoid heap copies of both. With R usable packets and
// D damaged slices, the solver's live payload is (R+D+1)*sliceSize:
// R file-backed slices, D copied right-hand sides and one working slice.
// D <= R. Serialize the solver; GOMEMLIMIT is a soft heap target.
const (
	maxParityBytes     = 2 << 30
	maxRepairSlice     = 128 << 20
	maxRecoveryPackets = 1024
	maxSourceSlices    = 32768
)

type parityFailure struct {
	Metadata  int64  `json:"metadata_bytes"`
	Fetched   int64  `json:"fetched_for_repair"`
	Budget    int64  `json:"budget"`
	Damaged   int64  `json:"damaged_bytes"`
	Requested int64  `json:"requested_bytes,omitempty"`
	Limit     string `json:"limit"`
	SliceSize uint64 `json:"slice_size"`
	Files     int    `json:"file_count"`
	Packets   int    `json:"recovery_packets"`
	Bytes     int64  `json:"cumulative_bytes"`
	Slices    int    `json:"slice_count"`
	FileSize  uint64 `json:"file_size"`
}

func (*parityFailure) Error() string { return "par2_unsupported" }

// Sort request order only. File IDs, paths and checkpoints must still refer
// to the same NZB entries across upgrades and restarts.
func (m manifest) parityOrder() []int {
	sizes := make([]int64, len(m.pars))
	order := make([]int, len(sizes))
	for i, parts := range m.pars {
		order[i] = i
		for _, a := range parts {
			sizes[i] += int64(a.Bytes)
		}
	}
	sort.SliceStable(order, func(a, b int) bool {
		i, k := order[a], order[b]
		if (i < m.parityIndexes) != (k < m.parityIndexes) {
			return i < m.parityIndexes
		}
		return sizes[i] < sizes[k]
	})
	return order
}

func (j job) recover(m manifest) error {
	holes := j.incomplete
	if e := j.stage("par2_verify"); e != nil {
		return e
	}
	for _, h := range holes {
		b, _ := json.Marshal(map[string]any{"file": h.detail.File, "segments_missing": h.detail.Missing, "integrity_failures": h.detail.Corrupt})
		if _, e := db.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'download_incomplete',?)", j.id, string(b)); e != nil {
			return e
		}
	}
	p := paritySet{
		rawStem: m.rawStem, source: m.sourceName, extras: m.ignored,
		seven: m.seven, legacyStem: m.legacyStem, volumes: len(m.volumes), holes: holes,
		fetchExtra: func(k int, path string) {
			if k < 0 || k >= len(m.ignored) || len(m.ignored[k].parts) == 0 {
				return
			}
			f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
			if err != nil {
				return
			}
			defer f.Close()
			ej := j
			ej.slot = 2048 + k
			ej.parityRemaining = nil
			_ = ej.download(manifest{segments: m.ignored[k].parts}, f)
		},
	}
	e := p.verifyAndRecover(j.dir, m, func(i int, remaining *int64) (string, int64, error) {
		j.slot = 1024 + i
		j.parityRemaining = remaining
		path := fmt.Sprintf("%s/%d.par2", j.dir, i)
		f, e := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
		if e != nil {
			return "", 0, e
		}
		defer f.Close()
		e = j.download(manifest{segments: m.pars[i]}, f)
		st, err := f.Stat()
		if err != nil {
			return "", 0, err
		}
		return path, st.Size(), e
	})
	if e == nil && m.rawStem != "" && !p.joined {
		e = joinMKV(j.dir+"/source", len(m.volumes), 0)
	}
	if len(holes) == 0 {
		return e
	}
	if e != nil {
		if failure, ok := e.(*parityFailure); ok {
			switch failure.Limit {
			case "recovery_packets_insufficient", "repair_failed", "fetched_for_repair":
				return holes[0]
			case "metadata":
				if !p.sawMetadata {
					return holes[0]
				}
			}
		}
		if e == corrupt {
			return holes[0]
		}
		return e
	}
	for _, h := range holes {
		if _, e = db.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'par2_repaired',?)", j.id, h.detail.File); e != nil {
			return e
		}
	}
	return nil
}

type fetchParity func(slot int, remaining *int64) (path string, size int64, err error)

func verifyAndRecover(dir string, m manifest, fetch fetchParity) error {
	return new(paritySet).verifyAndRecover(dir, m, fetch)
}

func pickNextParity(remaining []int, m manifest, need int) int {
	if need <= 0 || len(m.parBlocks) != len(m.pars) {
		return 0
	}
	// Prefer the smallest .vol file with blocks >= need (single-shot cover);
	// otherwise pick the largest .vol file to minimize wasted overhead.
	bestCover, bestCoverBlocks := -1, 0
	bestBig, bestBigBlocks := -1, 0
	for pos, slot := range remaining {
		b := m.parBlocks[slot]
		if b <= 0 {
			continue
		}
		if b >= need && (bestCover == -1 || b < bestCoverBlocks) {
			bestCover, bestCoverBlocks = pos, b
		}
		if b > bestBigBlocks {
			bestBig, bestBigBlocks = pos, b
		}
	}
	if bestCover >= 0 {
		return bestCover
	}
	if bestBig >= 0 {
		return bestBig
	}
	return 0
}

func (p *paritySet) verifyAndRecover(dir string, m manifest, fetch fetchParity) error {
	defer p.close()
	d := &p.detail
	var needed int
	var lastMismatch error
	queue := m.parityOrder()
	for len(queue) > 0 {
		metadata := p.set == nil
		pickPos := 0
		if !metadata {
			pickPos = pickNextParity(queue, m, needed-len(p.set.Recovery))
		}
		i := queue[pickPos]
		queue = append(queue[:pickPos], queue[pickPos+1:]...)
		var remaining *int64
		if !metadata {
			left := d.Budget - d.Fetched
			if left <= 0 {
				return p.reject("fetched_for_repair")
			}
			remaining = &left
		}
		path, size, e := fetch(i, remaining)
		d.Bytes += size
		if metadata {
			d.Metadata += size
		} else {
			d.Fetched += size
		}
		if rejected, ok := e.(*parityFailure); ok {
			d.Requested = rejected.Requested
			return p.reject(rejected.Limit)
		}
		if d.Fetched > d.Budget {
			return p.reject("fetched_for_repair")
		}
		if errors.Is(e, unsupported) {
			return p.reject("article_name")
		}
		partial := e == missing || e == corrupt
		if partial && size < 64 {
			continue
		}
		if e != nil && !partial {
			return e
		}
		p.sawMetadata = true
		if e = p.load(path); e == insufficient {
			continue
		} else if e != nil {
			if partial {
				continue
			}
			// Another PAR2 set in the same NZB (e.g. sample.par2 or subs.par2)
			// won't match our feature/volume names or count. Skip it and try the
			// next PAR2 file before failing.
			if pf, ok := e.(*parityFailure); ok && metadata && (pf.Limit == "file_name" || pf.Limit == "file_count") {
				copyPF := *pf
				lastMismatch = &copyPF
				continue
			}
			return e
		}
		if metadata {
			needed, e = p.inspect(dir)
			if e != nil || needed == 0 {
				return e
			}
		}
		if len(p.set.Recovery) >= needed {
			return p.restore(dir)
		}
	}
	if p.set == nil {
		if lastMismatch != nil {
			return lastMismatch
		}
		return p.reject("metadata")
	}
	return p.reject("recovery_packets_insufficient")
}

// Verify and count bad slices once. No network reads while holding the
// solver slot. A partial final slice still needs one full recovery packet.
func (p *paritySet) inspect(dir string) (int, error) {
	s := p.set
	if len(s.Files) < 1 || len(s.Files) > p.maxFiles() {
		return 0, p.reject("file_count")
	}
	if s.SliceSize == 0 || s.SliceSize%4 != 0 {
		return 0, p.reject("slice_alignment")
	}
	var total int64
	for _, d := range s.Files {
		if p.volumes == 0 && len(s.Files) == 1 {
			d.Name = "source"
		}
		if d.Size == 0 || d.Size > 256<<30 {
			return 0, p.reject("file_size")
		}
		if (p.volumes > 0 && !strings.HasPrefix(d.Name, "ignored-")) || d.Name == "source" {
			total += int64(d.Size)
		}
		if len(d.Slices) > maxSourceSlices || uint64(len(d.Slices)) != 1+(d.Size-1)/s.SliceSize {
			return 0, p.reject("slice_count")
		}
	}
	if p.joined {
		if err := joinMKV(dir+"/source", p.volumes, total); err != nil {
			return 0, err
		}
	}
	p.detail.Budget = min(total, maxParityBytes)
	if len(s.Recovery) > maxRecoveryPackets {
		return 0, p.reject("recovery_packets")
	}
	for exp, b := range s.Recovery {
		if exp >= 65535 || uint64(len(b)) != s.SliceSize {
			return 0, p.reject("recovery_packet")
		}
	}
	for _, h := range p.holes {
		for _, d := range s.Files {
			if h.detail.File != d.Name {
				continue
			}
			path := dir + "/" + d.Name
			st, e := os.Stat(path)
			if e != nil {
				return 0, e
			}
			if st.Size() == 0 {
				if e = os.Truncate(path, int64(d.Size)); e != nil {
					return 0, e
				}
			} else if uint64(st.Size()) != d.Size {
				return 0, p.reject("source_length")
			}
		}
	}
	ok, e := p.matchesAll(dir)
	if e != nil || ok {
		return 0, e
	}
	// Download any PAR2-protected sidecars on demand before VerifyWith so
	// missing skipped sidecars don't burn recovery blocks needed by the media.
	if p.fetchExtra != nil {
		for _, d := range s.Files {
			if !strings.HasPrefix(d.Name, "ignored-") {
				continue
			}
			path := dir + "/" + d.Name
			if _, err := os.Stat(path); err == nil {
				continue
			}
			var k int
			if _, err := fmt.Sscanf(d.Name, "ignored-%d", &k); err == nil {
				p.fetchExtra(k, path)
			}
		}
	}
	if s.SliceSize > maxRepairSlice {
		return 0, p.reject("repair_slice_size")
	}
	repairSlot.Lock()
	defer repairSlot.Unlock()
	p.useScan = false
	status, e := s.VerifyWith(dir, par2.Options{NoScan: true})
	if e != nil {
		return 0, e
	}
	count := 0
	allOK := true
	for _, st := range status {
		count += len(st.Damaged)
		allOK = allOK && st.OK
	}
	if !allOK && count == 0 {
		// Truncated/oversized/shifted file: fall back to rolling sliding-window scan.
		status, e = s.VerifyWith(dir, par2.Options{NoScan: false})
		if e != nil {
			return 0, e
		}
		p.useScan = true
		allOK = true
		for _, st := range status {
			count += len(st.Damaged)
			allOK = allOK && st.OK
		}
	}
	if allOK {
		return 0, corrupt
	}
	p.detail.Damaged = int64(count) * int64(s.SliceSize)
	if count == 0 {
		return 0, p.reject("source_length")
	}
	return count, nil
}

func (p *paritySet) restore(dir string) error {
	repairSlot.Lock()
	defer repairSlot.Unlock()
	s := p.set
	if e := disk(int64(p.detail.FileSize)); e != nil {
		return e
	}
	opts := par2.Options{NoScan: !p.useScan}
	if e := s.RepairWith(dir, opts); e != nil {
		return p.reject("repair_failed")
	}
	status, e := s.VerifyWith(dir, opts)
	if e != nil {
		return corrupt
	}
	for _, st := range status {
		if !st.OK {
			return corrupt
		}
	}
	ok, e := p.matchesAll(dir)
	if e != nil {
		return e
	}
	if !ok {
		return corrupt
	}
	return nil
}

func (p *paritySet) matchesAll(dir string) (bool, error) {
	for _, d := range p.set.Files {
		// A complete media digest is enough. When damaged, retain every
		// descriptor in Main order so parity slice offsets remain correct.
		if strings.HasPrefix(d.Name, "ignored-") || (p.volumes == 0 && len(p.extras) > 0 && d.Name != "source") {
			continue
		}
		if ok, e := matchesSource(dir, d); e != nil || !ok {
			return false, e
		}
	}
	return true, nil
}

func matchesSource(dir string, d *par2.FileDesc) (bool, error) {
	f, e := os.Open(dir + "/" + d.Name)
	if os.IsNotExist(e) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return false, e
	}
	if uint64(st.Size()) != d.Size {
		return false, nil
	}
	h := md5.New()
	n, e := io.Copy(h, f)
	if e != nil {
		return false, e
	}
	return uint64(n) == d.Size && [16]byte(h.Sum(nil)) == d.MD5, nil
}
