package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/textproto"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type segment struct {
	Number int    `xml:"number,attr"`
	Bytes  int    `xml:"bytes,attr"`
	ID     string `xml:",chardata"`
}
type mediaFile struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
	parts []segment
}

type manifest struct {
	rawStem        string
	seven          string
	opaque         []mediaFile
	sourceName     string
	legacyStem     string
	password       string
	ignored        []mediaFile
	contentBytes   int64
	parityIndexes  int
	parBlocks      []int
	segments       []segment
	volumes, pars  [][]segment
	digest, parity string
}

// A 4 MiB decoded article expands on the wire due to yEnc escaping.
const maxWireArticle = 5 << 20

var invalid = errors.New("invalid_nzb")
var corrupt = errors.New("integrity_failure")
var unsupported = errors.New("unsupported_format")

func fingerprint(ids []string) string {
	sort.Strings(ids)
	h := sha256.New()
	last := ""
	for _, id := range ids {
		if id != last {
			binary.Write(h, binary.BigEndian, uint32(len(id)))
			h.Write([]byte(id))
			last = id
		}
	}
	return fmt.Sprintf("v1-%x", h.Sum(nil))
}

var parVolBlocks = regexp.MustCompile(`(?i)\.vol\d+\+(\d+)\.par2`)

func parseParBlocks(subject string) int {
	m := parVolBlocks.FindStringSubmatch(subject)
	if m == nil {
		return 0
	}
	return int(number(m[1]))
}

var volumePattern = regexp.MustCompile(`(?i)\.part([0-9]{1,5})\.rar\b`)

// Classic RAR sets start with .rar, then .r00 ... .r99, .s00, etc.
// A lone .rar stays on the single-file path.
var classicPattern = regexp.MustCompile(`(?i)^(.+)\.(rar|[r-z][0-9]{2})$`)

func classicVolume(name string) (string, int) {
	match := classicPattern.FindStringSubmatch(name)
	if match == nil {
		return "", 0
	}
	ext := strings.ToLower(match[2])
	if ext == "rar" {
		return match[1], 1
	}
	return match[1], 2 + int(ext[0]-'r')*100 + int(number(ext[1:]))
}

var subordinate = regexp.MustCompile(`(?i)(^|[^a-z0-9])(samples?|trailers?|extras?)([^a-z0-9]|$)`)

func mediaName(subject string) string {
	// NZB subjects commonly quote the filename between release and yEnc metadata.
	if _, rest, ok := strings.Cut(subject, `"`); ok {
		if name, _, ok := strings.Cut(rest, `"`); ok && name != "" {
			return name
		}
	}
	name, _, _ := strings.Cut(subject, " yEnc")
	return strings.TrimSpace(name)
}

func (m *manifest) selectFeature(files []mediaFile) error {
	// Prefer an unmarked file, even if a trailer happens to be larger.
	best := 0
	marked := subordinate.MatchString(files[0].Name)
	for i, file := range files[1:] {
		isExtra := subordinate.MatchString(file.Name)
		if (marked && !isExtra) || (marked == isExtra && file.Bytes > files[best].Bytes) {
			best, marked = i+1, isExtra
		}
	}
	feature := files[best]
	for i, file := range files {
		if i == best {
			continue
		}
		if file.Bytes*10 >= feature.Bytes && !subordinate.MatchString(file.Name) {
			return ambiguous(files, best, i)
		}
		file.parts = nil
		m.ignored = append(m.ignored, file)
	}
	m.sourceName = feature.Name
	m.segments, m.contentBytes = feature.parts, feature.Bytes
	return nil
}

func nzbCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	c := strings.ToLower(strings.TrimSpace(charset))
	switch c {
	case "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		raw, err := io.ReadAll(input)
		if err != nil {
			return nil, err
		}
		var b strings.Builder
		b.Grow(len(raw) * 2)
		for _, ch := range raw {
			b.WriteRune(rune(ch))
		}
		return strings.NewReader(b.String()), nil
	}
	return nil, fmt.Errorf("unsupported charset %q", charset)
}

var curlyPassword = regexp.MustCompile(`\{\{([^}\r\n]{1,128})\}\}`)

func parse(s string) (m manifest, e error) {
	if len(s) > 32<<20 {
		return m, invalid
	}
	var doc struct {
		XMLName xml.Name `xml:"nzb"`
		Head    struct {
			Meta []struct {
				Type  string `xml:"type,attr"`
				Value string `xml:",chardata"`
			} `xml:"meta"`
		} `xml:"head"`
		Files []struct {
			Subject string    `xml:"subject,attr"`
			Parts   []segment `xml:"segments>segment"`
		} `xml:"file"`
	}
	dec := xml.NewDecoder(strings.NewReader(s))
	dec.CharsetReader = nzbCharsetReader
	dec.Entity = xml.HTMLEntity
	if dec.Decode(&doc) != nil {
		return m, invalid
	}
	for _, meta := range doc.Head.Meta {
		switch strings.ToLower(strings.TrimSpace(meta.Type)) {
		case "password":
			if v := strings.TrimSpace(meta.Value); v != "" {
				m.password = v
			}
		case "title", "name":
			if m.password == "" {
				if match := curlyPassword.FindStringSubmatch(meta.Value); match != nil {
					m.password = match[1]
				}
			}
		}
	}
	var payload, parity []string
	var files []mediaFile
	var classicName string
	type partSet struct {
		vols       map[int][]segment
		rawFiles   []mediaFile
		sourceName string
		bytes      int64
	}
	partSets := map[string]*partSet{}
	vols := map[int][]segment{}
	for _, file := range doc.Files {
		par := strings.Contains(strings.ToLower(file.Subject), ".par2")
		var size int64
		seen := map[int]bool{}
		if len(file.Parts) == 0 {
			continue
		}
		cleanParts := make([]segment, 0, len(file.Parts))
		for _, p := range file.Parts {
			id := strings.TrimSpace(p.ID)
			if len(id) > 480 || strings.Count(id, "@") != 1 || strings.HasPrefix(id, "@") || strings.HasSuffix(id, "@") || p.Number <= 0 || p.Bytes <= 0 || p.Bytes > maxWireArticle {
				return m, invalid
			}
			for _, c := range id {
				if c <= 32 || c >= 127 || c == '<' || c == '>' {
					return m, invalid
				}
			}
			if seen[p.Number] {
				continue
			}
			p.ID = id
			seen[p.Number] = true
			cleanParts = append(cleanParts, p)
			if par {
				parity = append(parity, id)
			} else {
				payload = append(payload, id)
				size += int64(p.Bytes)
			}
		}
		file.Parts = cleanParts
		if par {
			if len(m.pars) >= 128 {
				return m, refused("parse.parity_limit", mediaName(file.Subject), nil)
			}
			blocks := parseParBlocks(file.Subject)
			if strings.Contains(strings.ToLower(file.Subject), ".vol") {
				m.pars = append(m.pars, file.Parts)
				m.parBlocks = append(m.parBlocks, blocks)
			} else {
				m.parityIndexes++
				m.pars = append([][]segment{file.Parts}, m.pars...)
				m.parBlocks = append([]int{blocks}, m.parBlocks...)
			}
		} else if loc := volumePattern.FindStringSubmatchIndex(file.Subject); loc != nil {
			n := int(number(file.Subject[loc[2]:loc[3]]))
			if n < 1 || n > 2000 {
				return m, invalid
			}
			name := mediaName(file.Subject)
			stem := ""
			if nloc := volumePattern.FindStringIndex(name); nloc != nil {
				stem = strings.ToLower(name[:nloc[0]])
			}
			ps := partSets[stem]
			if ps == nil {
				ps = &partSet{vols: map[int][]segment{}}
				partSets[stem] = ps
			}
			if ps.vols[n] != nil {
				return m, invalid
			}
			ps.vols[n] = file.Parts
			ps.bytes += size
			ps.rawFiles = append(ps.rawFiles, mediaFile{name, size, file.Parts})
			if n == 1 {
				ps.sourceName = name
			}
		} else {
			name := mediaName(file.Subject)
			if stem, n := classicVolume(name); n > 1 {
				if m.legacyStem != "" && !strings.EqualFold(m.legacyStem, stem) {
					return m, refused("parse.classic_stems", name, nil)
				}
				classicName = name
				m.legacyStem = stem
			}
			files = append(files, mediaFile{name, size, file.Parts})
		}
	}
	if len(partSets) > 0 {
		var bestStem string
		var best *partSet
		for stem, ps := range partSets {
			if best == nil || ps.bytes > best.bytes || (ps.bytes == best.bytes && stem < bestStem) {
				bestStem, best = stem, ps
			}
		}
		vols = best.vols
		m.contentBytes += best.bytes
		m.sourceName = best.sourceName
		for stem, ps := range partSets {
			if stem != bestStem {
				files = append(files, ps.rawFiles...)
			}
		}
	}
	if len(payload) == 0 || len(payload) > 300000 {
		return m, invalid
	}
	m.digest = fingerprint(payload)
	m.parity = fingerprint(parity)
	if len(vols) == 0 && m.legacyStem == "" {
		if err := m.splitMKV(files); err != nil || m.rawStem != "" {
			return m, err
		}
		if err := m.splitSeven(files); err != nil {
			return m, err
		}
	}
	if m.seven != "" {
		return m, nil
	}
	if m.canResolve(files, vols) {
		if len(vols) == 1 {
			files = append(files, mediaFile{m.sourceName, m.contentBytes, vols[1]})
		}
		m.opaque = files
	} else if len(vols) > 0 || m.legacyStem != "" {
		if len(vols) > 0 && m.legacyStem != "" {
			return m, refused("parse.mixed_volumes", classicName, nil)
		}
		var extras []mediaFile
		for _, f := range files {
			if stem, n := classicVolume(f.Name); n != 0 && strings.EqualFold(stem, m.legacyStem) {
				if vols[n] != nil {
					return m, invalid
				}
				if n == 1 {
					m.sourceName = f.Name
				}
				vols[n] = f.parts
				m.contentBytes += f.Bytes
				continue
			}
			extras = append(extras, f)
		}
		for _, f := range extras {
			name := strings.ToLower(f.Name)
			smallExtra := f.Bytes < m.contentBytes/10 && (strings.HasSuffix(name, ".subs.rar") ||
				(strings.Contains(name, "subs") && strings.HasSuffix(name, ".rar")) ||
				subordinate.MatchString(name) && sampleVideo.MatchString(name))
			if !metadataFile(name) && !smallExtra {
				return m, refused("parse.archive_extra", f.Name, nil)
			}
			m.ignored = append(m.ignored, f)
		}
		for i := 1; i <= len(vols); i++ {
			if vols[i] == nil {
				return m, invalid
			}
			m.volumes = append(m.volumes, vols[i])
		}
	} else if e = m.selectFeature(files); e != nil {
		return m, e
	}
	return m, nil
}

type part struct {
	shortCRC            bool
	start, total, whole int64
	data                []byte
}

func fields(line string) map[string]string {
	out := map[string]string{}
	for _, s := range strings.Fields(line) {
		k, v, _ := strings.Cut(s, "=")
		out[k] = v
	}
	return out
}
func number(s string) int64 {
	v, e := strconv.ParseInt(s, 10, 64)
	if e != nil {
		return -1
	}
	return v
}
func decode(raw []byte, num int) (p part, err error) {
	p.whole = -1
	scan := bufio.NewScanner(bytes.NewReader(raw))
	scan.Buffer(make([]byte, 64*1024), 4*1024*1024)
	// Skip preamble/blank lines before =ybegin (up to 64 lines).
	foundBegin := false
	for pre := 0; pre < 64 && scan.Scan(); pre++ {
		if strings.HasPrefix(scan.Text(), "=ybegin ") {
			foundBegin = true
			break
		}
	}
	if !foundBegin {
		return decodeUU(raw)
	}
	beginLine := scan.Text()
	var inlinePart string
	if idx := strings.Index(beginLine, " =ypart "); idx > 0 {
		inlinePart = beginLine[idx+1:]
		beginLine = beginLine[:idx]
	}
	head, name, ok := strings.Cut(beginLine, " name=")
	if ok {
		rawName := strings.TrimSpace(name)
		for _, seg := range strings.FieldsFunc(rawName, func(r rune) bool { return r == '/' || r == '\\' }) {
			if seg == ".." {
				return p, refused("decode.article_name", name, nil)
			}
		}
		if i := strings.LastIndexAny(rawName, "/\\"); i >= 0 {
			name = rawName[i+1:]
		} else {
			name = rawName
		}
	}
	if !ok || name == "" || name == ".." {
		return p, refused("decode.article_name", name, nil)
	}
	h := fields(head)
	p.total = number(h["size"])
	end := p.total
	if p.total <= 0 || end > 256<<30 {
		return p, corrupt
	}
	if h["part"] != "" || inlinePart != "" {
		partLine := inlinePart
		if partLine == "" {
			if !scan.Scan() || !strings.HasPrefix(scan.Text(), "=ypart ") {
				return p, corrupt
			}
			partLine = scan.Text()
		}
		f := fields(partLine)
		p.start = number(f["begin"]) - 1
		end = number(f["end"])
		if end > p.total && end <= 256<<30 {
			p.total = end
		}
	}
	if p.start < 0 || end > p.total || end <= p.start || end-p.start > 4<<20 {
		return p, corrupt
	}
	p.data = make([]byte, 0, end-p.start)
	for scan.Scan() {
		line := scan.Bytes()
		if bytes.HasPrefix(line, []byte("=yend ")) {
			f := fields(string(line))
			yendSize := number(f["size"])
			if (yendSize != int64(len(p.data)) && yendSize != p.total) || p.start+int64(len(p.data)) != end || scan.Err() != nil {
				return p, corrupt
			}
			for _, key := range []string{"pcrc32", "crc32"} {
				if s, ok := f[key]; ok {
					v, e := strconv.ParseUint(s, 16, 32)
					// Some posters print the unsigned CRC without leading zeroes.
					// ParseUint still rejects empty, signed and non-hex values.
					if e != nil || len(s) > 8 {
						return p, corrupt
					}
					if len(s) < 8 {
						p.shortCRC = true
					}
					if key == "crc32" {
						p.whole = int64(v)
					} else if uint32(v) != crc32.ChecksumIEEE(p.data) {
						return p, corrupt
					}
				}
			}
			return p, nil
		}
		for i := 0; i < len(line); i++ {
			b := line[i]
			if b == '=' {
				i++
				if i == len(line) {
					return p, corrupt
				}
				b = line[i] - 64
			}
			if len(p.data) == cap(p.data) {
				return p, corrupt
			}
			p.data = append(p.data, b-42)
		}
	}
	return p, corrupt
}

func decodeUU(raw []byte) (part, error) {
	var p part
	p.whole = -1
	scan := bufio.NewScanner(bytes.NewReader(raw))
	scan.Buffer(make([]byte, 64*1024), 4*1024*1024)
	started := false
	for pre := 0; pre < 64 && scan.Scan(); pre++ {
		line := scan.Text()
		if strings.HasPrefix(line, "begin ") {
			parts := strings.SplitN(line, " ", 3)
			if len(parts) == 3 && len(parts[1]) >= 3 && strings.TrimSpace(parts[2]) != "" {
				started = true
				break
			}
		}
	}
	if !started {
		return p, corrupt
	}
	var out []byte
	ended := false
	for scan.Scan() {
		line := scan.Bytes()
		if bytes.Equal(line, []byte("end")) {
			ended = true
			break
		}
		if len(line) == 0 || line[0] == '`' || line[0] == ' ' {
			continue
		}
		n := int((line[0] - 32) & 0x3f)
		if n == 0 {
			continue
		}
		if n > 63 || len(out)+n > 4<<20 {
			return p, corrupt
		}
		pos := 1
		for rem := n; rem > 0; {
			if pos+3 >= len(line) {
				return p, corrupt
			}
			c0 := (line[pos] - 32) & 0x3f
			c1 := (line[pos+1] - 32) & 0x3f
			c2 := (line[pos+2] - 32) & 0x3f
			c3 := (line[pos+3] - 32) & 0x3f
			pos += 4
			out = append(out, (c0<<2)|(c1>>4))
			rem--
			if rem > 0 {
				out = append(out, (c1<<4)|(c2>>2))
				rem--
			}
			if rem > 0 {
				out = append(out, (c2<<6)|c3)
				rem--
			}
		}
	}
	if !ended || len(out) == 0 || scan.Err() != nil {
		return p, corrupt
	}
	p.start = 0
	p.total = int64(len(out))
	p.data = out
	return p, nil
}

var transient = errors.New("gateway_unavailable")
var missing = errors.New("missing_uncertain")
var auth = errors.New("authentication_failed")

type session struct {
	bytes int64
	conn  net.Conn
	tp    *textproto.Conn
}

type counted struct {
	net.Conn
	s *session
}

func (c counted) Read(b []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	n, e := c.Conn.Read(b)
	c.s.bytes += int64(n)
	return n, e
}
func (c counted) Write(b []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return c.Conn.Write(b)
}
func (s *session) close() {
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
}
func isConnectionLimitReply(msg string) bool {
	m := strings.ToLower(msg)
	for _, needle := range []string{
		"connection", "limit", "too many", "max", "concurrent",
		"simultaneous", "throttl", "busy", "overload", "temporary",
	} {
		if strings.Contains(m, needle) {
			return true
		}
	}
	return false
}
func (s *session) status(want int) error {
	code, msg, e := s.tp.ReadCodeLine(0)
	if e != nil {
		return transient
	}
	switch code {
	case want:
		return nil
	case 430, 423, 451:
		return missing
	case 480, 481:
		return auth
	case 502:
		if isConnectionLimitReply(msg) {
			return transient
		}
		return auth
	case 400, 503:
		return transient
	}
	return transient
}
func (s *session) body(a segment) (part, error) {
	var zero part
	if s.conn == nil {
		u, p := os.Getenv("NNTP_USER"), os.Getenv("NNTP_PASS")
		if u == "" || p == "" || strings.ContainsAny(u+p, "\r\n") {
			return zero, auth
		}
		c, e := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", os.Getenv("NNTP_ADDR"), &tls.Config{MinVersion: tls.VersionTLS12})
		if e != nil {
			return zero, transient
		}
		s.conn = c
		s.tp = textproto.NewConn(counted{c, s})
		c.SetDeadline(time.Now().Add(20 * time.Second))
		code, _, e := s.tp.ReadCodeLine(0)
		if e != nil || (code != 200 && code != 201) {
			return zero, transient
		}
		s.tp.PrintfLine("AUTHINFO USER %s", u)
		if e = s.status(381); e != nil {
			return zero, e
		}
		s.tp.PrintfLine("AUTHINFO PASS %s", p)
		if e = s.status(281); e != nil {
			return zero, e
		}
	}
	_ = s.conn.SetDeadline(time.Time{})
	if s.tp.PrintfLine("BODY <%s>", a.ID) != nil {
		return zero, transient
	}
	if e := s.status(222); e != nil {
		return zero, e
	}
	raw, e := io.ReadAll(io.LimitReader(s.tp.DotReader(), maxWireArticle+1))
	if e != nil {
		return zero, transient
	}
	if len(raw) > maxWireArticle {
		return zero, corrupt
	}
	return decode(raw, a.Number)
}
