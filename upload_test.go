package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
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
		{"wrapped_canceled", &s3TransportError{method: "PUT", cause: context.Canceled}, false},
		{"deadline", context.DeadlineExceeded, true},
		{"eof", io.EOF, true},
		{"403", &s3StatusError{status: 403}, false},
		{"404", &s3StatusError{status: 404}, false},
		{"408", &s3StatusError{status: 408}, true},
		{"429", &s3StatusError{status: 429}, true},
		{"500", &s3StatusError{status: 500}, true},
		{"503", &s3StatusError{status: 503}, true},
		{"599", &s3StatusError{status: 599}, true},
		{"600", &s3StatusError{status: 600}, false},
		{"601", &s3StatusError{status: 601}, false},
		{"reset_text", errors.New("read tcp: connection reset by peer"), true},
		{"wrapped_op_reset", &s3TransportError{method: "PUT", cause: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}, true},
		{"wrapped_op_refused", &s3TransportError{method: "PUT", cause: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}, true},
		{"wrapped_op_epipe", &s3TransportError{method: "PUT", cause: &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}}, true},
	}
	for _, tc := range cases {
		if got := isRetryableUploadErr(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestS3ErrorSanitizationRejectsArrayAndHeaders(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"json_array_header", `[{"Request":"X-Api-Key: fixture-value"}]`, "S3 PUT -> 403: Forbidden"},
		{"json_obj_header", `{"Code":"AccessDenied","Message":"X-Api-Key: fixture-value"}`, "S3 PUT -> 403: AccessDenied [redacted]"},
		{"json_obj_generic_header", `{"Code":"AccessDenied","Message":"X-Custom-Token: secret-val"}`, "S3 PUT -> 403: AccessDenied [redacted]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := testS3Client(srv)
			req, err := http.NewRequest(http.MethodPut, c.objectURL("k"), strings.NewReader("x"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.do(req)
			if err == nil {
				t.Fatal("expected error")
			}
			got := err.Error()
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "fixture-value") || strings.Contains(got, "secret-val") || strings.Contains(got, "X-Api-Key") {
				t.Fatalf("sensitive text leaked: %q", got)
			}
		})
	}
}

func TestConfiguredS3ClientRejectsSlashAndWhitespace(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("S3_KEY", "k")
	t.Setenv("S3_SECRET", "s")

	t.Setenv("S3_ENDPOINT", "")
	if c, has, err := configuredS3Client(); c != nil || has || err != nil {
		t.Fatalf("empty: got (%v, %v, %v), want (nil, false, nil)", c, has, err)
	}
	for _, raw := range []string{"/", "   "} {
		t.Setenv("S3_ENDPOINT", raw)
		c, has, err := configuredS3Client()
		if c != nil || !has || err == nil {
			t.Fatalf("%q: got (%v, %v, %v), want (nil, true, err)", raw, c, has, err)
		}
	}
}

func TestPutS3HeadChecksumMismatchFails(t *testing.T) {
	orig := uploadBackoffBase
	uploadBackoffBase = time.Millisecond
	t.Cleanup(func() { uploadBackoffBase = orig })

	path, digest, size := writeTempSegment(t, "verify-mismatch")
	var puts, heads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		n := heads.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set("x-amz-meta-sha256", "0000000000000000000000000000000000000000000000000000000000000000")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := putS3(context.Background(), testS3Client(srv), "seg00000.m4s", "native/a/1/seg00000.m4s", path, digest, size)
	if !errors.Is(err, upload) {
		t.Fatalf("expected upload_failed, got %v", err)
	}
	if puts.Load() != 1 {
		t.Fatalf("expected 1 PUT, got %d", puts.Load())
	}
	if heads.Load() != 1+maxUploadAttempts {
		t.Fatalf("expected %d HEADs (1 pre + %d verify), got %d", 1+maxUploadAttempts, maxUploadAttempts, heads.Load())
	}
	var d *failureDetail
	if !errors.As(err, &d) || d.Site != "upload.head_verify" || !strings.Contains(d.Message, "checksum match=false") {
		t.Fatalf("unexpected detail: %+v", d)
	}
}

func TestPutS3CancelDuringBackoff(t *testing.T) {
	orig := uploadBackoffBase
	uploadBackoffBase = 5 * time.Second
	t.Cleanup(func() { uploadBackoffBase = orig })

	path, digest, size := writeTempSegment(t, "cancel-during-backoff")
	var puts atomic.Int32
	firstPut := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if puts.Add(1) == 1 {
			firstPut <- struct{}{}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- putS3(ctx, testS3Client(srv), "seg00000.m4s", "native/a/1/seg00000.m4s", path, digest, size)
	}()

	<-firstPut
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, upload) {
			t.Fatalf("expected upload_failed, got %v", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("cancel took too long: %v", time.Since(start))
		}
		if puts.Load() != 1 {
			t.Fatalf("expected no further PUT after cancel, got %d", puts.Load())
		}
		var d *failureDetail
		if !errors.As(err, &d) || d.Site != "upload.put_backoff" {
			t.Fatalf("expected upload.put_backoff detail, got %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("putS3 did not abort promptly on cancel during backoff")
	}
}

func TestUploadBackoffShape(t *testing.T) {
	if uploadBackoffBase != 500*time.Millisecond {
		t.Fatalf("expected 500ms default base, got %v", uploadBackoffBase)
	}
	for attempt := 1; attempt <= 6; attempt++ {
		wantBase := uploadBackoffBase << (attempt - 1)
		if wantBase > uploadBackoffCap {
			wantBase = uploadBackoffCap
		}
		lo := wantBase - wantBase/4
		hi := wantBase + wantBase/4
		if hi > uploadBackoffCap {
			hi = uploadBackoffCap
		}
		for range 20 {
			d := uploadBackoff(attempt)
			if d < lo || d > hi {
				t.Fatalf("attempt %d: got %v, want in [%v, %v]", attempt, d, lo, hi)
			}
		}
	}
}
