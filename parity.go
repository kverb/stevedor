package main

import (
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"sort"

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
	maxParityBytes     = 512 << 20
	maxRepairSlice     = 64 << 20
	maxRecoveryPackets = 256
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
	if e := j.stage("par2_verify"); e != nil {
		return e
	}
	return verifyAndRecover(j.dir, m, func(i int, remaining *int64) (string, int64, error) {
		j.slot = 1024 + i
		j.parityRemaining = remaining
		path := fmt.Sprintf("%s/%d.par2", j.dir, i)
		f, e := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
		if e != nil {
			return "", 0, e
		}
		defer f.Close()
		e = j.download(manifest{segments: m.pars[i]}, f)
		if e == nil {
			e = j.verify(f, len(m.pars[i]))
		}
		st, err := f.Stat()
		if err != nil {
			return "", 0, err
		}
		return path, st.Size(), e
	})
}

type fetchParity func(slot int, remaining *int64) (path string, size int64, err error)

func verifyAndRecover(dir string, m manifest, fetch fetchParity) error {
	var p paritySet
	defer p.close()
	d := &p.detail
	var needed int
	for _, i := range m.parityOrder() {
		metadata := p.set == nil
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
		if e == unsupported {
			return p.reject("article_name")
		}
		if e == missing || e == corrupt {
			continue
		}
		if e != nil {
			return e
		}
		if e = p.load(path); e == insufficient {
			continue
		} else if e != nil {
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
		return p.reject("metadata")
	}
	return p.reject("recovery_packets_insufficient")
}

// Verify and count bad slices once. No network reads while holding the
// solver slot. A partial final slice still needs one full recovery packet.
func (p *paritySet) inspect(dir string) (int, error) {
	s := p.set
	if len(s.Files) != 1 {
		return 0, p.reject("file_count")
	}
	d := s.Files[0]
	if s.SliceSize == 0 || s.SliceSize%4 != 0 {
		return 0, p.reject("slice_alignment")
	}
	if d.Size == 0 || d.Size > 256<<30 {
		return 0, p.reject("file_size")
	}
	p.detail.Budget = min(int64(d.Size), maxParityBytes)
	if len(d.Slices) > maxSourceSlices || uint64(len(d.Slices)) != 1+(d.Size-1)/s.SliceSize {
		return 0, p.reject("slice_count")
	}
	if len(s.Recovery) > maxRecoveryPackets {
		return 0, p.reject("recovery_packets")
	}
	for exp, b := range s.Recovery {
		if exp >= 65535 || uint64(len(b)) != s.SliceSize {
			return 0, p.reject("recovery_packet")
		}
	}
	d.Name = "source"
	ok, e := matchesSource(dir, d)
	if e != nil || ok {
		return 0, e
	}
	if s.SliceSize > maxRepairSlice {
		return 0, p.reject("repair_slice_size")
	}
	repairSlot.Lock()
	defer repairSlot.Unlock()
	status, e := s.VerifyWith(dir, par2.Options{NoScan: true})
	if e != nil {
		return 0, e
	}
	if status[0].OK {
		return 0, corrupt
	}
	count := len(status[0].Damaged)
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
	d := s.Files[0]
	if e := disk(int64(d.Size)); e != nil {
		return e
	}
	opts := par2.Options{NoScan: true}
	if e := s.RepairWith(dir, opts); e != nil {
		return p.reject("repair_failed")
	}
	status, e := s.VerifyWith(dir, opts)
	if e != nil || !status[0].OK {
		return corrupt
	}
	ok, e := matchesSource(dir, d)
	if e != nil {
		return e
	}
	if !ok {
		return corrupt
	}
	return nil
}

func matchesSource(dir string, d *par2.FileDesc) (bool, error) {
	f, e := os.Open(dir + "/source")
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
