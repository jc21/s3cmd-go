package s3cmd

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	cfAPIVersion = "2010-11-01"
	cfResource   = "/" + cfAPIVersion + "/distribution"
	//nolint:revive // an identifier, the scheme is part of it
	cfXMLNS = "http://cloudfront.amazonaws.com/doc/" + cfAPIVersion + "/"
)

// cfOptions are the command line options of the CloudFront commands.
type cfOptions struct {
	cnamesAdd, cnamesRemove             []string
	comment, defaultRootObject, logging *string
	noLogging                           bool
	enable                              *bool
}

var cf cfOptions

// op is the name of the operation for messages.
func cfRequest(op, method, resource, body, etag string) (*response, error) {
	for retries := cfg.MaxRetries; ; retries-- {
		h := headers{"x-amz-date": time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 +0000")}
		if etag != "" {
			h["if-match"] = etag
		}
		if body != "" {
			h[hdrContentType] = mimeTextPlain
		}
		if cfg.AccessToken != "" {
			cfg.roleRefresh()
			h["x-amz-security-token"] = cfg.AccessToken
		}
		h["authorization"] = "AWS " + cfg.AccessKey + ":" + signStringV2(h["x-amz-date"])
		debugf("send_request(): %s %s", method, cfResource+resource)
		resp, err := roundTrip(&wireRequest{method: method, host: cfg.CloudfrontHost, ssl: true, uri: cfResource + resource,
			headers: h, body: strings.NewReader(body), size: int64(len(body))})
		if err == nil {
			err = resp.readAll()
		}
		if err != nil {
			return nil, err
		}
		debugf("CloudFront: response: %s", resp)
		if resp.status >= 200 && resp.status <= 299 {
			return resp, nil
		}
		e := newS3Error(resp)
		e.cloudfront = true
		if resp.status < 500 || retries <= 0 {
			return nil, e
		}
		warningf("Retrying failed request: %s (%s)", op, e)
		waitRetry(retries)
	}
}

func cfTree(resp *response, tag string) (*node, error) {
	t, err := getTreeFromXML(resp.data)
	if err != nil {
		return nil, err
	}
	if t.tag != tag {
		return nil, valueErr("Expected <%s /> xml, got: <%s />", tag, t.tag)
	}
	return t, nil
}

func (n *node) all(tag string) []string {
	var l []string
	for _, c := range n.children {
		if c.tag == tag {
			l = append(l, c.text)
		}
	}
	return l
}

// distConfig is the configuration of a distribution. Distribution summaries
// have the same elements except for the logging.
type distConfig struct {
	s3Origin, customOrigin *string
	callerRef, comment     string
	cnames                 []string
	enabled                bool
	defaultRoot            string
	logging                *s3URI
}

func parseDistSummary(t *node) *distConfig {
	c := &distConfig{
		callerRef: t.textOf("CallerReference"),
		comment:   t.textOf("Comment"),
		enabled: strings.EqualFold(
			t.textOf("Enabled"),
			xmlTrue,
		),
		defaultRoot: t.textOf("DefaultRootObject"),
		cnames:      t.all("CNAME"),
	}
	if o := t.find("S3Origin"); o != nil {
		n := o.textOf("DNSName")
		c.s3Origin = &n
	}
	if o := t.find("CustomOrigin"); o != nil {
		n := o.textOf("DNSName")
		c.customOrigin = &n
	}
	return c
}

func parseDistConfig(t *node) *distConfig {
	c := parseDistSummary(t)
	if l := t.find(".//Logging"); l != nil {
		bucket, ok := bucketFromHostname(l.textOf("Bucket"))
		if !ok {
			warningf("Logging to unparsable bucket name: %s", bucket)
		}
		c.logging = &s3URI{kind: kindS3, bucket: bucket, object: l.textOf("Prefix")}
	}
	return c
}

func (c *distConfig) origin() (string, error) {
	switch {
	case c.s3Origin != nil:
		u, err := httpURLToS3URI(*c.s3Origin)
		if err != nil {
			return "", err
		}
		return u.uri(), nil
	case c.customOrigin != nil:
		return "http://" + *c.customOrigin + "/", nil
	}
	return "<unknown>", nil
}

func (c *distConfig) toXML() (string, error) {
	if c.s3Origin == nil {
		return "", paramErr("Only distributions with an S3 bucket as origin can be changed.")
	}
	t := &node{tag: "DistributionConfig", attrs: []xmlAttr{{attrXMLNS, cfXMLNS}}}
	// The order of the elements matters
	t.add("S3Origin", "").add("DNSName", *c.s3Origin)
	t.add("CallerReference", c.callerRef)
	for _, n := range c.cnames {
		t.add("CNAME", strings.ToLower(n))
	}
	if c.comment != "" {
		t.add("Comment", c.comment)
	}
	t.add("Enabled", fmt.Sprint(c.enabled))
	if c.defaultRoot != "" { // an empty element is considered malformed
		t.add("DefaultRootObject", c.defaultRoot)
	}
	if c.logging != nil {
		l := t.add("Logging", "")
		l.add("Bucket", hostnameFromBucket(c.logging.bucket))
		l.add("Prefix", c.logging.object)
	}
	return t.String(), nil
}

func (c *distConfig) applyOptions() error {
	if cf.logging != nil {
		u, err := s3Arg(*cf.logging)
		if err != nil {
			return err
		}
		c.logging = u
	}
	for _, n := range cf.cnamesAdd {
		c.cnames = addUnique(c.cnames, n)
	}
	return nil
}

type distribution struct {
	id, status, domain string
	config             *distConfig
	etag               string
}

func (d *distribution) uri() string { return "cf://" + d.id }

func parseDistribution(resp *response) (*distribution, error) {
	t, err := cfTree(resp, "Distribution")
	if err != nil {
		return nil, err
	}
	c := t.find(".//DistributionConfig")
	if c == nil {
		return nil, valueErr("Distribution without DistributionConfig")
	}
	return &distribution{id: t.textOf("Id"), status: t.textOf("Status"), domain: t.textOf("DomainName"),
		config: parseDistConfig(c), etag: resp.headers["etag"]}, nil
}

func cfList() ([]*distribution, error) {
	resp, err := cfRequest("GetList", "GET", "", "", "")
	if err != nil {
		return nil, err
	}
	t, err := cfTree(resp, "DistributionList")
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(t.textOf("IsTruncated"), xmlTrue) {
		return nil, &unexpectedError{"List is truncated. Listing that many distributions is not supported."}
	}
	var list []*distribution
	for _, s := range t.descendants("DistributionSummary", nil) {
		list = append(
			list,
			&distribution{
				id:     s.textOf("Id"),
				status: s.textOf("Status"),
				domain: s.textOf("DomainName"),
				config: parseDistSummary(s),
			},
		)
	}
	return list, nil
}

func cfCheck(u *s3URI) error {
	if u.kind != kindCF {
		return valueErr("Expected CFUri instead of: %s", u)
	}
	return nil
}

func cfGetInfo(u *s3URI) (*distribution, error) {
	if err := cfCheck(u); err != nil {
		return nil, err
	}
	resp, err := cfRequest("GetDistInfo", "GET", "/"+u.bucket, "", "")
	if err != nil {
		return nil, err
	}
	return parseDistribution(resp)
}

func cfGetConfig(u *s3URI) (c *distConfig, etag string, err error) {
	if err := cfCheck(u); err != nil {
		return nil, "", err
	}
	resp, err := cfRequest("GetDistConfig", "GET", "/"+u.bucket+"/config", "", "")
	if err != nil {
		return nil, "", err
	}
	t, err := cfTree(resp, "DistributionConfig")
	if err != nil {
		return nil, "", err
	}
	return parseDistConfig(t), resp.headers["etag"], nil
}

func cfSetConfig(u *s3URI, c *distConfig, etag string) error {
	body, err := c.toXML()
	if err != nil {
		return err
	}
	debugf("SetDistConfig(): Etag = %s", etag)
	debugf("SetDistConfig(): request_body: %s", body)
	_, err = cfRequest("SetDistConfig", "PUT", "/"+u.bucket+"/config", body, etag)
	return err
}

var cfDistCache map[string][]*s3URI // bucket -> distributions

// cfDistributions finds the distributions of a bucket. A cf:// URI is
// returned as it is.
func cfDistributions(u *s3URI) ([]*s3URI, error) {
	if u.kind == kindCF {
		return []*s3URI{u}, nil
	}
	if u.kind != kindS3 {
		return nil, paramErr("CloudFront or S3 URI required instead of: %s", u)
	}
	if cfDistCache == nil {
		list, err := cfList()
		if err != nil {
			return nil, err
		}
		cfDistCache = map[string][]*s3URI{}
		for _, d := range list {
			bucket := ""
			switch {
			case d.config.s3Origin != nil:
				bucket, _ = bucketFromHostname(*d.config.s3Origin)
			case d.config.customOrigin != nil:
				// Buckets set up as website have a custom origin, which
				// starts with the name of the bucket
				bucket, _ = bucketFromHostname(*d.config.customOrigin)
				bucket = bucket[:min(len(bucket), len(u.bucket))]
			default:
				continue
			}
			cfDistCache[bucket] = append(cfDistCache[bucket], &s3URI{kind: kindCF, bucket: d.id})
		}
		debugf("dist_list: %v", cfDistCache)
	}
	l := cfDistCache[u.bucket]
	if len(l) == 0 {
		return nil, paramErr("Unable to translate S3 URI to CloudFront distribution name: %s", u)
	}
	return l, nil
}

func cfArgs(args []string) ([]*s3URI, error) {
	var l []*s3URI
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return nil, err
		}
		d, err := cfDistributions(u)
		if err != nil {
			return nil, err
		}
		l = append(l, d...)
	}
	return l, nil
}

// defaultIndexFile returns the index document of a bucket configured as
// website, if that matters for the invalidation.
func defaultIndexFile(s *s3Client, u *s3URI) (string, error) {
	if !cfg.InvalidateDefaultIndexOnCf && !cfg.InvalidateDefaultIndexRootOnCf {
		return "", nil
	}
	w, err := s.websiteInfo(u)
	if err != nil || w == nil {
		return "", err
	}
	return w.index, nil
}

// cfInvalidate invalidates paths in all distributions of the bucket, or in
// the given distribution.
func cfInvalidate(u *s3URI, paths []string, index string) ([]*response, error) {
	if index != "" && (!cfg.InvalidateDefaultIndexOnCf || cfg.InvalidateDefaultIndexRootOnCf) {
		var l []string
		for _, p := range paths {
			if p != index && !strings.HasSuffix(p, "/"+index) {
				l = append(l, p)
				continue
			}
			if cfg.InvalidateDefaultIndexOnCf {
				l = append(l, p)
			}
			if cfg.InvalidateDefaultIndexRootOnCf {
				l = append(l, strings.TrimSuffix(p, index))
			}
		}
		paths = l
	}
	dists, err := cfDistributions(u)
	if err != nil {
		return nil, err
	}
	if len(paths) > 999 {
		if tmp, err := mkTmpFile(""); err == nil {
			data := []byte(deunicodise(strings.Join(paths, "\n") + "\n"))
			//nolint:gosec // tmp was created by mkTmpFile
			if err := os.WriteFile(deunicodise(tmp), data, 0o600); err == nil {
				warningf("Request to invalidate %d paths (max 999 supported)", len(paths))
				warningf("All the paths are now saved in: %s", tmp)
			}
		}
		return nil, paramErr("Too many paths to invalidate")
	}
	var results []*response
	for _, d := range dists {
		t := &node{tag: "InvalidationBatch"}
		for _, p := range paths {
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			t.add("Path", p)
		}
		t.add("CallerReference", fmt.Sprintf("%s.%s.%d", d.bucket, time.Now().Format("20060102150405"), 1000+randInt(9000)))
		body := t.String()
		debugf("InvalidateObjects(): request_body: %s", body)
		resp, err := cfRequest("Invalidate", "POST", "/"+d.bucket+"/invalidation", body, "")
		if err != nil {
			return nil, err
		}
		resp.distID = d.bucket
		if resp.status == 201 {
			t, err := cfTree(resp, "Invalidation")
			if err != nil {
				return nil, err
			}
			resp.requests = t.textOf("Id")
		}
		results = append(results, resp)
	}
	return results, nil
}

func pretty(label string, value any) { output("%-15s %v", label+":", value) }

// Commands. Upstream forgets to set the exit code for all but cfinval, which
// results in 1.

func cmdCfInfo(args []string) (int, error) {
	if len(args) == 0 {
		list, err := cfList()
		if err != nil {
			return 0, err
		}
		for _, d := range list {
			origin, err := d.config.origin()
			if err != nil {
				return 0, err
			}
			pretty("Origin", origin)
			pretty("DistId", d.uri())
			pretty("DomainName", d.domain)
			if d.config.cnames != nil {
				pretty("CNAMEs", strings.Join(d.config.cnames, ", "))
			}
			pretty("Status", d.status)
			pretty("Enabled", pyBool(d.config.enabled))
			output("")
		}
		return exGeneral, nil
	}
	uris, err := cfArgs(args)
	if err != nil {
		return 0, err
	}
	for _, u := range uris {
		d, err := cfGetInfo(u)
		if err != nil {
			return 0, err
		}
		c := d.config
		origin, err := c.origin()
		if err != nil {
			return 0, err
		}
		pretty("Origin", origin)
		pretty("DistId", d.uri())
		pretty("DomainName", d.domain)
		pretty("CNAMEs", strings.ToLower(strings.Join(c.cnames, ", ")))
		pretty("Status", d.status)
		pretty("Comment", c.comment)
		pretty("Enabled", pyBool(c.enabled))
		pretty("DfltRootObject", c.defaultRoot)
		if c.logging != nil {
			pretty("Logging", c.logging)
		} else {
			pretty("Logging", "Disabled")
		}
		pretty("Etag", d.etag)
	}
	return exGeneral, nil
}

func cmdCfCreate(args []string) (int, error) {
	var buckets []*s3URI
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return 0, err
		}
		switch {
		case u.kind != kindS3:
			return 0, paramErr("Distribution can only be created from a s3:// URI instead of: %s", a)
		case u.object != "":
			return 0, paramErr("Use s3:// URI with a bucket name only instead of: %s", a)
		case !u.isDNSCompatible():
			return 0, paramErr("CloudFront can only handle lowercase-named buckets.")
		}
		buckets = append(buckets, u)
	}
	for _, u := range buckets {
		infof("Creating distribution from: %s", u)
		host := u.hostName()
		c := &distConfig{s3Origin: &host, callerRef: u.uri(), comment: u.publicURL(), enabled: true}
		if cf.comment != nil {
			c.comment = *cf.comment
		}
		if cf.defaultRootObject != nil {
			c.defaultRoot = *cf.defaultRootObject
		}
		if err := c.applyOptions(); err != nil {
			return 0, err
		}
		body, err := c.toXML()
		if err != nil {
			return 0, err
		}
		debugf("CreateDistribution(): request_body: %s", body)
		resp, err := cfRequest("CreateDist", "POST", "", body, "")
		if err != nil {
			return 0, err
		}
		d, err := parseDistribution(resp)
		if err != nil {
			return 0, err
		}
		output("Distribution created:")
		if err := d.show(false); err != nil {
			return 0, err
		}
	}
	return exGeneral, nil
}

// show prints a distribution after a change of it.
func (d *distribution) show(statusFirst bool) error {
	c := d.config
	origin, err := c.origin()
	if err != nil {
		return err
	}
	pretty("Origin", origin)
	pretty("DistId", d.uri())
	pretty("DomainName", d.domain)
	if statusFirst {
		pretty("Status", d.status)
	}
	pretty("CNAMEs", strings.ToLower(strings.Join(c.cnames, ", ")))
	pretty("Comment", c.comment)
	if !statusFirst {
		pretty("Status", d.status)
	}
	pretty("Enabled", pyBool(c.enabled))
	pretty("DefaultRootObject", c.defaultRoot)
	pretty("Etag", d.etag)
	return nil
}

func cmdCfDelete(args []string) (int, error) {
	uris, err := cfArgs(args)
	if err != nil {
		return 0, err
	}
	for _, u := range uris {
		infof("Checking current status of %s", u)
		c, etag, err := cfGetConfig(u)
		if err != nil {
			return 0, err
		}
		if c.enabled {
			infof("Distribution is ENABLED. Disabling first.")
			c.enabled = false
			if err := cfSetConfig(u, c, etag); err != nil {
				return 0, err
			}
			warningf("Waiting for Distribution to become disabled.")
			warningf("This may take several minutes, please wait.")
			for {
				d, err := cfGetInfo(u)
				if err != nil {
					return 0, err
				}
				if d.status == "Deployed" && !d.config.enabled {
					infof("Distribution is now disabled")
					etag = d.etag
					break
				}
				warningf("Still waiting...")
				sleep(10 * time.Second)
			}
		}
		if _, err := cfRequest("DeleteDist", "DELETE", "/"+u.bucket, "", etag); err != nil {
			return 0, err
		}
		output("Distribution %s deleted", u)
	}
	return exGeneral, nil
}

func cmdCfModify(args []string) (int, error) {
	if len(args) > 1 {
		return 0, paramErr("Too many parameters. Modify one Distribution at a time.")
	}
	uris, err := cfArgs(args)
	if err != nil {
		return 0, err
	}
	u := uris[0]
	infof("Checking current status of %s", u)
	c, etag, err := cfGetConfig(u)
	if err != nil {
		return 0, err
	}
	for i := range c.cnames {
		c.cnames[i] = strings.ToLower(c.cnames[i])
	}
	if cf.enable != nil {
		c.enabled = *cf.enable
	}
	if cf.comment != nil {
		c.comment = *cf.comment
	}
	if cf.defaultRootObject != nil {
		c.defaultRoot = *cf.defaultRootObject
	}
	if err := c.applyOptions(); err != nil {
		return 0, err
	}
	if cf.noLogging {
		c.logging = nil
	}
	var keep []string
	for _, n := range c.cnames {
		if !in(n, cf.cnamesRemove...) {
			keep = append(keep, n)
		}
	}
	c.cnames = keep
	if err := cfSetConfig(u, c, etag); err != nil {
		return 0, err
	}
	output("Distribution modified: %s", u)
	d, err := cfGetInfo(u)
	if err != nil {
		return 0, err
	}
	return exGeneral, d.show(true)
}

func cmdCfInvalinfo(args []string) (int, error) {
	uris, err := cfArgs(args)
	if err != nil {
		return 0, err
	}
	var requests []*s3URI
	for _, u := range uris {
		if u.object != "" {
			requests = append(requests, u)
			continue
		}
		resp, err := cfRequest("GetInvalList", "GET", "/"+u.bucket+"/invalidation", "", "")
		if err != nil {
			return 0, err
		}
		t, err := cfTree(resp, "InvalidationList")
		if err != nil {
			return 0, err
		}
		for _, s := range t.descendants("InvalidationSummary", nil) {
			requests = append(requests, &s3URI{kind: kindCF, bucket: u.bucket, object: s.textOf("Id")})
		}
	}
	for _, u := range requests {
		resp, err := cfRequest("GetInvalInfo", "GET", "/"+u.bucket+"/invalidation/"+u.object, "", "")
		if err != nil {
			return 0, err
		}
		t, err := cfTree(resp, "Invalidation")
		if err != nil {
			return 0, err
		}
		batch := t.find("InvalidationBatch")
		if batch == nil {
			return 0, valueErr("Invalidation without InvalidationBatch")
		}
		pretty("URI", u)
		pretty("Status", t.textOf("Status"))
		pretty("Created", t.textOf("CreateTime"))
		pretty("Nr of paths", len(batch.all("Path")))
		pretty("Reference", batch.textOf("CallerReference"))
		output("")
	}
	return exGeneral, nil
}

func cmdCfInvalidate(args []string) (int, error) {
	s := newS3()
	paths := map[string][]string{}
	var buckets []string
	for _, a := range args {
		u, err := s3BucketArg(a)
		if err != nil {
			return 0, err
		}
		p := u.object
		if p == "" || strings.HasSuffix(p, "/") {
			p += "*" // everything below it
		}
		buckets = addUnique(buckets, u.bucket)
		paths[u.bucket] = append(paths[u.bucket], p)
	}
	type job struct {
		bucket, dist *s3URI
		index        string
	}
	var jobs []job
	for _, b := range buckets {
		u := bucketURI(b)
		dists, err := cfDistributions(u)
		if err != nil {
			return 0, err
		}
		index, err := defaultIndexFile(s, u)
		if err != nil {
			return 0, err
		}
		if cfg.DryRun {
			var full []string
			for _, p := range paths[b] {
				full = append(full, composeURI(b, p))
			}
			output("[--dry-run] Would invalidate %s", pyList(full))
			continue
		}
		jobs = append(jobs, job{u, dists[0], index})
	}
	if cfg.DryRun {
		return dryRunExit()
	}
	ret, succeeded := exOK, 0
	for i, j := range jobs {
		if i > 0 {
			output("")
		}
		results, err := cfInvalidate(j.dist, paths[j.bucket.bucket], j.index)
		if err != nil {
			return 0, err
		}
		pretty("URI", j.bucket)
		pretty("DistId", j.dist.bucket)
		pretty("Nr of paths", len(paths[j.bucket.bucket]))
		for _, r := range results {
			if r.status != 201 {
				pretty("Status", fmt.Sprintf("Failed: %d", r.status))
				ret = exGeneral
				continue
			}
			succeeded++
			pretty("Status", "Created")
			pretty("RequestId", r.requests)
			pretty("Info", fmt.Sprintf("Check progress with: s3cmd cfinvalinfo %s/%s", r.distID, r.requests))
		}
		if ret != exOK && cfg.StopOnError {
			errorf("Exiting now because of --stop-on-error")
			break
		}
	}
	if ret != exOK && succeeded > 0 {
		ret = exPartial
	}
	return ret, nil
}
