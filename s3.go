package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

type s3StatusError struct {
	method  string
	status  int
	message string
}

func (e *s3StatusError) Error() string {
	return fmt.Sprintf("S3 %s -> %d: %s", e.method, e.status, e.message)
}

func (e *s3StatusError) retryable() bool {
	return e.status == http.StatusRequestTimeout || e.status == http.StatusTooManyRequests || (e.status >= 500 && e.status <= 599)
}

type s3TransportError struct {
	method string
	msg    string
	cause  error
}

func (e *s3TransportError) Error() string {
	return fmt.Sprintf("S3 %s: %s", e.method, e.msg)
}

func (e *s3TransportError) Unwrap() error { return e.cause }

func isRetryableUploadErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var st *s3StatusError
	if errors.As(err, &st) {
		return st.retryable()
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && (ne.Timeout() || ne.Temporary()) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "use of closed network connection") ||
		strings.Contains(msg, "tls handshake timeout") ||
		strings.Contains(msg, "http2: client connection lost")
}

func newS3HTTPClient() *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.MaxIdleConns = 32
	tr.MaxIdleConnsPerHost = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{
		Timeout:   2 * time.Minute,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type s3Client struct {
	endpoint  string // https://<account>.r2.cloudflarestorage.com
	bucket    string
	accessKey string
	secretKey string
	http      *http.Client
}

func (c *s3Client) objectURL(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("%s/%s/%s", c.endpoint, c.bucket, strings.Join(parts, "/"))
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// signNow is time.Now in production; tests pin it for SigV4 vectors.
var signNow = time.Now

// sign applies SigV4 headers. payloadHash is the hex SHA-256 of the
// request body (or the literal empty-body hash).
func (c *s3Client) sign(req *http.Request, payloadHash string, extra map[string]string) {
	now := signNow().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	// Canonical headers: host + everything x-amz-*, sorted.
	var names []string
	for k := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || strings.HasPrefix(lk, "x-amz-") {
			names = append(names, lk)
		}
	}
	names = append(names, "host")
	sort.Strings(names)
	// dedupe
	uniq := names[:0]
	prev := ""
	for _, n := range names {
		if n != prev {
			uniq = append(uniq, n)
			prev = n
		}
	}
	names = uniq
	var canonHeaders strings.Builder
	for _, n := range names {
		var v string
		if n == "host" {
			v = req.URL.Host
		} else {
			v = strings.Join(req.Header.Values(n), ",")
		}
		fmt.Fprintf(&canonHeaders, "%s:%s\n", n, strings.TrimSpace(v))
	}
	signedHeaders := strings.Join(names, ";")
	canonicalURI := canonicalURIForSign(req.URL.Path)
	canonicalQS := req.URL.RawQuery // already in key order as constructed
	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, canonicalQS,
		canonHeaders.String(), signedHeaders, payloadHash,
	}, "\n")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, "auto")
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" +
		sha256Hex([]byte(canonicalRequest))
	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, "auto")
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey, scope, signedHeaders, signature))
}

// canonicalURIForSign builds the SigV4 canonical URI from the decoded
// path: each segment is percent-encoded and the segments are rejoined
// with '/'. Only RFC 3986 unreserved bytes (A-Z a-z 0-9 - _ . ~) stay
// literal, as the SigV4 spec (and R2) require. url.PathEscape gets
// most of this but leaves $ & + : = @ literal, while R2's canonical
// request shows %3A / %26 for ':' / '&' — keys containing them
// ("Mission: Impossible (1996)", "Kicking & Screaming (2005)") failed
// with 403 SignatureDoesNotMatch when the canonical URI came from
// EscapedPath. The replacer covers the six characters PathEscape
// leaves that the spec says to encode.
var sigV4SegmentEscapes = strings.NewReplacer(
	"$", "%24", "&", "%26", "+", "%2B",
	":", "%3A", "=", "%3D", "@", "%40",
)

func canonicalURIForSign(decodedPath string) string {
	if decodedPath == "" {
		return "/"
	}
	segments := strings.Split(decodedPath, "/")
	for i, seg := range segments {
		segments[i] = sigV4SegmentEscapes.Replace(url.PathEscape(seg))
	}
	return strings.Join(segments, "/")
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func (c *s3Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return nil, &s3TransportError{
			method: req.Method,
			msg:    c.safeText(err.Error()),
			cause:  err,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		// Never persist a full error document (it may echo the signed request).
		var problem struct{ Code, Message string }
		if xml.Unmarshal(body, &problem) != nil && json.Unmarshal(body, &problem) != nil {
			msg := strings.TrimSpace(string(body))
			if len(msg) <= 256 &&
				!strings.HasPrefix(msg, "<") &&
				!strings.HasPrefix(msg, "{") &&
				!strings.HasPrefix(msg, "[") &&
				!strings.ContainsAny(msg, "\r\n") {
				problem.Message = msg
			}
		}
		if problem.Message == "" {
			problem.Message = http.StatusText(resp.StatusCode)
		}
		code := c.safeText(problem.Code)
		if code != "[redacted]" && len(code) > 64 {
			code = code[:64]
		}
		msg := c.safeText(problem.Message)
		if msg != "[redacted]" && len(msg) > 256 {
			msg = msg[:256]
		}
		return nil, &s3StatusError{
			method:  req.Method,
			status:  resp.StatusCode,
			message: strings.TrimSpace(code + " " + msg),
		}
	}
	return resp, nil
}

// head returns (size, metaSHA256 or "").
func (c *s3Client) head(ctx context.Context, key string) (int64, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.objectURL(key), nil)
	if err != nil {
		return 0, "", errors.New("S3 HEAD: invalid request URL")
	}
	c.sign(req, emptyHash, nil)
	resp, err := c.do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	return resp.ContentLength, resp.Header.Get("x-amz-meta-sha256"), nil
}

// Discard messages that could contain a URL, signed fields or header dumps.
var sensitiveText = regexp.MustCompile(`(?i)://|[?]|authorization|credential|x-amz-|x-api-key|signature=|signedheaders|cookie|(^|[\s"'{\[,;])([a-z0-9]+-)+[a-z0-9]+:\s*|(^|[\s"'{\[,;])host:\s*|bearer |[\r\n]`)

func (c *s3Client) safeText(s string) string {
	if sensitiveText.MatchString(s) {
		return "[redacted]"
	}
	for _, secret := range []string{c.accessKey, c.secretKey} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}
