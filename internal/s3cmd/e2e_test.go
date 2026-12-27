//nolint:goconst // test data reads best inline
package s3cmd

import (
	"bytes"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as s3cmd, so that tests can run the real thing.
func TestMain(m *testing.M) {
	if os.Getenv("S3CMD_TEST_MAIN") != "" {
		Main("0.0.0")
	}
	m.Run()
}

type env struct {
	t    *testing.T
	s3   *fakeS3
	host string
	dir  string
	// slept is the time the program would have waited between retries
	slept time.Duration
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, s3: newFakeS3(), dir: t.TempDir()}
	srv := httptest.NewServer(e.s3)
	t.Cleanup(srv.Close)
	e.host = strings.TrimPrefix(srv.URL, "http://")
	e.write("cfg", "[default]\naccess_key = a\nsecret_key = b\nuse_https = False\n")
	return e
}

func (e *env) write(name, data string) {
	e.t.Helper()
	p := filepath.Join(e.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(e.dir, name))
	return string(b)
}

// run executes s3cmd and checks its exit code.
func (e *env) run(want int, args ...string) string {
	e.t.Helper()
	c := exec.Command(os.Args[0], append([]string{"-c", "cfg", "--host", e.host, "--host-bucket", e.host}, args...)...)
	c.Dir = e.dir
	c.Env = append(os.Environ(), "S3CMD_TEST_MAIN=1", "HOME="+e.dir)
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	e.s3.sync()
	defer e.s3.sync()
	c.Run()
	if got := c.ProcessState.ExitCode(); got != want {
		e.t.Errorf("s3cmd %q: exit code %d, want %d\n%s", args, got, want, out.String())
	}
	return out.String()
}

// call does the same as run, but inside of the test process. That is faster
// and counts for the test coverage.
func (e *env) call(want int, args ...string) string {
	e.t.Helper()
	return e.callWithInput(want, "", args...)
}

func (e *env) callWithInput(want int, input string, args ...string) string {
	e.t.Helper()
	args = append([]string{"-c", "cfg", "--host", e.host, "--host-bucket", e.host}, args...)
	e.t.Chdir(e.dir)
	e.t.Setenv("HOME", e.dir)
	e.write(".stdin", input)
	in, err := os.Open(filepath.Join(e.dir, ".stdin"))
	if err != nil {
		e.t.Fatal(err)
	}
	defer in.Close()
	raw, err := os.Create(filepath.Join(e.dir, ".stdout")) // for downloads to stdout
	if err != nil {
		e.t.Fatal(err)
	}
	defer raw.Close()

	var out bytes.Buffer
	oldArgs, oldIn, oldOut, oldSleep := os.Args, os.Stdin, os.Stdout, sleep
	defer func() {
		os.Args, os.Stdin, os.Stdout, sleep = oldArgs, oldIn, oldOut, oldSleep
		stdout, stderr = os.Stdout, os.Stderr
		resetGlobals()
	}()
	os.Args, os.Stdin, os.Stdout = append([]string{"s3cmd"}, args...), in, raw
	sleep = func(d time.Duration) { e.slept += d }
	resetGlobals()
	stdout, stderr = &out, &out

	e.s3.sync()
	defer e.s3.sync()
	got, err := run(args)
	if err != nil {
		got = reportError(err)
	}
	res := out.String() + e.read(".stdout")
	if got != want {
		e.t.Errorf("s3cmd %q: exit code %d, want %d\n%s", args, got, want, res)
	}
	return res
}

func resetGlobals() {
	initConfig()
	resetTransport()
	logLevel = levelWarning
	cf, cfDistCache = cfOptions{}, nil
	regionMap, redirMap = map[string]string{}, map[string]string{}
}

// contains checks for pieces of the output.
func (e *env) contains(got string, want ...string) {
	e.t.Helper()
	var missing []string
	for _, w := range want {
		if !strings.Contains(got, w) {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		e.t.Errorf("missing: %q in:\n%s", missing, got)
	}
}

func TestPutGetDel(t *testing.T) {
	e := newEnv(t)
	e.write("a", "hello")
	e.run(0, "put", "a", "s3://bkt/x/a")
	if got := e.run(0, "get", "s3://bkt/x/a", "-"); got != "hello" {
		t.Errorf("got %q", got)
	}
	if got := e.run(0, "ls", "s3://bkt/x/"); got != "2020-01-01 00:00            5  s3://bkt/x/a\n" {
		t.Errorf("ls: %q", got)
	}
	e.run(64, "get", "s3://bkt/none", "b")
	e.run(0, "del", "s3://bkt/x/a")
	if len(e.s3.objects) != 0 {
		t.Error("object was not deleted")
	}
}

func TestSync(t *testing.T) {
	e := newEnv(t)
	e.write("src/keep", "1")
	e.write("src/sub/new", "2")
	e.write("src/skip.tmp", "3")
	e.s3.put("bkt/old", "x")
	e.run(0, "sync", "--delete-removed", "--exclude", "*.tmp", "src/", "s3://bkt/")
	if len(e.s3.objects) != 2 || e.s3.get("bkt/sub/new") != "2" {
		t.Errorf("remote objects: %s", e.s3.keys())
	}
	if out := e.run(0, "sync", "src/", "s3://bkt/", "--exclude", "*.tmp"); out != "" {
		t.Errorf("nothing should be uploaded again: %s", out)
	}
	e.write("dst/extra", "4")
	e.run(0, "sync", "--delete-removed", "s3://bkt/", "dst/")
	if e.read("dst/sub/new") != "2" || e.read("dst/extra") != "" {
		t.Error("local files are not in sync")
	}
}

func TestRetryAndResume(t *testing.T) {
	e := newEnv(t)
	data := strings.Repeat("0123456789", 20000)
	e.write("a", data)
	seen := map[string]int{}
	var ranges []string
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		seen[r.Method]++
		switch {
		case r.Method == "PUT" && seen["PUT"] == 1:
			w.WriteHeader(503)
			io.WriteString(w, "<Error><Code>SlowDown</Code></Error>")
			return true
		case r.Method == "GET" && !r.URL.Query().Has("location"):
			ranges = append(ranges, r.Header.Get("Range"))
			if len(ranges) == 1 { // breaks off half way
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.Header().Set("ETag", `"x-1"`)
				w.Write([]byte(data[:len(data)/2]))
				return true
			}
		}
		return false
	}
	e.call(0, "put", "a", "s3://bkt/a")
	e.call(0, "get", "s3://bkt/a", "b")
	if e.read("b") != data {
		t.Error("downloaded file is different")
	}
	if len(ranges) != 2 || !strings.HasPrefix(ranges[1], "bytes=") {
		t.Errorf("ranges: %q", ranges)
	}
}

func TestCertificateCheck(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewUnstartedServer(e.s3)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS() // valid for 127.0.0.1 and example.com
	defer srv.Close()
	e.write("ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	addr := strings.TrimPrefix(srv.URL, "https://")
	_, port, _ := strings.Cut(addr, ":")
	ls := func(want int, host string, args ...string) {
		t.Helper()
		e.run(want, append([]string{"--ssl", "--host", host, "--host-bucket", host, "ls", "s3://bkt"}, args...)...)
	}
	ls(77, addr)
	ls(0, addr, "--no-check-certificate")
	ls(0, addr, "--ca-certs=ca.pem")
	ls(77, "localhost:"+port, "--ca-certs=ca.pem")
	ls(0, "localhost:"+port, "--ca-certs=ca.pem", "--no-check-hostname")
}

func TestSecretsAreMasked(t *testing.T) {
	e := newEnv(t)
	out := e.run(0, "-d", "--secret_key=SEKRIT", "--access_token=TOKKEN", "ls", "s3://bkt")
	if !strings.Contains(out, "DEBUG") || strings.Contains(out, "SEKRIT") || strings.Contains(out, "TOKKEN") {
		t.Errorf("debug output:\n%s", out)
	}
}
