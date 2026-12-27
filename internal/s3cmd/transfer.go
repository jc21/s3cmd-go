package s3cmd

import (
	"bytes"
	"errors"
	"hash"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// inputStream is something to upload: a file, or stdin.
type inputStream struct {
	name string
	at   io.ReaderAt // nil for stdin
	seq  io.Reader   // stdin
}

func unquoteETag(s string) string { return strings.Trim(s, `"'`) }

func (s *s3Client) objectPut(filename string, u *s3URI, extra headers, extraLabel string) (*response, error) {
	if err := checkS3Type(u); err != nil {
		return nil, err
	}
	src := &inputStream{name: filename}
	var size int64
	isDirectory := false
	if filename == "-" {
		src.name, src.seq = "<stdin>", os.Stdin
	} else {
		st, err := statFile(filename)
		if err != nil {
			return nil, fileErr("%s", ioReason(err))
		}
		switch {
		case st.isDir():
			isDirectory = true // stored as an empty object
			src.at = bytes.NewReader(nil)
		case !st.isRegular():
			return nil, fileErr("Not a regular file")
		default:
			f, err := openLocal(filename)
			if err != nil {
				return nil, fileErr("%s", ioReason(err))
			}
			defer closeQuietly(f)
			src.at, size = f, st.size
		}
	}

	h := extra.clone()
	setEncryptionHeaders(h)
	ct, err := contentType(filename, isDirectory)
	if err != nil {
		return nil, err
	}
	h[hdrContentType] = ct
	if isPublic() {
		h["x-amz-acl"] = aclPublicRead
	}
	h["x-amz-storage-class"] = storageClass()

	if !cfg.EnableMultipart && src.seq != nil {
		return nil, paramErr("Multi-part upload is required to upload from stdin")
	}
	chunk := int64(cfg.MultipartChunkSizeMB) * size1MB
	if cfg.EnableMultipart && (size > chunk || src.seq != nil) {
		if size > int64(cfg.MultipartMaxChunks)*chunk {
			return nil, paramErr("Chunk size %d MB results in more than %d chunks. Please increase --multipart-chunk-size-mb",
				cfg.MultipartChunkSizeMB, cfg.MultipartMaxChunks)
		}
		return s.sendMultipart(src, nil, h, u, size, extraLabel)
	}

	if cfg.PutContinue {
		if skip, err := s.alreadyUploaded(src, u, size); skip || err != nil {
			return nil, err
		}
	}
	h[hdrContentLength] = strconv.FormatInt(size, 10)
	r := s.uriRequest("PUT", u, reqOpts{headers: h})
	return s.sendFile(r, src.name, src.at, 0, size, labels{source: filename, destination: u.uri(), extra: extraLabel})
}

// alreadyUploaded implements --continue-put for single part uploads.
func (s *s3Client) alreadyUploaded(src *inputStream, u *s3URI, size int64) (bool, error) {
	info, err := s.objectInfo(u)
	if err != nil {
		if errors.Is(err, errInterrupted) {
			return false, err
		}
		return false, nil
	}
	remoteSize, _ := strconv.ParseInt(info.headers[hdrContentLength], 10, 64)
	remoteSum := unquoteETag(info.headers["etag"])
	if remoteSize != size {
		warningf("MultiPart: size (%d vs %d) does not match for %s, reuploading.", remoteSize, size, u)
		return false, nil
	}
	sum, err := md5Section(src.at, 0, size)
	if err != nil {
		return false, err
	}
	if sum == remoteSum {
		warningf("Put: size and md5sum match for %s, skipping.", u)
		return true, nil
	}
	warningf("MultiPart: checksum (%s vs %s) does not match for %s, reuploading.", remoteSum, sum, u)
	return false, nil
}

// uploadBody feeds the transport with file data. The transport may still be
// reading when it reports a failure, hence the lock and the closed flag: a
// retry must not start before the previous reader is really gone.
type uploadBody struct {
	mu         sync.Mutex
	r          *io.SectionReader
	left       int64
	md5        hash.Hash
	progress   *progress
	throttle   float64 // seconds to sleep after each chunk
	chunkLeft  int64
	chunkStart time.Time
	started    bool
	closed     bool
	err        error // local problem that makes a retry pointless
}

func (b *uploadBody) pause() {
	if b.chunkLeft > 0 {
		return
	}
	chunk := int64(max(cfg.SendChunk, 1))
	if b.started {
		wait := b.throttle
		if cfg.LimitRate > 0 {
			expected := float64(chunk) / float64(cfg.LimitRate)
			wait = max(wait, expected-time.Since(b.chunkStart).Seconds())
		}
		if wait = min(wait, float64(cfg.ThrottleMax)); wait > 0 {
			sleep(time.Duration(wait * float64(time.Second)))
		}
	}
	b.chunkLeft, b.chunkStart = chunk, time.Now()
}

func (b *uploadBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	b.pause() // only ever called from one goroutine at a time
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, os.ErrClosed
	}
	b.started = true
	n, err := b.r.Read(p[:min(int64(len(p)), b.chunkLeft, b.left)])
	if n > 0 {
		b.md5.Write(p[:n])
		b.progress.add(int64(n))
		b.left -= int64(n)
		b.chunkLeft -= int64(n)
		return n, nil
	}
	if err == nil {
		return 0, nil
	}
	if err == io.EOF {
		err = fileErr("File smaller than expected. Was the file truncated?")
	}
	b.err = err
	return 0, err
}

func (b *uploadBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

// sendFile uploads size bytes of data starting at offset.
func (s *s3Client) sendFile(
	r *s3Request,
	filename string,
	data io.ReaderAt,
	offset, size int64,
	l labels,
) (*response, error) {
	retries := cfg.MaxRetries
	throttle := 0.0
	useExpect := cfg.UseHTTPExpect && size > 0
	l.action = "upload"
	for {
		s.updateRegion(r)
		p := newProgress(l, size)
		if p == nil {
			infof("Sending file '%s', please wait...", filename)
		}
		start := time.Now()
		sum, err := sha256Section(data, offset, size)
		if err != nil {
			return nil, err
		}
		r.payloadHash = sum
		useExpect = useExpect && !s.expectContinueNotSupported
		delete(r.headers, "expect")
		if useExpect {
			r.headers["expect"] = "100-continue"
		}
		w := r.prepare()
		body := &uploadBody{
			r:        io.NewSectionReader(data, offset, size),
			left:     size,
			md5:      newMD5(),
			progress: p,
			throttle: throttle,
		}
		w.body, w.size = body, size
		if useExpect {
			w.got100 = new(atomic.Bool)
		}
		resp, err := roundTrip(w)
		if err == nil {
			err = resp.readAll()
		}
		closeQuietly(body)
		body.mu.Lock() // synchronises with the last Read
		bodyErr, started, computed := body.err, body.started, hexSum(body.md5.Sum(nil))
		body.mu.Unlock()

		if useExpect && started && !w.got100.Load() {
			warningf(
				"HTTP Expect Continue feature disabled because of no reply of the server in %.2fs.",
				expectContinueTimeout.Seconds(),
			)
			s.expectContinueNotSupported = true
		}
		if err != nil {
			p.done("failed")
			if bodyErr != nil {
				return nil, bodyErr
			}
			if err := uploadInterrupted(r, filename, err, retries, started); err != nil {
				return nil, err
			}
			waitRetry(retries)
			retries--
			continue
		}
		debugf("Response:\n%s", resp)
		resp.size = size
		resp.elapsed = time.Since(start).Seconds()
		resp.speed = transferSpeed(size, resp.elapsed)
		p.add(0)
		p.done("done")

		if resend, err := s.handleRejection(r, resp); err != nil {
			return nil, err
		} else if resend {
			retries, throttle = cfg.MaxRetries, 0
			continue
		}
		if resp.status == 417 && retries > 0 {
			// Expect: 100-continue not supported by proxy or server
			s.expectContinueNotSupported = true
			retries--
			continue
		}
		if resp.status < 200 || resp.status > 299 {
			e := newS3Error(resp)
			if !uploadRetriable(e) {
				return nil, e
			}
			if resp.status == 503 || resp.status == 429 {
				throttle = max(throttle*5, 0.01)
			}
			if retries <= 0 {
				warningf("Too many failures. Giving up on '%s'", filename)
				return nil, uploadErr("%s", e)
			}
			warningf("Upload failed: %s (%s)", r.quotedURI(), e)
			if throttle > 0 {
				warningf("Retrying on lower speed (throttle=%0.2f)", throttle)
			}
			waitRetry(retries)
			retries--
			continue
		}

		received := unquoteETag(resp.headers["etag"])
		debugf("MD5 sums: computed=%s, received=%s", computed, received)
		// With KMS encryption the ETag is not the MD5 of the data
		if !strings.Contains(received, "-") && received != computed &&
			resp.headers["x-amz-server-side-encryption"] != sseKMS {
			warningf("MD5 Sums don't match!")
			if retries <= 0 {
				warningf("Too many failures. Giving up on '%s'", filename)
				return nil, uploadErr("MD5 sums of sent and received files don't match!")
			}
			warningf("Retrying upload of %s", filename)
			retries--
			continue
		}
		return resp, nil
	}
}

// uploadRetriable tells if an error response to an upload may be temporary.
func uploadRetriable(e *s3Error) bool {
	if e.status >= 500 {
		return e.status != 507 // InsufficientStorage, from S3 lookalikes
	}
	return e.status == 429 || e.status >= 400 && retriable(e.code)
}

// uploadInterrupted handles an upload that ended without a response. It
// returns nil if it should be tried again.
func uploadInterrupted(r *s3Request, filename string, err error, retries int, started bool) error {
	switch {
	case errors.Is(err, errInterrupted) || isErr[*valueError](err):
		return err
	case retries <= 0:
		debugf("Giving up on '%s' %s", filename, pyErr(err))
		return uploadErr("Upload failed for: %s", r.quotedURI())
	case started:
		warningf("Upload failed: %s (%s)", r.quotedURI(), pyErr(err))
	default:
		warningf("Retrying failed request: %s (%s)", r.quotedURI(), pyErr(err))
	}
	return nil
}

// outputStream is the destination of a download.
type outputStream struct {
	name string
	w    io.Writer
}

// Write passes data on. If it is for stdout and the reader went away, end
// the program quietly.
func (o *outputStream) Write(p []byte) (int, error) {
	n, err := o.w.Write(p)
	if err != nil && o.w == io.Writer(os.Stdout) && errors.Is(err, syscall.EPIPE) {
		os.Exit(exIOErr)
	}
	return n, err
}

func (s *s3Client) objectGet(
	u *s3URI,
	out *outputStream,
	destName string,
	start int64,
	extraLabel string,
) (*response, error) {
	if err := checkS3Type(u); err != nil {
		return nil, err
	}
	r := s.uriRequest("GET", u, reqOpts{})
	return s.recvFile(r, out, labels{action: "download", source: u.uri(), destination: destName, extra: extraLabel}, start)
}

func (s *s3Client) recvFile(r *s3Request, out *outputStream, l labels, start int64) (*response, error) {
	retries := cfg.MaxRetries
	for {
		s.updateRegion(r)
		w := r.prepare()
		p := newProgress(l, 0)
		if p == nil {
			infof("Receiving file '%s', please wait...", out.name)
		}
		began := time.Now()
		if start > 0 {
			debugf("Requesting Range: %d .. end", start)
			w.headers = w.headers.clone() // the range must not be signed
			w.headers["range"] = "bytes=" + strconv.FormatInt(start, 10) + "-"
		}
		retryOrFail := func(err error) error {
			p.done("failed")
			if errors.Is(err, errInterrupted) || isErr[*valueError](err) {
				return err
			}
			if retries <= 0 {
				return downloadErr("Download failed for: %s", r.quotedURI())
			}
			warningf("Retrying failed request: %s (%s)", r.quotedURI(), pyErr(err))
			waitRetry(retries)
			retries--
			return nil
		}
		resp, err := roundTrip(w)
		if err != nil {
			if isFatalNetError(err) {
				p.done("failed")
				return nil, err
			}
			if err := retryOrFail(err); err != nil {
				return nil, err
			}
			continue
		}
		debugf("Response:\n%s", resp)

		if resp.status < 200 || resp.status > 299 {
			_ = resp.readAll() // the status is what matters
			if resend, err := s.handleRejection(r, resp); err != nil {
				return nil, err
			} else if resend {
				retries = cfg.MaxRetries
				continue
			}
			e := newS3Error(resp)
			if resp.status != 429 && resp.status != 503 {
				return nil, e
			}
			if retries <= 0 {
				warningf("Too many failures. Giving up on '%s'", r.quotedURI())
				return nil, downloadErr("Download failed for: %s", r.quotedURI())
			}
			warningf("Retrying failed request: %s (%s)", r.quotedURI(), e)
			waitRetry(retries)
			retries--
			continue
		}

		length, err := strconv.ParseInt(resp.headers[hdrContentLength], 10, 64)
		if err != nil {
			closeQuietly(resp.stream)
			return nil, responseErr("The server did not send the size of the object")
		}
		sum := newMD5()
		pos, total := start, start+length
		p.reset(total, pos)
		readErr, writeErr := copyBody(resp.stream, out, sum, p, &pos, total)
		closeQuietly(resp.stream)
		if writeErr != nil {
			return nil, writeErr
		}
		if readErr != nil {
			if err := retryOrFail(readErr); err != nil {
				return nil, err
			}
			// Continue where it stopped
			start = pos
			continue
		}
		resp.elapsed = time.Since(began).Seconds()
		p.add(0)
		p.done("done")

		resp.size = pos
		resp.speed = transferSpeed(resp.size, resp.elapsed)
		if start > 0 {
			sum = nil // it only covers the last part
		}
		verifyDownload(resp, sum, out.name)
		return resp, nil
	}
}

// verifyDownload compares MD5 sums. sum is nil if it has to be calculated
// from the file.
func verifyDownload(resp *response, sum hash.Hash, name string) {
	expected := unquoteETag(resp.headers["etag"])
	if _, enc := resp.headers["x-amz-meta-s3tools-gpgenc"]; !enc {
		// The stored md5 of encrypted files is the one of the plain text
		if m, ok := resp.attrs["md5"]; ok {
			expected = m
		}
	}
	verifiable := !strings.Contains(expected, "-") // else from a multipart upload
	if verifiable {
		var err error
		if sum != nil {
			resp.md5 = hexSum(sum.Sum(nil))
		} else if resp.md5, err = hashFileMD5(name); err != nil {
			if !os.IsNotExist(err) {
				warningf("Unable to open file: %s: %s", name, pyErr(err))
			}
			warningf("Unable to verify MD5. Assume it matches.")
		}
	}
	computed := "None"
	if resp.md5 != "" {
		computed = resp.md5
	}
	debugf("ReceiveFile: Computed MD5 = %s", computed)
	if verifiable && resp.md5 != expected && resp.headers["x-amz-server-side-encryption"] != sseKMS {
		warningf("MD5 signatures do not match: computed=%s, received=%s", computed, expected)
	}
}

// copyBody downloads until pos reaches total. Failures to read and to write
// are told apart because only the former are worth a retry.
func copyBody(
	in io.Reader,
	out io.Writer,
	sum hash.Hash,
	p *progress,
	pos *int64,
	total int64,
) (readErr, writeErr error) {
	buf := make([]byte, max(cfg.RecvChunk, 1))
	for *pos < total {
		began := time.Now()
		chunk := min(int64(len(buf)), total-*pos)
		n, err := io.ReadFull(in, buf[:chunk])
		if n == 0 {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				err = responseErr("EOF from S3!")
			}
			if rootCtx.Err() != nil {
				err = errInterrupted
			}
			return err, nil
		}
		if cfg.LimitRate > 0 {
			expected := time.Duration(float64(chunk) / float64(cfg.LimitRate) * float64(time.Second))
			sleep(expected - time.Since(began))
		}
		if _, err := out.Write(buf[:n]); err != nil {
			return nil, err
		}
		sum.Write(buf[:n])
		*pos += int64(n)
		p.add(int64(n))
	}
	return nil, nil
}
