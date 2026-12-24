package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	path, _, err := j.acquireMember(m)
	return path, err
}

func (j job) acquireMember(m manifest) (string, string, error) {
	j.contentBytes = m.contentBytes
	j.volumes = len(m.volumes)
	var decoded int64
	j.decoded = &decoded
	src := j.dir + "/source"
	for i := range max(1, len(m.volumes)) {
		path := src
		if j.volumes > 0 {
			j.slot = i + 1
			m.segments = m.volumes[i]
			path = archivePath(src, j.slot, m.legacyStem != "", m.seven != "")
		}
		if e := j.fetchFile(m, path); e != nil {
			return "", "", e
		}
	}
	// Complete RAR sets retain their inline verification path. All
	// protected volumes must be present before solving a damaged set.
	if len(j.incomplete) > 0 || j.volumes == 0 && len(m.pars) > 0 {
		j.progress.update(verifying, 1, 2)
		if e := j.recover(m); e != nil {
			return "", "", e
		}
	}
	if j.volumes > 0 {
		src = archivePath(src, 1, m.legacyStem != "", m.seven != "")
	}
	f, e := os.Open(src)
	if e != nil {
		return "", "", e
	}
	var sig [4]byte
	_, e = io.ReadFull(f, sig[:])
	f.Close()
	if e != nil {
		return "", "", corrupt
	}
	if m.seven != "" {
		if e = j.stage("extract"); e != nil {
			return "", "", e
		}
		return extractSeven(src, j.dir+"/media", j.volumes)
	}
	if string(sig[:]) == "Rar!" {
		j.progress.update(verifying, 1, 2)
		if e = j.stage("extract"); e != nil {
			return "", "", e
		}
		expected := max(1, len(m.volumes))
		if path, member, e := extractMember(src, "", expected, m.sourceName); e == nil {
			j.progress.update(verifying, 1, 1)
			return path, member, nil
		} else if !errors.Is(e, unsupported) {
			return "", "", e
		}
		path, member, err := extractMember(src, j.dir+"/media", expected, m.sourceName)
		if err == nil {
			j.progress.update(verifying, 1, 1)
		}
		return path, member, err
	}
	if len(m.volumes) > 0 {
		return "", "", refused("acquire.volume_signature", m.sourceName, sig[:])
	}
	j.progress.update(verifying, 1, 1)
	return src, "", nil
}
func (j *job) fetchFile(m manifest, src string) error {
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
	return nil
}

func volumeName(base string, n int, classic bool) string {
	if classic {
		if n == 1 {
			return base + ".rar"
		}
		return fmt.Sprintf("%s.%c%02d", base, 'r'+(n-2)/100, (n-2)%100)
	}
	return fmt.Sprintf("%s.part%03d.rar", base, n)
}

func extract(src, dst string, expected int) (string, error) {
	return extractNamed(src, dst, expected, filepath.Base(src))
}

func extractNamed(src, dst string, expected int, name string) (string, error) {
	path, _, err := extractMember(src, dst, expected, name)
	return path, err
}

func extractMember(src, dst string, expected int, name string) (string, string, error) {
	r, e := rar.OpenReader(src, rar.MaxDictionarySize(64<<20))
	if errors.Is(e, rar.ErrArchiveEncrypted) {
		return "", "", password
	}
	if e != nil {
		return "", "", refused("extract.open", name, nil)
	}
	defer r.Close()
	h, e := r.Next()
	if errors.Is(e, rar.ErrArchiveEncrypted) {
		return "", "", password
	}
	if e != nil {
		return "", "", refused("extract.header", name, nil)
	}
	if h.Encrypted || h.HeaderEncrypted {
		return "", "", password
	}
	if !h.Mode().IsRegular() || h.LinkType != 0 || h.IsDir || strings.ContainsAny(h.Name, "/\\:") || h.Name == ".." || h.UnKnownSize || h.UnPackedSize <= 0 || h.UnPackedSize > 128<<30 {
		return "", "", refused("extract.entry", h.Name, nil)
	}
	if dst == "" {
		if h.Solid || (expected == 1 && h.PackedSize != h.UnPackedSize) {
			return "", "", refused("extract.virtual_storage", h.Name, nil)
		}
		n, e := io.Copy(io.Discard, io.LimitReader(r, h.UnPackedSize+1))
		if e != nil || n != h.UnPackedSize {
			return "", "", corrupt
		}
		if _, e = r.Next(); e != io.EOF || len(r.Volumes()) != expected {
			return "", "", refused("extract.virtual_volumes", h.Name, nil)
		}
		return src, h.Name, nil
	}
	if e = disk(h.UnPackedSize * 2); e != nil {
		return "", "", e
	}
	f, e := os.Create(dst + ".tmp")
	if e != nil {
		return "", "", e
	}
	n, e := io.Copy(f, io.LimitReader(r, h.UnPackedSize+1))
	ce := f.Close()
	if e != nil || ce != nil || n != h.UnPackedSize {
		return "", "", corrupt
	}
	if _, e = r.Next(); e != io.EOF || len(r.Volumes()) != expected {
		return "", "", refused("extract.volumes", h.Name, nil)
	}
	return dst, h.Name, os.Rename(dst+".tmp", dst)
}
