package s3cmd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

// config holds the program settings. Options that can appear in the config
// file are listed in configFields under their external name.
type config struct {
	AccessKey, SecretKey, AccessToken                 string
	HostBase, HostBucket                              string
	StsEndpoint, SimpledbHost, CloudfrontHost         string
	KmsKey                                            string
	Verbosity                                         int
	ProgressMeter                                     bool
	SendChunk, RecvChunk                              int
	ListMD5, LongListing, HumanReadableSizes          bool
	Force, ServerSideEncryption                       bool
	Enable, ACLPublic                                 *bool
	GetContinue, PutContinue                          bool
	UploadID                                          string
	SkipExisting, Recursive                           bool
	RestoreDays                                       int
	RestorePriority                                   string
	ProxyHost                                         string
	ProxyPort                                         int
	Encrypt, DryRun                                   bool
	AddEncodingExts                                   string
	PreserveAttrs, KeepDirs                           bool
	DeleteRemoved, DeleteAfter, DeleteAfterFetch      bool
	MaxDelete, Limit                                  int
	DelayUpdates                                      bool
	GpgPassphrase, GpgCommand, GpgEncrypt, GpgDecrypt string
	UseHTTPS                                          bool
	CaCertsFile, SslClientKeyFile, SslClientCertFile  string
	CheckSslCertificate, CheckSslHostname             bool
	BucketLocation, DefaultMimeType                   string
	GuessMimeType, UseMimeMagic                       bool
	MimeType                                          string
	EnableMultipart                                   bool
	MultipartChunkSizeMB, MultipartCopyChunkSizeMB    int
	MultipartMaxChunks                                int
	Encoding, UrlencodingMode, LogTargetPrefix        string
	ReducedRedundancy                                 bool
	StorageClass                                      string
	FollowSymlinks                                    bool
	SocketTimeout                                     int
	InvalidateOnCf, InvalidateDefaultIndexOnCf        bool
	InvalidateDefaultIndexRootOnCf                    bool
	WebsiteIndex, WebsiteError, WebsiteEndpoint       string
	CacheFile, AddHeaders                             string
	ExpiryDays, ExpiryDate, ExpiryPrefix              string
	SkipDestinationValidation, SignatureV2            bool
	LimitRate                                         int
	RequesterPays, StopOnError                        bool
	ContentDisposition, ContentType                   string
	Stats, UseHTTPExpect, SignurlUseHTTPS             bool
	ThrottleMax                                       int
	PublicURLUseHTTPS, ConnectionPooling              bool
	ConnectionMaxAge                                  int
	ListAllowUnordered                                bool
	MaxRetries                                        int

	// not settable from the config file
	noAccessLogging        bool // --no-access-logging: log_target_prefix is False
	extraHeaders           headers
	aclGrants, aclRevokes  []aclArg
	preserveAttrsList      []string
	checkSize, checkMD5    bool // sync_checks
	exclude, include       []*pattern
	additionalDestinations []string
	filesFrom              []string
	removeHeaders          []string

	tokenRefresh    bool
	tokenExpiration time.Time
	tokenLastUpdate time.Time
}

var cfg *config
var configFields map[string]any

func init() { initConfig() }

//nolint:goconst // the table of all option names reads best with literals
func initConfig() {
	cfg = &config{
		HostBase:        "s3.amazonaws.com",
		HostBucket:      "%(bucket)s.s3.amazonaws.com",
		StsEndpoint:     "sts.amazonaws.com",
		SimpledbHost:    "sdb.amazonaws.com",
		CloudfrontHost:  "cloudfront.amazonaws.com",
		Verbosity:       levelWarning,
		ProgressMeter:   term.IsTerminal(int(os.Stdout.Fd())),
		SendChunk:       64 * 1024,
		RecvChunk:       64 * 1024,
		RestoreDays:     1,
		RestorePriority: "Standard",
		ProxyPort:       3128,
		PreserveAttrs:   true,
		MaxDelete:       -1,
		Limit:           -1,
		GpgEncrypt: "%(gpg_command)s -c --verbose --no-use-agent --batch --yes --passphrase-fd " +
			"%(passphrase_fd)s -o %(output_file)s %(input_file)s",
		GpgDecrypt: "%(gpg_command)s -d --verbose --no-use-agent --batch --yes --passphrase-fd " +
			"%(passphrase_fd)s -o %(output_file)s %(input_file)s",
		UseHTTPS:                       true,
		CheckSslCertificate:            true,
		CheckSslHostname:               true,
		BucketLocation:                 "US",
		DefaultMimeType:                "binary/octet-stream",
		GuessMimeType:                  true,
		UseMimeMagic:                   true,
		EnableMultipart:                true,
		MultipartChunkSizeMB:           15,
		MultipartCopyChunkSizeMB:       1024,
		MultipartMaxChunks:             10000,
		Encoding:                       localeEncoding(),
		UrlencodingMode:                "normal",
		SocketTimeout:                  300,
		InvalidateDefaultIndexRootOnCf: true,
		WebsiteIndex:                   "index.html",
		//nolint:revive // website endpoints of S3 only speak plain HTTP
		WebsiteEndpoint:   "http://%(bucket)s.s3-website-%(location)s.amazonaws.com/",
		ThrottleMax:       100,
		ConnectionPooling: true,
		ConnectionMaxAge:  5,
		MaxRetries:        5,

		extraHeaders:      headers{},
		preserveAttrsList: []string{"uname", "uid", "gname", "gid", "atime", "mtime", "ctime", "mode", "md5"},
		checkSize:         true,
		checkMD5:          true,
		tokenRefresh:      true,
	}
	c := cfg
	configFields = map[string]any{
		"access_key":                          &c.AccessKey,
		"secret_key":                          &c.SecretKey,
		"access_token":                        &c.AccessToken,
		"host_base":                           &c.HostBase,
		"host_bucket":                         &c.HostBucket,
		"sts_endpoint":                        &c.StsEndpoint,
		"kms_key":                             &c.KmsKey,
		"simpledb_host":                       &c.SimpledbHost,
		"cloudfront_host":                     &c.CloudfrontHost,
		"verbosity":                           &c.Verbosity,
		"progress_meter":                      &c.ProgressMeter,
		"send_chunk":                          &c.SendChunk,
		"recv_chunk":                          &c.RecvChunk,
		"list_md5":                            &c.ListMD5,
		"long_listing":                        &c.LongListing,
		"human_readable_sizes":                &c.HumanReadableSizes,
		"force":                               &c.Force,
		"server_side_encryption":              &c.ServerSideEncryption,
		"enable":                              &c.Enable,
		"acl_public":                          &c.ACLPublic,
		"get_continue":                        &c.GetContinue,
		"put_continue":                        &c.PutContinue,
		"upload_id":                           &c.UploadID,
		"skip_existing":                       &c.SkipExisting,
		"recursive":                           &c.Recursive,
		"restore_days":                        &c.RestoreDays,
		"restore_priority":                    &c.RestorePriority,
		"proxy_host":                          &c.ProxyHost,
		"proxy_port":                          &c.ProxyPort,
		"encrypt":                             &c.Encrypt,
		"dry_run":                             &c.DryRun,
		"add_encoding_exts":                   &c.AddEncodingExts,
		"preserve_attrs":                      &c.PreserveAttrs,
		"keep_dirs":                           &c.KeepDirs,
		"delete_removed":                      &c.DeleteRemoved,
		"delete_after":                        &c.DeleteAfter,
		"delete_after_fetch":                  &c.DeleteAfterFetch,
		"max_delete":                          &c.MaxDelete,
		"limit":                               &c.Limit,
		"delay_updates":                       &c.DelayUpdates,
		"gpg_passphrase":                      &c.GpgPassphrase,
		"gpg_command":                         &c.GpgCommand,
		"gpg_encrypt":                         &c.GpgEncrypt,
		"gpg_decrypt":                         &c.GpgDecrypt,
		"use_https":                           &c.UseHTTPS,
		"ca_certs_file":                       &c.CaCertsFile,
		"ssl_client_key_file":                 &c.SslClientKeyFile,
		"ssl_client_cert_file":                &c.SslClientCertFile,
		"check_ssl_certificate":               &c.CheckSslCertificate,
		"check_ssl_hostname":                  &c.CheckSslHostname,
		"bucket_location":                     &c.BucketLocation,
		"default_mime_type":                   &c.DefaultMimeType,
		"guess_mime_type":                     &c.GuessMimeType,
		"use_mime_magic":                      &c.UseMimeMagic,
		"mime_type":                           &c.MimeType,
		"enable_multipart":                    &c.EnableMultipart,
		"multipart_chunk_size_mb":             &c.MultipartChunkSizeMB,
		"multipart_copy_chunk_size_mb":        &c.MultipartCopyChunkSizeMB,
		"multipart_max_chunks":                &c.MultipartMaxChunks,
		"encoding":                            &c.Encoding,
		"urlencoding_mode":                    &c.UrlencodingMode,
		"log_target_prefix":                   &c.LogTargetPrefix,
		"reduced_redundancy":                  &c.ReducedRedundancy,
		"storage_class":                       &c.StorageClass,
		"follow_symlinks":                     &c.FollowSymlinks,
		"socket_timeout":                      &c.SocketTimeout,
		"invalidate_on_cf":                    &c.InvalidateOnCf,
		"invalidate_default_index_on_cf":      &c.InvalidateDefaultIndexOnCf,
		"invalidate_default_index_root_on_cf": &c.InvalidateDefaultIndexRootOnCf,
		"website_index":                       &c.WebsiteIndex,
		"website_error":                       &c.WebsiteError,
		"website_endpoint":                    &c.WebsiteEndpoint,
		"cache_file":                          &c.CacheFile,
		"add_headers":                         &c.AddHeaders,
		"expiry_days":                         &c.ExpiryDays,
		"expiry_date":                         &c.ExpiryDate,
		"expiry_prefix":                       &c.ExpiryPrefix,
		"skip_destination_validation":         &c.SkipDestinationValidation,
		"signature_v2":                        &c.SignatureV2,
		"limitrate":                           &c.LimitRate,
		"requester_pays":                      &c.RequesterPays,
		"stop_on_error":                       &c.StopOnError,
		"content_disposition":                 &c.ContentDisposition,
		"content_type":                        &c.ContentType,
		"stats":                               &c.Stats,
		"use_http_expect":                     &c.UseHTTPExpect,
		"signurl_use_https":                   &c.SignurlUseHTTPS,
		"throttle_max":                        &c.ThrottleMax,
		"public_url_use_https":                &c.PublicURLUseHTTPS,
		"connection_pooling":                  &c.ConnectionPooling,
		"connection_max_age":                  &c.ConnectionMaxAge,
		"list_allow_unordered":                &c.ListAllowUnordered,
		"max_retries":                         &c.MaxRetries,
	}
	_ = setCharset(cfg.Encoding) // UTF-8 stays in use for an unknown locale
}

// optionList returns the sorted names of all options that have a value;
// tri-state options only count once they are set.
func optionList() []string {
	var l []string
	for k, v := range configFields {
		if p, ok := v.(**bool); ok && *p == nil {
			continue
		}
		l = append(l, k)
	}
	slices.Sort(l)
	return l
}

func parseBool(s string) (val, ok bool) {
	switch strings.ToLower(s) {
	case xmlTrue, "yes", "on", "1":
		return true, true
	case xmlFalse, "no", "off", "0":
		return false, true
	}
	return false, false
}

func (c *config) updateOption(option, value string) error {
	for strings.HasPrefix(value, "$") {
		v, ok := os.LookupEnv(value[1:])
		if !ok {
			return nil
		}
		value = v
	}
	switch option {
	case "verbosity":
		n, err := pyInt(value)
		if err != nil {
			lv, ok := levelValues[value]
			if !ok {
				return valueErr("Config: verbosity level '%s' is not valid", value)
			}
			n = int64(lv)
		}
		c.Verbosity = int(n)
		return nil
	case "limitrate":
		num, shift := value, 0
		if l := strings.ToLower(value); strings.HasSuffix(l, "k") {
			num, shift = value[:len(value)-1], 10
		} else if strings.HasSuffix(l, "m") {
			num, shift = value[:len(value)-1], 20
		}
		n, err := pyInt(num)
		if err != nil {
			return valueErr("Config: value of option %s must have suffix m, k, or nothing, not '%s'", option, value)
		}
		c.LimitRate = int(n << shift)
		return nil
	case "host_base", "host_bucket", "cloudfront_host":
		value = strings.TrimPrefix(value, "http://")
		value = strings.TrimPrefix(value, "https://")
	case optLogTarget:
		c.noAccessLogging = false
	}
	switch p := configFields[option].(type) {
	case *string:
		*p = value
	case *bool, **bool:
		b, ok := parseBool(value)
		if !ok {
			return valueErr("Config: value of option '%s' must be Yes or No, not '%s'", option, value)
		}
		if bp, isPlain := p.(*bool); isPlain {
			*bp = b
		} else {
			*(p.(**bool)) = &b
		}
	case *int:
		n, err := pyInt(value)
		if err != nil {
			return valueErr("Config: value of option '%s' must be an integer, not '%s'", option, value)
		}
		*p = int(n)
	}
	if option == "encoding" {
		return setCharset(c.Encoding)
	}
	return nil
}

func fieldString(name string) string {
	switch p := configFields[name].(type) {
	case *string:
		if name == optLogTarget && cfg.noAccessLogging {
			return "False"
		}
		return *p
	case *bool:
		return pyBool(*p)
	case **bool:
		return pyBool(*p != nil && **p)
	case *int:
		if name == "verbosity" {
			if n, ok := levelNames[*p]; ok {
				return n
			}
		}
		return strconv.Itoa(*p)
	}
	return ""
}

func (*config) dump(w io.Writer) error {
	var b strings.Builder
	b.WriteString("[default]\n")
	for _, o := range optionList() {
		fmt.Fprintf(&b, "%s = %s\n", o, fieldString(o))
	}
	_, err := io.WriteString(w, encodeOutput(b.String()))
	return err
}

var (
	reCfgComment = regexp.MustCompile(`^\s*#`)
	reCfgSection = regexp.MustCompile(`^\[([^\]]+)\]`)
	reCfgData    = regexp.MustCompile(`^\s*([\p{L}\p{N}_]+)\s*=\s*(.*)`)
	reCfgQuotes  = regexp.MustCompile(`^"(.*)"\s*$`)
	secretFields = []string{"access_key", "secret_key", "access_token", "gpg_passphrase"}
)

// maskSecret shows just enough of a secret to recognise it.
func maskSecret(v string) string {
	if v == "" {
		return ""
	}
	r := []rune(v)
	return fmt.Sprintf("%s...%d_chars...%s", string(r[:min(2, len(r))]), len(r)-3, string(r[len(r)-1:]))
}

func parseConfigFile(file string) (map[string]string, error) {
	debugf("ConfigParser: Reading file '%s'", file)
	f, err := openLocal(file)
	if err != nil {
		return nil, err
	}
	defer closeQuietly(f)
	if fi, err := f.Stat(); err == nil && fi.IsDir() {
		return nil, &os.PathError{Op: opRead, Path: file, Err: errIsDir}
	}
	vals := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		line := validUTF8(strings.TrimSuffix(sc.Text(), "\r"))
		if strings.TrimSpace(line) == "" || reCfgComment.MatchString(line) || reCfgSection.MatchString(line) {
			continue
		}
		m := reCfgData.FindStringSubmatch(line)
		if m == nil {
			warningf("Ignoring invalid line in '%s': %s\n", file, line)
			continue
		}
		key, value := m[1], m[2]
		if q := reCfgQuotes.FindStringSubmatch(value); q != nil {
			value = q[1]
		}
		vals[key] = value
		if in(key, secretFields...) {
			value = maskSecret(value)
		}
		debugf("ConfigParser: %s->%s", key, value)
	}
	return vals, sc.Err()
}

func (c *config) readConfigFile(file string) error {
	vals, err := parseConfigFile(file)
	if err != nil {
		return err
	}
	for _, o := range optionList() {
		if v, ok := vals[o]; ok {
			if err := c.updateOption(o, strings.TrimSpace(v)); err != nil {
				return err
			}
		}
	}
	if v := strings.TrimSpace(vals[optACLPublic]); v != "" {
		if err := c.updateOption(optACLPublic, v); err != nil {
			return err
		}
	}
	if v := vals["add_headers"]; v != "" {
		for h := range strings.SplitSeq(v, ",") {
			k, val, ok := strings.Cut(h, ":")
			if !ok {
				return valueErr("not enough values to unpack (expected 2, got 1)")
			}
			c.extraHeaders.set(strings.TrimSpace(k), strings.TrimSpace(val))
		}
	}
	return nil
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// load reads the config file and finds credentials: from the file, the
// command line, the environment, or the EC2/STS role services.
func (c *config) load(file string, accessKey, secretKey, accessToken *string) error {
	if err := c.readConfigFile(file); err != nil {
		if _, ok := errors.AsType[*os.PathError](err); !ok {
			return err
		}
		for _, v := range []string{"AWS_SHARED_CREDENTIALS_FILE", "AWS_CREDENTIAL_FILE", "AWS_PROFILE"} {
			if _, ok := os.LookupEnv(v); ok {
				if err := c.awsCredentialFile(); err != nil {
					return err
				}
				break
			}
		}
	}
	if accessKey != nil && *accessKey != "" && secretKey != nil {
		c.AccessKey, c.SecretKey = *accessKey, *secretKey
	}
	if accessToken != nil && *accessToken != "" {
		c.AccessToken = *accessToken
		c.tokenRefresh = false
	}
	if c.AccessKey == "" {
		if ak := firstEnv("AWS_ACCESS_KEY", "AWS_ACCESS_KEY_ID"); ak != "" {
			sk := firstEnv("AWS_SECRET_KEY", "AWS_SECRET_ACCESS_KEY")
			if sk == "" {
				return valueErr("AWS_ACCESS_KEY environment variable is used but AWS_SECRET_KEY variable is missing")
			}
			c.AccessKey, c.SecretKey = ak, sk
			if t := firstEnv("AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN"); t != "" {
				c.tokenRefresh = false
				c.AccessToken = t
			}
		} else if err := c.roleConfig(); err != nil {
			return &roleError{err}
		}
	}
	if c.KmsKey != "" && c.ServerSideEncryption {
		warningf(
			"Cannot have server_side_encryption (S3 SSE) and KMS_key set (S3 KMS). KMS encryption will be used. Please " +
				"set server_side_encryption to False",
		)
	}
	if c.KmsKey != "" && c.SignatureV2 {
		return &unexpectedError{"KMS encryption requires signature v4. Please set signature_v2 to False"}
	}
	return nil
}

// roleError means that no credentials could be obtained anywhere.
type roleError struct{ err error }

func (e *roleError) Error() string { return e.err.Error() }
func (e *roleError) Unwrap() error { return e.err }

type unexpectedError struct{ msg string }

func (e *unexpectedError) Error() string { return e.msg }

var errNoRole = errors.New("None")

func (c *config) setRole(ak, sk, token, expiration string) error {
	exp, err := parseDate(expiration)
	if err != nil {
		return err
	}
	c.AccessKey, c.SecretKey, c.AccessToken = ak, sk, token
	// margin in case the clock of this machine is off
	c.tokenExpiration = exp.Add(-15 * time.Minute)
	c.tokenLastUpdate = time.Now()
	return nil
}

// roleTransport talks to the STS and EC2 metadata services. Replaced by tests.
var roleTransport http.RoundTripper = &http.Transport{}

func (c *config) roleConfig() error {
	client := &http.Client{Timeout: 2 * time.Second, Transport: roleTransport}
	do := func(method, url string, hdr map[string]string) (int, []byte, error) {
		//nolint:gosec // the STS endpoint is configurable on purpose
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			return 0, nil, err
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req) //nolint:gosec // see above
		if err != nil {
			return 0, nil, err
		}
		defer closeQuietly(resp.Body)
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, b, err
	}

	if arn := os.Getenv("AWS_ROLE_ARN"); arn != "" {
		params := map[string]string{
			"Action": "AssumeRole", "Version": "2011-06-15", "RoleArn": arn,
			"RoleSessionName": fmt.Sprintf("role-session-%d", time.Now().Unix()),
		}
		if tf := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"); tf != "" {
			tok, err := os.ReadFile(tf) //nolint:gosec // provided by the environment on purpose
			if err != nil {
				return err
			}
			params["Action"] = "AssumeRoleWithWebIdentity"
			params["WebIdentityToken"] = strings.TrimRight(string(tok), " \t\r\n")
		}
		endpoint := c.StsEndpoint
		if e, ok := os.LookupEnv("AWS_STS_ENDPOINT"); ok {
			endpoint = e
		}
		if os.Getenv("AWS_STS_REGIONAL_ENDPOINTS") == "regional" {
			region := os.Getenv("AWS_REGION")
			if region == "" {
				region = c.BucketLocation
			}
			endpoint = "sts." + region + ".amazonaws.com"
		}
		status, body, err := do("POST", "https://"+endpoint+"/"+formatParams(params, false, nil), nil)
		if err != nil {
			return err
		}
		if status != 200 || len(body) <= 1 {
			return errNoRole
		}
		tree, err := getTreeFromXML(body)
		if err != nil {
			return err
		}
		if tree.tag != "AssumeRoleResponse" && tree.tag != "AssumeRoleWithWebIdentityResponse" {
			return &unexpectedError{fmt.Sprintf("Unexpected XML message from STS server: <%s />", tree.tag)}
		}
		creds := tree.find(".//Credentials")
		if creds == nil {
			return errNoRole
		}
		return c.setRole(
			creds.textOf("AccessKeyId"),
			creds.textOf("SecretAccessKey"),
			creds.textOf("SessionToken"),
			creds.textOf("Expiration"),
		)
	}

	//nolint:revive // the metadata service only speaks plain HTTP
	const base = "http://169.254.169.254/latest/"
	auth := map[string]string{}
	// IMDSv2 token; optional, as some lookalikes only implement IMDSv1
	ttl := map[string]string{"X-aws-ec2-metadata-token-ttl-seconds": "60"}
	if st, tok, err := do("PUT", base+"api/token", ttl); err == nil && st == 200 {
		auth["X-aws-ec2-metadata-token"] = string(tok)
	}
	//nolint:gosec // a path, not a credential
	const credPath = "meta-data/iam/security-credentials/"
	st, role, err := do("GET", base+credPath, auth)
	if err != nil {
		return err
	}
	if st != 200 || len(role) <= 1 {
		return errNoRole
	}
	st, body, err := do("GET", base+credPath+string(role), auth)
	if err != nil {
		return err
	}
	if st != 200 {
		return errNoRole
	}
	var creds struct{ AccessKeyId, SecretAccessKey, Token, Expiration string }
	if err := json.Unmarshal(body, &creds); err != nil {
		return err
	}
	return c.setRole(creds.AccessKeyId, creds.SecretAccessKey, creds.Token, creds.Expiration)
}

func (c *config) roleRefresh() {
	if !c.tokenRefresh {
		return
	}
	now := time.Now()
	if now.Before(c.tokenExpiration) && !c.tokenLastUpdate.IsZero() && !c.tokenLastUpdate.After(now) {
		return
	}
	if err := c.roleConfig(); err != nil {
		warningf("Could not refresh role")
	}
}

// parseIni reads an AWS credentials file. Lines before the first section
// belong to "default": that is the deprecated credentials file format.
func parseIni(data string) (map[string]map[string]string, error) {
	res := map[string]map[string]string{}
	section := "default"
	for i, line := range strings.Split(data, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || t[0] == '#' || t[0] == ';' {
			continue
		}
		if m := reCfgSection.FindStringSubmatch(t); m != nil {
			section = m[1]
			if res[section] == nil {
				res[section] = map[string]string{}
			}
			continue
		}
		p := strings.IndexAny(t, "=:")
		if p <= 0 {
			if line[0] == ' ' || line[0] == '\t' {
				continue // continuation of a nested setting
			}
			return nil, fmt.Errorf("[line %2d]: %s", i+1, pyRepr(line))
		}
		if res[section] == nil {
			res[section] = map[string]string{}
		}
		res[section][strings.ToLower(strings.TrimSpace(t[:p]))] = strings.TrimSpace(t[p+1:])
	}
	return res, nil
}

func (c *config) awsCredentialFile() error {
	home, _ := os.UserHomeDir()
	file := filepath.Join(home, ".aws", "credentials")
	if env := firstEnv("AWS_SHARED_CREDENTIALS_FILE", "AWS_CREDENTIAL_FILE"); env != "" && isFile(env) {
		file = env
	} else if !isFile(file) {
		return nil
	}
	debugf("Reading AWS credentials from %s", file)
	data, err := os.ReadFile(file) //nolint:gosec // the location is configurable on purpose
	if err != nil {
		warningf("%s accessing credentials file %s", pyErr(err), file)
		return nil
	}
	ini, err := parseIni(string(data))
	if err != nil {
		return valueErr("Error reading aws_credential_file (%s): %s", file, err)
	}
	profile, ok := os.LookupEnv("AWS_PROFILE")
	if !ok {
		profile = "default"
	}
	debugf("Using AWS profile '%s'", profile)
	if ini[profile] == nil {
		warningf("Couldn't find AWS Profile '%s' in the credentials file '%s'", profile, file)
		return nil
	}
	get := func(key, legacy string) string {
		if v, ok := ini[profile][key]; ok {
			return v
		}
		if legacy == "" {
			return ""
		}
		warningf("Couldn't find key '%s' for the AWS Profile '%s' in the credentials file '%s'", key, profile, file)
		v, ok := ini["default"][strings.ToLower(legacy)]
		if ok {
			warningf(
				"Legacy configuration key '%s' used, please use the standardized config format as described here: "+
					"https://aws.amazon.com/blogs/security/a-new-and-standardized-way-to-manage-credentials-in-the-aws-sdks/",
				legacy,
			)
		}
		return v
	}
	for _, k := range [][3]string{
		{"access_key", "aws_access_key_id", "AWSAccessKeyId"},
		{"secret_key", "aws_secret_access_key", "AWSSecretKey"},
		{"access_token", "aws_session_token", ""},
	} {
		if v := get(k[1], k[2]); v != "" {
			if err := c.updateOption(k[0], v); err != nil {
				return err
			}
		}
	}
	return nil
}
