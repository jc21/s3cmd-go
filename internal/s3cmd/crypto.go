package s3cmd

import (
	"crypto/hmac"
	"crypto/md5"  //nolint:gosec // ETags and Content-MD5 are MD5 sums
	"crypto/sha1" //nolint:gosec // required by signature v2
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

// headers is a set of HTTP headers with lowercase names.
type headers map[string]string

func (h headers) set(k, v string) { h[strings.ToLower(k)] = v }

func (h headers) keys() []string {
	k := make([]string, 0, len(h))
	for n := range h {
		k = append(k, n)
	}
	slices.Sort(k)
	return k
}

func (h headers) clone() headers {
	c := make(headers, len(h))
	maps.Copy(c, h)
	return c
}

func (h headers) update(o headers) {
	maps.Copy(h, o)
}

func (h headers) String() string {
	p := make([]string, 0, len(h))
	for _, k := range h.keys() {
		p = append(p, pyRepr(k)+": "+pyRepr(h[k]))
	}
	return "{" + strings.Join(p, ", ") + "}"
}

// s3Quote percent-encodes every byte except the unreserved characters.
func s3Quote(s string, quoteSlashes bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' || c == '/' && !quoteSlashes {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// formatParams renders URL parameters as "?a=1&b" or "" if there are none.
// alwaysEqual adds "=" to parameters without value; limit restricts the
// output to the given names.
func formatParams(params map[string]string, alwaysEqual bool, limit []string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		if limit == nil || in(k, limit...) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	slices.Sort(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = s3Quote(k, true)
		if v := params[k]; v != "" {
			parts[i] += "=" + s3Quote(v, true)
		} else if alwaysEqual {
			parts[i] += "="
		}
	}
	return "?" + strings.Join(parts, "&")
}

func signStringV2(s string) string {
	m := hmac.New(sha1.New, []byte(cfg.SecretKey))
	m.Write([]byte(s))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

var v2Subresources = []string{"acl", "lifecycle", "location", "logging", "notification", "partNumber", "policy",
	"requestPayment", "tagging", "torrent", paramUploadID, "uploads", "versionId", "versioning", "versions", "website",
	"delete", "cors", "restore"}

func signRequestV2(method, uri string, params map[string]string, h headers) headers {
	var s strings.Builder
	s.WriteString(method + "\n" + h["content-md5"] + "\n" + h["content-type"] + "\n" + h["date"] + "\n")
	for _, k := range h.keys() {
		if strings.HasPrefix(k, "x-amz-") || strings.HasPrefix(k, "x-emc-") {
			s.WriteString(k + ":" + h[k] + "\n")
		}
	}
	s.WriteString(s3Quote(uri, false) + formatParams(params, false, v2Subresources))
	debugf("SignHeaders: %s", pyRepr(s.String()))
	n := h.clone()
	n["authorization"] = "AWS " + cfg.AccessKey + ":" + signStringV2(s.String())
	return n
}

func signURLV2(u *s3URI, expiry string) (string, error) {
	exp, err := timeToEpoch(expiry)
	if err != nil {
		return "", err
	}
	object := s3Quote(u.object, false)
	proto := schemeHTTP
	if cfg.SignurlUseHTTPS {
		proto = schemeHTTPS
	}
	debugf("Expiry interpreted as epoch time %d", exp)
	var text strings.Builder
	fmt.Fprintf(&text, "GET\n\n\n%d\n/%s/%s", exp, u.bucket, object)
	extra, sep := "", "?"
	for _, p := range [][2]string{
		{"response-content-disposition", cfg.ContentDisposition},
		{"response-content-type", cfg.ContentType},
	} {
		if p[1] != "" {
			text.WriteString(sep + p[0] + "=" + p[1])
			extra += "&" + p[0] + "=" + s3Quote(p[1], true)
			sep = "&"
		}
	}
	debugf("Signing plaintext: %s", pyRepr(text.String()))
	sig := s3Quote(signStringV2(text.String()), true)
	debugf("Urlencoded signature: %s", sig)
	url := proto + "://"
	if bucketDNSSupport(cfg.HostBucket, u.bucket) {
		url += u.bucket + "." + cfg.HostBase + "/" + object
	} else {
		url += cfg.HostBase + "/" + u.bucket + "/" + object
	}
	return url + fmt.Sprintf("?AWSAccessKeyId=%s&Expires=%d&Signature=%s", cfg.AccessKey, exp, sig) + extra, nil
}

func hmac256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// Replaced by tests.
var (
	timeNow = time.Now
	sleep   = time.Sleep
)

func signRequestV4(
	method, host, uri string,
	params map[string]string,
	region string,
	h headers,
	payloadHash string,
) headers {
	now := timeNow().UTC()
	amzdate, datestamp := now.Format("20060102T150405Z"), now.Format("20060102")

	n := h.clone()
	delete(n, "authorization")
	n["x-amz-content-sha256"] = payloadHash
	n["x-amz-date"] = amzdate

	canon := n.clone()
	canon["host"] = host
	names := canon.keys()
	var ch strings.Builder
	for _, k := range names {
		ch.WriteString(k + ":" + strings.TrimSpace(canon[k]) + "\n")
	}
	debugf("canonical_headers = %s", ch.String())
	signed := strings.Join(names, ";")

	creq := method + "\n" + s3Quote(uri, false) + "\n" + strings.TrimPrefix(formatParams(params, true, nil), "?") + "\n" +
		ch.String() + "\n" + signed + "\n" + payloadHash
	debugf("Canonical Request:\n%s\n----------------------", creq)

	scope := datestamp + "/" + region + "/s3/aws4_request"
	sts := "AWS4-HMAC-SHA256\n" + amzdate + "\n" + scope + "\n" + sha256Hex([]byte(creq))
	key := hmac256(hmac256(hmac256(hmac256([]byte("AWS4"+cfg.SecretKey), datestamp), region), "s3"), "aws4_request")
	n["authorization"] = "AWS4-HMAC-SHA256 Credential=" + cfg.AccessKey + "/" + scope +
		",SignedHeaders=" + signed + ",Signature=" + hex.EncodeToString(hmac256(key, sts))
	debugf("signature-v4 headers: %s", n)
	return n
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sha256Section(r io.ReaderAt, off, size int64) (string, error) {
	h := sha256.New()
	_, err := io.Copy(h, io.NewSectionReader(r, off, size))
	return hex.EncodeToString(h.Sum(nil)), err
}

// newMD5 is for comparing contents with what the server has.
func newMD5() hash.Hash { return md5.New() } //nolint:gosec // imposed by the protocol

func md5Section(r io.ReaderAt, off, size int64) (string, error) {
	h := newMD5()
	_, err := io.Copy(h, io.NewSectionReader(r, off, size))
	return hex.EncodeToString(h.Sum(nil)), err
}

func contentMD5(body string) string {
	s := md5.Sum([]byte(body)) //nolint:gosec // imposed by the protocol
	return base64.StdEncoding.EncodeToString(s[:])
}

func hashFileMD5(name string) (string, error) {
	f, err := openLocal(name)
	if err != nil {
		return "", err
	}
	defer closeQuietly(f)
	h := newMD5()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
