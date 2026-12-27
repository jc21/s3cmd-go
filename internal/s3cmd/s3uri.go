package s3cmd

import (
	"regexp"
	"strings"
)

// s3URI is any location s3cmd deals with: S3 objects and buckets, local
// files and CloudFront distributions.
type s3URI struct {
	kind   string // "s3", "s3fs", "file" or "cf"
	bucket string // file system name for s3fs, distribution id for cf
	object string // path for files, request id for cf
}

// (?s): keys may contain newlines. Upstream truncates them there, which can
// make it act on a different object than the one listed.
var (
	reS3URI   = regexp.MustCompile(`(?is)^s3:///*([^/]*)/?(.*)`)
	reS3fsURI = regexp.MustCompile(`(?is)^s3fs:///*([^/]*)/?(.*)`)
	reFileURI = regexp.MustCompile(`(?s)^(\w+://)?(.*)`)
	reCfURI   = regexp.MustCompile(`(?is)^cf://([^/]*)/*(.*)`)
)

func parseURI(s string) (*s3URI, error) {
	if m := reS3URI.FindStringSubmatch(s); m != nil {
		return &s3URI{kind: kindS3, bucket: m[1], object: m[2]}, nil
	}
	if m := reS3fsURI.FindStringSubmatch(s); m != nil {
		return &s3URI{kind: kindS3FS, bucket: m[1], object: m[2]}, nil
	}
	if m := reCfURI.FindStringSubmatch(s); m != nil {
		return &s3URI{kind: kindCF, bucket: m[1], object: m[2]}, nil
	}
	m := reFileURI.FindStringSubmatch(s)
	switch m[1] {
	case "":
		return &s3URI{kind: kindFile, object: m[2]}, nil
	case "file://":
		return &s3URI{kind: kindFile, object: strings.ReplaceAll(m[2], "/", osSep)}, nil
	}
	return nil, valueErr("%s: not a recognized URI", s)
}

func bucketURI(bucket string) *s3URI { return &s3URI{kind: kindS3, bucket: bucket} }

func (u *s3URI) hasBucket() bool { return u.kind == kindS3 && u.bucket != "" }
func (u *s3URI) hasObject() bool { return u.kind == kindS3 && u.object != "" }

func (u *s3URI) uri() string {
	switch u.kind {
	case kindFile:
		return "file://" + strings.ReplaceAll(u.object, osSep, "/")
	case kindCF:
		if u.object != "" {
			return "cf://" + u.bucket + "/" + u.object
		}
		return "cf://" + u.bucket
	}
	return u.kind + "://" + u.bucket + "/" + u.object
}

func (u *s3URI) String() string { return u.uri() }

func composeURI(bucket, object string) string { return "s3://" + bucket + "/" + object }

func (u *s3URI) isDNSCompatible() bool { return bucketDNSSupport(cfg.HostBucket, u.bucket) }

func (u *s3URI) publicURL() string {
	proto := schemeHTTP
	if cfg.PublicURLUseHTTPS {
		proto = schemeHTTPS
	}
	if u.isDNSCompatible() {
		return proto + "://" + u.bucket + "." + cfg.HostBase + "/" + u.object
	}
	return proto + "://" + cfg.HostBase + "/" + u.bucket + "/" + u.object
}

func (u *s3URI) hostName() string {
	if u.isDNSCompatible() {
		return u.bucket + ".s3.amazonaws.com"
	}
	return "s3.amazonaws.com"
}

var (
	reHTTPURL = regexp.MustCompile(`(?is)^(?:https?://)?([^/]+)/?(.*)`)
	reAWSHost = regexp.MustCompile(`(?i)^(.*\.)?s3(?:-[^.]*)?(?:\.dualstack)?(?:\.[^.]*)?\.amazonaws\.com(?:\.cn)?$`)
)

func httpURLToS3URI(u string) (*s3URI, error) {
	m := reHTTPURL.FindStringSubmatch(u)
	if m == nil {
		return nil, valueErr("Unable to parse URL: %s", u)
	}
	h := reAWSHost.FindStringSubmatch(strings.ToLower(m[1]))
	if h == nil {
		return nil, valueErr("Unable to parse URL: %s", u)
	}
	bucket, object := strings.TrimRight(h[1], "."), m[2]
	if bucket == "" {
		bucket, object, _ = strings.Cut(object, "/")
	}
	return &s3URI{kind: kindS3, bucket: bucket, object: object}, nil
}
