package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/joamag/parchive-go/par2"
)

func TestArticleHoles(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bad         []int
		crc, parity bool
		want        string
	}{
		{"missing", []int{2, 8}, false, true, ""},
		{"corrupt", []int{2}, true, true, ""},
		{"no-parity", []int{2, 8}, false, false, "download_missing_articles"},
		{"no-parity-corrupt", []int{2}, true, false, "download_corrupt_articles"},
		{"insufficient", []int{2, 5, 8}, false, true, "download_missing_articles"},
		{"wrong-digest", []int{2}, true, true, "download_corrupt_articles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture(t)
			const chunk = 1024
			media := markedSource(60)
			data := archive("movie.mkv", media, 0)
			if e := os.MkdirAll("scratch/1", 0700); e != nil {
				t.Fatal(e)
			}
			c := assign()
			var xml strings.Builder
			xml.WriteString(`<nzb><file subject="movie.rar"><segments>`)
			for i := 1; i <= 8; i++ {
				fmt.Fprintf(&xml, `<segment number="%d" bytes="1024">article-%d@fixture</segment>`, i, i)
			}
			xml.WriteString("</segments></file>")
			if tc.parity {
				if e := os.WriteFile("movie.rar", data, 0600); e != nil {
					t.Fatal(e)
				}
				s, e := par2.Create([]string{"movie.rar"}, chunk, 0, 2, "fixture")
				if e != nil {
					t.Fatal(e)
				}
				if tc.name == "wrong-digest" {
					s.Files[0].MD5[0] ^= 1
				}
				var index, vol bytes.Buffer
				if e = s.WriteIndex(&index); e != nil {
					t.Fatal(e)
				}
				if e = s.WriteVolume(&vol, []uint32{0, 1}); e != nil {
					t.Fatal(e)
				}
				xml.WriteString(seedPostedFile(t, 1024, "movie.par2", index.Bytes()))
				xml.WriteString(seedPostedFile(t, 1025, "movie.vol0+2.par2", vol.Bytes()))
			}
			c.NZB = xml.String() + "</nzb>"
			accept(t, c)
			articleServer(t, func(n int) []byte {
				body := post(data, n, (n-1)*chunk, min(n*chunk, len(data)))
				for _, bad := range tc.bad {
					if bad == n {
						if !tc.crc {
							return nil
						}
						i := bytes.Index(body, []byte("pcrc32=")) + 7
						if body[i] == '0' {
							body[i] = '1'
						} else {
							body[i] = '0'
						}
					}
				}
				return body
			})
			m, e := parse(c.NZB)
			if e != nil {
				t.Fatal(e)
			}
			j := job{id: 1, dir: "scratch/1"}
			src, e := j.acquire(m)
			if tc.want != "" {
				if e == nil || e.Error() != tc.want {
					t.Fatalf("got %v, want %s", e, tc.want)
				}
				if !tc.parity || tc.name == "insufficient" {
					want := bytes.Clone(data)
					for _, n := range tc.bad {
						clear(want[(n-1)*chunk : min(n*chunk, len(data))])
					}
					got, err := os.ReadFile("scratch/1/source")
					if err != nil || !bytes.Equal(got, want) {
						t.Fatal("incorrect hole or length", err)
					}
				}
				if e = j.fail("failed", e); e != nil {
					t.Fatal(e)
				}
			} else {
				if e != nil {
					t.Fatal(e)
				}
				if _, e = extract(src, "out", 1); e != nil {
					t.Fatal(e)
				}
				got, e := os.ReadFile("out")
				if e != nil || !bytes.Equal(got, media) {
					t.Fatal("extracted media mismatch", e)
				}
			}
			var details, handed, repaired, volume int
			var raw string
			if e = db.QueryRow(`SELECT count(*),max(reason) FROM events WHERE kind='download_detail' AND json_extract(reason,'$.file')='source'`).Scan(&details, &raw); e != nil {
				t.Fatal(e)
			}
			var d downloadDetail
			if json.Unmarshal([]byte(raw), &d) != nil || details != 1 || d.Missing != len(tc.bad) || d.Fetched != 8-len(tc.bad) || (d.Corrupt > 0) != tc.crc {
				t.Fatal(details, raw)
			}
			if e = db.QueryRow(`SELECT count(*) FILTER(WHERE kind='download_incomplete'),count(*) FILTER(WHERE kind='par2_repaired'),count(*) FILTER(WHERE kind='download_detail' AND reason LIKE '%"1.par2"%') FROM events`).Scan(&handed, &repaired, &volume); e != nil {
				t.Fatal(e)
			}
			if (handed == 1) != tc.parity || (volume == 1) != tc.parity || (repaired == 1) != (tc.want == "") {
				t.Fatal(handed, volume, repaired)
			}
			if tc.name == "missing" {
				// A restart must discard the old repair in uncheckpointed ranges.
				if _, e = j.acquire(m); e != nil {
					t.Fatal(e)
				}
				var resumed, requests int
				if e = db.QueryRow(`SELECT max(json_extract(reason,'$.segments_resumed')) FILTER (WHERE json_extract(reason,'$.file')='source'),
                    count(*) FILTER(WHERE json_extract(reason,'$.file')='1.par2')
                    FROM events WHERE kind='download_detail'`).Scan(&resumed, &requests); e != nil || resumed != 6 || requests != 2 {
					t.Fatal(e, resumed, requests)
				}
			}
		})
	}
}

func TestSplitRARHole(t *testing.T) {
	t.Run("part", func(t *testing.T) { splitRARHole(t, []string{"movie.part01.rar", "movie.part02.rar"}, false) })
	t.Run("classic", func(t *testing.T) { splitRARHole(t, []string{"movie.rar", "movie.r00"}, true) })
}

func splitRARHole(t *testing.T, paths []string, classic bool) {
	fixture(t)
	if e := os.MkdirAll("scratch/1", 0700); e != nil {
		t.Fatal(e)
	}

	data := [][]byte{archive("a.mkv", []byte(splitMedia[:5]), 2), archive("a.mkv", []byte(splitMedia[5:]), 1)}
	if classic {
		for _, b := range data {
			// Clear RAR4's new-numbering flag and update the archive header CRC.
			b[10] &^= 0x10
			binary.LittleEndian.PutUint16(b[7:], uint16(crc32.ChecksumIEEE(b[9:20])))
		}
	}
	c := assign()
	c.NZB = "<nzb>"
	for i, path := range paths {
		if e := os.WriteFile(path, data[i], 0600); e != nil {
			t.Fatal(e)
		}
		c.NZB += fmt.Sprintf(`<file subject="%s"><segments><segment number="1" bytes="128">article-%d@fixture</segment><segment number="2" bytes="128">article-%d@fixture</segment></segments></file>`, path, 2*i+1, 2*i+2)
	}
	s, e := par2.Create(paths, 64, 0, 1, "fixture")
	if e != nil {
		t.Fatal(e)
	}
	var vol bytes.Buffer
	if e = s.WriteVolume(&vol, []uint32{0}); e != nil {
		t.Fatal(e)
	}
	c.NZB += seedPostedFile(t, 1024, "movie.vol0+1.par2", vol.Bytes()) + "</nzb>"
	accept(t, c)
	articleServer(t, func(n int) []byte {
		if n == 4 {
			return nil
		}
		b := data[(n-1)/2]
		if n%2 == 1 {
			return post(b, 1, 0, 64)
		}
		return post(b, 2, 64, len(b))
	})
	m, e := parse(c.NZB)
	if e != nil {
		t.Fatal(e)
	}
	src, e := (job{id: 1, dir: "scratch/1"}).acquire(m)
	if e != nil {
		t.Fatal(e)
	}
	url, _, stop, err := virtual(src)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	streamed, err := io.ReadAll(resp.Body)
	if err != nil || string(streamed) != splitMedia {
		t.Fatalf("virtual read: %q, %v", streamed, err)
	}
	if _, e = extract(src, "out", 2); e != nil {
		t.Fatal(e)
	}
	got, e := os.ReadFile("out")
	if e != nil || string(got) != splitMedia {
		t.Fatal(string(got), e)
	}
}
