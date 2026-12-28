package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"testing"
)

// A three-volume stored file with RAR5 block checksums and a final CRC.
func rarFive(index int) []byte {
	data := []byte("firstmiddlelast")
	slice := data[index*5 : (index+1)*5]
	raw := []byte("Rar!\x1a\x07\x01\x00")
	header := func(b []byte) {
		block := append(binary.AppendUvarint(nil, uint64(len(b))), b...)
		raw = binary.LittleEndian.AppendUint32(raw, crc32.ChecksumIEEE(block))
		raw = append(raw, block...)
	}
	if index == 0 {
		header([]byte{1, 0, 1})
	} else {
		header([]byte{1, 0, 3, byte(index)})
	}
	flags := []byte{18, 26, 10}[index]
	h := []byte{2, flags, 5, 4, 15, 0}
	sum := crc32.ChecksumIEEE(slice)
	if index == 2 {
		sum = crc32.ChecksumIEEE(data)
	}
	h = binary.LittleEndian.AppendUint32(h, sum)
	h = append(h, 0, 0, 5)
	header(append(h, "a.mkv"...))
	raw = append(raw, slice...)
	header([]byte{5, 0, []byte{1, 1, 0}[index]})
	return raw
}
func TestRAR5Order(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {1, 2, 0}, {0, 2, 1}, {0, 0, 2}, {0, 1, 3}} {
		dir := t.TempDir()
		base := dir + "/source"
		for i, id := range order {
			data := rarFive(id % 3)
			if id == 3 {
				data[8] ^= 1
			}
			if err := os.WriteFile(volumeName(base, i+1, false), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		path, err := orderedRAR(base, 3, false)
		if order[1] == 0 || order[2] == 3 {
			if err == nil {
				t.Fatal("accepted invalid headers", order)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		dst, err := extract(path, dir+"/feature", 3)
		if err != nil {
			t.Fatal(order, err)
		}
		data, err := os.ReadFile(dst)
		if err != nil || string(data) != "firstmiddlelast" {
			t.Fatal(order, err)
		}
		for i, id := range order {
			before, err := os.ReadFile(volumeName(base, i+1, false))
			if err != nil || !bytes.Equal(before, rarFive(id)) {
				t.Fatal("checkpoint changed")
			}
		}
	}
}
