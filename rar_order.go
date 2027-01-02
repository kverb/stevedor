package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
)

// RAR5 main headers carry a zero-based volume number (implicit zero
// on the first volume). Leave other formats and encrypted headers to
// rardecode. Never derive a new order from a partial or invalid header.
func rar5Index(path string) (int, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	var prefix [22]byte
	n, err := io.ReadFull(f, prefix[:])
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return 0, false, err
	}
	if n < 8 || string(prefix[:8]) != "Rar!\x1a\x07\x01\x00" {
		return 0, false, nil
	}
	if n < 13 {
		return 0, false, corrupt
	}
	size, k := binary.Uvarint(prefix[12:n])
	if k <= 0 || size < 2 || size > 2<<20 {
		return 0, false, corrupt
	}
	raw := make([]byte, k+int(size))
	if _, err = f.ReadAt(raw, 12); err != nil || crc32.ChecksumIEEE(raw) != binary.LittleEndian.Uint32(prefix[8:12]) {
		return 0, false, corrupt
	}
	data := bytes.NewReader(raw[k:])
	kind, err := binary.ReadUvarint(data)
	if err != nil {
		return 0, false, corrupt
	}
	if kind != 1 {
		return 0, false, nil
	}
	flags, err := binary.ReadUvarint(data)
	if err != nil {
		return 0, false, corrupt
	}
	if flags&1 != 0 {
		extra, e := binary.ReadUvarint(data)
		if e != nil || extra >= uint64(data.Len()) {
			return 0, false, corrupt
		}
		data = bytes.NewReader(raw[len(raw)-data.Len() : len(raw)-int(extra)])
	}
	if flags&2 != 0 {
		return 0, false, corrupt
	}
	arc, err := binary.ReadUvarint(data)
	if err != nil || arc&1 == 0 {
		return 0, false, corrupt
	}
	if arc&2 == 0 {
		return 0, true, nil
	}
	index, err := binary.ReadUvarint(data)
	if err != nil || index >= 2000 {
		return 0, false, corrupt
	}
	return int(index), true, nil
}

// rar4Position inspects a RAR3/4 volume's main + first file header to classify
// whether it is the first volume (pos=0), last volume (pos=2), or middle (pos=1).
// Returns ok=false for non-RAR4 or encrypted headers.
func rar4Position(path string) (pos int, ok bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	var buf [64]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return 0, false, err
	}
	if n < 14 || string(buf[:7]) != "Rar!\x1a\x07\x00" {
		return 0, false, nil
	}
	// Main archive header at offset 7: CRC(2), Type(1)=0x73, Flags(2), Size(2)
	if buf[9] != 0x73 {
		return 0, false, nil
	}
	mainFlags := binary.LittleEndian.Uint16(buf[10:12])
	mainSize := int(binary.LittleEndian.Uint16(buf[12:14]))
	if mainFlags&0x0001 == 0 || mainFlags&0x0080 != 0 || mainSize < 7 {
		return 0, false, nil
	}
	if mainFlags&0x0100 != 0 { // MHD_FIRSTVOLUME
		return 0, true, nil
	}
	// Inspect first file header (0x74) for LHD_SPLIT_BEFORE (0x01) / LHD_SPLIT_AFTER (0x02)
	var fh [7]byte
	if _, err = f.ReadAt(fh[:], int64(7+mainSize)); err != nil || fh[2] != 0x74 {
		return 1, true, nil
	}
	fileFlags := binary.LittleEndian.Uint16(fh[3:5])
	if fileFlags&0x0001 == 0 {
		return 0, true, nil
	}
	if fileFlags&0x0002 == 0 {
		return 2, true, nil
	}
	return 1, true, nil
}

func orderedRAR4(base string, count int, classic bool) (string, error) {
	first := volumeName(base, 1, classic)
	var firstVol, lastVol []string
	var middle []string
	orig := make([]string, count)
	for i := range count {
		path := volumeName(base, i+1, classic)
		orig[i] = path
		pos, ok, err := rar4Position(path)
		if err != nil {
			return "", err
		}
		if !ok {
			return first, nil
		}
		switch pos {
		case 0:
			firstVol = append(firstVol, path)
		case 2:
			lastVol = append(lastVol, path)
		default:
			middle = append(middle, path)
		}
	}
	if len(firstVol) != 1 || len(lastVol) > 1 {
		return first, nil
	}
	paths := make([]string, 0, count)
	paths = append(paths, firstVol...)
	paths = append(paths, middle...)
	paths = append(paths, lastVol...)
	changed := false
	for i := range count {
		if paths[i] != orig[i] {
			changed = true
			break
		}
	}
	if !changed {
		return first, nil
	}
	dir := base + ".ordered"
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	for i, path := range paths {
		if err := os.Link(path, volumeName(dir+"/source", i+1, classic)); err != nil {
			return "", err
		}
	}
	return volumeName(dir+"/source", 1, classic), nil
}

// Keep checkpoint files and PAR2 paths in posted order. A separate
// hard-linked view gives the archive reader the internally numbered set.
func orderedRAR(base string, count int, classic bool) (string, error) {
	first := volumeName(base, 1, classic)
	paths := make([]string, count)
	changed := false
	for i := range count {
		path := volumeName(base, i+1, classic)
		index, ok, err := rar5Index(path)
		if err == corrupt {
			return "", &failureDetail{cause: corrupt, Site: "extract.rar5_header", Volume: i + 1}
		}
		if err != nil {
			return "", err
		}
		if !ok {
			if i == 0 {
				return orderedRAR4(base, count, classic)
			}
			return "", &failureDetail{cause: corrupt, Site: "extract.rar5_mixed", Volume: i + 1}
		}
		if index >= count || paths[index] != "" {
			return "", &failureDetail{cause: corrupt, Site: "extract.rar5_number", Volume: i + 1}
		}
		paths[index] = path
		changed = changed || index != i
	}
	if !changed {
		return first, nil
	}
	dir := base + ".ordered"
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	for i, path := range paths {
		if err := os.Link(path, volumeName(dir+"/source", i+1, false)); err != nil {
			return "", err
		}
	}
	return volumeName(dir+"/source", 1, false), nil
}
