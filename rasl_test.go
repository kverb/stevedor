package main

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
)

func TestHasRASLLeadingPictures(t *testing.T) {
	const (
		trailR = 1
		radlN  = 6
		radlR  = 7
		raslN  = 8
		raslR  = 9
		idrW   = 19
		idrN   = 20
		cra    = 21
	)

	cases := []struct {
		name string
		nals []int
		want bool
	}{
		{
			name: "CRA followed by TRAIL cuts",
			nals: []int{cra, trailR, trailR, trailR},
			want: false,
		},
		{
			name: "CRA followed by RASL_R does not cut",
			nals: []int{cra, raslR, raslR, raslR, raslR, trailR},
			want: true,
		},
		{
			name: "CRA followed by RASL_N does not cut",
			nals: []int{cra, raslN, trailR},
			want: true,
		},
		{
			name: "CRA followed by RADL only cuts",
			nals: []int{cra, radlR, radlN, trailR},
			want: false,
		},
		{
			name: "CRA followed by RADL then RASL does not cut",
			nals: []int{cra, radlR, raslR, trailR},
			want: true,
		},
		{
			name: "IDR_W_RADL followed by RADL cuts",
			nals: []int{idrW, radlR, radlR, trailR},
			want: false,
		},
		{
			name: "IDR_N_LP followed by TRAIL cuts",
			nals: []int{idrN, trailR, trailR},
			want: false,
		},
		{
			name: "RASL beyond 16-sample scan window treated as cuttable",
			nals: append(append([]int{cra}, repeatInt(radlR, 16)...), raslR),
			want: false,
		},
		{
			name: "RASL at 16th sample after keyframe is detected",
			nals: append(append([]int{cra}, repeatInt(radlR, 15)...), raslR),
			want: true,
		},
		{
			name: "RASL after non-leading TRAIL is ignored",
			nals: []int{cra, trailR, raslR},
			want: false,
		},
		{
			name: "non-VCL samples skipped while scanning leading pictures",
			nals: []int{cra, -1, raslR, trailR},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasRASLLeadingPictures(tc.nals); got != tc.want {
				t.Fatalf("hasRASLLeadingPictures(%v) = %v, want %v", tc.nals, got, tc.want)
			}
		})
	}
}

func TestPlanRASLGroups(t *testing.T) {
	// First segment (index 0) is exempt even when hasRASL[0] is true.
	groups, skips := planRASLGroups([]bool{true, false, true, true, false, true})
	want := [][]int{{0}, {1, 2, 3}, {4, 5}}
	if skips != 3 {
		t.Fatalf("skips = %d, want 3", skips)
	}
	if !reflect.DeepEqual(groups, want) {
		t.Fatalf("groups = %v, want %v", groups, want)
	}

	// Clean sequence produces zero skips.
	groups, skips = planRASLGroups([]bool{false, false, false})
	if skips != 0 || !reflect.DeepEqual(groups, [][]int{{0}, {1}, {2}}) {
		t.Fatalf("clean sequence got groups=%v skips=%d", groups, skips)
	}
}

func TestReadSampleVCLNALType(t *testing.T) {
	// Construct a length-prefixed HVCC sample: AUD (35), SEI (39), then RASL_R (9).
	var buf bytes.Buffer
	appendNAL := func(nalType byte, payloadLen int) {
		nal := make([]byte, 2+payloadLen)
		nal[0] = nalType << 1
		nal[1] = 0x01
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(nal)))
		buf.Write(nal)
	}
	appendNAL(35, 1) // AUD (non-VCL)
	appendNAL(39, 4) // PREFIX_SEI (non-VCL)
	appendNAL(9, 10) // RASL_R (VCL)

	r := bytes.NewReader(buf.Bytes())
	got, err := readSampleVCLNALType(r, 0, int64(buf.Len()), 4)
	if err != nil {
		t.Fatalf("readSampleVCLNALType error: %v", err)
	}
	if got != 9 {
		t.Fatalf("got NAL type %d, want 9", got)
	}
}

func repeatInt(v, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = v
	}
	return out
}
