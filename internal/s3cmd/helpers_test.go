//nolint:goconst // test data reads best inline
package s3cmd

import (
	"bytes"
	"crypto/x509"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func TestUnpickle(t *testing.T) {
	for _, c := range []struct {
		data string
		want any
	}{
		// Python: pickle.dumps({'a': 1, 'b': [True, False, None]...}, protocol), reduced to what is supported
		{"(dp0\nS'a'\np1\nI1\nsS'b'\nL-5L\ns.", map[any]any{"a": int64(1), "b": int64(-5)}},
		{"\x80\x02}q\x00(X\x01\x00\x00\x00aq\x01K\x07U\x01bM\x01\x02u.", map[any]any{"a": int64(7), "b": int64(513)}},
		{"\x80\x04\x95\x00\x00\x00\x00\x00\x00\x00\x00}\x94(\x8c\x01a\x94h\x01u.", map[any]any{"a": "a"}},
		{"J\xff\xff\xff\xff.", int64(-1)},
		{"\x8a\x00.", int64(0)},
		{"\x8a\x02\x00\xff.", int64(-256)},
		{"\x8a\x09\xff\xff\xff\xff\xff\xff\xff\xff\x00.", uint64(1<<64 - 1)},
		{"I18446744073709551615\n.", uint64(1<<64 - 1)},
		{"Vtext\n.", "text"},
		{"T\x02\x00\x00\x00hi.", "hi"},
		{"\x88.", true}, {"\x89.", false}, {"N.", nil},
		{"K\x01r\x05\x00\x00\x00K\x02j\x05\x00\x00\x00.", int64(1)},
		{"K\x01p3\nK\x02g3\n.", int64(1)},
	} {
		got, err := unpickle([]byte(c.data))
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %#v (%v), want %#v", c.data, got, err, c.want)
		}
	}
	for _, data := range []string{"", ".", "K", "X\xff\xff\xff\x7fa.", "u.", "K\x01(K\x02K\x03u.", "Ix\n.", "px\n.", "cos\nsystem\n."} {
		if v, err := unpickle([]byte(data)); err == nil {
			t.Errorf("%q: got %#v, want an error", data, v)
		}
	}
}

func TestBucketNames(t *testing.T) {
	for name, want := range map[string][2]bool{ // {DNS compatible, acceptable otherwise}
		"my-bucket.1":            {true, true},
		"My_Bucket":              {false, true},
		"ab":                     {false, false},
		"a/b":                    {false, false},
		"a..b":                   {false, true},
		"a-.b":                   {false, true},
		"-abc":                   {false, true},
		"abc-":                   {false, true},
		strings.Repeat("a", 64):  {false, true},
		strings.Repeat("a", 256): {false, false},
	} {
		if got := [2]bool{checkBucketName(name, true) == nil, checkBucketName(name, false) == nil}; got != want {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
}

func TestWildcardCertificates(t *testing.T) {
	resetGlobals()
	t.Cleanup(resetGlobals)
	aws := &x509.Certificate{DNSNames: []string{"*.s3.amazonaws.com"}}
	other := &x509.Certificate{DNSNames: []string{"*.eu.example.org"}}
	for _, c := range []struct {
		cert           *x509.Certificate
		template, host string
		want           bool
	}{
		{aws, "%(bucket)s.s3.amazonaws.com", "my.bucket.s3.amazonaws.com", true},
		{aws, "%(bucket)s.s3.amazonaws.com", "evil.example.org", false},
		{other, "%(bucket)s.s3.amazonaws.com", "my.bucket.s3.amazonaws.com", false},
		{other, "%(bucket)s.%(location)s.example.org", "my.bucket.eu.example.org", true},
		{other, "fixed.example.org", "my.bucket.eu.example.org", false},
	} {
		cfg.HostBucket, cfg.BucketLocation = c.template, "EU"
		if got := forgiveWildcardCert(c.cert, c.host); got != c.want {
			t.Errorf("%s with %v: got %t", c.host, c.cert.DNSNames, got)
		}
	}
}

func TestCharsets(t *testing.T) {
	resetGlobals()
	t.Cleanup(resetGlobals)
	for name, encoded := range map[string]string{"UTF-8": "\xc3\xa4", "latin1": "\xe4", "cp437": "\x84", "utf_8": "\xc3\xa4"} {
		if err := setCharset(name); err != nil {
			t.Fatal(err)
		}
		if got := deunicodise("ä"); got != encoded {
			t.Errorf("%s: encoded %q, want %q", name, got, encoded)
		}
		if got := unicodise(encoded); got != "ä" {
			t.Errorf("%s: decoded %q", name, got)
		}
	}
	if err := setCharset("latin1"); err != nil {
		t.Fatal(err)
	}
	if got := unicodiseSafe("ä€"); got != "ä?" {
		t.Errorf("unicodiseSafe: %q", got)
	}
	if setCharset("klingon") == nil {
		t.Error("an unknown encoding was accepted")
	}
	n, err := parseXML([]byte("<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><a>\xe4</a>"))
	if err != nil || n.text != "ä" {
		t.Errorf("XML: %v (%v)", n, err)
	}

	for lang, want := range map[string]string{"de_DE.ISO-8859-1@euro": "ISO-8859-1", "en_US.utf8": "UTF-8", "C": "UTF-8"} {
		t.Setenv("LC_ALL", lang)
		if got := localeEncoding(); got != want {
			t.Errorf("%s: got %s, want %s", lang, got, want)
		}
	}
}

func TestPythonRegexp(t *testing.T) {
	for _, c := range []struct {
		re, name string
		want     bool
	}{
		{`(?P<x>a|b)(?P=x)`, "aa", true},
		{`(?P<x>a|b)(?P=x)`, "ab", false},
		{`^a{,2}$`, "aa", true},
		{`^a{,2}$`, "aaa", false},
		{`[]x]\Z`, "a]", true},
		{`[^]x]\Z`, "a]", false},
		{`[[]`, "[", true},
		{`a(?!b)`, "ab", false},
		{`\.txt$`, "a.txt", true},
	} {
		p, err := compileRegexp(c.re)
		if err != nil {
			t.Errorf("%s: %v", c.re, err)
		} else if got := p.match(c.name); got != c.want {
			t.Errorf("%s with %s: got %t", c.re, c.name, got)
		}
	}
}

func TestDates(t *testing.T) {
	t.Setenv("TZ", "UTC")
	for in, want := range map[string]int64{
		"2020-01-01T00:00:00.000Z":      1577836800,
		"2020-01-01T01:00:00+0100":      1577836800,
		"Wed, 01 Jan 2020 00:00:00 GMT": 1577836800,
		"2020-01-01":                    1577836800,
	} {
		if got, err := dateToUnix(in); err != nil || got != want {
			t.Errorf("%s: got %d (%v)", in, got, err)
		}
	}
	if _, err := dateToUnix("soon"); err == nil {
		t.Error("a bad date was accepted")
	}
	if _, err := lastModifiedLocal("2020-01-01"); err == nil {
		t.Error("a bad Last-Modified header was accepted")
	}
	if got, err := timeToEpoch("+60"); err != nil || got < 1577836800 {
		t.Errorf("relative time: %d (%v)", got, err)
	}
	if _, err := timeToEpoch("Wed Jan  1 00:00:00 2020"); err != nil {
		t.Error(err)
	}
}

func TestPythonStyleOutput(t *testing.T) {
	for in, want := range map[string]string{
		"a":            `'a'`,
		"it's":         `"it's"`,
		`it's "x"`:     `'it\'s "x"'`,
		"\t\n\r\\\x01": `'\t\n\r\\\x01'`,
		"ä\u00a0":      `'ä\xa0'`,
		"\u200b":       `'\u200b'`,
		"\U000e0001":   `'\U000e0001'`,
	} {
		if got := pyRepr(in); got != want {
			t.Errorf("%q: got %s, want %s", in, got, want)
		}
	}
	for want, err := range map[string]error{
		"[Errno 2] No such file or directory: 'x'":      &os.PathError{Op: "open", Path: "x", Err: syscall.ENOENT},
		"Remote end closed connection without response": io.EOF,
		"plain": errors.New("plain"),
	} {
		if got := pyErr(err); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestHTTPURLToS3URI(t *testing.T) {
	for in, want := range map[string]string{
		"http://bkt.s3.amazonaws.com/a/b":             "s3://bkt/a/b",
		"https://s3-eu-west-1.amazonaws.com/bkt/a":    "s3://bkt/a",
		"my.bkt.s3.dualstack.eu-west-1.amazonaws.com": "s3://my.bkt/",
	} {
		if u, err := httpURLToS3URI(in); err != nil || u.uri() != want {
			t.Errorf("%s: got %v (%v), want %s", in, u, err, want)
		}
	}
	if _, err := httpURLToS3URI("http://example.org/a"); err == nil {
		t.Error("a foreign host was accepted")
	}
}

func TestFetchProblem(t *testing.T) {
	for code, want := range map[syscall.Errno]struct {
		text  string
		fatal bool
	}{
		syscall.EISDIR:       {"d is a directory", false},
		syscall.EACCES:       {"d permission denied", false},
		syscall.EBUSY:        {"d is busy", false},
		syscall.ETXTBSY:      {"open for execute", false},
		syscall.EFBIG:        {"d is too big", false},
		syscall.ENAMETOOLONG: {"File Name is too long", false},
		syscall.ENOSPC:       {"No space left", true},
		syscall.EIO:          {"Unknown OsError 5", true},
	} {
		msg, fatal := fetchProblem(&os.PathError{Op: "write", Path: "d", Err: code}, "n", "d")
		if !strings.Contains(msg, want.text) || fatal != want.fatal {
			t.Errorf("%s: got %q, fatal %t", code, msg, fatal)
		}
	}
}

func TestExitCodes(t *testing.T) {
	var out bytes.Buffer
	stderr = &out
	t.Cleanup(func() { stderr = os.Stderr })
	for _, c := range []struct {
		err  error
		want int
		text string
	}{
		{&exitError{9}, 9, ""},
		{paramErr("p"), 64, "Parameter problem: p"},
		{uploadErr("u"), 75, "Please try again later"},
		{&s3Error{status: 301}, 10, "301"},
		{&s3Error{status: 504}, 11, "504"},
		{&s3Error{status: 412}, 14, "412"},
		{&s3Error{status: 429}, 15, "429"},
		{responseErr("r"), 70, "Problem: S3ResponseError: r"},
		{errInterrupted, 130, "See ya!"},
		{&sslError{"s"}, 77, "SSL certificate verification failure: s"},
		{syscall.ECONNREFUSED, 111, "Could not connect to server: [Errno 111]"},
		{syscall.EPIPE, 74, ""},
		{syscall.EACCES, 74, "Problem: OSError: [Errno 13] Permission denied"},
		{valueErr("v"), 1, "Problem: ValueError: v"},
		{errors.New("e"), 1, "Problem: Exception: e"},
	} {
		out.Reset()
		if got := reportError(c.err); got != c.want || !strings.Contains(out.String(), c.text) {
			t.Errorf("%v: got %d, want %d; output: %s", c.err, got, c.want, out.String())
		}
	}
}

func TestCommandLineIsMasked(t *testing.T) {
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = []string{"s3cmd", "--access_key=AK", "--secret_key", "SK", "ls"}
	if got, want := maskedCommandLine(), "s3cmd --access_key=*** --secret_key *** ls"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestDefaultConfigFile(t *testing.T) {
	t.Setenv("HOME", "/home/x")
	t.Setenv("S3CMD_CONFIG", "")
	if got := defaultConfigFile(); got != "/home/x/.s3cfg" {
		t.Errorf("got %s", got)
	}
	t.Setenv("S3CMD_CONFIG", "/etc/s3cfg")
	if got := defaultConfigFile(); got != "/etc/s3cfg" {
		t.Errorf("got %s", got)
	}
}

func TestMakeDirs(t *testing.T) {
	dir := t.TempDir()
	if err := makeDirs(filepath.Join(dir, "a/b")); err != nil {
		t.Error(err)
	}
	if err := makeDirs(filepath.Join(dir, "a")); !errors.Is(err, os.ErrExist) {
		t.Errorf("existing directory: got %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !mkdirWithParents(filepath.Join(dir, "c/d")) || mkdirWithParents(filepath.Join(dir, "file/x")) {
		t.Error("mkdirWithParents")
	}
}
