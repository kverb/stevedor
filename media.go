package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var processing = errors.New("media_processing")
var upload = errors.New("upload_failed")

const maxUploadAttempts = 4

// uploadBackoffBase is overridden in unit tests for fast deterministic retries.
var uploadBackoffBase = 500 * time.Millisecond

const uploadBackoffCap = 8 * time.Second

func uploadBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := uploadBackoffBase
	for i := 1; i < attempt && base < uploadBackoffCap; i++ {
		if base > uploadBackoffCap/2 {
			base = uploadBackoffCap
			break
		}
		base *= 2
	}
	if base > uploadBackoffCap {
		base = uploadBackoffCap
	}
	// Apply +/-25% jitter while staying capped at uploadBackoffCap.
	jitter := base / 4
	if jitter <= 0 {
		return base
	}
	d := base - jitter + time.Duration(rand.Int63n(int64(2*jitter+1)))
	if d > uploadBackoffCap {
		return uploadBackoffCap
	}
	return d
}

func newUploadFailure(file, key string, size int64, attempts int, stage string, err error) error {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	return &failureDetail{
		cause:     upload,
		Site:      "upload." + stage,
		Name:      file,
		Extension: filepath.Ext(file),
		Key:       key,
		Size:      size,
		Attempts:  attempts,
		Message:   msg,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func configuredS3Client() (*s3Client, bool, error) {
	raw := os.Getenv("S3_ENDPOINT")
	if raw == "" {
		return nil, false, nil
	}
	endpoint := strings.TrimSuffix(raw, "/")
	c := &s3Client{
		endpoint:  endpoint,
		bucket:    os.Getenv("S3_BUCKET"),
		accessKey: os.Getenv("S3_KEY"),
		secretKey: os.Getenv("S3_SECRET"),
		http:      newS3HTTPClient(),
	}
	if !strings.HasPrefix(endpoint, "https://") || c.bucket == "" || c.accessKey == "" || c.secretKey == "" {
		return nil, true, errors.New("invalid S3 configuration")
	}
	return c, true, nil
}

func tool(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"LC_ALL=C"}
	return cmd
}

func mediaFormat(head []byte) string {
	if len(head) >= 4 && string(head[:4]) == "\x1a\x45\xdf\xa3" {
		return "mkv"
	}
	if len(head) >= 8 && string(head[4:8]) == "ftyp" {
		return "mp4"
	}
	return ""
}

func (j job) packageFile(ctx context.Context, src, out string) error {
	f, e := os.Open(src)
	if e != nil {
		return e
	}
	var sig [8]byte
	n, _ := io.ReadFull(f, sig[:])
	f.Close()
	if j.sourceName == "" {
		j.sourceName = filepath.Base(src)
	}
	protocol := "file"
	container := mediaFormat(sig[:n])
	if string(sig[:4]) == "Rar!" {
		url, format, close, err := virtual(src, j.password)
		if err != nil {
			return err
		}
		defer close()
		src = url
		container = format
		protocol = "http,tcp"
	}
	var demuxer []string
	switch container {
	case "mkv":
		demuxer = []string{"-f", "matroska"}
	case "mp4":
		// Auto-detect MP4 in both ffprobe and ffmpeg.
	default:
		return refused("package.signature", j.sourceName, sig[:n])
	}
	filename := "source." + container
	input := append([]string{"-protocol_whitelist", protocol}, demuxer...)
	raw, e := probeJSON(ctx, append(input, src)...)
	if e != nil {
		return processingAt("package.source_probe")
	}
	var probe struct {
		Streams []sourceStream
		Format  struct{ Duration string }
	}
	if json.Unmarshal(raw, &probe) != nil {
		return processingAt("package.source_json")
	}
	duration, e := strconv.ParseFloat(probe.Format.Duration, 64)
	if e != nil || !(duration > 0 && duration <= 86400) {
		return processingAt("package.source_duration")
	}
	plan, e := selectForLanguage(probe.Streams, j.originalLanguage)
	if e != nil {
		return e
	}
	if e = os.MkdirAll(out, 0700); e != nil {
		return e
	}
	video, audio := plan.Kept[0], plan.Kept[1]
	containerDuration := duration
	duration = videoDuration(ctx, input, src, probe.Streams, video.Index, duration)
	args := []string{"-nostdin", "-v", "error", "-xerror"}
	args = append(args, input...)
	args = append(args, "-i", src,
		"-map", video.mapping(), "-map", audio.mapping(), "-c:v", "copy")
	if audio.SourceCodec == "flac" {
		args = append(args, "-c:a", "aac", "-b:a", "256k")
	} else if audio.SourceCodec == "ac3" {
		args = append(args, "-c:a", "eac3", "-b:a", "640k")
	} else {
		args = append(args, "-c:a", "copy")
	}
	if video.Codec == "hevc" {
		args = append(args, "-tag:v", "hvc1")
	}
	if audio.Codec == "truehd" {
		// FFmpeg 7 marks the MP4 TrueHD sample entry experimental.
		args = append(args, "-strict", "-2")
	}
	if duration < containerDuration {
		args = append(args, "-t", strconv.FormatFloat(duration, 'f', 6, 64))
	}
	args = append(args, "-f", "hls", "-hls_time", "6", "-hls_playlist_type", "vod", "-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", out+"/seg%05d.m4s", "-y", out+"/playlist.m3u8")
	// All outputs share the same demux pass, including virtual RAR sources.
	for _, sub := range plan.Sidecars {
		args = append(args, "-map", sub.mapping(), "-c:s", "webvtt", "-f", "webvtt", out+"/"+sub.Name)
	}
	if j.progress != nil {
		j.progress.segments.Store(int64(math.Ceil(duration / 6)))
		j.progress.update(packagingStage, 0, 1)
	}
	runMux := func(muxArgs []string) error {
		cmd := tool(ctx, "ffmpeg", muxArgs...)
		var diagnostic muxDiagnostic
		cmd.Stderr = &diagnostic
		if cmd.Run() == nil {
			return nil
		}
		err := diagnostic.failure(plan)
		if err == processing {
			return processingAt(diagnostic.site())
		}
		return err
	}
	if err := runMux(args); err != nil {
		// Some WEB-DLs (e.g. Peacock ad-splices) carry a duplicate video DTS that
		// fails strict fMP4 muxing; retry once nudging only non-monotonic video DTS.
		var fd *failureDetail
		if errors.As(err, &fd) && fd.Site == "mux.timestamps" {
			if e = os.RemoveAll(out); e != nil {
				return e
			}
			if e = os.MkdirAll(out, 0700); e != nil {
				return e
			}
			retryArgs := make([]string, 0, len(args)+2)
			for i, a := range args {
				retryArgs = append(retryArgs, a)
				if i > 0 && args[i-1] == "-c:v" && a == "copy" {
					retryArgs = append(retryArgs, "-bsf:v", `setts=dts=if(eq(N\,0)\,DTS\,if(lte(DTS\,PREV_OUTDTS)\,PREV_OUTDTS+1\,DTS))`)
				}
			}
			if err2 := runMux(retryArgs); err2 != nil {
				return err2
			}
		} else {
			return err
		}
	}
	var raslSkips int
	if video.Codec == "hevc" {
		raslSkips, e = mergeRASLSegments(out)
		if e != nil {
			return e
		}
	}
	if _, e = files(out, duration); e != nil {
		return e
	}
	j.progress.update(packagingStage, 1, 1)
	packaged, e := probePackage(ctx, out, &plan)
	if e != nil {
		return e
	}
	// Keep ffprobe's streams array intact for existing readers.
	var metadata map[string]json.RawMessage
	if json.Unmarshal(raw, &metadata) != nil {
		return processingAt("package.metadata_json")
	}
	var format map[string]json.RawMessage
	if json.Unmarshal(metadata["format"], &format) != nil {
		return processingAt("package.format_json")
	}
	format["filename"], _ = json.Marshal(filename)
	metadata["format"], _ = json.Marshal(format)
	metadata["video_duration"], _ = json.Marshal(duration)
	metadata["stream_selection"], _ = json.Marshal(plan)
	metadata["rasl_skips"], _ = json.Marshal(raslSkips)
	metadata["probe"], e = json.Marshal(packaged)
	if e != nil {
		return processingAt("package.probe_encode")
	}
	raw, e = json.Marshal(metadata)
	if e != nil {
		return processingAt("package.metadata_encode")
	}
	if e = os.WriteFile(out+"/package.json", raw, 0600); e != nil {
		return e
	}
	return nil
}
func files(dir string, duration float64) ([]string, error) {
	b, e := os.ReadFile(dir + "/playlist.m3u8")
	if e != nil {
		return nil, e
	}
	names := []string{"init.mp4"}
	var total float64
	var count int
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "#EXTINF:") {
			d, e := strconv.ParseFloat(strings.TrimSuffix(line[8:], ","), 64)
			if e != nil || !(d > 0 && d <= 86400) {
				return nil, processingAt("playlist.segment_duration")
			}
			total += d
			count++
		}
		if line != "" && line[0] != '#' {
			if line != fmt.Sprintf("seg%05d.m4s", len(names)-1) {
				return nil, processingAt("playlist.segment_name")
			}
			names = append(names, line)
		}
	}
	if !strings.Contains(string(b), "#EXT-X-MAP:URI=\"init.mp4\"") || !strings.HasSuffix(strings.TrimSpace(string(b)), "#EXT-X-ENDLIST") || count == 0 || count != len(names)-1 {
		return nil, processingAt("playlist.structure")
	}
	if math.Abs(total-duration) > 1 {
		return nil, &failureDetail{cause: processing, Site: "playlist.duration", ExpectedSeconds: duration, PlaylistSeconds: total, Segments: count}
	}
	return append(names, "playlist.m3u8", "package.json"), nil
}
func (j job) media(ctx context.Context, src string) (string, error) {
	out := j.dir + "/package"
	var e error
	if src != "" {
		if e = os.RemoveAll(out); e != nil {
			return "", e
		}
		if e = j.stage("package"); e != nil {
			return "", e
		}
		st, e := os.Stat(src)
		if e != nil {
			return "", e
		}
		if e = disk(max(st.Size(), j.contentBytes)); e != nil {
			return "", e
		}
		tmp := j.dir + "/building"
		_ = os.RemoveAll(tmp)
		e = j.packageFile(ctx, src, tmp)
		if errors.Is(e, unsupported) && strings.HasSuffix(src, ".rar") {
			_ = os.RemoveAll(tmp)
			path, member, err := extractMember(src, j.dir+"/media", max(1, j.volumes), j.sourceName, j.password)
			if err != nil {
				return "", err
			}
			if member != "" {
				j.sourceName = member
			}
			e = j.packageFile(ctx, path, tmp)
		}
		if e != nil {
			_ = os.RemoveAll(tmp)
			return "", e
		}
		if e = os.Rename(tmp, out); e != nil {
			return "", e
		}
		if e = j.seal(out); e != nil {
			return "", e
		}
	}
	m, ok, e := j.cached()
	if e != nil {
		return "", e
	}
	if !ok {
		return "", processingAt("package.cache_validation")
	}
	b, e := json.Marshal(m)
	if e != nil {
		return "", e
	}
	// Even a rebuilt package may have an earlier partial upload if a
	// checkpoint file was lost. Check before recording this transition.
	var resume bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM events WHERE job=? AND kind='upload')", j.id).Scan(&resume); err != nil {
		return "", err
	}
	if e = j.stage("upload"); e != nil {
		return "", e
	}
	c, remote, err := configuredS3Client()
	if err != nil {
		return "", newUploadFailure("", j.prefix, 0, 0, "config", err)
	}
	workers := 1
	if remote {
		defer c.http.CloseIdleConnections()
		workers = uploadWorkers()
	}
	if err := j.uploadPackage(ctx, c, out, m.Files, workers, resume); err != nil {
		return "", err
	}
	return string(b), nil
}

func uploadWorkers() int {
	n := number(os.Getenv("S3_UPLOAD_WORKERS"))
	if n < 1 {
		return 8
	}
	return int(min(n, 16))
}

func (j job) uploadPackage(ctx context.Context, c *s3Client, dir string, files []object, workers int, resume bool) error {
	var total int64
	for _, o := range files {
		total += o.Bytes
	}
	var uploaded atomic.Int64
	j.progress.update(uploading, 0, total)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	send := func(o object) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := j.active(); err != nil {
			return err
		}
		path, key := dir+"/"+o.Name, j.prefix+o.Name
		var err error
		if c != nil {
			err = uploadS3Object(ctx, c, o.Name, key, path, o.SHA256, o.Bytes, resume)
		} else {
			err = putLocal(o.Name, key, path, o.SHA256, o.Bytes)
		}
		if err != nil {
			return err
		}
		if _, err = db.Exec("INSERT OR REPLACE INTO receipts VALUES(?,?,?,?)", j.id, o.Name, o.SHA256, o.Bytes); err != nil {
			return err
		}
		j.progress.update(uploading, uploaded.Add(o.Bytes), total)
		return nil
	}
	// A failed object cancels its peers and drains the pool before returning.
	parallel := func(batch []object, verified func(int)) error {
		var wg sync.WaitGroup
		var next atomic.Int64
		for range min(workers, len(batch)) {
			wg.Go(func() {
				for {
					i := int(next.Add(1) - 1)
					if i >= len(batch) {
						return
					}
					if err := send(batch[i]); err != nil {
						cancel(err)
						return
					}
					if verified != nil {
						verified(i)
					}
				}
			})
		}
		wg.Wait()
		return context.Cause(ctx)
	}
	// seal puts sidecars before init, followed by numbered segments and
	// finally the playlist and package metadata. Local sinks stay manifest-last.
	init, split := -1, len(files)
	for i, o := range files {
		if o.Name == "init.mp4" {
			init = i
		}
		if o.Name == "playlist.m3u8" || o.Name == "package.json" {
			split = i
			break
		}
	}
	const start = 10
	totalSegments := split - init - 1
	early := j.remote && j.progress != nil && c != nil && init >= 0 && totalSegments > start && split+2 == len(files)
	end := split
	if early {
		end = init + 1 + start
		j.progress.preview.Store(nil)
	}
	if err := parallel(files[:end], nil); err != nil {
		return err
	}
	for _, o := range files[split:] {
		if err := send(o); err != nil {
			return err
		}
	}
	if early {
		// The complete playlist stays private. Rutter truncates it at this
		// watermark until the normal, fenced final commit publishes the package.
		publish := func(n int) { j.progress.preview.Store(&preview{Prefix: j.prefix, Ready: n, Total: totalSegments}) }
		publish(start)
		var mu sync.Mutex
		ready := make([]bool, split-end)
		cursor := 0
		err := parallel(files[end:split], func(i int) {
			mu.Lock()
			defer mu.Unlock()
			ready[i] = true
			if i != cursor {
				return
			}
			for cursor < len(ready) && ready[cursor] {
				cursor++
			}
			publish(start + cursor)
		})
		if err != nil {
			j.progress.preview.Store(nil)
			return err
		}
	}
	return context.Cause(ctx)
}

func contentTypeForPath(path string) string {
	ct := map[string]string{
		".vtt":  "text/vtt",
		".mp4":  "video/mp4",
		".m4s":  "video/iso.segment",
		".json": "application/json",
		".m3u8": "application/vnd.apple.mpegurl",
	}[filepath.Ext(path)]
	if ct == "" {
		return "application/octet-stream"
	}
	return ct
}

func putLocal(name, key, path, digest string, size int64) error {
	f, e := os.Open(path)
	if e != nil {
		return newUploadFailure(name, key, size, 1, "local_open", e)
	}
	defer f.Close()
	dst := "objects/" + key
	if hash, n, e := fileSHA256(dst); e == nil && hash == digest && n == size {
		return nil
	}
	if e = os.MkdirAll(filepath.Dir(dst), 0700); e != nil {
		return newUploadFailure(name, key, size, 1, "local_mkdir", e)
	}
	tmpPath := dst + ".tmp"
	tmp, e := os.Create(tmpPath)
	if e != nil {
		return newUploadFailure(name, key, size, 1, "local_create", e)
	}
	_, e = io.Copy(tmp, f)
	if e == nil {
		e = tmp.Sync()
	}
	ce := tmp.Close()
	if e != nil || ce != nil {
		os.Remove(tmpPath)
		if e == nil {
			e = ce
		}
		return newUploadFailure(name, key, size, 1, "local_write", e)
	}
	if hash, n, e := fileSHA256(tmpPath); e != nil || hash != digest || n != size {
		os.Remove(tmpPath)
		if e == nil {
			e = errors.New("local upload checksum or size mismatch")
		}
		return newUploadFailure(name, key, size, 1, "local_verify", e)
	}
	if e = os.Rename(tmpPath, dst); e != nil {
		os.Remove(tmpPath)
		return newUploadFailure(name, key, size, 1, "local_rename", e)
	}
	return nil
}

func putS3(ctx context.Context, c *s3Client, name, key, path, digest string, size int64) error {
	return uploadS3Object(ctx, c, name, key, path, digest, size, true)
}

func uploadS3Object(ctx context.Context, c *s3Client, name, key, path, digest string, size int64, resume bool) error {
	f, e := os.Open(path)
	if e != nil {
		return newUploadFailure(name, key, size, 0, "open", e)
	}
	defer f.Close()

	// A newly sealed attempt owns a fresh prefix. Only a previously sealed
	// package can have objects from an interrupted upload.
	if resume {
		// Any error here (404 or transient) simply falls through to PUT.
		if n, h, e := c.head(ctx, key); e == nil && n == size && h == digest {
			return nil
		}
	}
	ct := contentTypeForPath(path)
	objURL := c.objectURL(key)

	var lastErr error
	var putAttempts int
	for attempt := 1; attempt <= maxUploadAttempts; attempt++ {
		putAttempts = attempt
		if _, e := f.Seek(0, io.SeekStart); e != nil {
			return newUploadFailure(name, key, size, attempt, "seek", e)
		}
		req, e := http.NewRequestWithContext(ctx, http.MethodPut, objURL, io.NopCloser(f))
		if e != nil {
			return newUploadFailure(name, key, size, attempt, "request", errors.New("S3 PUT: invalid request URL"))
		}
		req.ContentLength = size
		req.Header.Set("Content-Type", ct)
		c.sign(req, digest, map[string]string{"x-amz-meta-sha256": digest})
		resp, e := c.do(req)
		if e == nil {
			// Drain small response body so the HTTP/1.1 connection can be reused.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			lastErr = nil
			break
		}
		lastErr = e
		if !isRetryableUploadErr(e) || attempt == maxUploadAttempts {
			return newUploadFailure(name, key, size, attempt, "put", lastErr)
		}
		if se := sleepWithContext(ctx, uploadBackoff(attempt)); se != nil {
			return newUploadFailure(name, key, size, attempt, "put_backoff", se)
		}
	}

	// Verify with HEAD (retried for transient errors or brief R2 lag).
	var headErr error
	for attempt := 1; attempt <= maxUploadAttempts; attempt++ {
		n, h, e := c.head(ctx, key)
		if e == nil && n == size && h == digest {
			return nil
		}
		if e != nil {
			headErr = e
			if !isRetryableUploadErr(e) || attempt == maxUploadAttempts {
				return newUploadFailure(name, key, size, putAttempts+attempt-1, "head_verify", headErr)
			}
		} else {
			headErr = fmt.Errorf("S3 HEAD: expected %d bytes, got %d, checksum match=%t", size, n, h == digest)
			if attempt == maxUploadAttempts {
				return newUploadFailure(name, key, size, putAttempts+attempt-1, "head_verify", headErr)
			}
		}
		if se := sleepWithContext(ctx, uploadBackoff(attempt)); se != nil {
			return newUploadFailure(name, key, size, putAttempts+attempt-1, "head_backoff", se)
		}
	}
	return newUploadFailure(name, key, size, putAttempts, "head_verify", headErr)
}

func put(ctx context.Context, key, path, digest string, size int64) error {
	c, hasS3, err := configuredS3Client()
	if hasS3 {
		if err != nil {
			return newUploadFailure(filepath.Base(path), key, size, 0, "config", err)
		}
		return putS3(ctx, c, filepath.Base(path), key, path, digest, size)
	}
	return putLocal(filepath.Base(path), key, path, digest, size)
}
