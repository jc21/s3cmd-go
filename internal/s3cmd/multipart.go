package s3cmd

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	minChunkSizeMB = 5
	maxChunkSizeMB = 5 * 1024
)

type multipart struct {
	s         *s3Client
	in        *inputStream // upload from a file or stdin, or ...
	src       *s3URI       // ... copy from another object
	dst       *s3URI
	size      int64
	chunkSize int64
	id        string
	etags     []string
	remote    map[int]map[string]string // parts uploaded earlier (--continue-put)
}

// sendMultipart uploads in, or copies src, to dst in several parts.
func (s *s3Client) sendMultipart(
	in *inputStream,
	src *s3URI,
	h headers,
	dst *s3URI,
	size int64,
	extraLabel string,
) (*response, error) {
	start := time.Now()
	m := &multipart{s: s, in: in, src: src, dst: dst, size: size, chunkSize: int64(cfg.MultipartChunkSizeMB) * size1MB}
	if src != nil {
		m.chunkSize = int64(cfg.MultipartCopyChunkSizeMB) * size1MB
		if size <= 0 {
			return nil, paramErr("Source size is missing for MultipartUploadCopy operation")
		}
	}
	if err := m.initiate(h); err != nil {
		return nil, err
	}
	if err := m.sendParts(extraLabel); err != nil {
		return nil, err
	}
	resp, err := m.complete()
	if err != nil {
		return nil, err
	}
	resp.elapsed = time.Since(start).Seconds()
	resp.size = size
	resp.speed = transferSpeed(size, resp.elapsed)
	if len(resp.data) > 0 {
		root, err := rootTagName(resp.data)
		if err != nil {
			return nil, err
		}
		if root == tagError { // happens with status 200, too
			return nil, uploadErr("%s", xmlText(resp.data, "Message"))
		}
	}
	return resp, nil
}

func (m *multipart) initiate(h headers) error {
	m.id = cfg.UploadID
	if m.id == "" && cfg.PutContinue {
		var err error
		if m.id, err = m.findUpload(); err != nil {
			return err
		}
	}
	if m.id == "" {
		resp, err := m.s.send(m.s.uriRequest("POST", m.dst, reqOpts{headers: h, params: param("uploads")}))
		if err != nil {
			return err
		}
		if m.id, err = getTextFromXML(resp.data, "UploadId"); err != nil {
			return err
		}
	}
	if m.id == "" {
		return paramErr("Attempting to use a multipart upload that has not been initiated.")
	}
	return nil
}

// findUpload looks for an unfinished upload of the same object.
func (m *multipart) findUpload() (string, error) {
	uploads, err := m.s.listMultipartUploads(m.dst)
	if err != nil {
		return "", err
	}
	found := ""
	for _, u := range uploads {
		id, ok1 := u["UploadId"]
		key, ok2 := u["Key"]
		if !ok1 || !ok2 {
			continue
		}
		infof("mp_path: %s, object: %s", key, m.dst.object)
		if key != m.dst.object {
			continue
		}
		if found != "" {
			return "", valueErr("More than one UploadId for URI %s.  Disable multipart upload, or use\n %s multipart %s\n"+
				"to list the Ids, then pass a unique --upload-id into the put command.", m.dst, os.Args[0], m.dst)
		}
		found = id
	}
	return found, nil
}

func (m *multipart) loadRemoteParts() error {
	m.remote = map[int]map[string]string{}
	if !cfg.PutContinue {
		return nil
	}
	parts, err := m.s.listParts(m.dst, m.id)
	if err != nil {
		return err
	}
	for _, p := range parts {
		n, err := strconv.Atoi(p["PartNumber"])
		_, hasTag := p["ETag"]
		_, hasSize := p["Size"]
		if err == nil && hasTag && hasSize {
			m.remote[n] = p
		}
	}
	return nil
}

func (m *multipart) sendParts(extraLabel string) error {
	if err := m.loadRemoteParts(); err != nil {
		return err
	}
	if extraLabel != "" {
		extraLabel = " " + extraLabel
	}
	filename := ""
	if m.src != nil {
		filename = m.src.uri()
	} else {
		filename = m.in.name
	}
	l := labels{source: filename, destination: m.dst.uri()}
	seq := 1
	hint := func() {
		abort := "to abort the upload, or"
		if m.size == 0 {
			abort = "to abort, or"
		}
		errorf(
			"\nUpload of '%s' part %d failed. Use\n  %s abortmp %s %s\n%s\n  %s --upload-id %s put ...\nto continue the upload.",
			filename,
			seq,
			os.Args[0],
			m.dst,
			m.id,
			abort,
			os.Args[0],
			m.id,
		)
	}
	restore := onInterrupt(hint)
	defer restore()
	send := func(size int64, count string, fn func() (string, error)) error {
		n, unit := formatSizeInt(size, true)
		l.extra = fmt.Sprintf("[part %d of %s, %d%sB]%s", seq, count, n, unit, extraLabel)
		etag, err := fn()
		if err != nil {
			hint()
			return err
		}
		m.etags = append(m.etags, etag)
		seq++
		return nil
	}

	if m.size > 0 {
		parts := (m.size + m.chunkSize - 1) / m.chunkSize
		debugf("MultiPart: Uploading %s in %d parts", filename, parts)
		for off := int64(0); off < m.size; off += m.chunkSize {
			n := min(m.size-off, m.chunkSize)
			err := send(n, strconv.FormatInt(parts, 10), func() (string, error) {
				if m.src != nil {
					return m.copyPart(seq, off, n, l)
				}
				return m.uploadPart(seq, m.in.at, off, n, l)
			})
			if err != nil {
				return err
			}
		}
	} else {
		debugf("MultiPart: Uploading from %s", filename)
		for {
			// Grows with the input, so small streams don't need a whole chunk
			var b bytes.Buffer
			n, err := io.CopyN(&b, m.in.seq, m.chunkSize)
			if err != nil && err != io.EOF {
				return err
			}
			if n == 0 {
				break
			}
			err = send(n, "-", func() (string, error) {
				return m.uploadPart(seq, bytes.NewReader(b.Bytes()), 0, n, l)
			})
			if err != nil {
				return err
			}
		}
	}
	debugf("MultiPart: Upload finished: %d parts", seq-1)
	return nil
}

func (m *multipart) partParams(seq int) map[string]string {
	return map[string]string{"partNumber": strconv.Itoa(seq), paramUploadID: m.id}
}

func (m *multipart) uploadPart(seq int, data io.ReaderAt, off, size int64, l labels) (string, error) {
	debugf("Uploading part %d of %s (%d bytes)", seq, pyRepr(m.id), size)
	if st := m.remote[seq]; st != nil {
		remoteSize, _ := strconv.ParseInt(st["Size"], 10, 64)
		if remoteSize == size {
			sum, err := md5Section(data, off, size)
			if err != nil {
				return "", err
			}
			remoteSum := unquoteETag(st["ETag"])
			if sum == remoteSum {
				warningf("MultiPart: size and md5sum match for %s part %d, skipping.", m.dst, seq)
				return st["ETag"], nil
			}
			warningf("MultiPart: checksum (%s vs %s) does not match for %s part %d, reuploading.", remoteSum, sum, m.dst, seq)
		} else {
			warningf("MultiPart: size (%d vs %d) does not match for %s part %d, reuploading.", remoteSize, size, m.dst, seq)
		}
	}
	h := headers{hdrContentLength: strconv.FormatInt(size, 10)}
	r := m.s.uriRequest("PUT", m.dst, reqOpts{headers: h, params: m.partParams(seq)})
	resp, err := m.s.sendFile(r, m.in.name, data, off, size, l)
	if err != nil {
		return "", err
	}
	return unquoteETag(resp.headers["etag"]), nil
}

func (m *multipart) copyPart(seq int, off, size int64, l labels) (string, error) {
	debugf("Copying part %d of %s (%d bytes)", seq, pyRepr(m.id), size)
	h := headers{
		"x-amz-copy-source":       copySource(m.src),
		"x-amz-copy-source-range": fmt.Sprintf("bytes=%d-%d", off, off+size-1),
	}
	l.action = "remote copy"
	p := newProgress(l, size)
	if p == nil {
		infof("Sending slow request, please wait...")
	}
	resp, err := m.s.send(m.s.uriRequest("PUT", m.dst, reqOpts{headers: h, params: m.partParams(seq)}))
	if err != nil {
		p.done("failed")
		return "", err
	}
	p.add(size)
	p.done("done")
	return getTextFromXML(resp.data, "ETag")
}

func (m *multipart) complete() (*response, error) {
	debugf("MultiPart: Completing upload: %s", m.id)
	var b strings.Builder
	b.WriteString("<CompleteMultipartUpload>")
	for i, etag := range m.etags {
		fmt.Fprintf(&b, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", i+1, etag)
	}
	b.WriteString("</CompleteMultipartUpload>")
	return m.s.send(
		m.s.uriRequest("POST", m.dst, reqOpts{body: b.String(), params: map[string]string{paramUploadID: m.id}}),
	)
}
