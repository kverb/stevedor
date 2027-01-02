package main

import (
	"crypto/rand"
	rar "github.com/nwaples/rardecode/v2"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

// Only expose an entry after the sequential reader has checked the entire
// archive. Seekable readers omit the checksum wrapper, which requires EOF.
func virtual(src string, passwords ...string) (string, string, func(), error) {
	pw := ""
	if len(passwords) > 0 {
		pw = passwords[0]
	}
	opts := append([]rar.Option{rar.SkipCheck}, rarOptions(pw)...)
	files, e := rar.List(src, opts...)
	if e != nil || len(files) != 1 {
		return "", "", nil, refused("virtual.list", filepath.Base(src), nil)
	}
	entry := files[0]
	f, e := entry.Open()
	if e != nil {
		return "", "", nil, refused("virtual.open", entry.Name, nil)
	}
	_, ok := f.(io.ReadSeeker)
	var head [8]byte
	n, e := io.ReadFull(f, head[:])
	f.Close()
	if !ok || (e != nil && e != io.ErrUnexpectedEOF) {
		return "", "", nil, refused("virtual.read", entry.Name, head[:n])
	}
	format := mediaFormat(head[:n])
	if format == "" {
		return "", "", nil, refused("virtual.signature", entry.Name, head[:n])
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return "", "", nil, e
	}
	contentType, name := "video/x-matroska", "video.mkv"
	if format == "mp4" {
		contentType, name = "video/mp4", "video.mp4"
	}
	path := "/" + rand.Text()
	server := http.Server{ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || (r.Method != "GET" && r.Method != "HEAD") {
			http.NotFound(w, r)
			return
		}
		f, e := entry.Open()
		if e != nil {
			w.WriteHeader(500)
			return
		}
		defer f.Close()
		reader, ok := f.(io.ReadSeeker)
		if !ok {
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", contentType)
		http.ServeContent(w, r, name, time.Time{}, reader)
	})}
	go server.Serve(l)
	return "http://" + l.Addr().String() + path, format, func() { server.Close() }, nil
}
