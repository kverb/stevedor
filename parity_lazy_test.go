package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/joamag/parchive-go/par2"
)

// Real PAR2 files, but record requests at the download boundary instead of
// sourcing 80+ MiB of deliberately unused parity from an NNTP server.
func TestLazyParity(t *testing.T) {
	fixture(t)
	const slice = 2 << 20
	good := bytes.Repeat([]byte("post"), 3*slice/4)
	if e := os.WriteFile("source", good, 0600); e != nil {
		t.Fatal(e)
	}
	set, e := par2.Create([]string{"source"}, slice, 0, 43, "lazy")
	if e != nil {
		t.Fatal(e)
	}
	sizes := map[string]int64{}
	write := func(name string, exps ...uint32) {
		t.Helper()
		f, e := os.Create(name)
		if e != nil {
			t.Fatal(e)
		}
		if len(exps) == 0 {
			e = set.WriteIndex(f)
		} else {
			e = set.WriteVolume(f, exps)
		}
		if e != nil {
			t.Fatal(e)
		}
		st, e := f.Stat()
		if e != nil {
			t.Fatal(e)
		}
		sizes[name] = st.Size()
		if e = f.Close(); e != nil {
			t.Fatal(e)
		}
	}
	const index = "sample.par2"
	const first = "sample.vol00+1.par2"
	const second = "sample.vol01+1.par2"
	const third = "sample.vol02+1.par2"
	write(index)
	write(first, 0)
	write(second, 1)
	write(third, 2)
	var large []string
	var total int64
	for i := uint32(3); i < 43; i += 2 {
		name := fmt.Sprintf("sample.vol%02d+2.par2", i)
		write(name, i, i+1)
		total += sizes[name]
		large = append(large, name)
	}
	if total <= 80<<20 {
		t.Fatal("fixture must exceed the previous cap")
	}
	// Larger volumes occur first in the NZB. Each single-packet volume is
	// self-describing, so its own recovery packet is immediately usable.
	vols := append(large, first, second, third)
	for _, tc := range []struct {
		name        string
		damage      int
		files, want []string
		limit       string
	}{
		{"intact-vol-only", 0, vols, []string{first}, ""},
		{"intact-index", 0, append(slices.Clone(vols), index), []string{index}, ""},
		{"damaged-vol-only", 2, vols, []string{first, second}, ""},
		{"damaged-index", 2, append(slices.Clone(vols), index), []string{index, first, second}, ""},
		{"insufficient", 2, []string{index, first}, []string{index, first}, "recovery_packets_insufficient"},
		{"over-budget", 3, append(slices.Clone(vols), index), []string{index, first, second, third}, "fetched_for_repair"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(good)
			for n := 0; n < tc.damage; n++ {
				data[n*slice] ^= 1
			}
			if e := os.WriteFile("source", data, 0600); e != nil {
				t.Fatal(e)
			}
			var xml strings.Builder
			xml.WriteString(strings.TrimSuffix(nzb, "</nzb>"))
			for _, name := range tc.files {
				fmt.Fprintf(&xml, `<file subject="%s"><segments>`, name)
				for i, left := 1, sizes[name]; left > 0; i, left = i+1, left-(2<<20) {
					fmt.Fprintf(&xml, `<segment number="%d" bytes="%d">%s@%d</segment>`, i, min(left, 2<<20), name, i)
				}
				xml.WriteString("</segments></file>")
			}
			m, e := parse(xml.String() + "</nzb>")
			if e != nil {
				t.Fatal(e)
			}
			var asked []string
			e = verifyAndRecover(".", m, func(i int, left *int64) (string, int64, error) {
				name, _, _ := strings.Cut(m.pars[i][0].ID, "@")
				asked = append(asked, name)
				if left != nil && sizes[name] > *left {
					return "", 0, (job{parityRemaining: left}).save(nil, 1, part{total: sizes[name]})
				}
				return name, sizes[name], nil
			})
			if !slices.Equal(asked, tc.want) {
				t.Fatalf("asked %v, want %v, error %v", asked, tc.want, e)
			}
			if tc.limit == "" {
				if e != nil {
					t.Fatal(e)
				}
				got, e := os.ReadFile("source")
				if e != nil || !bytes.Equal(good, got) {
					t.Fatal("source mismatch", e)
				}
				return
			}
			d, ok := e.(*parityFailure)
			if !ok || d.Limit != tc.limit || d.Damaged != int64(tc.damage*slice) || d.Metadata != sizes[index] || d.Budget != int64(len(good)) {
				t.Fatalf("detail %+v", d)
			}
			if tc.limit == "fetched_for_repair" {
				accept(t, assign())
				if err := (job{id: 1, acq: "a"}).fail("failed", e); err != nil {
					t.Fatal(err)
				}
				var raw, reason string
				if err := db.QueryRow("SELECT jobs.reason,events.reason FROM jobs JOIN events ON jobs.id=events.job WHERE kind='par2_detail'").Scan(&reason, &raw); err != nil {
					t.Fatal(err)
				}
				var fields map[string]any
				if reason != "par2_unsupported" || json.Unmarshal([]byte(raw), &fields) != nil || fields["fetched_for_repair"] != float64(sizes[first]+sizes[second]) || fields["budget"] != float64(len(good)) || fields["requested_bytes"] != float64(sizes[third]) {
					t.Fatal(reason, raw)
				}
			}
		})
	}
}
