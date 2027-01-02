package main

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	"github.com/joamag/parchive-go/par2"
)

func TestRawSplitParse(t *testing.T) {
	names := []string{"Film.mkv.nfo", "Film.mkv.nzb", "Film.mkv.par2"}
	for i := 28; i > 0; i-- {
		names = append(names, fmt.Sprintf("Film.mkv.%03d", i))
	}
	m, err := parse(recentNZB(names...))
	if err != nil || m.rawStem != "Film.mkv" || len(m.volumes) != 28 || len(m.ignored) != 2 || m.volumes[0][0].ID != "30@fixture" {
		t.Fatal(m.rawStem, err)
	}
	for _, bad := range [][]string{
		{"a.mkv.001"}, {"a.mkv.001", "a.mkv.003"}, {"a.mkv.001", "a.mkv.001"},
		{"a.mkv.000", "a.mkv.002"}, {"a.mkv.001", "b.mkv.002"},
		{"a.mkv.002", "a.mkv.001", "b.mp4"}, {"a.mkv.001", "a.mkv.002", "b.7z.001"},
	} {
		if _, err := parse(recentNZB(bad...)); err == nil {
			t.Fatal("unsafe raw split", bad)
		}
	}
}

func TestRawSplitToPublication(t *testing.T) {
	for _, mode := range []string{"plain", "joined", "pieces", "missing", "wrongName"} {
		t.Run(mode, func(t *testing.T) {
			fixture(t)
			t.Setenv("S3_ENDPOINT", "")
			makeMedia(t, "libx264", "aac", "subrip", false, false, false)
			whole, err := os.ReadFile("sample.mkv")
			if err != nil {
				t.Fatal(err)
			}
			if err = os.MkdirAll("scratch/1", 0700); err != nil {
				t.Fatal(err)
			}
			paths := []string{"film.mkv.001", "film.mkv.002", "film.mkv.003"}
			width := (len(whole) + 2) / 3
			c := assign()
			c.NZB = "<nzb>"
			for i := len(paths) - 1; i >= 0; i-- {
				name := paths[i]
				b := whole[i*width : min(len(whole), (i+1)*width)]
				if err = os.WriteFile(name, b, 0600); err != nil {
					t.Fatal(err)
				}
				damaged := bytes.Clone(b)
				if i == 1 && (mode == "joined" || mode == "pieces") {
					damaged[0] ^= 1
				}
				if i == 2 && mode == "missing" {
					c.NZB += `<file subject="film.mkv.003"><segments><segment number="1" bytes="100">article-1@fixture</segment></segments></file>`
					articleServer(t, func(int) []byte { return nil })
					continue
				}
				c.NZB += seedPostedFile(t, i+1, name, damaged)
			}
			if mode != "plain" {
				if mode != "pieces" {
					name := "film.mkv"
					if mode == "wrongName" {
						name = "other.mkv"
					}
					paths = []string{name}
					if err = os.WriteFile(name, whole, 0600); err != nil {
						t.Fatal(err)
					}
				}
				set, err := par2.Create(paths, 4096, 0, 8, "test")
				if err != nil {
					t.Fatal(err)
				}
				var volume bytes.Buffer
				if err = set.WriteVolume(&volume, []uint32{0, 1, 2, 3, 4, 5, 6, 7}); err != nil {
					t.Fatal(err)
				}
				c.NZB += seedPostedFile(t, 1024, "film.mkv.vol0+8.par2", volume.Bytes())
			}
			c.NZB += "</nzb>"
			accept(t, c)
			err = next()
			if mode == "wrongName" {
				if err == nil {
					t.Fatal("accepted unrelated parity")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile("scratch/1/source")
			if err != nil || !bytes.Equal(data, whole) {
				t.Fatal("assembly mismatch", err)
			}
			var published int
			if err = db.QueryRow("select count(*) from library where job=1").Scan(&published); err != nil || published != 1 {
				t.Fatal(published, err)
			}
		})
	}
}

func TestRawSplitGeometry(t *testing.T) {
	for _, sizes := range [][]int{{16, 15, 8}, {16, 16, 17}, {16, 16, 0}, {16, 16, 8}} {
		base := t.TempDir() + "/source"
		for i, n := range sizes {
			data := make([]byte, n)
			copy(data, splitMedia)
			if err := os.WriteFile(rawPath(base, i+1), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := joinMKV(base, len(sizes), 0); err == nil {
			t.Fatal("accepted unsafe split", sizes)
		}
		if _, err := os.Stat(base); !os.IsNotExist(err) {
			t.Fatal("published partial file")
		}
	}
}
