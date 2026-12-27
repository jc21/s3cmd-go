//nolint:goconst // test data reads best inline
package s3cmd

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// fakeCF is a CloudFront server with one distribution.
type fakeCF struct {
	config  string // XML
	status  string
	exists  bool
	paths   []string
	ifMatch []string
	fail    int // number of requests to answer with 503
}

func (f *fakeCF) dist() string {
	return "<Distribution><Id>D1</Id><Status>" + f.status + "</Status><DomainName>d1.cloudfront.net</DomainName>" +
		f.config + "</Distribution>"
}

func (f *fakeCF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	body := strings.Replace(string(b), ` xmlns="`+cfXMLNS+`"`, "", 1)
	if f.fail > 0 {
		f.fail--
		fakeError(w, 503, "ServiceUnavailable")
		return
	}
	if m := r.Header.Get("If-Match"); m != "" {
		f.ifMatch = append(f.ifMatch, m)
	}
	w.Header().Set("ETag", "E1")
	path := strings.TrimPrefix(r.URL.Path, cfResource)
	switch r.Method + " " + path {
	case "GET ":
		io.WriteString(w, "<DistributionList><IsTruncated>false</IsTruncated>")
		if f.exists {
			s := strings.NewReplacer("<DistributionConfig>", "", "</DistributionConfig>", "",
				"Distribution>", "DistributionSummary>").Replace(f.dist())
			io.WriteString(w, s)
		}
		io.WriteString(w, "</DistributionList>")
	case "POST ":
		f.config, f.exists, f.status = body, true, "InProgress"
		w.WriteHeader(201)
		io.WriteString(w, f.dist())
	case "GET /D1":
		io.WriteString(w, f.dist())
	case "GET /D1/config":
		io.WriteString(w, f.config)
	case "PUT /D1/config":
		f.config, f.status = body, "Deployed"
	case "DELETE /D1":
		f.exists = false
		w.WriteHeader(204)
	case "POST /D1/invalidation":
		for _, m := range regexp.MustCompile("<Path>(.*?)</Path>").FindAllStringSubmatch(body, -1) {
			f.paths = append(f.paths, m[1])
		}
		w.WriteHeader(201)
		io.WriteString(w, "<Invalidation><Id>I1</Id></Invalidation>")
	case "GET /D1/invalidation":
		io.WriteString(w, "<InvalidationList><InvalidationSummary><Id>I1</Id></InvalidationSummary></InvalidationList>")
	case "GET /D1/invalidation/I1":
		fmt.Fprintf(w, "<Invalidation><Id>I1</Id><Status>Completed</Status><CreateTime>now</CreateTime><InvalidationBatch>"+
			"<Path>/a</Path><Path>/b</Path><CallerReference>ref</CallerReference></InvalidationBatch></Invalidation>")
	default:
		fakeError(w, 404, "NoSuchDistribution")
	}
}

func newCFEnv(t *testing.T) (*env, *fakeCF) {
	t.Helper()
	e := newEnv(t)
	f := &fakeCF{}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	// A DNS style host_bucket is required to find the bucket of a distribution
	e.write("cfg", "access_key = a\nsecret_key = b\nuse_https = False\ncheck_ssl_certificate = False\ncloudfront_host = "+
		strings.TrimPrefix(srv.URL, "https://")+"\n")
	return e, f
}

const dnsStyle = "--host-bucket=%(bucket)s.s3.amazonaws.com"

func TestCloudFrontLifecycle(t *testing.T) {
	e, f := newCFEnv(t)
	out := e.call(1, "cfcreate", dnsStyle, "--cf-add-cname=WWW.example.com", "--cf-comment=hi", "--cf-default-root-object=i.html",
		"--access-logging-target-prefix=s3://logs/cf-", "s3://bkt")
	e.contains(out, "Distribution created:", "Origin:         s3://bkt/", "DistId:         cf://D1",
		"CNAMEs:         www.example.com", "Comment:        hi", "DefaultRootObject: i.html", "Status:         InProgress")
	e.contains(f.config, "<DNSName>bkt.s3.amazonaws.com</DNSName>", "<Bucket>logs.s3.amazonaws.com</Bucket><Prefix>cf-</Prefix>")

	e.contains(e.call(1, "cflist"), "Origin:         s3://bkt/", "Enabled:        True")
	e.contains(e.call(1, "cfinfo", dnsStyle, "s3://bkt"), "Logging:        s3://logs/cf-", "Etag:           E1")

	out = e.call(1, "cfmodify", dnsStyle, "--disable", "--no-access-logging", "--cf-remove-cname=www.example.com",
		"--cf-add-cname=b.example.com", "--cf-comment=new", "--cf-default-root-object=", "cf://D1")
	e.contains(out, "Distribution modified: cf://D1", "CNAMEs:         b.example.com", "Enabled:        False", "Comment:        new")
	if strings.Contains(f.config, "Logging") || strings.Contains(f.config, "DefaultRootObject") {
		t.Errorf("config: %s", f.config)
	}
	e.contains(e.call(1, "cfinfo", "cf://D1"), "Logging:        Disabled")

	e.call(1, "cfmodify", dnsStyle, "--enable", "cf://D1")
	e.contains(e.call(1, "cfdelete", "cf://D1"), "Waiting for Distribution to become disabled", "Distribution cf://D1 deleted")
	if f.exists || len(f.ifMatch) != 4 {
		t.Errorf("exists: %t, If-Match headers: %q", f.exists, f.ifMatch)
	}
}

func TestCloudFrontInvalidation(t *testing.T) {
	e, f := newCFEnv(t)
	e.call(1, "cfcreate", dnsStyle, "s3://bkt")
	e.s3.settings["bkt/?website"] = "<W><IndexDocument><Suffix>index.html</Suffix></IndexDocument></W>"
	e.write("src/index.html", "x")
	e.write("src/d/index.html", "y")
	e.write("src/a", "z")

	// The bucket is reached through the template, so point it to the server
	port := e.host[strings.LastIndexByte(e.host, ':'):]
	f.config = strings.ReplaceAll(f.config, "bkt.s3.amazonaws.com", "bkt.localhost"+port)
	host := "--host-bucket=%(bucket)s.localhost" + port
	e.s3.fault = virtualHost
	out := e.call(0, "sync", host, "--cf-invalidate", "src/", "s3://bkt")
	e.contains(out, "Created invalidation request for 3 paths", "s3cmd cfinvalinfo cf://D1/I1")
	if got := strings.Join(f.paths, " "); got != "/a /d/ /" {
		t.Errorf("invalidated paths: %s", got)
	}

	f.paths = nil
	e.contains(e.call(0, "-n", "cfinval", host, "s3://bkt/x"), "[--dry-run] Would invalidate ['s3://bkt/x']")
	e.contains(e.call(0, "cfinval", host, "s3://bkt/x", "s3://bkt/dir/"), "Nr of paths:    2", "RequestId:      I1")
	if got := strings.Join(f.paths, " "); got != "/x /dir/*" {
		t.Errorf("invalidated paths: %s", got)
	}
	e.contains(e.call(1, "cfinvalinfo", "cf://D1"), "URI:            cf://D1/I1", "Status:         Completed", "Nr of paths:    2")
}

// virtualHost makes the server accept "bucket.localhost" host names.
func virtualHost(_ http.ResponseWriter, r *http.Request) bool {
	if b, _, ok := strings.Cut(r.Host, ".localhost"); ok {
		r.URL.Path = "/" + b + r.URL.Path
	}
	return false
}

func TestCloudFrontErrors(t *testing.T) {
	e, f := newCFEnv(t)
	e.contains(e.call(64, "cfinfo", dnsStyle, "s3://bkt"), "Unable to translate S3 URI to CloudFront distribution name")
	e.contains(e.call(12, "cfinfo", "cf://D2"), "404 (NoSuchDistribution)")
	for _, args := range []string{"cfcreate cf://x", "cfcreate s3://bkt/key", "cfcreate s3://Upper", "cfmodify cf://a cf://b", "cfinfo file", "cfinval cf://D1"} {
		e.call(64, append([]string{dnsStyle}, strings.Fields(args)...)...)
	}
	f.fail = 1
	e.contains(e.call(1, "cflist"), "Retrying failed request: GetList (503 (ServiceUnavailable)")
	f.fail = 10
	e.call(15, "cflist", "--max-retries=1")
}

func TestTooManyPaths(t *testing.T) {
	resetGlobals()
	t.Setenv("TMP", t.TempDir())
	_, err := cfInvalidate(&s3URI{kind: "cf", bucket: "D1"}, make([]string, 1000), "")
	if !isErr[*parameterError](err) {
		t.Errorf("got %v", err)
	}
}
