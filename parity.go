package main

import (
	"crypto/md5"
	"fmt"
	"io"
	"os"

	"github.com/joamag/parchive-go/par2"
)

// Serialize Parse as well as RepairWith. Parse can hold input, packet bodies
// and copied recovery data (3 * 80 MiB). The solver holds R recovery slices,
// D <= R right-hand sides and one source buffer. Solutions reuse the RHS.
// (R+D+1)*sliceSize <= 2*80+64 = 224 MiB, or 3*64 MiB at maximum
// slice size. These are payload bounds, excluding metadata and GC overhead.
const (
	maxParityBytes     = 80 << 20
	maxRepairSlice     = 64 << 20
	maxRecoveryPackets = 256
	maxSourceSlices    = 32768
)

type parityFailure struct {
	Limit     string `json:"limit"`
	SliceSize uint64 `json:"slice_size"`
	Files     int    `json:"file_count"`
	Packets   int    `json:"recovery_packets"`
	Bytes     int64  `json:"cumulative_bytes"`
	Slices    int    `json:"slice_count"`
	FileSize  uint64 `json:"file_size"`
}

func (*parityFailure) Error() string { return "par2_unsupported" }

func describeParity(s *par2.Set) parityFailure {
	d := parityFailure{SliceSize: s.SliceSize, Files: len(s.Files), Packets: len(s.Recovery)}
	if len(s.Files) == 1 {
		d.FileSize = s.Files[0].Size
		d.Slices = len(s.Files[0].Slices)
	}
	return d
}

func (j job) recover(files [][]segment, loss error) error {
	var paths []string
	var observed parityFailure
	for i, parts := range files {
		sub := j
		sub.slot = 1024 + i
		sub.parityBytes = observed.Bytes
		path := fmt.Sprintf("%s/%d.par2", j.dir, i)
		f, e := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
		if e != nil {
			return e
		}
		e = sub.download(manifest{segments: parts}, f)
		if e == nil {
			e = sub.verify(f, len(parts))
		}
		st, statErr := f.Stat()
		f.Close()
		if statErr != nil {
			return statErr
		}
		// Count partial/damaged files too, including checkpoints from earlier runs.
		observed.Bytes += st.Size()
		if rejected, ok := e.(*parityFailure); ok {
			observed.Bytes = max(observed.Bytes, rejected.Bytes)
		}
		if observed.Bytes > maxParityBytes {
			observed.Limit = "cumulative_bytes"
			return &observed
		}
		if e == unsupported {
			observed.Limit = "article_name"
			return &observed
		}
		if e == missing || e == corrupt {
			continue
		}
		if e != nil {
			return e
		}
		paths = append(paths, path)
		if e = j.stage("par2_verify"); e != nil {
			return e
		}
		e = checkParity(j.dir, paths, &observed)
		if e != insufficient {
			return e
		}
	}
	if loss != nil {
		return loss
	}
	return insufficient
}

func checkParity(dir string, paths []string, observed *parityFailure) error {
	if observed.Bytes > maxParityBytes {
		observed.Limit = "cumulative_bytes"
		return observed
	}
	repairSlot.Lock()
	defer repairSlot.Unlock()
	set, e := par2.Parse(paths...)
	if e != nil {
		return insufficient
	}
	total := observed.Bytes
	*observed = describeParity(set)
	observed.Bytes = total
	e = repair(dir, set)
	if rejected, ok := e.(*parityFailure); ok {
		rejected.Bytes = observed.Bytes
	}
	return e
}

func repair(dir string, s *par2.Set) error {
	detail := describeParity(s)
	reject := func(limit string) error { detail.Limit = limit; return &detail }
	if len(s.Files) != 1 {
		return reject("file_count")
	}
	d := s.Files[0]

	if s.SliceSize == 0 || s.SliceSize%4 != 0 {
		return reject("slice_alignment")
	}
	if d.Size == 0 || d.Size > 256<<30 {
		return reject("file_size")
	}
	// Avoid overflow even for a malicious uint64 slice size.
	if len(d.Slices) > maxSourceSlices || uint64(len(d.Slices)) != 1+(d.Size-1)/s.SliceSize {
		return reject("slice_count")
	}
	if len(s.Recovery) > maxRecoveryPackets {
		return reject("recovery_packets")
	}
	for exp, b := range s.Recovery {
		if exp >= 65535 || uint64(len(b)) != s.SliceSize {
			return reject("recovery_packet")
		}
		detail.Bytes += int64(len(b))
	}
	if detail.Bytes > maxParityBytes {
		return reject("cumulative_bytes")
	}
	d.Name = "source"
	// The PAR2 FileDesc digest covers the exact unpadded payload. Verify it
	// before invoking the library, which allocates an entire declared slice
	// even for an aligned scan. Never allocate or hash untrusted tail padding.
	ok, e := matchesSource(dir, d)
	if e != nil || ok {
		return e
	}
	if s.SliceSize > maxRepairSlice {
		return reject("repair_slice_size")
	}
	opts := par2.Options{NoScan: true}
	status, e := s.VerifyWith(dir, opts)
	if e != nil || status[0].OK {
		return corrupt
	}
	if len(status[0].Damaged) > len(s.Recovery) {
		return insufficient
	}
	if e = disk(int64(d.Size)); e != nil {
		return e
	}
	if e = s.RepairWith(dir, opts); e != nil {
		return insufficient
	}
	status, e = s.VerifyWith(dir, opts)
	if e != nil || !status[0].OK {
		return corrupt
	}
	ok, e = matchesSource(dir, d)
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
