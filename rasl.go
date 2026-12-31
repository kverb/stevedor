package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	hevcNALRadlN       = 6
	hevcNALRadlR       = 7
	hevcNALRaslN       = 8
	hevcNALRaslR       = 9
	raslScanWindow     = 16
	hevcMaxVCLNALType  = 31
)

// hasRASLLeadingPictures inspects the per-sample VCL NAL unit types starting at
// a candidate keyframe (index 0) and reports whether any RASL leading picture
// (NAL types 8 or 9) follows the keyframe before the first non-leading VCL
// picture, within at most raslScanWindow (16) samples after the keyframe.
//
// Each entry in sampleVCLTypes is the VCL NAL unit type of that sample, or -1
// if the sample contained no VCL NAL unit.
func hasRASLLeadingPictures(sampleVCLTypes []int) bool {
	if len(sampleVCLTypes) <= 1 {
		return false
	}
	limit := min(len(sampleVCLTypes)-1, raslScanWindow)
	for i := 1; i <= limit; i++ {
		t := sampleVCLTypes[i]
		if t < 0 {
			continue
		}
		if t == hevcNALRaslN || t == hevcNALRaslR {
			return true
		}
		if t == hevcNALRadlN || t == hevcNALRadlR {
			continue
		}
		// Reached the first non-leading VCL picture without encountering RASL.
		return false
	}
	return false
}

// planRASLGroups decides which consecutive segments to merge given per-segment
// hasRASL flags. Segment 0 is always exempt from skipping.
// Returns the grouped source segment indices and the number of skipped cuts.
func planRASLGroups(segmentHasRASL []bool) ([][]int, int) {
	if len(segmentHasRASL) == 0 {
		return nil, 0
	}
	groups := [][]int{{0}}
	skips := 0
	for i := 1; i < len(segmentHasRASL); i++ {
		if segmentHasRASL[i] {
			groups[len(groups)-1] = append(groups[len(groups)-1], i)
			skips++
		} else {
			groups = append(groups, []int{i})
		}
	}
	return groups, skips
}

type hevcTrackInfo struct {
	trackID       uint32
	nalLengthSize int
}

// parseHEVCInit parses an fMP4 init segment (init.mp4) and returns the video
// track ID and HVCC NAL length field size (1..4 bytes).
func parseHEVCInit(initPath string) (hevcTrackInfo, error) {
	data, err := os.ReadFile(initPath)
	if err != nil {
		return hevcTrackInfo{}, err
	}
	var info hevcTrackInfo
	err = walkBoxes(data, func(boxType string, payload []byte) error {
		if boxType != "moov" {
			return nil
		}
		return walkBoxes(payload, func(t string, p []byte) error {
			if t != "trak" || info.trackID != 0 {
				return nil
			}
			tid, nls := inspectHEVCTrak(p)
			if tid != 0 && nls > 0 {
				info = hevcTrackInfo{trackID: tid, nalLengthSize: nls}
			}
			return nil
		})
	})
	if err != nil {
		return hevcTrackInfo{}, err
	}
	if info.trackID == 0 || info.nalLengthSize == 0 {
		return hevcTrackInfo{}, processingAt("rasl.hevc_init")
	}
	return info, nil
}

func inspectHEVCTrak(trak []byte) (uint32, int) {
	var trackID uint32
	var isVideo bool
	var nalLengthSize int
	_ = walkBoxes(trak, func(t string, p []byte) error {
		switch t {
		case "tkhd":
			if len(p) >= 16 && p[0] == 0 {
				trackID = binary.BigEndian.Uint32(p[12:16])
			} else if len(p) >= 24 && p[0] == 1 {
				trackID = binary.BigEndian.Uint32(p[20:24])
			}
		case "mdia":
			_ = walkBoxes(p, func(mt string, mp []byte) error {
				switch mt {
				case "hdlr":
					if len(mp) >= 12 && string(mp[8:12]) == "vide" {
						isVideo = true
					}
				case "minf":
					_ = walkBoxes(mp, func(nt string, np []byte) error {
						if nt != "stbl" {
							return nil
						}
						return walkBoxes(np, func(st string, sp []byte) error {
							if st != "stsd" || len(sp) < 8 {
								return nil
							}
							return walkBoxes(sp[8:], func(et string, ep []byte) error {
								if (et != "hvc1" && et != "hev1") || len(ep) < 78 {
									return nil
								}
								return walkBoxes(ep[78:], func(ct string, cp []byte) error {
									if ct == "hvcC" && len(cp) >= 22 {
										nalLengthSize = int(cp[21]&0x03) + 1
									}
									return nil
								})
							})
						})
					})
				}
				return nil
			})
		}
		return nil
	})
	if !isVideo {
		return 0, 0
	}
	return trackID, nalLengthSize
}

func walkBoxes(data []byte, fn func(boxType string, payload []byte) error) error {
	pos := 0
	for pos+8 <= len(data) {
		size := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		boxType := string(data[pos+4 : pos+8])
		hdr := 8
		if size == 1 {
			if pos+16 > len(data) {
				return io.ErrUnexpectedEOF
			}
			size64 := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if size64 > uint64(len(data)-pos) {
				return io.ErrUnexpectedEOF
			}
			size = int(size64)
			hdr = 16
		} else if size == 0 {
			size = len(data) - pos
		}
		if size < hdr || pos+size > len(data) {
			return io.ErrUnexpectedEOF
		}
		if err := fn(boxType, data[pos+hdr:pos+size]); err != nil {
			return err
		}
		pos += size
	}
	return nil
}

type sampleSpan struct {
	offset int64
	size   uint32
}

// inspectSegmentVCLTypes reads the first up to (raslScanWindow + 1) video
// samples from an fMP4 segment's first moof+mdat pair and returns each
// sample's VCL NAL unit type (or -1 if none).
func inspectSegmentVCLTypes(segPath string, info hevcTrackInfo) ([]int, error) {
	f, err := os.Open(segPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	fileSize := st.Size()

	var moofOff, moofSize int64
	var pos int64
	var hdr [16]byte
	for pos+8 <= fileSize {
		if _, err := f.ReadAt(hdr[:8], pos); err != nil {
			return nil, err
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		boxHdr := int64(8)
		if boxSize == 1 {
			if pos+16 > fileSize {
				return nil, io.ErrUnexpectedEOF
			}
			if _, err := f.ReadAt(hdr[8:16], pos+8); err != nil {
				return nil, err
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
			boxHdr = 16
		} else if boxSize == 0 {
			boxSize = fileSize - pos
		}
		if boxSize < boxHdr || pos+boxSize > fileSize {
			return nil, io.ErrUnexpectedEOF
		}
		if boxType == "moof" {
			moofOff = pos
			moofSize = boxSize
			break
		}
		pos += boxSize
	}
	if moofSize == 0 {
		return nil, nil
	}

	moofBuf := make([]byte, moofSize)
	if _, err := f.ReadAt(moofBuf, moofOff); err != nil {
		return nil, err
	}
	spans, err := extractVideoSampleSpans(moofBuf[8:], moofOff, info.trackID, raslScanWindow+1)
	if err != nil || len(spans) == 0 {
		return nil, err
	}

	types := make([]int, len(spans))
	for i, sp := range spans {
		t, err := readSampleVCLNALType(f, sp.offset, int64(sp.size), info.nalLengthSize)
		if err != nil {
			return nil, err
		}
		types[i] = t
	}
	return types, nil
}

func extractVideoSampleSpans(moofPayload []byte, moofOff int64, trackID uint32, maxSamples int) ([]sampleSpan, error) {
	var spans []sampleSpan
	err := walkBoxes(moofPayload, func(t string, p []byte) error {
		if t != "traf" || len(spans) > 0 {
			return nil
		}
		var (
			tid               uint32
			baseDataOffset    = moofOff
			defaultSampleSize uint32
			matched           bool
		)
		if err := walkBoxes(p, func(tt string, tp []byte) error {
			if tt != "tfhd" || len(tp) < 8 {
				return nil
			}
			flags := uint32(tp[1])<<16 | uint32(tp[2])<<8 | uint32(tp[3])
			tid = binary.BigEndian.Uint32(tp[4:8])
			if tid != trackID {
				return nil
			}
			matched = true
			off := 8
			if flags&0x000001 != 0 && off+8 <= len(tp) {
				baseDataOffset = int64(binary.BigEndian.Uint64(tp[off : off+8]))
				off += 8
			}
			if flags&0x000002 != 0 {
				off += 4 // sample-description-index
			}
			if flags&0x000008 != 0 {
				off += 4 // default-sample-duration
			}
			if flags&0x000010 != 0 && off+4 <= len(tp) {
				defaultSampleSize = binary.BigEndian.Uint32(tp[off : off+4])
			}
			return nil
		}); err != nil {
			return err
		}
		if !matched {
			return nil
		}
		return walkBoxes(p, func(tt string, tp []byte) error {
			if tt != "trun" || len(tp) < 8 || len(spans) >= maxSamples {
				return nil
			}
			flags := uint32(tp[1])<<16 | uint32(tp[2])<<8 | uint32(tp[3])
			count := int(binary.BigEndian.Uint32(tp[4:8]))
			off := 8
			sampleOff := baseDataOffset
			if flags&0x000001 != 0 {
				if off+4 > len(tp) {
					return io.ErrUnexpectedEOF
				}
				sampleOff = baseDataOffset + int64(int32(binary.BigEndian.Uint32(tp[off:off+4])))
				off += 4
			}
			if flags&0x000004 != 0 {
				off += 4 // first-sample-flags
			}
			want := min(count, maxSamples-len(spans))
			for i := 0; i < want; i++ {
				if flags&0x000100 != 0 {
					off += 4 // sample-duration
				}
				sz := defaultSampleSize
				if flags&0x000200 != 0 {
					if off+4 > len(tp) {
						return io.ErrUnexpectedEOF
					}
					sz = binary.BigEndian.Uint32(tp[off : off+4])
					off += 4
				}
				if flags&0x000400 != 0 {
					off += 4 // sample-flags
				}
				if flags&0x000800 != 0 {
					off += 4 // sample-composition-time-offset
				}
				spans = append(spans, sampleSpan{offset: sampleOff, size: sz})
				sampleOff += int64(sz)
			}
			return nil
		})
	})
	return spans, err
}

// readSampleVCLNALType walks length-prefixed HEVC NAL units in a single video
// sample and returns the first VCL NAL unit type (0..31), or -1 if none.
func readSampleVCLNALType(r io.ReaderAt, sampleOff, sampleSize int64, nalLengthSize int) (int, error) {
	var buf [6]byte
	var pos int64
	for pos+int64(nalLengthSize)+2 <= sampleSize {
		n := nalLengthSize + 2
		if _, err := r.ReadAt(buf[:n], sampleOff+pos); err != nil {
			return -1, err
		}
		var nalLen int64
		for i := 0; i < nalLengthSize; i++ {
			nalLen = (nalLen << 8) | int64(buf[i])
		}
		if nalLen < 2 || pos+int64(nalLengthSize)+nalLen > sampleSize {
			break
		}
		nalType := int((buf[nalLengthSize] >> 1) & 0x3F)
		if nalType <= hevcMaxVCLNALType {
			return nalType, nil
		}
		pos += int64(nalLengthSize) + nalLen
	}
	return -1, nil
}

type playlistSegment struct {
	duration float64
	name     string
}

type parsedPlaylist struct {
	headers  []string
	segments []playlistSegment
}

func parsePlaylist(path string) (parsedPlaylist, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return parsedPlaylist{}, err
	}
	var pl parsedPlaylist
	var pendingDur float64
	var hasDur bool
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if line == "" || line == "#EXT-X-ENDLIST" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			d, err := strconv.ParseFloat(strings.TrimSuffix(line[8:], ","), 64)
			if err != nil {
				return parsedPlaylist{}, processingAt("rasl.playlist_duration")
			}
			pendingDur = d
			hasDur = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			if len(pl.segments) == 0 && !hasDur {
				pl.headers = append(pl.headers, line)
			}
			continue
		}
		if !hasDur {
			return parsedPlaylist{}, processingAt("rasl.playlist_structure")
		}
		pl.segments = append(pl.segments, playlistSegment{duration: pendingDur, name: line})
		hasDur = false
	}
	return pl, nil
}

// mergeRASLSegments inspects an already-muxed HEVC fMP4 HLS directory and
// merges any segment (excluding segment 0) whose leading pictures contain RASL
// NAL units into the preceding segment. When no cuts are skipped, no segment
// or playlist file is modified.
func mergeRASLSegments(dir string) (int, error) {
	plPath := filepath.Join(dir, "playlist.m3u8")
	pl, err := parsePlaylist(plPath)
	if err != nil {
		return 0, err
	}
	if len(pl.segments) <= 1 {
		return 0, nil
	}
	info, err := parseHEVCInit(filepath.Join(dir, "init.mp4"))
	if err != nil {
		return 0, err
	}

	hasRASL := make([]bool, len(pl.segments))
	for i := 1; i < len(pl.segments); i++ {
		types, err := inspectSegmentVCLTypes(filepath.Join(dir, pl.segments[i].name), info)
		if err != nil {
			return 0, err
		}
		hasRASL[i] = hasRASLLeadingPictures(types)
	}

	groups, skips := planRASLGroups(hasRASL)
	if skips == 0 {
		return 0, nil
	}

	// Stage merged/renumbered segments into temporary names, then swap cleanly.
	tmpNames := make([]string, len(groups))
	newDurs := make([]float64, len(groups))
	for gi, grp := range groups {
		tmpName := fmt.Sprintf(".rasl_seg%05d.m4s", gi)
		tmpPath := filepath.Join(dir, tmpName)
		tmpNames[gi] = tmpName
		var sumDur float64
		for _, idx := range grp {
			sumDur += pl.segments[idx].duration
		}
		newDurs[gi] = sumDur
		if len(grp) == 1 {
			if err := os.Rename(filepath.Join(dir, pl.segments[grp[0]].name), tmpPath); err != nil {
				return 0, err
			}
			continue
		}
		srcPaths := make([]string, len(grp))
		for k, idx := range grp {
			srcPaths[k] = filepath.Join(dir, pl.segments[idx].name)
		}
		if err := concatFMP4Segments(tmpPath, srcPaths); err != nil {
			return 0, err
		}
		for _, p := range srcPaths {
			if err := os.Remove(p); err != nil {
				return 0, err
			}
		}
	}

	for gi, tmpName := range tmpNames {
		finalName := fmt.Sprintf("seg%05d.m4s", gi)
		if err := os.Rename(filepath.Join(dir, tmpName), filepath.Join(dir, finalName)); err != nil {
			return 0, err
		}
	}

	var maxDur float64
	for _, d := range newDurs {
		if d > maxDur {
			maxDur = d
		}
	}
	targetDur := int(math.Ceil(maxDur))

	var out bytes.Buffer
	for _, h := range pl.headers {
		if strings.HasPrefix(h, "#EXT-X-TARGETDURATION:") {
			if cur, err := strconv.Atoi(strings.TrimPrefix(h, "#EXT-X-TARGETDURATION:")); err == nil && cur > targetDur {
				targetDur = cur
			}
			fmt.Fprintf(&out, "#EXT-X-TARGETDURATION:%d\n", targetDur)
		} else {
			out.WriteString(h)
			out.WriteByte('\n')
		}
	}
	for gi, d := range newDurs {
		fmt.Fprintf(&out, "#EXTINF:%.6f,\nseg%05d.m4s\n", d, gi)
	}
	out.WriteString("#EXT-X-ENDLIST\n")

	if err := os.WriteFile(plPath, out.Bytes(), 0600); err != nil {
		return 0, err
	}
	return skips, nil
}

// concatFMP4Segments concatenates multiple fMP4 segments into dstPath, keeping
// the first segment's styp box and all moof+mdat pairs in order while dropping
// stale sidx boxes and redundant styp boxes from appended segments.
func concatFMP4Segments(dstPath string, srcPaths []string) error {
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			dst.Close()
			os.Remove(dstPath)
		}
	}()

	var hdr [16]byte
	for idx, srcPath := range srcPaths {
		src, openErr := os.Open(srcPath)
		if openErr != nil {
			err = openErr
			return err
		}
		st, statErr := src.Stat()
		if statErr != nil {
			src.Close()
			err = statErr
			return err
		}
		fileSize := st.Size()
		var pos int64
		for pos+8 <= fileSize {
			if _, readErr := src.ReadAt(hdr[:8], pos); readErr != nil {
				src.Close()
				err = readErr
				return err
			}
			boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
			boxType := string(hdr[4:8])
			boxHdr := int64(8)
			if boxSize == 1 {
				if pos+16 > fileSize {
					src.Close()
					err = io.ErrUnexpectedEOF
					return err
				}
				if _, readErr := src.ReadAt(hdr[8:16], pos+8); readErr != nil {
					src.Close()
					err = readErr
					return err
				}
				boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
				boxHdr = 16
			} else if boxSize == 0 {
				boxSize = fileSize - pos
			}
			if boxSize < boxHdr || pos+boxSize > fileSize {
				src.Close()
				err = io.ErrUnexpectedEOF
				return err
			}
			skip := boxType == "sidx" || (idx > 0 && boxType == "styp")
			if !skip {
				if _, copyErr := io.Copy(dst, io.NewSectionReader(src, pos, boxSize)); copyErr != nil {
					src.Close()
					err = copyErr
					return err
				}
			}
			pos += boxSize
		}
		src.Close()
	}
	err = dst.Close()
	return err
}
