package main

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bodgit/sevenzip"
)

var sampleVideo = regexp.MustCompile(`(?i)\.(mkv|mp4|m4v|avi)$`)

func metadataFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".nfo", ".sfv", ".srr", ".nzb", ".txt", ".jpg", ".jpeg", ".png",
		".srt", ".sub", ".idx", ".ass", ".ssa", ".sup", ".vtt":
		return true
	}
	return false
}

var sevenPattern = regexp.MustCompile(`(?i)^(.+\.7z)\.([0-9]{3,4})$`)

func sevenVolume(name string) (string, int) {
	match := sevenPattern.FindStringSubmatch(name)
	if match == nil {
		return "", -1
	}
	return match[1], int(number(match[2]))
}

func (m *manifest) splitSeven(files []mediaFile) error {
	zeroBased := false
	for _, f := range files {
		if stem, n := sevenVolume(f.Name); stem != "" && n == 0 {
			zeroBased = true
			break
		}
	}
	for _, f := range files {
		stem, n := sevenVolume(f.Name)
		if stem == "" {
			continue
		}
		if zeroBased {
			n++
		}
		if n < 1 || n > len(files) {
			return invalid
		}
		if m.seven != "" && !strings.EqualFold(stem, m.seven) {
			return refused("parse.seven_sets", f.Name, nil)
		}
		m.seven = stem
		for len(m.volumes) < n {
			m.volumes = append(m.volumes, nil)
		}
		if m.volumes[n-1] != nil {
			return invalid
		}
		m.volumes[n-1] = f.parts
		m.contentBytes += f.Bytes
		if n == 1 {
			m.sourceName = f.Name
		}
	}
	if m.seven == "" {
		return nil
	}
	for _, parts := range m.volumes {
		if parts == nil {
			return invalid
		}
	}
	for _, f := range files {
		if stem, _ := sevenVolume(f.Name); stem != "" {
			continue
		}
		if !metadataFile(f.Name) {
			return refused("parse.archive_extra", f.Name, nil)
		}
		f.parts = nil
		m.ignored = append(m.ignored, f)
	}
	return nil
}

func archivePath(base string, n int, classic, seven bool) string {
	if seven {
		return fmt.Sprintf("%s.7z.%03d", base, n)
	}
	return volumeName(base, n, classic)
}

// Release folders often include screenshots and an NFO. Only open the
// feature, and bound the data a solid archive could require skipping.
func sevenFeature(files []*sevenzip.File) (*sevenzip.File, error) {
	var feature *sevenzip.File
	var firstSample bool
	var metadata, samples uint64
	for _, f := range files {
		name := strings.TrimSuffix(f.Name, "/")
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") {
			return nil, refused("7z.path", f.Name, nil)
		}
		if f.Mode().IsDir() && f.UncompressedSize == 0 {
			continue
		}
		if !f.Mode().IsRegular() || f.UncompressedSize > 128<<30 {
			return nil, refused("7z.member", f.Name, nil)
		}
		if metadataFile(name) {
			metadata += f.UncompressedSize
			if metadata > 64<<20 {
				return nil, refused("7z.metadata", f.Name, nil)
			}
			continue
		}
		sample := subordinate.MatchString(name) && sampleVideo.MatchString(name)
		if feature != nil && firstSample && !sample {
			samples += feature.UncompressedSize
			if samples > 512<<20 {
				return nil, refused("7z.samples", feature.Name, nil)
			}
			feature, firstSample = nil, false
		}
		if feature != nil && sample {
			samples += f.UncompressedSize
			if samples > 512<<20 {
				return nil, refused("7z.samples", f.Name, nil)
			}
			continue
		}
		if feature != nil {
			return nil, refused("7z.multiple_features", f.Name, nil)
		}
		if f.UncompressedSize == 0 || f.CRC32 == 0 {
			return nil, refused("7z.member", f.Name, nil)
		}
		feature = f
		firstSample = sample
	}
	if feature == nil || samples*10 >= feature.UncompressedSize {
		return nil, refused("7z.no_feature", "", nil)
	}
	return feature, nil
}

// Only a single regular feature may be extracted. No member path is used
// for output, and no partial file can become the packaging input.
func extractSeven(src, dst string, expected int, passwords ...string) (string, string, error) {
	var r *sevenzip.ReadCloser
	var e error
	if len(passwords) > 0 && passwords[0] != "" {
		r, e = sevenzip.OpenReaderWithPassword(src, passwords[0])
	} else {
		r, e = sevenzip.OpenReader(src)
	}
	if e != nil {
		return "", "", sevenError(e)
	}
	defer r.Close()
	if len(r.Volumes()) != expected {
		return "", "", refused("7z.volumes", filepath.Base(src), nil)
	}
	f, e := sevenFeature(r.File)
	if e != nil {
		return "", "", e
	}
	size := int64(f.UncompressedSize)
	if e = disk(size * 2); e != nil {
		return "", "", e
	}
	in, e := f.Open()
	if e != nil {
		return "", "", sevenError(e)
	}
	defer in.Close()
	out, e := os.Create(dst + ".tmp")
	if e != nil {
		return "", "", e
	}
	defer os.Remove(dst + ".tmp")
	h := crc32.NewIEEE()
	n, e := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, size+1))
	closeErr := out.Close()
	if e != nil {
		return "", "", sevenError(e)
	}
	if closeErr != nil {
		return "", "", closeErr
	}
	if n != size || h.Sum32() != f.CRC32 {
		return "", "", corrupt
	}
	return dst, filepath.Base(f.Name), os.Rename(dst+".tmp", dst)
}

func sevenError(err error) error {
	var re *sevenzip.ReadError
	if errors.As(err, &re) && re.Encrypted {
		return password
	}
	return refused("7z.read", "source.7z", nil)
}
