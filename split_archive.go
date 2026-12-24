package main

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bodgit/sevenzip"
)

var sampleVideo = regexp.MustCompile(`(?i)\.(mkv|mp4|m4v|avi)$`)

func metadataFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".nfo", ".sfv", ".srr", ".nzb", ".txt", ".jpg", ".jpeg", ".png":
		return true
	}
	return false
}

var sevenPattern = regexp.MustCompile(`(?i)^(.+\.7z)\.([0-9]{3})$`)

func sevenVolume(name string) (string, int) {
	match := sevenPattern.FindStringSubmatch(name)
	if match == nil {
		return "", 0
	}
	return match[1], int(number(match[2]))
}

func (m *manifest) splitSeven(files []mediaFile) error {
	for _, f := range files {
		stem, n := sevenVolume(f.Name)
		if stem == "" {
			continue
		}
		if n == 0 || n > len(files) {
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
		if _, n := sevenVolume(f.Name); n > 0 {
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

// Only a single regular feature may be extracted. No member path is used
// for output, and no partial file can become the packaging input.
func extractSeven(src, dst string, expected int) (string, string, error) {
	r, e := sevenzip.OpenReader(src)
	if e != nil {
		return "", "", sevenError(e)
	}
	defer r.Close()
	if len(r.Volumes()) != expected || len(r.File) != 1 {
		return "", "", refused("7z.layout", filepath.Base(src), nil)
	}
	f := r.File[0]
	if !f.Mode().IsRegular() || strings.ContainsAny(f.Name, "/\\:") || f.Name == ".." || f.UncompressedSize == 0 || f.UncompressedSize > 128<<30 || f.CRC32 == 0 {
		return "", "", refused("7z.member", f.Name, nil)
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
	return dst, f.Name, os.Rename(dst+".tmp", dst)
}

func sevenError(err error) error {
	var re *sevenzip.ReadError
	if errors.As(err, &re) && re.Encrypted {
		return password
	}
	return refused("7z.read", "source.7z", nil)
}
