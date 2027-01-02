package main

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/joamag/parchive-go/par2"
)

// par2.Parse copies whole volumes and all recovery bodies. Instead, walk
// checksum-verified packet boundaries in a read-only mapping. Keep only this
// set's metadata and views of its distinct recovery slices for RepairWith.
type paritySet struct {
	rawStem     string
	joined      bool
	source      string
	extras      []mediaFile
	seven       string
	legacyStem  string
	set         *par2.Set
	detail      parityFailure
	mappings    [][]byte
	volumes     int
	sawMetadata bool
	useScan     bool
	holes       []*downloadFailure
	fetchExtra  func(k int, path string)
}

// Some posts protect the video or RAR volumes along with their NFO, SRR, SFV,
// sample or subs together. Allow only sidecars actually listed in this NZB.
// Never use posted paths.
func (p *paritySet) maxFiles() int {
	if p.volumes == 0 && p.source != "" {
		return 1 + min(len(p.extras), 32)
	}
	return max(1, p.volumes) + min(len(p.extras), 32)
}

func (p *paritySet) matchExtra(posted string, size uint64) string {
	if size > 512<<20 {
		return ""
	}
	base := posted
	if i := strings.LastIndexAny(base, "/\\"); i >= 0 {
		base = base[i+1:]
	}
	for k, f := range p.extras {
		if strings.EqualFold(posted, f.Name) || strings.EqualFold(base, f.Name) {
			if metadataFile(base) || size <= 512<<20 {
				return fmt.Sprintf("ignored-%d", k)
			}
		}
	}
	return ""
}

func (p *paritySet) close() {
	for _, b := range p.mappings {
		syscall.Munmap(b)
	}
}

func (p *paritySet) reject(limit string) error {
	p.detail.Limit = limit
	return &p.detail
}

func (p *paritySet) load(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return e
	}
	if st.Size() < 64 {
		return insufficient
	}
	data, e := syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ, syscall.MAP_PRIVATE)
	if e != nil {
		return e
	}
	// Keep mappings only while the solver has packet views into them.
	before := p.detail.Packets
	defer func() {
		if p.set != nil && p.detail.Packets > before {
			p.mappings = append(p.mappings, data)
		} else {
			syscall.Munmap(data)
		}
	}()
	var main []byte
	type packets struct{ desc, ifsc []byte }
	var files map[[16]byte]*packets
	var setID [16]byte
	isNew := p.set == nil
	if !isNew {
		setID = p.set.SetID
	}
	failNew := func(limit string) error {
		if isNew {
			p.set = nil
			p.detail.Packets = 0
			p.detail.Slices = 0
			p.detail.FileSize = 0
		}
		return p.reject(limit)
	}
	// Packets may precede Main. Index the critical packet views first, then
	// match them by set and file ID, ignoring unrelated recovery sets.
	if isNew {
		for pkt := range parityPackets(data) {
			if pkt.Type == par2.TypeMain && len(pkt.Body) >= 12 {
				main = pkt.Body
				setID = pkt.SetID
				break
			}
		}
		if main == nil {
			return insufficient
		}
		p.detail.SliceSize = binary.LittleEndian.Uint64(main)
		p.detail.Files = int(binary.LittleEndian.Uint32(main[8:]))
		if p.detail.Files < 1 || p.detail.Files > p.maxFiles() || len(main) < 12+16*p.detail.Files {
			return p.reject("file_count")
		}
		files = make(map[[16]byte]*packets)
		for i := range p.detail.Files {
			id := [16]byte(main[12+i*16:])
			if files[id] != nil {
				return p.reject("file_count")
			}
			files[id] = &packets{}
		}
		p.set = &par2.Set{SetID: setID, SliceSize: p.detail.SliceSize, Recovery: map[uint32][]byte{}}
	}
	for pkt := range parityPackets(data) {
		if pkt.SetID != setID {
			continue
		}
		b := pkt.Body
		switch pkt.Type {
		case par2.TypeFileDesc, par2.TypeIFSC:
			if len(b) < 16 || files[[16]byte(b)] == nil {
				continue
			}
			if pkt.Type == par2.TypeFileDesc {
				files[[16]byte(b)].desc = b
			} else {
				files[[16]byte(b)].ifsc = b
			}
		case par2.TypeRecovery:
			if len(b) < 4 {
				return p.reject("recovery_packet")
			}
			exp := binary.LittleEndian.Uint32(b)
			if exp >= 65535 || uint64(len(b)-4) != p.set.SliceSize {
				return p.reject("recovery_packet")
			}
			if _, ok := p.set.Recovery[exp]; !ok {
				p.set.Recovery[exp] = b[4:]
				p.detail.Packets = len(p.set.Recovery)
				if p.detail.Packets > maxRecoveryPackets {
					return p.reject("recovery_packets")
				}
			}
		}
	}
	if main == nil {
		return nil
	}
	// The solver indexes slices in Main order, independent of NZB
	// order and the order in which metadata packets arrived.
	names := map[string]bool{}
	for i := range p.detail.Files {
		f := files[[16]byte(main[12+i*16:])]
		desc, ifsc := f.desc, f.ifsc
		if len(desc) < 56 || len(ifsc) < 16 {
			p.set = nil
			p.detail.Packets = 0
			p.detail.Slices = 0
			p.detail.FileSize = 0
			return insufficient
		}
		name := "source"
		posted := string(bytes.TrimRight(desc[56:], "\x00"))
		if p.volumes == 0 && p.detail.Files > 1 {
			if !strings.EqualFold(posted, p.source) {
				name = p.matchExtra(posted, binary.LittleEndian.Uint64(desc[48:]))
			}
			if name == "" || names[name] {
				return failNew("file_name")
			}
		}
		if p.rawStem != "" {
			if p.detail.Files == 1 && strings.EqualFold(posted, p.rawStem) {
				p.joined = true
			} else {
				stem, n := rawVolume(posted)
				if strings.EqualFold(stem, p.rawStem) && n >= 1 && n <= p.volumes {
					name = rawPath("source", n)
				} else {
					name = p.matchExtra(posted, binary.LittleEndian.Uint64(desc[48:]))
				}
				if name == "" || names[name] {
					return failNew("file_name")
				}
			}
		} else if p.volumes > 0 {
			var n int
			matched := true
			if p.seven != "" {
				stem, index := sevenVolume(posted)
				if !strings.EqualFold(stem, p.seven) {
					matched = false
				}
				n = index
			} else if p.legacyStem != "" {
				stem, index := classicVolume(posted)
				if !strings.EqualFold(stem, p.legacyStem) {
					matched = false
				}
				n = index
			} else {
				match := volumePattern.FindSubmatch(desc[56:])
				if match == nil {
					matched = false
				} else {
					n = int(number(string(match[1])))
				}
			}
			if matched && n >= 1 && n <= p.volumes {
				name = archivePath("source", n, p.legacyStem != "", p.seven != "")
			} else {
				name = p.matchExtra(posted, binary.LittleEndian.Uint64(desc[48:]))
			}
			if name == "" || names[name] {
				return failNew("file_name")
			}
		}
		names[name] = true
		p.detail.Slices += (len(ifsc) - 16) / 20
		size := binary.LittleEndian.Uint64(desc[48:])
		p.detail.FileSize += size
		if (len(ifsc)-16)%20 != 0 || p.detail.Slices > maxSourceSlices {
			return failNew("slice_count")
		}
		d := &par2.FileDesc{ID: [16]byte(desc), MD5: [16]byte(desc[16:]), MD516k: [16]byte(desc[32:]), Size: size, Name: name}
		for b := ifsc[16:]; len(b) > 0; b = b[20:] {
			d.Slices = append(d.Slices, par2.SliceHash{MD5: [16]byte(b), CRC32: binary.LittleEndian.Uint32(b[16:])})
		}
		p.set.Files = append(p.set.Files, d)
	}
	if p.volumes == 0 && !names["source"] {
		return failNew("file_name")
	}
	for _, h := range p.holes {
		if !p.joined && !names[h.detail.File] {
			return h
		}
	}
	return nil
}

// Same framing and checksum as par2.ReadPackets, without copying bodies.
func parityPackets(data []byte) func(func(par2.Packet) bool) {
	return func(yield func(par2.Packet) bool) {
		for len(data) >= 64 {
			i := bytes.Index(data, []byte("PAR2\x00PKT"))
			if i < 0 || len(data)-i < 64 {
				return
			}
			data = data[i:]
			n := binary.LittleEndian.Uint64(data[8:])
			if n < 64 || n%4 != 0 || n > uint64(len(data)) || md5.Sum(data[32:n]) != [16]byte(data[16:]) {
				data = data[8:]
				continue
			}
			if !yield(par2.Packet{SetID: [16]byte(data[32:]), Type: [16]byte(data[48:]), Body: data[64:n:n]}) {
				return
			}
			data = data[n:]
		}
	}
}
