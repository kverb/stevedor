package main

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

var rawPattern = regexp.MustCompile(`(?i)^([^/\\:\x00]+\.(?:mkv|mp4|m4v))\.([0-9]{3,4})$`)

func rawVolume(name string) (string, int) {
	match := rawPattern.FindStringSubmatch(name)
	if match == nil {
		return "", -1
	}
	return match[1], int(number(match[2]))
}

func (m *manifest) splitMKV(files []mediaFile) error {
	zeroBased := false
	for _, f := range files {
		if stem, n := rawVolume(f.Name); stem != "" && n == 0 {
			zeroBased = true
			break
		}
	}
	for _, f := range files {
		stem, n := rawVolume(f.Name)
		if stem == "" {
			continue
		}
		if zeroBased {
			n++
		}
		if n < 1 || n > len(files) {
			return invalid
		}
		if m.rawStem != "" && !strings.EqualFold(stem, m.rawStem) {
			return refused("parse.raw_sets", f.Name, nil)
		}
		m.rawStem = stem
		for len(m.volumes) < n {
			m.volumes = append(m.volumes, nil)
		}
		if m.volumes[n-1] != nil {
			return invalid
		}
		m.volumes[n-1] = f.parts
		m.contentBytes += f.Bytes
	}
	if m.rawStem == "" {
		return nil
	}
	if len(m.volumes) < 2 {
		return invalid
	}
	for _, v := range m.volumes {
		if v == nil {
			return invalid
		}
	}
	for _, f := range files {
		if stem, _ := rawVolume(f.Name); stem != "" {
			continue
		}
		if !metadataFile(f.Name) {
			return refused("parse.raw_extra", f.Name, nil)
		}
		f.parts = nil
		m.ignored = append(m.ignored, f)
	}
	m.sourceName = m.rawStem
	return nil
}

func rawPath(base string, n int) string { return fmt.Sprintf("%s.mkv.%03d", base, n) }

// Every piece has independent article numbering and yEnc offsets. Stream
// verified checkpoints in order, keeping holes at their original offsets
// for PAR2 sets which protect the original unsplit Matroska file.
func joinMKV(base string, count int, expected int64) error {
	var total, width int64
	sizes := make([]int64, count)
	for i := range count {
		st, err := os.Stat(rawPath(base, i+1))
		if err != nil {
			return err
		}
		sizes[i] = st.Size()
		if i < count-1 && st.Size() > 0 {
			if width != 0 && width != st.Size() {
				return corrupt
			}
			width = st.Size()
		}
	}
	if width == 0 {
		return corrupt
	}
	for i, n := range sizes {
		if n == 0 && expected > 0 {
			n = width
			if i == count-1 {
				n = expected - total
			}
		}
		if n <= 0 || n > width || total+n > 128<<30 {
			return corrupt
		}
		total += n
	}
	if expected != 0 && expected != total {
		return corrupt
	}
	if err := disk(total); err != nil {
		return err
	}
	tmp := base + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	defer out.Close()
	for i, size := range sizes {
		if size == 0 {
			if _, err = out.Seek(width, io.SeekCurrent); err != nil {
				return err
			}
			continue
		}
		f, err := os.Open(rawPath(base, i+1))
		if err != nil {
			return err
		}
		// A second independent container is not a byte continuation.
		if i > 0 {
			var sig [4]byte
			if _, e := f.ReadAt(sig[:], 0); e == nil && mediaFormat(sig[:]) == "mkv" {
				f.Close()
				return refused("acquire.raw_multiple", "", sig[:])
			}
		}
		n, err := io.Copy(out, f)
		f.Close()
		if err != nil {
			return err
		}
		if n != size {
			return corrupt
		}
	}
	if err = out.Truncate(total); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, base)
}
