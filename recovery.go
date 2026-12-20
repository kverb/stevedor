package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	rar "github.com/nwaples/rardecode/v2"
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
	j.contentBytes = m.contentBytes
	j.volumes = len(m.volumes)
	var decoded int64
	j.decoded = &decoded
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
		j.progress.update(verifying, 1, 2)
		if e = j.stage("extract"); e != nil {
			return "", e
		}
		expected := max(1, len(m.volumes))
		if path, e := extract(src, "", expected); e == nil {
			j.progress.update(verifying, 1, 1)
			return path, nil
		} else if e != unsupported {
			return "", e
		}
		path, err := extract(src, j.dir+"/media", expected)
		if err == nil {
			j.progress.update(verifying, 1, 1)
		}
		return path, err
	}
	if len(m.volumes) > 0 {
		return "", unsupported
	}
	j.progress.update(verifying, 1, 1)
	return src, nil
}
func (j job) fetchFile(m manifest, src string) error {
	f, e := os.OpenFile(src, os.O_RDWR|os.O_CREATE, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	if e = j.stage("download"); e != nil {
		return e
	}
	if e = j.download(m, f); e != nil {
		return e
	}
	// Each RAR volume is verified inline. Reserve one file for extraction.
	if j.volumes > 0 {
		j.progress.update(verifying, int64(j.slot), int64(j.volumes+1))
	}
	if len(m.pars) == 0 {
		return nil
	}
	j.progress.update(verifying, 1, 2)
	return j.recover(m)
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
