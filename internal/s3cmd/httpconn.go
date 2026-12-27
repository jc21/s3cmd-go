package s3cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const expectContinueTimeout = 2 * time.Second

// rootCtx applies to all requests, see catchInterrupt.
var rootCtx = context.Background()

// timeoutConn applies socket_timeout to each individual read and write.
// Writes also extend the read deadline: the transport always has a read
// pending, and it must not expire while a long upload is progressing.
type timeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *timeoutConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *timeoutConn) Write(p []byte) (int, error) {
	if err := c.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

var (
	transportMu sync.Mutex
	transports  = map[string]*http.Transport{}
)

// resetTransport makes changed connection settings take effect.
func resetTransport() {
	transportMu.Lock()
	defer transportMu.Unlock()
	transports = map[string]*http.Transport{}
}

// getTransport returns the connection pool to use for host. IP addresses get
// a pool of their own: they are not sent as TLS server name, so verifyConn
// could not tell otherwise which address the certificate has to match.
func getTransport(host string) (*http.Transport, error) {
	ip := ""
	if h := (&url.URL{Host: host}).Hostname(); net.ParseIP(h) != nil {
		ip = h
	}
	transportMu.Lock()
	defer transportMu.Unlock()
	if t := transports[ip]; t != nil {
		return t, nil
	}
	t, err := newTransport(ip)
	if err == nil {
		transports[ip] = t
	}
	return t, err
}

func newTransport(ip string) (*http.Transport, error) {
	timeout := time.Duration(cfg.SocketTimeout) * time.Second
	dialer := &net.Dialer{Timeout: timeout}
	tlsCfg, err := tlsConfig(ip)
	if err != nil {
		return nil, err
	}
	t := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			debugf("ConnMan.get(): creating new connection: %s", addr)
			c, err := dialer.DialContext(ctx, network, addr)
			if err != nil || timeout <= 0 {
				return c, err
			}
			return &timeoutConn{c, timeout}, nil
		},
		TLSClientConfig:       tlsCfg,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{}, // HTTP/1.1 only
		DisableCompression:    true,
		DisableKeepAlives:     !cfg.ConnectionPooling,
		IdleConnTimeout:       time.Duration(cfg.ConnectionMaxAge) * time.Second,
		ExpectContinueTimeout: expectContinueTimeout,
	}
	if cfg.ProxyHost != "" {
		proxy := &url.URL{Scheme: schemeHTTP, Host: net.JoinHostPort(cfg.ProxyHost, strconv.Itoa(cfg.ProxyPort))}
		t.Proxy = http.ProxyURL(proxy)
	}
	return t, nil
}

func tlsConfig(ip string) (*tls.Config, error) {
	debugf("Using ca_certs_file %s", cfg.CaCertsFile)
	debugf("Using ssl_client_cert_file %s", cfg.SslClientCertFile)
	debugf("Using ssl_client_key_file %s", cfg.SslClientKeyFile)
	tc := &tls.Config{}
	if cfg.CaCertsFile != "" {
		pem, err := readLocal(cfg.CaCertsFile)
		if err != nil {
			return nil, err
		}
		tc.RootCAs = x509.NewCertPool()
		if !tc.RootCAs.AppendCertsFromPEM(pem) {
			return nil, &sslError{"no certificate found in " + cfg.CaCertsFile}
		}
	}
	if cfg.SslClientCertFile != "" {
		key := cfg.SslClientKeyFile
		if key == "" {
			key = cfg.SslClientCertFile // the key may be embedded into the cert file
		}
		cert, err := tls.LoadX509KeyPair(deunicodise(cfg.SslClientCertFile), deunicodise(key))
		if err != nil {
			if _, ok := errors.AsType[*os.PathError](err); ok {
				return nil, err
			}
			return nil, &sslError{err.Error()}
		}
		tc.Certificates = []tls.Certificate{cert}
	}
	// Verification is done in verifyConn instead of by the library, because
	// the host name check has to be more lenient than the standard one.
	tc.InsecureSkipVerify = true //nolint:gosec // see above
	if cfg.CheckSslCertificate {
		tc.VerifyConnection = func(cs tls.ConnectionState) error { return verifyConn(cs, ip, tc.RootCAs) }
	} else {
		debugf("Disabling SSL certificate checking")
	}
	return tc, nil
}

func verifyConn(cs tls.ConnectionState, ip string, roots *x509.CertPool) error {
	if len(cs.PeerCertificates) == 0 {
		return &sslError{"no peer certificate"}
	}
	leaf := cs.PeerCertificates[0]
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter}); err != nil {
		return err
	}
	if !cfg.CheckSslHostname {
		return nil
	}
	host := cs.ServerName
	if host == "" {
		host = ip
	}
	err := leaf.VerifyHostname(host)
	if err != nil && forgiveWildcardCert(leaf, host) {
		return nil
	}
	return err
}

// forgiveWildcardCert accepts wildcard certificates for buckets with dots in
// their name. "*.s3.amazonaws.com" strictly does not cover
// "my.bucket.s3.amazonaws.com", yet that is what AWS serves.
func forgiveWildcardCert(cert *x509.Certificate, host string) bool {
	host = strings.ToLower(host)
	bucket, ok := bucketFromHostname(host)
	if !ok || !strings.Contains(bucket, ".") {
		return false
	}
	debugf("checking SSL subjectAltName as forgiving wildcard cert")
	tplHost, _, _ := strings.Cut(strings.ToLower(cfg.HostBucket), "/")
	if i := strings.LastIndexByte(tplHost, ':'); i >= 0 {
		tplHost = tplHost[:i]
	}
	expand := func(b string) string {
		return expandTemplate(tplHost, map[string]string{tplBucket: b, tplLocation: strings.ToLower(cfg.BucketLocation)})
	}
	for _, san := range cert.DNSNames {
		san = strings.ToLower(san)
		if strings.HasPrefix(san, "*.s3") {
			for _, dom := range []string{".amazonaws.com", ".amazonaws.com.cn"} {
				if strings.HasSuffix(san, dom) && strings.HasSuffix(host, dom) {
					return true
				}
			}
		}
		if san == expand("*") && strings.HasSuffix(host, expand("")) {
			return true
		}
	}
	return false
}

type sslError struct{ msg string }

func (e *sslError) Error() string { return e.msg }

func isSSLError(err error) bool {
	return isErr[*sslError](err) || isErr[*tls.CertificateVerificationError](err) ||
		isErr[x509.UnknownAuthorityError](err) || isErr[x509.HostnameError](err) ||
		isErr[x509.CertificateInvalidError](err) || isErr[tls.RecordHeaderError](err) || isErr[tls.AlertError](err) ||
		isErr[x509.SystemRootsError](err) || strings.Contains(err.Error(), "remote error: tls:")
}

// isFatalNetError tells errors for which retrying makes no sense (connection
// refused, unknown host, ...) from transient ones.
func isFatalNetError(err error) bool {
	if errors.Is(err, errInterrupted) || isSSLError(err) {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	var en syscall.Errno
	return errors.As(err, &en) && !hasErrno(err, syscall.EPIPE, syscall.ECONNRESET, syscall.ETIMEDOUT)
}

// response is a complete server response.
type response struct {
	status   int
	reason   string
	headers  headers
	data     []byte
	attrs    map[string]string // decoded x-amz-meta-s3cmd-attrs
	size     int64
	elapsed  float64
	speed    float64
	md5      string
	stream   io.ReadCloser // unread body, for downloads only
	distID   string        // CloudFront
	requests string        // CloudFront invalidation id
}

func (r *response) String() string {
	return "{'data': " + bytesRepr(r.data) + ",\n 'headers': " + r.headers.String() +
		",\n 'reason': " + pyRepr(r.reason) + ",\n 'status': " + strconv.Itoa(r.status) + "}"
}

type wireRequest struct {
	method  string
	host    string // host[:port][/base/path]
	ssl     bool
	uri     string // already quoted path and query
	headers headers
	body    io.Reader
	size    int64
	// got100 is set once the server asked for the body (Expect: 100-continue)
	got100 *atomic.Bool
}

// roundTrip sends a request; the response body is left unread in stream.
func roundTrip(w *wireRequest) (*response, error) {
	scheme, defPort := schemeHTTP, ":80"
	if w.ssl {
		scheme, defPort = schemeHTTPS, ":443"
	}
	host, base, _ := strings.Cut(w.host, "/")
	t, err := getTransport(host)
	if err != nil {
		return nil, err
	}
	path, query, _ := strings.Cut(w.uri, "?")
	if base = strings.TrimRight(base, "/"); base != "" {
		path = "/" + base + path
	}
	plain, err := url.PathUnescape(path)
	if err != nil {
		return nil, err
	}
	req := &http.Request{
		Method: w.method, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		URL:  &url.URL{Scheme: scheme, Host: host, Path: plain, RawPath: path, RawQuery: query},
		Host: strings.TrimSuffix(host, defPort),
		Header: http.Header{
			"User-Agent":      {""}, // suppresses Go's default
			"Accept-Encoding": {"identity"},
		},
	}
	for k, v := range w.headers {
		if k != hdrContentLength && k != "host" {
			req.Header.Set(k, v)
		}
	}
	if w.size > 0 {
		req.ContentLength = w.size
		if rc, ok := w.body.(io.ReadCloser); ok {
			req.Body = rc
		} else {
			req.Body = io.NopCloser(w.body)
		}
	}
	ctx := rootCtx
	if w.got100 != nil {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got100Continue: func() { w.got100.Store(true) }})
	}
	hr, err := t.RoundTrip(req.WithContext(ctx)) //nolint:bodyclose // whoever reads the stream closes it
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, errInterrupted
		}
		return nil, err
	}
	r := &response{status: hr.StatusCode, headers: headers{}, stream: hr.Body}
	r.reason = strings.TrimSpace(strings.TrimPrefix(hr.Status, strconv.Itoa(hr.StatusCode)))
	for k, v := range hr.Header {
		r.headers.set(k, v[len(v)-1])
	}
	if a, ok := r.headers["x-amz-meta-s3cmd-attrs"]; ok {
		r.attrs = parseAttrsHeader(a)
	}
	return r, nil
}

// readAll loads the response body into data and releases the connection.
func (r *response) readAll() error {
	defer closeQuietly(r.stream)
	var err error
	r.data, err = io.ReadAll(r.stream)
	if errors.Is(err, context.Canceled) {
		return errInterrupted
	}
	return err
}

func parseAttrsHeader(s string) map[string]string {
	attrs := map[string]string{}
	for a := range strings.SplitSeq(s, "/") {
		if k, v, ok := strings.Cut(a, ":"); ok {
			attrs[k] = v
		}
	}
	return attrs
}
