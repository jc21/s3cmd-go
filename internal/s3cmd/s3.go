package s3cmd

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const size1MB = 1024 * 1024

// Per bucket knowledge gained from redirects and errors, keyed by bucket.
var (
	regionMap = map[string]string{}
	redirMap  = map[string]string{}
)

type s3Client struct {
	fallbackToV2               bool
	requiresV4                 bool
	expectContinueNotSupported bool
}

func newS3() *s3Client { return &s3Client{} }

type s3Request struct {
	s3          *s3Client
	method      string
	bucket      string
	uri         string // unquoted
	headers     headers
	params      map[string]string
	body        string
	payloadHash string // overrides the hash of body
	forwards    int    // number of times the request was sent elsewhere
}

type reqOpts struct {
	headers headers
	body    string
	params  map[string]string
}

// param builds the parameters of a sub-resource request such as "?acl".
func param(name string) map[string]string { return map[string]string{name: ""} }

func (s *s3Client) newRequest(method, bucket, object string, o reqOpts) *s3Request {
	r := &s3Request{
		s3:      s,
		method:  method,
		bucket:  bucket,
		uri:     "/" + object,
		headers: o.headers,
		params:  o.params,
		body:    o.body,
	}
	if r.headers == nil {
		r.headers = headers{}
	}
	if cfg.AccessToken != "" {
		cfg.roleRefresh()
		r.headers["x-amz-security-token"] = cfg.AccessToken
	}
	if cfg.RequesterPays && in(method, "GET", "POST", "PUT", "HEAD") {
		r.headers["x-amz-request-payer"] = "requester"
	}
	debugf("CreateRequest: resource[uri]=%s", r.uri)
	return r
}

func (s *s3Client) bucketRequest(method, bucket string, o reqOpts) *s3Request {
	return s.newRequest(method, bucket, "", o)
}

func (s *s3Client) uriRequest(method string, u *s3URI, o reqOpts) *s3Request {
	return s.newRequest(method, u.bucket, u.object, o)
}

func (r *s3Request) useV2() bool {
	return !r.s3.requiresV4 && (cfg.SignatureV2 || r.s3.fallbackToV2)
}

// pathStyle tells whether the bucket has to be part of the path.
func pathStyle(bucket string) bool {
	if bucket == "" {
		return false
	}
	if h, ok := redirMap[bucket]; ok {
		return !strings.HasPrefix(h, bucket+".")
	}
	return !bucketDNSSupport(cfg.HostBucket, bucket)
}

func hostnameFor(bucket string) string {
	var host string
	if h, ok := redirMap[bucket]; ok && bucket != "" {
		host = h
	} else if bucket != "" && bucketDNSSupport(cfg.HostBucket, bucket) {
		host = hostnameFromBucket(bucket)
	} else {
		host = strings.ToLower(cfg.HostBase)
	}
	// Some servers fail the signature check if the default port is given
	if cfg.UseHTTPS {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	debugf("get_hostname(%s): %s", bucket, host)
	return host
}

func regionFor(bucket string) string {
	if r, ok := regionMap[bucket]; ok {
		return r
	}
	return cfg.BucketLocation
}

// prepare signs the request and returns what to put on the wire.
func (r *s3Request) prepare() *wireRequest {
	delete(r.headers, "date")
	r.headers["x-amz-date"] = time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 +0000")
	host := hostnameFor(r.bucket)
	uri := r.uri
	if pathStyle(r.bucket) {
		uri = "/" + r.bucket + uri
	}
	if r.useV2() {
		debugf("Using signature v2")
		signed := r.uri
		if r.bucket != "" {
			signed = "/" + r.bucket + signed
		}
		r.headers = signRequestV2(r.method, signed, r.params, r.headers)
	} else {
		debugf("Using signature v4")
		hash := r.payloadHash
		if hash == "" {
			hash = sha256Hex([]byte(r.body))
		}
		r.headers = signRequestV4(r.method, host, uri, r.params, regionFor(r.bucket), r.headers, hash)
	}
	full := s3Quote(uri, false) + formatParams(r.params, false, nil)
	debugf("format_uri(): %s", full)
	return &wireRequest{method: r.method, host: host, ssl: cfg.UseHTTPS, uri: full, headers: r.headers}
}

// quotedURI identifies the request in messages.
func (r *s3Request) quotedURI() string {
	return s3Quote(r.uri, false) + formatParams(r.params, false, nil)
}

func failWait(retries int) int { return (cfg.MaxRetries - retries + 1) * 3 }

func waitRetry(retries int) {
	n := failWait(retries)
	warningf("Waiting %d sec...", n)
	sleep(time.Duration(n) * time.Second)
}

func retriable(code string) bool {
	return in(code, "BadDigest", "OperationAborted", "TokenRefreshRequired", "RequestTimeout")
}

func (s *s3Client) send(r *s3Request) (*response, error) {
	return s.sendRequest(r, cfg.MaxRetries)
}

func (s *s3Client) sendRequest(r *s3Request, retries int) (*response, error) {
	s.updateRegion(r)
	w := r.prepare()
	w.body, w.size = strings.NewReader(r.body), int64(len(r.body))
	debugf("Processing request, please wait...")
	debugf(
		"Sending request method_string=%s, uri=%s, headers=%s, body=(%d bytes)",
		pyRepr(w.method),
		pyRepr(w.uri),
		w.headers,
		w.size,
	)
	resp, err := roundTrip(w)
	if err == nil {
		err = resp.readAll()
	}
	if err != nil {
		if isFatalNetError(err) || isErr[*valueError](err) {
			return nil, err
		}
		if retries > 0 {
			warningf("Retrying failed request: %s (%s)", r.quotedURI(), pyErr(err))
			waitRetry(retries)
			return s.sendRequest(r, retries-1)
		}
		return nil, requestErr("Request failed for: %s", r.quotedURI())
	}
	debugf("Response:\n%s", resp)

	if resend, err := s.handleRejection(r, resp); err != nil {
		return nil, err
	} else if resend {
		return s.sendRequest(r, cfg.MaxRetries)
	}
	if resp.status >= 200 && resp.status <= 299 {
		return resp, nil
	}
	e := newS3Error(resp)
	retry := resp.status == 400 && retriable(e.code) || resp.status == 429 || resp.status >= 500 && resp.status != 501
	if !retry || retries <= 0 {
		return nil, e
	}
	warningf("Retrying failed request: %s (%s)", r.quotedURI(), e)
	waitRetry(retries)
	return s.sendRequest(r, retries-1)
}

// handleRejection deals with responses telling us to send the request to
// another host or region, or to sign it differently. It returns true if the
// request should be sent again.
func (s *s3Client) handleRejection(r *s3Request, resp *response) (bool, error) {
	var resend bool
	var err error
	switch resp.status {
	case 301, 307:
		resend, err = s.handleRedirect(r, resp)
	case 400:
		resend = s.handle400(r, resp)
	case 403:
		if len(resp.data) > 0 && xmlText(resp.data, "Code") == codeAccessDenied &&
			// message from an Eucalyptus walrus server
			xmlText(resp.data, "Message") == "AWS authentication requires a valid Date or x-amz-date header" {
			resend = s.fallBackToV2(r)
		}
	}
	if resend {
		if r.forwards++; r.forwards > 10 {
			return false, newS3Error(resp)
		}
	}
	return resend, err
}

func (*s3Client) handleRedirect(r *s3Request, resp *response) (bool, error) {
	region := resp.headers["x-amz-bucket-region"]
	bucket, host := "", ""
	if len(resp.data) > 0 {
		if tree, err := getTreeFromXML(resp.data); err == nil {
			bucket, host = tree.textOf(".//Bucket"), tree.textOf(".//Endpoint")
		}
	} else if r.method == "HEAD" {
		if loc := resp.headers["location"]; loc != "" {
			if u, err := url.Parse(loc); err == nil {
				bucket, host = r.bucket, u.Hostname()
			}
		}
		if host == "" {
			warningf(
				"Redirection error: No info provided by the server to where should be forwarded the request (HEAD request). "+
					"(Hint target region: %s)",
				region,
			)
		}
	}
	if bucket == "" || host == "" {
		return false, newS3Error(resp)
	}
	redirMap[bucket] = strings.ToLower(host)
	infof("Redirected to: %s", host)
	if region != "" {
		regionMap[bucket] = region
		infof("Redirected to region: %s", region)
	}
	return true, nil
}

func (s *s3Client) fallBackToV2(r *s3Request) bool {
	if r.useV2() || s.fallbackToV2 || s.requiresV4 {
		return false
	}
	debugf("Falling back to signature v2")
	s.fallbackToV2 = true
	return true
}

func (s *s3Client) handle400(r *s3Request, resp *response) bool {
	if len(resp.data) == 0 {
		return s.fallBackToV2(r)
	}
	tree, err := getTreeFromXML(resp.data)
	if err != nil {
		return false
	}
	switch tree.textOf("Code") {
	case "AuthorizationHeaderMalformed": // sent to the wrong region
		region := tree.textOf("Region")
		if region == "" {
			warningf("Could not determine the bucket location. Please consider using the --region parameter.")
			return false
		}
		if region == regionFor(r.bucket) {
			return false
		}
		regionMap[r.bucket] = region
		infof("Forwarding request to %s", region)
		return true
	case "InvalidRequest":
		if tree.textOf(
			"Message",
		) == "The authorization mechanism you have provided is not supported. Please use AWS4-HMAC-SHA256." &&
			!s.requiresV4 {
			debugf("Endpoint requires signature v4")
			s.requiresV4 = true
			return true
		}
	case "InvalidArgument": // DreamObjects doesn't support signature v4
		return s.fallBackToV2(r)
	}
	return false
}

// updateRegion finds out the region of the bucket, which signature v4 needs,
// unless the user provided it. Failing is fine, this is an optimisation.
func (s *s3Client) updateRegion(r *s3Request) {
	if r.bucket == "" || r.useV2() || regionFor(r.bucket) != "US" {
		return
	}
	debugf("===== SEND Inner request to determine the bucket region =====")
	region, err := s.bucketLocation(r.bucket, true)
	if err != nil {
		debugf("getlocation inner request failure reason: %s", err)
		debugf("===== FAILED Inner request to determine the bucket region =====")
		return
	}
	regionMap[r.bucket] = region
	debugf("===== SUCCESS Inner request to determine the bucket region (%s) =====", pyRepr(region))
}

func (s *s3Client) bucketLocation(bucket string, forceUSDefault bool) (string, error) {
	r := s.bucketRequest("GET", bucket, reqOpts{params: param("location")})
	redir, hadRedir := redirMap[bucket]
	region, hadRegion := regionMap[bucket]
	if forceUSDefault && (!hadRedir || !hadRegion) {
		redirMap[bucket] = cfg.HostBase
		regionMap[bucket] = defaultRegion
	}
	resp, err := s.send(r)
	if forceUSDefault {
		delete(redirMap, bucket)
		delete(regionMap, bucket)
		if hadRedir {
			redirMap[bucket] = redir
		}
		if hadRegion {
			regionMap[bucket] = region
		}
	}
	if err != nil {
		return "", err
	}
	loc, err := getTextFromXML(resp.data, "LocationConstraint")
	if err != nil {
		return "", err
	}
	switch loc {
	case "", "US":
		return defaultRegion, nil
	case "EU":
		return "eu-west-1", nil
	}
	return loc, nil
}

func storageClass() string {
	if cfg.StorageClass != "" {
		return cfg.StorageClass
	}
	if cfg.ReducedRedundancy {
		return "REDUCED_REDUNDANCY"
	}
	return "STANDARD"
}

func isPublic() bool { return cfg.ACLPublic != nil && *cfg.ACLPublic }

// Commands / Actions

func (s *s3Client) listAllBuckets() ([]map[string]string, error) {
	resp, err := s.send(s.bucketRequest("GET", "", reqOpts{}))
	if err != nil {
		return nil, err
	}
	return getListFromXML(resp.data, "Bucket")
}

type bucketListing struct {
	objects, prefixes []map[string]string
	truncated         bool
}

func (s *s3Client) bucketList(bucket, prefix string, recursive bool, limit int) (*bucketListing, error) {
	res := &bucketListing{}
	err := s.bucketListStreaming(bucket, prefix, recursive, limit, func(page *bucketListing) error {
		res.objects = append(res.objects, page.objects...)
		res.prefixes = append(res.prefixes, page.prefixes...)
		res.truncated = page.truncated
		return nil
	})
	return res, err
}

// bucketListStreaming calls fn for each page of the bucket listing.
func (s *s3Client) bucketListStreaming(
	bucket, prefix string,
	recursive bool,
	limit int,
	fn func(*bucketListing) error,
) error {
	params := map[string]string{}
	count, maxKeys := 0, limit
	for {
		resp, err := s.bucketListNoparse(bucket, prefix, recursive, params, maxKeys)
		if err != nil {
			return err
		}
		page := &bucketListing{}
		if page.objects, err = getListFromXML(resp.data, "Contents"); err != nil {
			return err
		}
		if page.prefixes, err = getListFromXML(resp.data, "CommonPrefixes"); err != nil {
			return err
		}
		count += len(page.objects) + len(page.prefixes)
		if limit > count {
			maxKeys = limit - count
		}
		t := xmlText(resp.data, ".//IsTruncated")
		page.truncated = t != "" && strings.ToLower(t) != xmlFalse
		more := page.truncated && (limit == -1 || count < limit)
		if more {
			marker := xmlText(resp.data, "NextMarker")
			switch {
			case len(page.objects) > 0:
				if marker == "" {
					marker = page.objects[len(page.objects)-1]["Key"]
				}
			case len(page.prefixes) > 0:
				if marker == "" {
					marker = page.prefixes[len(page.prefixes)-1]["Prefix"]
				}
			default:
				// The server lied, there is nothing more to get
				page.truncated, more = false, false
			}
			if more {
				params["marker"] = marker
				debugf("Listing continues after '%s'", marker)
			}
		}
		if err := fn(page); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

func (s *s3Client) bucketListNoparse(
	bucket, prefix string,
	recursive bool,
	params map[string]string,
	maxKeys int,
) (*response, error) {
	if prefix != "" {
		params["prefix"] = prefix
	}
	if !cfg.Recursive && !recursive {
		params["delimiter"] = "/"
	}
	if maxKeys != -1 {
		params["max-keys"] = strconv.Itoa(maxKeys)
	}
	if cfg.ListAllowUnordered {
		params["allow-unordered"] = xmlTrue
	}
	return s.send(s.bucketRequest("GET", bucket, reqOpts{params: params}))
}

func (s *s3Client) bucketCreate(bucket, location string) error {
	h := cfg.extraHeaders.clone()
	body := ""
	location = strings.TrimSpace(location)
	custom := location != "" && strings.ToUpper(location) != "US" && strings.ToLower(location) != "us-east-1"
	if custom {
		if strings.ToUpper(location) == "EU" {
			location = "EU"
		}
		body = "<CreateBucketConfiguration><LocationConstraint>" + location + "</LocationConstraint>" +
			"</CreateBucketConfiguration>"
		debugf("bucket_location: %s", body)
	}
	if err := checkBucketName(bucket, custom); err != nil {
		return err
	}
	if isPublic() {
		h["x-amz-acl"] = aclPublicRead
		// ACLs are disabled by default since 2023
		h["x-amz-object-ownership"] = "ObjectWriter"
	}
	_, err := s.send(s.bucketRequest("PUT", bucket, reqOpts{headers: h, body: body}))
	return err
}

func (s *s3Client) bucketDelete(bucket string) error {
	_, err := s.send(s.bucketRequest("DELETE", bucket, reqOpts{}))
	return err
}

// getSub fetches a sub-resource of a bucket or, if u has one, an object.
func (s *s3Client) getSub(u *s3URI, sub string) (*response, error) {
	return s.send(s.uriRequest("GET", u, reqOpts{params: param(sub)}))
}

func (s *s3Client) getBucketSub(u *s3URI, sub string) (*response, error) {
	return s.getSub(bucketURI(u.bucket), sub)
}

func (s *s3Client) putSub(u *s3URI, sub string, h headers, body string) (*response, error) {
	debugf("put %s(%s): %s", sub, u, body)
	return s.send(s.uriRequest("PUT", u, reqOpts{params: param(sub), headers: h, body: body}))
}

func (s *s3Client) deleteSub(u *s3URI, sub string) (*response, error) {
	debugf("delete %s(%s)", sub, u)
	return s.send(s.uriRequest("DELETE", u, reqOpts{params: param(sub)}))
}

func md5Header(body string) headers { return headers{hdrContentMD5: contentMD5(body)} }

func xmlHeaders(body string) headers {
	return headers{hdrContentType: mimeXML, hdrContentMD5: contentMD5(body)}
}

func (s *s3Client) setBucketOwnership(u *s3URI, ownership string) (*response, error) {
	body := `<OwnershipControls xmlns="` + s3XMLNS + `"><Rule><ObjectOwnership>` + ownership + `</ObjectOwnership>` +
		`</Rule></OwnershipControls>`
	return s.putSub(u, "ownershipControls", md5Header(body), body)
}

var publicAccessFlags = []string{"BlockPublicAcls", "IgnorePublicAcls", "BlockPublicPolicy", "RestrictPublicBuckets"}

func (s *s3Client) setPublicAccessBlock(u *s3URI, flags map[string]bool) (*response, error) {
	var body strings.Builder
	body.WriteString(`<PublicAccessBlockConfiguration xmlns="` + s3XMLNS + `">`)
	for _, f := range publicAccessFlags {
		fmt.Fprintf(&body, "<%s>%t</%s>", f, flags[f], f)
	}
	body.WriteString("</PublicAccessBlockConfiguration>")
	return s.putSub(u, "publicAccessBlock", md5Header(body.String()), body.String())
}

type bucketInfo struct {
	location, payer, versioning, ownership string
	accessBlock                            []string
}

func (s *s3Client) bucketInfo(u *s3URI) (*bucketInfo, error) {
	loc, err := s.bucketLocation(u.bucket, false)
	if err != nil {
		return nil, err
	}
	bi := &bucketInfo{location: loc}
	// Anything but the location is optional
	sub := func(name string) ([]byte, error) {
		resp, err := s.getBucketSub(u, name)
		if err != nil {
			if asS3Error(err) != nil {
				err = nil
			}
			return nil, err
		}
		return resp.data, nil
	}
	for _, q := range []struct {
		sub, path string
		dst       *string
	}{
		{"requestPayment", "Payer", &bi.payer},
		{"versioning", "Status", &bi.versioning},
		{"ownershipControls", ".//Rule//ObjectOwnership", &bi.ownership},
	} {
		data, err := sub(q.sub)
		if err != nil {
			return nil, err
		}
		if len(data) > 0 {
			*q.dst = xmlText(data, q.path)
		}
	}
	data, err := sub("publicAccessBlock")
	if err != nil {
		return nil, err
	}
	if len(data) > 0 {
		for _, f := range publicAccessFlags {
			if xmlText(data, f) == xmlTrue {
				bi.accessBlock = append(bi.accessBlock, f)
			}
		}
	}
	return bi, nil
}

type websiteInfo struct{ index, errorDoc, endpoint string }

// websiteInfo returns nil if the bucket has no website configuration.
func (s *s3Client) websiteInfo(u *s3URI) (*websiteInfo, error) {
	resp, err := s.getBucketSub(u, "website")
	if err == nil {
		var loc string
		if loc, err = s.bucketLocation(u.bucket, false); err == nil {
			return &websiteInfo{
				index:    xmlText(resp.data, ".//IndexDocument//Suffix"),
				errorDoc: xmlText(resp.data, ".//ErrorDocument//Key"),
				endpoint: expandTemplate(cfg.WebsiteEndpoint, map[string]string{tplBucket: u.bucket, tplLocation: loc}),
			}, nil
		}
	}
	if e := asS3Error(err); e != nil && e.status == 404 {
		debugf("Could not get /?website - website probably not configured for this bucket")
		return nil, nil
	}
	return nil, err
}

func (s *s3Client) websiteCreate(u *s3URI) error {
	body := `<WebsiteConfiguration xmlns="` + s3XMLNS + `">  <IndexDocument>    ` +
		`<Suffix>` + cfg.WebsiteIndex + `</Suffix>  </IndexDocument>`
	if cfg.WebsiteError != "" {
		body += `  <ErrorDocument>    <Key>` + cfg.WebsiteError + `</Key>  </ErrorDocument>`
	}
	body += `</WebsiteConfiguration>`
	_, err := s.putSub(bucketURI(u.bucket), "website", nil, body)
	return err
}

func (s *s3Client) websiteDelete(u *s3URI) error {
	resp, err := s.deleteSub(bucketURI(u.bucket), "website")
	if err == nil && resp.status != 204 {
		return responseErr("Expected status 204: %s", resp)
	}
	return err
}

type expirationInfo struct {
	prefix     string
	hasPrefix  bool
	date, days string
}

func (s *s3Client) expirationInfo(u *s3URI) (*expirationInfo, error) {
	resp, err := s.getBucketSub(u, "lifecycle")
	if err != nil {
		if e := asS3Error(err); e != nil && (e.status == 404 || e.status == 501) {
			debugf(
				"Could not get /?lifecycle - lifecycle probably not configured for this bucket or not implemented by the server",
			)
			return nil, nil
		}
		return nil, err
	}
	tree, err := getTreeFromXML(resp.data)
	if err != nil {
		return nil, err
	}
	if tree.tag != "LifecycleConfiguration" {
		debugf("Could not get /?lifecycle - unexpected xml response: %s", tree.tag)
		return nil, nil
	}
	ei := &expirationInfo{date: tree.textOf(".//Rule//Expiration//Date"), days: tree.textOf(".//Rule//Expiration//Days")}
	ei.prefix, ei.hasPrefix = tree.findText(".//Rule//Prefix")
	return ei, nil
}

func (s *s3Client) expirationSet(u *s3URI) (*response, error) {
	both := cfg.ExpiryDate != "" && cfg.ExpiryDays != ""
	none := cfg.ExpiryDate == "" && cfg.ExpiryDays == ""
	if both || none && cfg.ExpiryPrefix != "" {
		return nil, paramErr("Expect either --expiry-day or --expiry-date")
	}
	b := bucketURI(u.bucket)
	if none {
		return s.deleteSub(b, "lifecycle")
	}
	body := "<LifecycleConfiguration>  <Rule>    <Filter>      <Prefix>" + cfg.ExpiryPrefix + "</Prefix>    " +
		"</Filter>    <Status>Enabled</Status>    <Expiration>"
	if cfg.ExpiryDate != "" {
		body += "      <Date>" + cfg.ExpiryDate + "</Date>"
	} else {
		body += "      <Days>" + cfg.ExpiryDays + "</Days>"
	}
	body += "    </Expiration>  </Rule></LifecycleConfiguration>"
	return s.putSub(b, "lifecycle", md5Header(body), body)
}

func guessContentType(filename string) (typ, cs string, err error) {
	if filename == "-" && cfg.DefaultMimeType == "" {
		return "", "", paramErr("You must specify --mime-type or --default-mime-type for files uploaded from stdin.")
	}
	if cfg.GuessMimeType {
		if cfg.FollowSymlinks {
			if p, err := filepath.EvalSymlinks(deunicodise(filename)); err == nil {
				filename = unicodise(p)
			}
		}
		if cfg.UseMimeMagic {
			typ = mimeByContent(filename)
		} else {
			typ, cs = mimeByExtension(filename)
		}
	}
	if typ == "" {
		typ = cfg.DefaultMimeType
	}
	return typ, cs, nil
}

func contentType(filename string, isDir bool) (string, error) {
	typ, cs := cfg.MimeType, ""
	enc := strings.ToUpper(cfg.Encoding)
	if filename == "-" {
		if typ == "" {
			typ = cfg.DefaultMimeType
		}
		return typ + "; charset=" + enc, nil
	}
	if isDir {
		typ = "application/x-directory"
	} else if typ == "" {
		var err error
		if typ, cs, err = guessContentType(filename); err != nil {
			return "", err
		}
	}
	if cs == "" {
		cs = enc
	}
	if wantsEncoding(filename, typ) {
		typ += "; charset=" + cs
	}
	return typ, nil
}

// wantsEncoding implements --add-encoding-exts.
func wantsEncoding(filename, typ string) bool {
	exts := strings.Split(cfg.AddEncodingExts, ",")
	if filename == "" || strings.Contains(typ, "charset=") || exts[0] == "" {
		return false
	}
	i := strings.LastIndexByte(filename, '.')
	return i >= 0 && in(filename[i+1:], exts...)
}

func setEncryptionHeaders(h headers) {
	if cfg.ServerSideEncryption {
		h["x-amz-server-side-encryption"] = "AES256"
	}
	if cfg.KmsKey != "" {
		h["x-amz-server-side-encryption"] = sseKMS
		h["x-amz-server-side-encryption-aws-kms-key-id"] = cfg.KmsKey
	}
}

func checkS3Type(uris ...*s3URI) error {
	for _, u := range uris {
		if u.kind != kindS3 {
			return valueErr("Expected URI type 's3', got '%s'", u.kind)
		}
	}
	return nil
}

func (s *s3Client) batchDelete(uris []string) error {
	if len(uris) == 0 {
		return valueErr("Key list is empty")
	}
	bucket := ""
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><Delete>`)
	for i, us := range uris {
		u, err := parseURI(us)
		if err != nil {
			return err
		}
		if err := checkS3Type(u); err != nil {
			return err
		}
		if i == 0 {
			bucket = u.bucket
		}
		if !u.hasObject() {
			return valueErr("URI '%s' has no object", us)
		}
		if u.bucket != bucket {
			return valueErr("The batch should contain keys from the same bucket")
		}
		b.WriteString("<Object><Key>" + strings.ReplaceAll(xmlTextEsc.Replace(u.object), "\r", "&#13;") + "</Key></Object>")
	}
	b.WriteString("</Delete>")
	body := b.String()
	_, err := s.send(
		s.bucketRequest("POST", bucket, reqOpts{headers: xmlHeaders(body), body: body, params: param("delete")}),
	)
	return err
}

func (s *s3Client) objectDelete(u *s3URI) error {
	if err := checkS3Type(u); err != nil {
		return err
	}
	_, err := s.send(s.uriRequest("DELETE", u, reqOpts{}))
	return err
}

func (s *s3Client) objectRestore(u *s3URI) error {
	if err := checkS3Type(u); err != nil {
		return err
	}
	body := fmt.Sprintf(
		`<RestoreRequest xmlns="%s">  <Days>%d</Days>  <GlacierJobParameters>    <Tier>%s</Tier>  `+
			`</GlacierJobParameters></RestoreRequest>`,
		s3XMLNS,
		cfg.RestoreDays,
		cfg.RestorePriority,
	)
	_, err := s.send(s.uriRequest("POST", u, reqOpts{body: body, params: param("restore")}))
	return err
}

// Response headers that must not be sent back when replacing metadata.
var unwantedHeaders = []string{"date", hdrContentLength, "last-modified", hdrContentMD5, "x-amz-version-id",
	"x-amz-delete-marker", "accept-ranges", "connection", "etag", "server", "x-amz-id-2", "x-amz-request-id",
	"cf-ray", "x-amz-storage-class", "transfer-encoding", "trailer"}

// objectCopy copies an object and possibly sets metadata.
//
// AWS semantics: COPY keeps the metadata of the source and ignores additional
// headers; REPLACE sets the given headers and drops those of the source. So
// to add to existing metadata, fetch it, modify it, then REPLACE. Multipart
// copies never copy metadata. src == dst (same pointer) means modify.
func (s *s3Client) objectCopy(
	src, dst *s3URI,
	extra headers,
	srcSize int64,
	extraLabel string,
	replaceMeta bool,
) (*response, error) {
	if err := checkS3Type(src, dst); err != nil {
		return nil, err
	}
	srcACL, err := s.aclToCopy(src)
	if err != nil {
		return nil, err
	}
	var h, srcHeaders headers
	stat := func() error {
		info, err := s.objectInfo(src)
		if err != nil {
			return err
		}
		srcHeaders = info.headers
		srcSize, err = strconv.ParseInt(srcHeaders[hdrContentLength], 10, 64)
		return err
	}
	if len(extra) > 0 || cfg.MimeType != "" {
		replaceMeta = true
	}
	if replaceMeta {
		if err := stat(); err != nil {
			return nil, err
		}
		h = srcHeaders
	}
	multipart := false
	if cfg.EnableMultipart {
		if srcSize < 0 {
			if err := stat(); err != nil {
				return nil, err
			}
		}
		threshold := int64(cfg.MultipartCopyChunkSizeMB) * size1MB
		if src == dst {
			threshold = maxChunkSizeMB * size1MB
		}
		if srcSize > threshold {
			if srcHeaders == nil {
				if err := stat(); err != nil {
					return nil, err
				}
			}
			h, multipart = srcHeaders, true
		}
	}
	if h == nil {
		h = headers{}
	}
	for _, n := range slices.Concat(unwantedHeaders, cfg.removeHeaders) {
		delete(h, strings.ToLower(n))
	}
	if isPublic() {
		h["x-amz-acl"] = aclPublicRead
	}
	h["x-amz-storage-class"] = storageClass()
	setEncryptionHeaders(h)
	h.update(extra)
	if cfg.MimeType != "" {
		h[hdrContentType] = cfg.MimeType
	}
	h["x-amz-metadata-directive"] = "COPY"
	if replaceMeta {
		h["x-amz-metadata-directive"] = "REPLACE"
	}

	var resp *response
	if multipart {
		resp, err = s.sendMultipart(nil, src, h, dst, srcSize, extraLabel)
	} else {
		h["x-amz-copy-source"] = copySource(src)
		resp, err = s.send(s.uriRequest("PUT", dst, reqOpts{headers: h}))
	}
	if err != nil {
		return nil, err
	}
	if err := copyFailure(resp); err != nil {
		return nil, err
	}
	if srcACL != nil {
		if _, err := s.setACL(dst, srcACL); err != nil {
			if e := asS3Error(err); e == nil || e.status != 501 {
				return nil, err
			}
		}
	}
	return resp, nil
}

// aclToCopy returns the ACL a copy of src shall get, or nil if that is
// determined by an option or the server doesn't support ACLs.
func (s *s3Client) aclToCopy(src *s3URI) (*acl, error) {
	if cfg.ACLPublic != nil {
		return nil, nil
	}
	a, err := s.getACL(src)
	if e := asS3Error(err); e != nil && e.status == 501 {
		return nil, nil
	}
	return a, err
}

// copyFailure finds errors that the server reports with status 200.
func copyFailure(resp *response) error {
	if len(resp.data) == 0 {
		return nil
	}
	root, err := rootTagName(resp.data)
	if err != nil || root != tagError {
		return err
	}
	resp.status = 500
	errorf("Server error during the COPY operation. Overwrite response status to 500")
	return newS3Error(resp)
}

func copySource(u *s3URI) string { return s3Quote("/"+u.bucket+"/"+u.object, false) }

func (s *s3Client) objectModify(src, _ *s3URI, extra headers, size int64, label string) (*response, error) {
	return s.objectCopy(src, src, extra, size, label, true)
}

func (s *s3Client) objectMove(src, dst *s3URI, extra headers, size int64, label string) (*response, error) {
	resp, err := s.objectCopy(src, dst, extra, size, label, false)
	if err != nil {
		return nil, err
	}
	debugf("Object %s copied to %s", src, dst)
	root := ""
	if len(resp.data) > 0 {
		if root, err = rootTagName(resp.data); err != nil {
			return nil, err
		}
	}
	if len(resp.data) == 0 || in(root, "CopyObjectResult", "CompleteMultipartUploadResult") {
		if err := s.objectDelete(src); err != nil {
			return nil, err
		}
		debugf("Object '%s' deleted", src)
	} else {
		warningf("Object '%s' NOT deleted because of an unexpected response data content.", src)
	}
	return resp, nil
}

func (s *s3Client) objectInfo(u *s3URI) (*response, error) {
	resp, err := s.send(s.uriRequest("HEAD", u, reqOpts{}))
	if e := asS3Error(err); e != nil && e.status == 404 && e.code == "" {
		// HEAD responses have no body and thus no error details
		e.code = codeNoSuchKey
		e.message = "The specified key does not exist."
		e.resource = u.uri()
	}
	return resp, err
}

func (s *s3Client) getACL(u *s3URI) (*acl, error) {
	resp, err := s.getSub(u, "acl")
	if err != nil {
		return nil, err
	}
	return parseACL(resp.data)
}

func (s *s3Client) setACL(u *s3URI, a *acl) (*response, error) {
	return s.putSub(u, "acl", headers{hdrContentType: mimeXML}, a.String())
}

func (s *s3Client) setVersioning(u *s3URI, enabled bool) (*response, error) {
	status := "Suspended"
	if enabled {
		status = "Enabled"
	}
	body := `<VersioningConfiguration xmlns="` + s3XMLNS + `"><Status>` + status + `</Status></VersioningConfiguration>`
	return s.putSub(u, "versioning", md5Header(body), body)
}

func (s *s3Client) setObjectLegalHold(u *s3URI, status string) (*response, error) {
	body := `<LegalHold xmlns="` + s3XMLNS + `"><Status>` + status + `</Status></LegalHold>`
	return s.putSub(u, "legal-hold", xmlHeaders(body), body)
}

func (s *s3Client) setObjectRetention(u *s3URI, mode, until string) (*response, error) {
	body := `<Retention xmlns="` + s3XMLNS + `"><Mode>` + mode + `</Mode>` +
		`<RetainUntilDate>` + until + `</RetainUntilDate></Retention>`
	return s.putSub(u, "retention", xmlHeaders(body), body)
}

func (s *s3Client) setPayer(u *s3URI) (*response, error) {
	payer := "BucketOwner"
	if cfg.RequesterPays {
		payer = "Requester"
	}
	body := `<RequestPaymentConfiguration xmlns="` + s3XMLNS + `">` + "\n<Payer>" + payer + "</Payer>\n" +
		"</RequestPaymentConfiguration>\n"
	return s.putSub(u, "requestPayment", nil, body)
}

func (s *s3Client) setNotification(u *s3URI, policy string) (*response, error) {
	h := headers{}
	if cfg.SkipDestinationValidation {
		h["x-amz-skip-destination-validation"] = pyTrue
	}
	return s.putSub(u, "notification", h, policy)
}

func (s *s3Client) setTagging(u *s3URI, tags [][2]string) (*response, error) {
	if err := checkS3Type(u); err != nil {
		return nil, err
	}
	var body strings.Builder
	body.WriteString(`<Tagging xmlns="` + s3XMLNS + `"><TagSet>`)
	for _, t := range tags {
		body.WriteString("<Tag>    <Key>" + t[0] + "</Key>    <Value>" + t[1] + "</Value></Tag>")
	}
	body.WriteString("</TagSet></Tagging>")
	return s.putSub(u, "tagging", md5Header(body.String()), body.String())
}

// listMultipartUploads returns the unfinished multipart uploads of a bucket.
func (s *s3Client) listMultipartUploads(u *s3URI) ([]map[string]string, error) {
	var list []map[string]string
	params := param("uploads")
	for {
		resp, err := s.bucketListNoparse(u.bucket, "", true, params, -1)
		if err != nil {
			return nil, err
		}
		page, err := getListFromXML(resp.data, "Upload")
		if err != nil {
			return nil, err
		}
		list = append(list, page...)
		t := xmlText(resp.data, ".//IsTruncated")
		if t == "" || strings.ToLower(t) == "false" || len(page) == 0 {
			return list, nil
		}
		next := xmlText(resp.data, "NextKeyMarker")
		if next == "" {
			next = page[len(page)-1]["Key"]
		}
		params["key-marker"] = next
		delete(params, "upload-id-marker")
		if id := xmlText(resp.data, "NextUploadIdMarker"); id != "" {
			params["upload-id-marker"] = id
		}
		debugf("Listing continues after '%s'", next)
	}
}

// listParts returns the parts uploaded so far for a multipart upload.
func (s *s3Client) listParts(u *s3URI, uploadID string) ([]map[string]string, error) {
	var list []map[string]string
	params := map[string]string{paramUploadID: uploadID}
	for {
		resp, err := s.send(s.uriRequest("GET", u, reqOpts{params: params}))
		if err != nil {
			return nil, err
		}
		page, err := getListFromXML(resp.data, "Part")
		if err != nil {
			return nil, err
		}
		list = append(list, page...)
		t := xmlText(resp.data, ".//IsTruncated")
		if t == "" || strings.ToLower(t) == "false" || len(page) == 0 {
			return list, nil
		}
		next := xmlText(resp.data, "NextPartNumberMarker")
		if next == "" {
			next = page[len(page)-1]["PartNumber"]
		}
		params["part-number-marker"] = next
		debugf("Listing continues after Part '%s'", next)
	}
}

func (s *s3Client) abortMultipart(u *s3URI, id string) (*response, error) {
	return s.send(s.uriRequest("DELETE", u, reqOpts{params: map[string]string{paramUploadID: id}}))
}

func (s *s3Client) getAccessLog(u *s3URI) (*accessLog, error) {
	resp, err := s.getBucketSub(u, "logging")
	if err != nil {
		return nil, err
	}
	return parseAccessLog(resp.data)
}

func (s *s3Client) setAccessLog(u *s3URI, l *accessLog) error {
	put := func() error {
		_, err := s.putSub(bucketURI(u.bucket), "logging", nil, l.String())
		return err
	}
	err := put()
	if e := asS3Error(err); e == nil || e.code != "InvalidTargetBucketForLogging" || l.target == nil {
		return err
	}
	infof("Setting up log-delivery ACL for target bucket.")
	target := bucketURI(l.target.bucket)
	a, err := s.getACL(target)
	if err != nil {
		return err
	}
	for _, p := range []string{"READ_ACP", "WRITE"} {
		a.grantees = append(a.grantees, &grantee{xsiType: typeGroup, tag: "URI", name: logDeliveryURI, permission: p})
	}
	if _, err := s.setACL(target, a); err != nil {
		return err
	}
	return put()
}

func hexSum(b []byte) string { return hex.EncodeToString(b) }
