//nolint:goconst // test data reads best inline
package s3cmd

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const fakeOwner = "<Owner><ID>owner-id</ID><DisplayName>Olive</DisplayName></Owner>"

type fakeObject struct {
	data   []byte
	etag   string
	header map[string]string // stored with the object
}

type fakeUpload struct {
	path   string
	header map[string]string
	parts  map[int][]byte
}

// fakeS3 is a small S3 server with path style buckets. fault may answer a
// request in place of it.
type fakeS3 struct {
	mu       sync.Mutex
	buckets  map[string]bool
	objects  map[string]*fakeObject // "bucket/key"
	settings map[string]string      // "bucket/key?acl" etc.
	uploads  map[string]*fakeUpload
	region   string
	pageSize int // of listings
	requests []string
	fault    func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeS3() *fakeS3 {
	return &fakeS3{
		buckets: map[string]bool{"bkt": true}, objects: map[string]*fakeObject{}, settings: map[string]string{},
		uploads: map[string]*fakeUpload{}, pageSize: 1000,
	}
}

func fakeETag(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

// sync makes sure that the server sees what the test changed, and vice versa.
func (f *fakeS3) sync() {
	f.mu.Lock()
	defer f.mu.Unlock()
}

func (f *fakeS3) put(path, data string) *fakeObject {
	o := &fakeObject{data: []byte(data), etag: fakeETag([]byte(data)), header: map[string]string{}}
	f.objects[path] = o
	return o
}

func (f *fakeS3) get(path string) string {
	if o := f.objects[path]; o != nil {
		return string(o.data)
	}
	return "<missing>"
}

func (f *fakeS3) keys() string {
	l := make([]string, 0, len(f.objects))
	for k := range f.objects {
		l = append(l, k)
	}
	slices.Sort(l)
	return strings.Join(l, " ")
}

// count returns the number of requests starting with prefix, as in "PUT /bkt".
func (f *fakeS3) count(prefix string) int {
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func fakeError(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>message of %s</Message></Error>", code, code)
}

func storedHeaders(r *http.Request) map[string]string {
	h := map[string]string{}
	for k := range r.Header {
		l := strings.ToLower(k)
		if l == "content-type" || strings.HasPrefix(l, "x-amz-meta-") ||
			in(l, "x-amz-storage-class", "x-amz-server-side-encryption", "x-amz-acl") {
			h[l] = r.Header.Get(k)
		}
	}
	return h
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	if f.fault != nil && f.fault(w, r) {
		return
	}
	path := r.URL.Path[1:]
	bucket, key, _ := strings.Cut(path, "/")
	q := r.URL.Query()
	switch {
	case bucket == "":
		f.listBuckets(w)
	case !f.buckets[bucket] && (key != "" || r.Method != http.MethodPut):
		fakeError(w, 404, "NoSuchBucket")
	case q.Has("location"):
		fmt.Fprintf(w, "<LocationConstraint>%s</LocationConstraint>", f.region)
	case q.Has("delete"):
		for _, m := range regexp.MustCompile("<Key>(.*?)</Key>").FindAllSubmatch(body, -1) {
			delete(f.objects, bucket+"/"+string(m[1]))
		}
		io.WriteString(w, "<DeleteResult/>")
	case q.Has("uploads") || q.Has("uploadId"):
		f.multipart(w, r, path, body)
	case q.Has("restore"):
		w.WriteHeader(202)
	case r.URL.RawQuery != "" && (key != "" || !slices.ContainsFunc([]string{"prefix", "delimiter", "marker", "max-keys", "allow-unordered"}, q.Has)):
		f.setting(w, r, bucket+"/"+key, body)
	case key == "":
		f.bucket(w, r, bucket)
	default:
		f.object(w, r, path, body)
	}
}

func (f *fakeS3) listBuckets(w io.Writer) {
	names := make([]string, 0, len(f.buckets))
	for b := range f.buckets {
		names = append(names, b)
	}
	slices.Sort(names)
	slices.Reverse(names)
	io.WriteString(w, "<ListAllMyBucketsResult><Buckets>")
	for _, b := range names {
		fmt.Fprintf(w, "<Bucket><Name>%s</Name><CreationDate>2020-01-02T03:04:05.000Z</CreationDate></Bucket>", b)
	}
	io.WriteString(w, "</Buckets></ListAllMyBucketsResult>")
}

// setting stores sub-resources without looking at them.
func (f *fakeS3) setting(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	name, _, _ := strings.Cut(r.URL.RawQuery, "=")
	id := path + "?" + name
	switch r.Method {
	case http.MethodPut:
		f.settings[id] = string(body)
		if in(name, "policy", "cors", "legal-hold", "retention") {
			w.WriteHeader(204)
		}
	case http.MethodDelete:
		delete(f.settings, id)
		w.WriteHeader(204)
	default:
		v, ok := f.settings[id]
		switch {
		case ok:
			io.WriteString(w, v)
		case name == "acl":
			io.WriteString(w, "<AccessControlPolicy>"+fakeOwner+"<AccessControlList/></AccessControlPolicy>")
		default:
			fakeError(w, 404, "NoSuchConfiguration")
		}
	}
}

func (f *fakeS3) bucket(w http.ResponseWriter, r *http.Request, bucket string) {
	var names []string
	for k := range f.objects {
		if n, ok := strings.CutPrefix(k, bucket+"/"); ok {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	switch r.Method {
	case http.MethodPut:
		if f.buckets[bucket] {
			fakeError(w, 409, "BucketAlreadyExists")
			return
		}
		f.buckets[bucket] = true
	case http.MethodDelete:
		if len(names) > 0 {
			fakeError(w, 409, "BucketNotEmpty")
			return
		}
		delete(f.buckets, bucket)
		w.WriteHeader(204)
	default:
		f.list(w, r, bucket, names)
	}
}

func (f *fakeS3) list(w io.Writer, r *http.Request, bucket string, names []string) {
	q := r.URL.Query()
	limit := f.pageSize
	if n, err := strconv.Atoi(q.Get("max-keys")); err == nil {
		limit = min(limit, n)
	}
	var b strings.Builder
	n, last, truncated := 0, "", false // last includes the common prefixes
	seen := map[string]bool{}
	for _, k := range names {
		if !strings.HasPrefix(k, q.Get("prefix")) || k <= q.Get("marker") {
			continue
		}
		entry, isPrefix := k, false
		if d := q.Get("delimiter"); d != "" {
			if i := strings.Index(k[len(q.Get("prefix")):], d); i >= 0 {
				entry, isPrefix = k[:len(q.Get("prefix"))+i+1], true
			}
		}
		if seen[entry] || entry <= q.Get("marker") {
			continue
		}
		if n == limit {
			truncated = true
			break
		}
		n++
		seen[entry], last = true, entry
		if isPrefix {
			fmt.Fprintf(&b, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", entry)
			continue
		}
		o := f.objects[bucket+"/"+k]
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><LastModified>2020-01-01T00:00:00.000Z</LastModified>"+
			"<ETag>\"%s\"</ETag><Size>%d</Size><StorageClass>STANDARD</StorageClass></Contents>",
			xmlTextEsc.Replace(k), o.etag, len(o.data))
	}
	fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%t</IsTruncated>", truncated)
	if truncated {
		fmt.Fprintf(w, "<NextMarker>%s</NextMarker>", last)
	}
	io.WriteString(w, b.String()+"</ListBucketResult>")
}

func (f *fakeS3) multipart(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	q := r.URL.Query()
	id := q.Get("uploadId")
	up := f.uploads[id]
	switch {
	case q.Has("uploads") && r.Method == http.MethodPost:
		id = fmt.Sprintf("upload-%d", len(f.uploads)+1)
		f.uploads[id] = &fakeUpload{path: path, header: storedHeaders(r), parts: map[int][]byte{}}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case q.Has("uploads"):
		io.WriteString(w, "<ListMultipartUploadsResult>")
		for id, u := range f.uploads {
			_, key, _ := strings.Cut(u.path, "/")
			fmt.Fprintf(w, "<Upload><Key>%s</Key><UploadId>%s</UploadId><Initiated>2020-01-01</Initiated></Upload>", key, id)
		}
		io.WriteString(w, "</ListMultipartUploadsResult>")
	case up == nil:
		fakeError(w, 404, "NoSuchUpload")
	case r.Method == http.MethodPut:
		n, _ := strconv.Atoi(q.Get("partNumber"))
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			var from, to int
			fmt.Sscanf(r.Header.Get("X-Amz-Copy-Source-Range"), "bytes=%d-%d", &from, &to)
			up.parts[n] = f.objects[src[1:]].data[from : to+1]
			fmt.Fprintf(w, "<CopyPartResult><ETag>%s</ETag></CopyPartResult>", fakeETag(up.parts[n]))
			return
		}
		up.parts[n] = body
		w.Header().Set("ETag", `"`+fakeETag(body)+`"`)
	case r.Method == http.MethodPost:
		var data []byte
		for i := 1; i <= len(up.parts); i++ {
			data = append(data, up.parts[i]...)
		}
		f.objects[path] = &fakeObject{data: data, etag: fmt.Sprintf("%s-%d", fakeETag(data), len(up.parts)), header: up.header}
		delete(f.uploads, id)
		io.WriteString(w, "<CompleteMultipartUploadResult/>")
	case r.Method == http.MethodDelete:
		delete(f.uploads, id)
		w.WriteHeader(204)
	default:
		io.WriteString(w, "<ListPartsResult>")
		for i := 1; i <= 100; i++ {
			if p, ok := up.parts[i]; ok {
				fmt.Fprintf(w, "<Part><PartNumber>%d</PartNumber><LastModified>2020-01-01</LastModified><ETag>\"%s\"</ETag><Size>%d</Size></Part>",
					i, fakeETag(p), len(p))
			}
		}
		io.WriteString(w, "</ListPartsResult>")
	}
}

func (f *fakeS3) object(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	switch r.Method {
	case http.MethodPut:
		h := storedHeaders(r)
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			from := f.objects[strings.TrimPrefix(src, "/")]
			if from == nil {
				fakeError(w, 404, "NoSuchKey")
				return
			}
			if r.Header.Get("X-Amz-Metadata-Directive") == "COPY" {
				h = from.header
			}
			f.objects[path] = &fakeObject{data: from.data, etag: fakeETag(from.data), header: h}
			io.WriteString(w, "<CopyObjectResult/>")
			return
		}
		f.put(path, string(body)).header = h
		w.Header().Set("ETag", `"`+fakeETag(body)+`"`)
	case http.MethodDelete:
		delete(f.objects, path)
		w.WriteHeader(204)
	default:
		o := f.objects[path]
		if o == nil {
			fakeError(w, 404, "NoSuchKey")
			return
		}
		for k, v := range o.header {
			w.Header().Set(k, v)
		}
		w.Header().Set("ETag", `"`+o.etag+`"`)
		w.Header().Set("Last-Modified", "Wed, 01 Jan 2020 00:00:00 GMT")
		data := o.data
		status := 200
		if from, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok {
			n, _ := strconv.Atoi(strings.TrimSuffix(from, "-"))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(data)-1, len(data)))
			data, status = data[n:], 206
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(status)
		w.Write(data)
	}
}
