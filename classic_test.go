package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestClassicVolumes(t *testing.T) {
	parseNames := func(names ...string) (manifest, error) {
		var xml strings.Builder
		xml.WriteString("<nzb>")
		for i, name := range names {
			fmt.Fprintf(&xml, `<file subject="[1/24] - &quot;%s&quot; yEnc (1/1)"><segments><segment number="1" bytes="100">id%d@fixture</segment></segments></file>`, name, i)
		}
		xml.WriteString("</nzb>")
		return parse(xml.String())
	}
	names := []string{"episode.nfo", "episode.sfv", "episode.par2", "episode.vol00-01.par2", "episode.vol01-03.par2", "episode.vol03-07.par2", "episode.vol07-10.par2"}
	for i := 15; i >= 0; i-- {
		names = append(names, fmt.Sprintf("episode.r%02d", i))
	}
	names = append(names, "EPISODE.RAR")
	m, e := parseNames(names...)
	if e != nil || len(m.volumes) != 17 || len(m.pars) != 5 || len(m.ignored) != 2 || m.contentBytes != 1700 {
		t.Fatalf("volumes=%d parity=%d ignored=%d bytes=%d err=%v", len(m.volumes), len(m.pars), len(m.ignored), m.contentBytes, e)
	}
	for i, v := range m.volumes {
		if v[0].ID != fmt.Sprintf("id%d@fixture", 23-i) {
			t.Fatal(i, v)
		}
	}
	for _, bad := range [][]string{{"a.r00"}, {"a.rar", "a.r01"}, {"a.rar", "a.r00", "a.R00"}, {"a.rar", "b.r00"}, {"a.rar", "a.r00", "b.rar", "b.r00"}, {"a.rar", "a.r00", "b.mkv"}, {"a.part01.rar", "a.r00"}} {
		if _, e := parseNames(bad...); e == nil {
			t.Fatal(bad)
		}
	}
}
