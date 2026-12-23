package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeTempSegment(t *testing.T, content string) (string, string, int64) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "seg00000.m4s")
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(sum[:]), int64(len(content))
}

func testS3Client(srv *httptest.Server) *s3Client {
	return &s3Client{
		endpoint:  srv.URL,
		bucket:    "test-bucket",
		accessKey: "ak",
		secretKey: "sk",
		http:      srv.Client(),
	}
}

func TestPutS3RetriesTransientErrorsAndRewindsBody(t *testing.T) {
	orig := uploadBackoffBase
	uploadBackoffBase = time.Millisecond
	t.Cleanup(func() { uploadBackoffBase = orig })

	const payload = "hello-cmaf-segment-bytes-0123456789"
	path, digest, size := writeTempSegment(t, payload)

	var puts atomic.Int32
	var heads atomic.Int32
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			n := heads.Add(1)
			if n == 1 {
				// Pre-check: not found
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if n == 2 {
				// Post-PUT transient 503
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("slow down"))
				return
			}
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			w.Header().Set("x-amz-meta-sha256", digest)
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			lastBody = string(b)
			n := puts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("boom 500"))
				return
			}
			if n == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("boom 503"))
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	err := putS3(context.Background(), testS3Client(srv), "seg00000.m4s", "native/a/1/seg00000.m4s", path, digest, size)
	if err != nil {
		var d *failureDetail
		if errors.As(err, &d) {
			t.Fatalf("expected retry recovery, got: %v detail=%+v", err, d)
		}
		t.Fatalf("expected retry recovery, got: %v", err)
	}
	if puts.Load() != 3 {
		t.Fatalf("expected 3 PUT attempts, got %d", puts.Load())
	}
	if heads.Load() != 3 {
		t.Fatalf("expected 3 HEAD calls (1 pre + 2 post), got %d", heads.Load())
	}
	if lastBody != payload {
		t.Fatalf("body not rewound on retry: got %q, want %q", lastBody, payload)
	}
}

func TestPutS3FailsFastOnPermanent403WithDetail(t *testing.T) {
	orig := uploadBackoffBase
	uploadBackoffBase = time.Millisecond
	t.Cleanup(func() { uploadBackoffBase = orig })

	path, digest, size := writeTempSegment(t, "secret-segment")
	var puts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		puts.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("SignatureDoesNotMatch"))
	}))
	defer srv.Close()

	err := putS3(context.Background(), testS3Client(srv), "seg00000.m4s", "native/a/1/seg00000.m4s", path, digest, size)
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, upload) || err.Error() != "upload_failed" {
		t.Fatalf("expected upload_failed sentinel, got %v", err)
	}
	if puts.Load() != 1 {
		t.Fatalf("expected no retry on 403, got %d PUT attempts", puts.Load())
	}
	var d *failureDetail
	if !errors.As(err, &d) {
		t.Fatalf("expected *failureDetail, got %T", err)
	}
	if !strings.Contains(d.Message, "403") || !strings.Contains(d.Message, "SignatureDoesNotMatch") || d.Attempts != 1 || d.Site != "upload.put" {
		t.Fatalf("expected 403 detail preserved, got %+v", d)
	}
}

func TestPutS3SkipsWhenPrecheckMatches(t *testing.T) {
	path, digest, size := writeTempSegment(t, "already-there")
	var puts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set("x-amz-meta-sha256", digest)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := putS3(context.Background(), testS3Client(srv), "seg00000.m4s", "native/a/1/seg00000.m4s", path, digest, size); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if puts.Load() != 0 {
		t.Fatalf("expected 0 PUTs when HEAD already matches, got %d", puts.Load())
	}
}

func TestIsRetryableUploadErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, true},
		{"eof", io.EOF, true},
		{"403", &s3StatusError{status: 403}, false},
		{"404", &s3StatusError{status: 404}, false},
		{"429", &s3StatusError{status: 429}, true},
		{"500", &s3StatusError{status: 500}, true},
		{"503", &s3StatusError{status: 503}, true},
		{"reset", errors.New("read tcp: connection reset by peer"), true},
	}
	for _, tc := range cases {
		if got := isRetryableUploadErr(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
