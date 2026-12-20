package main

import (
	"crypto/md5"
	"errors"
	"fmt"
	"github.com/joamag/parchive-go/par2"
	rar "github.com/nwaples/rardecode/v2"
	"io"
	"os"
	"strings"
)

var password = errors.New("password_required")
var insufficient = errors.New("repair_inconclusive")

// Keep the primary file keyed by job for the snapshot view.
func (j job) fileID() int {
	if j.slot == 0 {
		return j.id
	}
	return -(j.id*2048 + j.slot)
}
func (j job) acquire(m manifest) (string, error) {
	src := j.dir + "/source"
	if len(m.volumes) > 0 {
		for i, parts := range m.volumes {
			j.slot = i + 1
			if e := j.fetchFile(manifest{segments: parts}, fmt.Sprintf("%s.part%03d.rar", src, i+1)); e != nil {
				return "", e
			}
		}
		src += ".part001.rar"
	} else if e := j.fetchFile(m, src); e != nil {
		return "", e
	}
	f, e := os.Open(src)
	if e != nil {
		return "", e
	}
	var sig [4]byte
	_, e = io.ReadFull(f, sig[:])
	f.Close()
	if e != nil {
		return "", corrupt
	}
	if string(sig[:]) == "Rar!" {
		if e = j.stage("extract"); e != nil {
			return "", e
		}
		expected := max(1, len(m.volumes))
		if path, e := extract(src, "", expected); e == nil {
			return path, nil
		} else if e != unsupported {
			return "", e
		}
		return extract(src, j.dir+"/media", expected)
	}
	if len(m.volumes) > 0 {
		return "", unsupported
	}
	return src, nil
}
func (j job) fetchFile(m manifest, src string) error {
	f, e := os.OpenFile(src, os.O_RDWR|os.O_CREATE, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	e = j.download(m, f)
	if e == nil {
		if e = j.stage("verify"); e != nil {
			return e
		}
		e = j.verify(f, len(m.segments))
	}
	if len(m.pars) == 0 || (e != nil && e != missing && e != corrupt) {
		return e
	}
	return j.recover(m.pars, e)
}
func extract(src, dst string, expected int) (string, error) {
	r, e := rar.OpenReader(src, rar.MaxDictionarySize(64<<20))
	if errors.Is(e, rar.ErrArchiveEncrypted) {
		return "", password
	}
	if e != nil {
		return "", unsupported
	}
	defer r.Close()
	h, e := r.Next()
	if errors.Is(e, rar.ErrArchiveEncrypted) {
		return "", password
	}
	if e != nil {
		return "", unsupported
	}
	if h.Encrypted || h.HeaderEncrypted {
		return "", password
	}
	if !h.Mode().IsRegular() || h.LinkType != 0 || h.IsDir || strings.ContainsAny(h.Name, "/\\:") || h.Name == ".." || h.UnKnownSize || h.UnPackedSize <= 0 || h.UnPackedSize > 128<<30 {
		return "", unsupported
	}
	if dst == "" {
		if h.Solid || (expected == 1 && h.PackedSize != h.UnPackedSize) {
			return "", unsupported
		}
		n, e := io.Copy(io.Discard, io.LimitReader(r, h.UnPackedSize+1))
		if e != nil || n != h.UnPackedSize {
			return "", corrupt
		}
		if _, e = r.Next(); e != io.EOF || len(r.Volumes()) != expected {
			return "", unsupported
		}
		return src, nil
	}
	if e = disk(h.UnPackedSize * 2); e != nil {
		return "", e
	}
	f, e := os.Create(dst + ".tmp")
	if e != nil {
		return "", e
	}
	n, e := io.Copy(f, io.LimitReader(r, h.UnPackedSize+1))
	ce := f.Close()
	if e != nil || ce != nil || n != h.UnPackedSize {
		return "", corrupt
	}
	if _, e = r.Next(); e != io.EOF || len(r.Volumes()) != expected {
		return "", unsupported
	}
	return dst, os.Rename(dst+".tmp", dst)
}
func (j job) recover(files [][]segment, loss error) error {
	var paths []string
	var total int64
	for i, parts := range files {
		sub := j
		sub.slot = 1024 + i
		path := fmt.Sprintf("%s/%d.par2", j.dir, i)
		f, e := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
		if e != nil {
			return e
		}
		e = sub.download(manifest{segments: parts}, f)
		if e == nil {
			e = sub.verify(f, len(parts))
		}
		f.Close()
		if e == missing || e == corrupt {
			continue
		}
		if e != nil {
			return e
		}
		st, e := os.Stat(path)
		if e != nil {
			return e
		}
		total += st.Size()
		if total > 16<<20 {
			return unsupported
		}
		paths = append(paths, path)
		set, e := par2.Parse(paths...)
		if e != nil {
			continue
		}
		if e = j.stage("par2_verify"); e != nil {
			return e
		}
		repairSlot.Lock()
		e = repair(j.dir, set)
		repairSlot.Unlock()
		if e != insufficient {
			return e
		}
	}
	if loss != nil {
		return loss
	}
	return insufficient
}
func repair(dir string, s *par2.Set) error {
	if len(s.Files) != 1 || s.SliceSize < 4 || s.SliceSize%4 != 0 || s.SliceSize > 4<<20 || len(s.Recovery) > 256 {
		return unsupported
	}
	d := s.Files[0]
	if d.Size == 0 || d.Size > 256<<30 || len(d.Slices) > 32768 || uint64(len(d.Slices)) != (d.Size+s.SliceSize-1)/s.SliceSize {
		return unsupported
	}
	for exp, b := range s.Recovery {
		if exp >= 65535 || uint64(len(b)) != s.SliceSize {
			return unsupported
		}
	}
	d.Name = "source"
	opts := par2.Options{NoScan: true}
	status, e := s.VerifyWith(dir, opts)
	if e != nil {
		return corrupt
	}
	if !status[0].OK {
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
	}
	f, e := os.Open(dir + "/source")
	if e != nil {
		return e
	}
	defer f.Close()
	h := md5.New()
	n, e := io.Copy(h, f)
	if e != nil || uint64(n) != d.Size || [16]byte(h.Sum(nil)) != d.MD5 {
		return corrupt
	}
	return nil
}
