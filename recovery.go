package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	j.password = m.password
	j.volumes = len(m.volumes)
	var decoded int64
	j.decoded = &decoded
	src := j.dir + "/source"
	for i := range max(1, len(m.volumes)) {
		path := src
		if j.volumes > 0 {
			j.slot = i + 1
			m.segments = m.volumes[i]
			if m.rawStem != "" {
				path = rawPath(src, j.slot)
			} else {
				path = archivePath(src, j.slot, m.legacyStem != "", m.seven != "")
			}
		}
		if e := j.fetchFile(m, path); e != nil {
			return "", "", e
		}
	}
	// Fail fast on single-file encrypted RARs without a password before spending PAR2.
	if j.volumes == 0 && len(j.incomplete) == 0 && len(m.pars) > 0 && j.password == "" {
		if r, err := rar.OpenReader(src, rar.MaxDictionarySize(256<<20)); errors.Is(err, rar.ErrArchiveEncrypted) {
			return "", "", password
		} else if err == nil {
			r.Close()
		}
	}
	// Complete RAR sets retain their inline verification path. All
	// protected volumes must be present before solving a damaged set.
	ranParity := false
	if len(j.incomplete) > 0 || (j.volumes == 0 || m.rawStem != "") && len(m.pars) > 0 {
		j.progress.update(verifying, 1, 2)
		if e := j.recover(m); e != nil {
			return "", "", e
		}
		ranParity = true
	}
	if m.rawStem != "" && len(m.pars) == 0 {
		if e := joinMKV(src, j.volumes, 0); e != nil {
			return "", "", e
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		path, member, err := j.extractAcquired(m, src)
		if err == nil {
			return path, member, nil
		}
		// If a multi-volume RAR/7z failed extraction without prior PAR2 check
		// (e.g. posted corruption or bad CRC despite clean yEnc), fall back to
		// PAR2 repair once and retry extraction.
		if attempt == 0 && !ranParity && len(m.pars) > 0 && !errors.Is(err, password) && !errors.Is(err, stopped) {
			j.progress.update(verifying, 1, 2)
			ranParity = true
			if recErr := j.recover(m); recErr == nil {
				continue
			}
		}
		return "", "", err
	}
	return "", "", corrupt
}
func (j *job) extractAcquired(m manifest, src string) (string, string, error) {
	if j.volumes > 0 && m.rawStem == "" {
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
	if m.rawStem != "" {
		if f := mediaFormat(sig[:]); f != "mkv" && f != "mp4" {
			return "", "", refused("acquire.raw_signature", m.rawStem, sig[:])
		}
		j.progress.update(verifying, 1, 1)
		return src, m.rawStem, nil
	}
	if m.seven != "" || string(sig[:]) == "7z\xbc\xaf" {
		if e = j.stage("extract"); e != nil {
			return "", "", e
		}
		return extractSeven(src, j.dir+"/media", max(1, j.volumes), j.password)
	}
	if string(sig[:]) == "Rar!" {
		j.progress.update(verifying, 1, 2)
		if e = j.stage("extract"); e != nil {
			return "", "", e
		}
		expected := max(1, len(m.volumes))
		if expected > 1 {
			src, e = orderedRAR(j.dir+"/source", expected, m.legacyStem != "")
			if e != nil {
				return "", "", e
			}
		}
		if path, member, e := extractMember(src, "", expected, m.sourceName, j.password); e == nil {
			j.progress.update(verifying, 1, 1)
			return path, member, nil
		} else if !errors.Is(e, unsupported) {
			return "", "", e
		}
		path, member, err := extractMember(src, j.dir+"/media", expected, m.sourceName, j.password)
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

func rarOptions(pw string) []rar.Option {
	opts := []rar.Option{rar.MaxDictionarySize(256 << 20)}
	if pw != "" {
		opts = append(opts, rar.Password(pw))
	}
	return opts
}

func rarIsSeekableSingle(src, pw string) bool {
	opts := append([]rar.Option{rar.SkipCheck}, rarOptions(pw)...)
	files, err := rar.List(src, opts...)
	if err != nil || len(files) != 1 {
		return false
	}
	f, err := files[0].Open()
	if err != nil {
		return false
	}
	_, ok := f.(io.ReadSeeker)
	f.Close()
	return ok
}

func extractMember(src, dst string, expected int, name string, passwords ...string) (string, string, error) {
	pw := ""
	if len(passwords) > 0 {
		pw = passwords[0]
	}
	if dst == "" && expected > 1 && !rarIsSeekableSingle(src, pw) {
		return "", "", refused("extract.virtual_storage", name, nil)
	}
	r, e := rar.OpenReader(src, rarOptions(pw)...)
	if errors.Is(e, rar.ErrArchiveEncrypted) {
		return "", "", password
	}
	if e != nil {
		return "", "", refused("extract.open", name, nil)
	}
	defer r.Close()
	// Keep single-file archives seekable. Multiple entries take the
	// materialized path, where we verify every member before publishing.
	if dst != "" {
		defer os.Remove(dst + ".tmp")
	}
	var feature string
	var firstSample bool
	var size, metadata, samples int64
	for entries := 0; ; entries++ {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if errors.Is(err, rar.ErrArchiveEncrypted) {
			return "", "", password
		}
		if err != nil {
			return "", "", refused("extract.header", name, nil)
		}
		if h.Encrypted || h.HeaderEncrypted {
			return "", "", password
		}
		clean := strings.TrimSuffix(strings.ReplaceAll(h.Name, "\\", "/"), "/")
		if entries >= 128 || h.LinkType != 0 || strings.ContainsAny(h.Name, ":\x00") || !fs.ValidPath(clean) || clean == "." {
			return "", "", refused("extract.entry", h.Name, nil)
		}
		if h.IsDir {
			if h.UnPackedSize != 0 {
				return "", "", refused("extract.entry", h.Name, nil)
			}
			continue
		}
		if !h.Mode().IsRegular() || h.UnKnownSize || h.UnPackedSize < 0 || h.UnPackedSize > 128<<30 {
			return "", "", refused("extract.entry", h.Name, nil)
		}
		baseName := filepath.Base(clean)
		if dst == "" && (entries > 0 || h.Solid || (expected == 1 && h.PackedSize != h.UnPackedSize)) {
			return "", "", refused("extract.virtual_storage", h.Name, nil)
		}
		// An archive with a single member may legitimately be named
		// sample.mkv. Reclassify it only once another member appears.
		if entries == 1 && firstSample {
			samples = size
			if samples > 512<<20 {
				return "", "", refused("extract.samples", feature, nil)
			}
			feature, size = "", 0
		}
		sample := subordinate.MatchString(clean) && sampleVideo.MatchString(baseName)
		var out io.Writer = io.Discard
		var file *os.File
		switch {
		case metadataFile(baseName):
			metadata += h.UnPackedSize
			if metadata > 64<<20 {
				return "", "", refused("extract.metadata", h.Name, nil)
			}
		case entries > 0 && sample:
			samples += h.UnPackedSize
			if samples > 512<<20 {
				return "", "", refused("extract.samples", h.Name, nil)
			}
		default:
			if feature != "" || h.UnPackedSize == 0 {
				return "", "", refused("extract.multiple_features", h.Name, nil)
			}
			feature, size = baseName, h.UnPackedSize
			firstSample = entries == 0 && sample
			if dst != "" {
				if e = disk(size * 2); e != nil {
					return "", "", e
				}
				file, e = os.Create(dst + ".tmp")
				if e != nil {
					return "", "", e
				}
				out = file
			}
		}
		n, err := io.Copy(out, io.LimitReader(r, h.UnPackedSize+1))
		if file != nil {
			if ce := file.Close(); ce != nil {
				return "", "", ce
			}
		}
		if err != nil || n != h.UnPackedSize {
			site := "extract.member_length"
			if err != nil {
				site = "extract.member_read"
			}
			return "", "", &failureDetail{cause: corrupt, Site: site, ExpectedBytes: h.UnPackedSize, Size: n, Volume: len(r.Volumes())}
		}
	}
	if len(r.Volumes()) != expected {
		return "", "", refused("extract.volumes", name, nil)
	}
	if feature == "" || samples*10 >= size {
		return "", "", refused("extract.feature", name, nil)
	}
	if dst == "" {
		return src, feature, nil
	}
	return dst, feature, os.Rename(dst+".tmp", dst)
}
