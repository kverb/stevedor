package main

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"os"
	"syscall"

	"github.com/joamag/parchive-go/par2"
)

// par2.Parse copies whole volumes and all recovery bodies. Instead, walk
// checksum-verified packet boundaries in a read-only mapping. Keep only this
// set's metadata and views of its distinct recovery slices for RepairWith.
type paritySet struct {
	set      *par2.Set
	detail   parityFailure
	mappings [][]byte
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
	var main, desc, ifsc []byte
	var setID [16]byte
	if p.set != nil {
		setID = p.set.SetID
	}
	// Packets may precede Main. Index the critical packet views first, then
	// match them by set and file ID, ignoring unrelated recovery sets.
	if p.set == nil {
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
		if p.detail.Files != 1 || len(main) < 28 {
			return p.reject("file_count")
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
			if main == nil || len(b) < 16 || !bytes.Equal(main[12:28], b[:16]) {
				continue
			}
			if pkt.Type == par2.TypeFileDesc {
				desc = b
			} else {
				ifsc = b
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
	if len(desc) < 56 || len(ifsc) < 16 {
		p.set = nil
		p.detail.Packets = 0
		return insufficient
	}
	p.detail.Slices = (len(ifsc) - 16) / 20
	p.detail.FileSize = binary.LittleEndian.Uint64(desc[48:])
	if (len(ifsc)-16)%20 != 0 || p.detail.Slices > maxSourceSlices {
		return p.reject("slice_count")
	}
	d := &par2.FileDesc{ID: [16]byte(desc), MD5: [16]byte(desc[16:]), MD516k: [16]byte(desc[32:]), Size: p.detail.FileSize, Name: "source"}
	for b := ifsc[16:]; len(b) > 0; b = b[20:] {
		d.Slices = append(d.Slices, par2.SliceHash{MD5: [16]byte(b), CRC32: binary.LittleEndian.Uint32(b[16:])})
	}
	p.set.Files = []*par2.FileDesc{d}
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
