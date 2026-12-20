package main

import (
	"crypto/rand"
	rar "github.com/nwaples/rardecode/v2"
	"io"
	"net"
	"net/http"
	"time"
)

// Only expose an entry after the sequential reader has checked the entire
// archive. Seekable readers omit the checksum wrapper, which requires EOF.
func virtual(src string) (string, func(), error) {
	files, e := rar.List(src, rar.SkipCheck, rar.MaxDictionarySize(64<<20))
	if e != nil || len(files) != 1 {
		return "", nil, unsupported
	}
	entry := files[0]
	f, e := entry.Open()
	if e != nil {
		return "", nil, unsupported
	}
	_, ok := f.(io.ReadSeeker)
	f.Close()
	if !ok {
		return "", nil, unsupported
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return "", nil, e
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
		w.Header().Set("Content-Type", "video/x-matroska")
		http.ServeContent(w, r, "video.mkv", time.Time{}, reader)
	})}
	go server.Serve(l)
	return "http://" + l.Addr().String() + path, func() { server.Close() }, nil
}
