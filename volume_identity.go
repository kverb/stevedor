package main

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/joamag/parchive-go/par2"
)

// Only defer ambiguous, archive-shaped posts with a recovery index. Never
// infer order from the subject, XML position, or relative file sizes.
var opaqueName = regexp.MustCompile(`(?i)^[a-z0-9_-]{6,}(?:\.[a-z0-9]{1,5})?$`)
var namedPart = regexp.MustCompile(`(?i)^(.+)\.part([0-9]{1,5})\.rar$`)

func (m manifest) canResolve(files []mediaFile, vols map[int][]segment) bool {
	if m.legacyStem != "" || len(files) < 1 || len(files) > 1000 || len(vols) > 1 || (len(vols) == 1 && vols[1] == nil) {
		return false
	}
	var biggest, second int64
	hiddenIndex := false
	count := 0
	for _, f := range files {
		if metadataFile(f.Name) {
			continue
		}
		if sampleVideo.MatchString(f.Name) {
			return false
		}
		if !opaqueName.MatchString(f.Name) {
			return false
		}
		if len(f.parts) >= 1 && len(f.parts) <= 16 {
			hiddenIndex = true
		}
		if f.Bytes > biggest {
			second, biggest = biggest, f.Bytes
		} else if f.Bytes > second {
			second = f.Bytes
		}
		count++
	}
	if count == 0 || (len(m.pars) == 0 && !hiddenIndex) {
		return false
	}
	if count < 3 {
		return len(m.pars) > 0
	}
	return second*10 >= biggest
}

func unresolvedArchive(site string) error {
	return &failureDetail{cause: errors.New("ambiguous_media"), Site: site}
}

type volumeID struct {
	size   uint64
	prefix [16]byte
}

// Read only verified packets in the Main set. A repeated prefix makes
// identification inconclusive, even when the full file digests differ.
func archiveIndex(data []byte) map[volumeID]string {
	var main []byte
	var set [16]byte
	for pkt := range parityPackets(data) {
		if pkt.Type == par2.TypeMain && len(pkt.Body) >= 12 {
			main = pkt.Body
			set = pkt.SetID
			break
		}
	}
	if main == nil {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(main[8:]))
	if n < 2 || n > 1024 || len(main) < 12+n*16 {
		return nil
	}
	wanted := map[[16]byte]bool{}
	for i := range n {
		wanted[[16]byte(main[12+16*i:])] = true
	}
	if len(wanted) != n {
		return nil
	}
	out := map[volumeID]string{}
	for pkt := range parityPackets(data) {
		b := pkt.Body
		if pkt.SetID != set || pkt.Type != par2.TypeFileDesc || len(b) <= 56 || !wanted[[16]byte(b)] {
			continue
		}
		rawName := string(bytes.TrimRight(b[56:], "\x00"))
		clean := strings.TrimSuffix(strings.ReplaceAll(rawName, "\\", "/"), "/")
		if clean == "" || len(rawName) > 512 || strings.ContainsAny(rawName, ":\x00") || !fs.ValidPath(clean) || clean == "." {
			return nil
		}
		name := filepath.Base(clean)
		id := volumeID{binary.LittleEndian.Uint64(b[48:]), [16]byte(b[32:])}
		if out[id] != "" && out[id] != name {
			return nil
		}
		out[id] = name
	}
	if len(out) != n {
		return nil
	}
	return out
}

func (j job) resolveVolumes(m *manifest) error {
	if err := j.stage("download"); err != nil {
		return err
	}
	var local session
	defer local.close()
	read := func(s segment) (part, error) {
		if err := j.active(); err != nil {
			return part{}, err
		}
		return j.fetchArticle(&local, s)
	}
	if len(m.pars) == 0 {
		// Some posts hide even the parity extensions. Probe small opaque files
		// (up to 16 articles) for PAR2 magic and assemble multi-article indexes.
		for _, f := range m.opaque {
			if len(f.parts) == 0 || len(f.parts) > 16 || metadataFile(f.Name) {
				continue
			}
			sections := append([]segment(nil), f.parts...)
			sort.Slice(sections, func(i, k int) bool { return sections[i].Number < sections[k].Number })
			p, e := read(sections[0])
			if e != nil {
				return e
			}
			if !bytes.HasPrefix(p.data, []byte("PAR2\x00PKT")) || p.total > 8<<20 {
				continue
			}
			data := append([]byte(nil), p.data...)
			total := p.total
			ok := p.start == 0
			for _, s := range sections[1:] {
				if !ok {
					break
				}
				partData, err := read(s)
				if err != nil {
					return err
				}
				if partData.start != int64(len(data)) || partData.total != total {
					ok = false
					break
				}
				data = append(data, partData.data...)
			}
			if ok && int64(len(data)) == total {
				if index := archiveIndex(data); len(index) > 0 {
					return m.bindVolumes(index, read)
				}
			}
		}
		return unresolvedArchive("archive.no_index")
	}
	// Try advertised PAR2 indexes in order so an unrelated sample.par2 or
	// subs.par2 doesn't shadow the main release's PAR2 index.
	var lastErr error = insufficient
	tried := 0
	for _, idx := range m.parityOrder() {
		if tried >= 8 {
			break
		}
		tried++
		j.slot = 1024 + idx
		sections := append([]segment(nil), m.pars[idx]...)
		sort.Slice(sections, func(i, k int) bool { return sections[i].Number < sections[k].Number })
		var data []byte
		var total int64
		ok := true
		for _, s := range sections {
			p, e := read(s)
			if e != nil {
				j.slot = 0
				return e
			}
			if p.start != int64(len(data)) || p.total > 8<<20 || (total != 0 && total != p.total) {
				ok = false
				break
			}
			total = p.total
			data = append(data, p.data...)
		}
		j.slot = 0
		if !ok || int64(len(data)) != total {
			continue
		}
		index := archiveIndex(data)
		if len(index) == 0 {
			continue
		}
		if e := m.bindVolumes(index, read); e == nil {
			return nil
		} else {
			lastErr = e
		}
	}
	return lastErr
}

func (m *manifest) bindVolumes(index map[volumeID]string, read func(segment) (part, error)) error {
	unresolved := unresolvedArchive("archive.unmatched_volume")
	hidden := len(m.pars) == 0
	if len(index) == 0 {
		return unresolved
	}
	var files []mediaFile
	for _, f := range m.opaque {
		if metadataFile(f.Name) {
			f.parts = nil
			m.ignored = append(m.ignored, f)
			continue
		}
		first := f.parts[0]
		for _, a := range f.parts {
			if a.Number < first.Number {
				first = a
			}
		}
		p, e := read(first)
		if e != nil {
			return e
		}
		if hidden && bytes.HasPrefix(p.data, []byte("PAR2\x00PKT")) && p.start == 0 {
			if len(m.pars) >= 64 {
				return unresolved
			}
			m.pars = append(m.pars, f.parts)
			continue
		}
		length := min(p.total, 16384)
		if p.start != 0 || length <= 0 || int64(len(p.data)) < length {
			return unresolved
		}
		id := volumeID{uint64(p.total), md5.Sum(p.data[:length])}
		name := index[id]
		if name == "" {
			return unresolved
		}
		delete(index, id)
		f.Name = name
		if metadataFile(name) {
			f.parts = nil
			m.ignored = append(m.ignored, f)
			continue
		}
		files = append(files, f)
	}
	for _, name := range index {
		if !metadataFile(name) {
			return unresolved
		}
	}
	if len(files) < 2 {
		return unresolved
	}
	m.contentBytes = 0
	if err := m.splitSeven(files); err != nil {
		return err
	}
	if m.seven != "" {
		m.opaque = nil
		return nil
	}
	var stem string
	var classic bool
	volumes := make([][]segment, len(files))
	for i, f := range files {
		base, n := classicVolume(f.Name)
		old := true
		if match := namedPart.FindStringSubmatch(f.Name); match != nil {
			base, n, old = match[1], int(number(match[2])), false
		}
		if i == 0 {
			stem, classic = base, old
		}
		if n < 1 || n > len(files) || volumes[n-1] != nil || old != classic || !strings.EqualFold(stem, base) {
			return unresolved
		}
		if n == 1 {
			m.sourceName = f.Name
		}
		volumes[n-1] = f.parts
		m.contentBytes += f.Bytes
	}
	if classic {
		m.legacyStem = stem
	}
	m.volumes = volumes
	m.opaque = nil
	return nil
}
