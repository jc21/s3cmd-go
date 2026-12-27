//nolint:goconst // test data reads best inline
package s3cmd

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPutOptions(t *testing.T) {
	e := newEnv(t)
	e.write("page.html", "<html><body>x</body></html>")
	e.write("dir/sub/f", "in tree")
	out := e.call(0, "put", "--acl-public", "--rr", "--no-mime-magic", "--add-encoding-exts=html", "--add-header=X-Amz-Meta-A: 1",
		"--server-side-encryption", "page.html", "s3://bkt")
	e.contains(out, "upload: 'page.html' -> 's3://bkt/page.html' (27 bytes in ", "Public URL of the object is: http://"+e.host+"/bkt/page.html")
	h := e.s3.objects["bkt/page.html"].header
	for k, want := range map[string]string{
		"content-type": "text/html; charset=UTF-8", "x-amz-acl": "public-read", "x-amz-storage-class": "REDUCED_REDUNDANCY",
		"x-amz-meta-a": "1", "x-amz-server-side-encryption": "AES256",
	} {
		if h[k] != want {
			t.Errorf("%s: got %q, want %q", k, h[k], want)
		}
	}
	e.contains(h["x-amz-meta-s3cmd-attrs"], "md5:"+fakeETag([]byte("<html><body>x</body></html>")), "mode:33188")

	e.contains(e.call(64, "put", "dir", "s3://bkt"), "Use --recursive to upload a directory")
	e.contains(e.call(0, "-n", "put", "-r", "dir", "s3://bkt"), "upload: 'dir/sub/f' -> 's3://bkt/dir/sub/f'")
	e.call(0, "put", "-r", "--keep-dirs", "dir", "s3://bkt")
	if got := e.s3.keys(); got != "bkt/dir/sub/ bkt/dir/sub/f bkt/page.html" {
		t.Errorf("objects: %s", got)
	}
	e.call(64, "put", "-r", "dir", "page.html", "s3://bkt/name")

	e.contains(e.call(0, "put", "--continue-put", "page.html", "s3://bkt"), "size and md5sum match for s3://bkt/page.html, skipping")
	e.write("page.html", "<html><body>y</body></html>")
	e.contains(e.call(0, "put", "--continue-put", "page.html", "s3://bkt"), "does not match")
	e.contains(e.call(0, "--progress", "put", "page.html", "s3://bkt"), "upload: 'page.html' -> 's3://bkt/page.html'  [1 of 1]",
		"27 of 27   100% in    0s", "done\n")
}

func TestGetOptions(t *testing.T) {
	e := newEnv(t)
	e.s3.put("bkt/a", "0123456789")
	e.s3.put("bkt/d/b", "bee")
	e.contains(e.call(0, "get", "s3://bkt/a", "new/dir/a"), "download: 's3://bkt/a' -> 'new/dir/a' (10 bytes in")
	e.contains(e.call(64, "get", "s3://bkt/a", "new/dir/a"), "already exists")
	e.call(0, "get", "--skip-existing", "s3://bkt/a", "new/dir/a")

	e.write("part", "01234")
	e.call(0, "get", "--continue", "s3://bkt/a", "part")
	if got := e.read("part"); got != "0123456789" {
		t.Errorf("continued: %q", got)
	}
	e.call(0, "get", "--continue", "s3://bkt/a", "part") // complete
	e.write("part", "longer than the object")
	e.call(0, "get", "--continue", "s3://bkt/a", "part")
	e.write("part", "old")
	e.call(0, "get", "--force", "s3://bkt/a", "part")
	if got := e.read("part"); got != "0123456789" {
		t.Errorf("forced: %q", got)
	}

	e.call(0, "get", "-r", "s3://bkt", "new/")
	if e.read("new/d/b") != "bee" {
		t.Error("recursive get failed")
	}
	e.contains(e.call(0, "-n", "get", "s3://bkt/d/*"), "download: 's3://bkt/d/b' -> './b'")
	e.call(64, "get", "-r", "s3://bkt", "notadir")
	e.call(0, "get", "--delete-after-fetch", "s3://bkt/a", "gone")
	if got := e.s3.keys(); got != "bkt/d/b" {
		t.Errorf("objects: %s", got)
	}
	e.contains(e.call(0, "--progress", "get", "s3://bkt/d/b", "p"), "download: 's3://bkt/d/b' -> 'p'", "3 of 3   100%")
}

func TestMultipartUpload(t *testing.T) {
	e := newEnv(t)
	data := strings.Repeat("0123456789abcdef", 11*size1MB/2/16) // 5.5 MB
	e.write("big", data)
	e.contains(e.call(0, "put", "--multipart-chunk-size-mb=5", "big", "s3://bkt"), "(5767168 bytes in ")
	if o := e.s3.objects["bkt/big"]; string(o.data) != data || !strings.HasSuffix(o.etag, "-2") {
		t.Errorf("wrong object: %d bytes, etag %s", len(o.data), o.etag)
	}

	// The second part fails, --continue-put sends just that one
	broken := true
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if broken && r.URL.Query().Get("partNumber") == "2" {
			fakeError(w, 400, "Broken")
			return true
		}
		return false
	}
	delete(e.s3.objects, "bkt/big")
	e.contains(e.call(11, "put", "--multipart-chunk-size-mb=5", "big", "s3://bkt"), "Upload of 'big' part 2 failed", "s3cmd abortmp s3://bkt/big upload-1")
	e.contains(e.call(0, "multipart", "s3://bkt"), "2020-01-01\ts3://bkt/big\tupload-1")
	e.contains(e.call(0, "listmp", "s3://bkt/big", "upload-1"), "2020-01-01\t1\t")
	broken = false
	e.contains(e.call(0, "put", "--continue-put", "--multipart-chunk-size-mb=5", "big", "s3://bkt"),
		"size and md5sum match for s3://bkt/big part 1, skipping")
	if e.s3.get("bkt/big") != data {
		t.Error("the continued upload is different")
	}

	e.s3.uploads["u7"] = &fakeUpload{path: "bkt/x"}
	e.call(0, "abortmp", "s3://bkt/x", "u7")
	if len(e.s3.uploads) != 0 {
		t.Error("the upload was not aborted")
	}
	e.call(12, "listmp", "s3://bkt/x", "u7")
}

func TestStdin(t *testing.T) {
	e := newEnv(t)
	e.contains(e.callWithInput(0, "from stdin", "put", "-", "s3://bkt/in"), "upload: '<stdin>' -> 's3://bkt/in'")
	if got := e.s3.get("bkt/in"); got != "from stdin" {
		t.Errorf("got %q", got)
	}
	e.callWithInput(64, "x", "put", "-", "s3://bkt/dir/")
	e.callWithInput(64, "x", "put", "-", "cfg", "s3://bkt/dir/")
	e.callWithInput(64, "x", "put", "--disable-multipart", "-", "s3://bkt/in")
	if got := e.call(0, "get", "s3://bkt/in", "-"); got != "from stdin" {
		t.Errorf("get to stdout: %q", got)
	}
}

func TestMultipartCopy(t *testing.T) {
	e := newEnv(t)
	data := strings.Repeat("x", size1MB) + strings.Repeat("y", 10)
	e.s3.put("bkt/a", data)
	e.write("cfg", e.read("cfg")+"multipart_copy_chunk_size_mb = 1\n")
	e.call(0, "cp", "s3://bkt/a", "s3://bkt/b")
	if o := e.s3.objects["bkt/b"]; string(o.data) != data || !strings.HasSuffix(o.etag, "-2") {
		t.Errorf("wrong copy: %d bytes, etag %s", len(o.data), o.etag)
	}
}

func TestUploadRetries(t *testing.T) {
	e := newEnv(t)
	e.write("a", "hello")
	var status int
	var code string
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut || status == 0 {
			return false
		}
		fakeError(w, status, code)
		return true
	}
	for _, c := range []struct {
		status, rc, requests int
		code, out            string
	}{
		{503, 2, 3, "SlowDown", "Retrying on lower speed (throttle=0.01)"},
		{500, 2, 3, "InternalError", "failed too many times"},
		{400, 2, 3, "RequestTimeout", "Waiting 3 sec"},
		{507, 70, 1, "InsufficientStorage", "S3 error: 507"},
		{403, 77, 1, "AccessDenied", "S3 error: 403 (AccessDenied): message of AccessDenied"},
	} {
		status, code = c.status, c.code
		e.s3.requests, e.slept = nil, 0
		e.contains(e.call(c.rc, "put", "--max-retries=2", "a", "s3://bkt"), c.out)
		if n := e.s3.count("PUT"); n != c.requests {
			t.Errorf("%s: %d requests, want %d", c.code, n, c.requests)
		}
		if c.requests == 3 && e.slept < 9*time.Second {
			t.Errorf("%s: only waited %s", c.code, e.slept)
		}
	}
	status, code = 500, "InternalError"
	e.contains(e.call(65, "put", "--max-retries=0", "--stop-on-error", "a", "a", "s3://bkt/"), "Exiting now because of --stop-on-error")
}

func TestConnectionLoss(t *testing.T) {
	e := newEnv(t)
	e.write("a", "hello")
	e.s3.put("bkt/b", "bee")
	failures := 1
	e.s3.fault = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("location") || failures == 0 {
			return false
		}
		failures--
		panic(http.ErrAbortHandler)
	}
	e.contains(e.call(0, "--no-connection-pooling", "put", "a", "s3://bkt"), "Upload failed: /a (Remote end closed connection without response)")
	failures = 1
	e.contains(e.call(0, "--no-connection-pooling", "get", "s3://bkt/b"), "Retrying failed request")
	failures = 100
	e.contains(e.call(75, "--no-connection-pooling", "ls", "s3://bkt"), "S3 Temporary Error: Request failed for: /?delimiter")
	e.contains(e.call(2, "--max-retries=1", "--no-connection-pooling", "put", "a", "s3://bkt"), "Upload failed for: /a")
}

func TestWrongChecksums(t *testing.T) {
	e := newEnv(t)
	e.write("a", "hello")
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut {
			w.Header().Set("ETag", `"0123"`)
			return true
		}
		return false
	}
	e.contains(e.call(2, "put", "--max-retries=1", "a", "s3://bkt"), "MD5 Sums don't match!", "Too many failures. Giving up on 'a'")
	e.s3.fault = nil
	e.s3.put("bkt/b", "bee").etag = "0123"
	e.contains(e.call(0, "get", "s3://bkt/b"), "MD5 signatures do not match: computed="+fakeETag([]byte("bee"))+", received=0123")
	if e.read("b") != "bee" {
		t.Error("file was not kept")
	}
}

func TestDownloadErrors(t *testing.T) {
	e := newEnv(t)
	for _, k := range []string{"a", "b"} {
		e.s3.put("bkt/"+k, "123")
	}
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/bkt/a" {
			fakeError(w, 503, "SlowDown")
			return true
		}
		return false
	}
	e.contains(e.call(2, "get", "--max-retries=1", "s3://bkt/a", "s3://bkt/b", "."), "Download of './a' failed", "s3://bkt/b' -> './b'")
	if _, err := os.Stat(filepath.Join(e.dir, "a")); err == nil {
		t.Error("the empty file was not removed")
	}
	e.contains(e.call(2, "sync", "--max-retries=1", "s3://bkt/", "out/"), "failed too many times")
	if e.read("out/b") != "123" {
		t.Error("sync did not go on after the failure")
	}
	e.call(75, "sync", "--max-retries=0", "--stop-on-error", "s3://bkt/", "out2/")
}

func TestRedirectAndRegion(t *testing.T) {
	e := newEnv(t)
	e.s3.put("bkt/a", "123")
	var auth []string
	redirected := false
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("location") {
			return false
		}
		auth = append(auth, r.Header.Get("Authorization"))
		switch {
		case !redirected:
			redirected = true
			w.Header().Set("X-Amz-Bucket-Region", "eu-west-1")
			w.WriteHeader(307)
			io.WriteString(w, "<Error><Bucket>bkt</Bucket><Endpoint>"+e.host+"</Endpoint></Error>")
		case strings.Contains(r.Header.Get("Authorization"), "/eu-west-1/"):
			w.WriteHeader(400)
			io.WriteString(w, "<Error><Code>AuthorizationHeaderMalformed</Code><Region>eu-north-1</Region></Error>")
		default:
			return false
		}
		return true
	}
	e.contains(e.call(0, "ls", "s3://bkt"), "s3://bkt/a")
	if len(auth) != 3 || !strings.Contains(auth[2], "/eu-north-1/s3/aws4_request") {
		t.Errorf("signatures: %q", auth)
	}
}

func TestSignatureFallback(t *testing.T) {
	e := newEnv(t)
	e.s3.put("bkt/a", "123")
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-") {
			fakeError(w, 400, "InvalidArgument")
			return true
		}
		return false
	}
	e.contains(e.call(0, "ls", "s3://bkt"), "s3://bkt/a")

	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-") {
			return false
		}
		w.WriteHeader(400)
		io.WriteString(w, "<Error><Code>InvalidRequest</Code><Message>The authorization mechanism you have provided is not supported."+
			" Please use AWS4-HMAC-SHA256.</Message></Error>")
		return true
	}
	e.contains(e.call(0, "ls", "--signature-v2", "s3://bkt"), "s3://bkt/a")
}

func TestSyncUpload(t *testing.T) {
	e := newEnv(t)
	e.write("src/a", "same content")
	e.write("src/b", "same content")
	e.write("src/c", "1")
	e.s3.put("bkt/gone", "x")

	e.contains(e.call(0, "-n", "sync", "--delete-removed", "src/", "s3://bkt"), "upload: 'src/a' -> 's3://bkt/a'",
		"remote copy: 'a' -> 'b'", "delete: 's3://bkt/gone'")
	if got := e.s3.keys(); got != "bkt/gone" {
		t.Fatalf("--dry-run changed something: %s", got)
	}
	e.contains(e.call(0, "sync", "--stats", "--delete-removed", "--delete-after", "src/", "s3://bkt"), "remote copy: 'a' -> 'b'",
		"Stats: Number of files: 3 (25 bytes)", "Stats: Number of files copied: 1", "Stats: Number of files deleted: 1")
	if got := e.s3.keys(); got != "bkt/a bkt/b bkt/c" {
		t.Errorf("objects: %s", got)
	}

	e.write("src/c", "2")
	e.contains(e.call(0, "sync", "--cache-file=cache", "src/", "s3://bkt"), "upload: 'src/c'")
	if e.read("cache") == "" {
		t.Error("cache file was not written")
	}
	if out := e.call(0, "sync", "--cache-file=cache", "src/", "s3://bkt"); out != "" {
		t.Errorf("nothing to do expected: %s", out)
	}
	e.write("src/c", "3")
	e.call(0, "sync", "--no-check-md5", "src/", "s3://bkt")  // same size
	e.call(0, "sync", "--skip-existing", "src/", "s3://bkt") // exists
	if got := e.s3.get("bkt/c"); got != "2" {
		t.Errorf("c was uploaded: %q", got)
	}

	e.contains(e.call(0, "sync", "src/c", "s3://bkt/renamed"), "'s3://bkt/renamed'")
	e.write("enc", e.read("cfg")+"gpg_passphrase = pw\n")
	e.contains(e.call(64, "sync", "-e", "src/", "s3://bkt", "--config=enc"), "doesn't yet support GPG encryption")

	if err := os.Mkdir(filepath.Join(e.dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.contains(e.call(0, "sync", "--delete-removed", "empty/", "s3://bkt"), "cowardly refusing to delete")
}

func TestSyncFilters(t *testing.T) {
	e := newEnv(t)
	for _, f := range []string{"a.txt", "b.jpg", "tmp/c.txt", "keep/d.txt", "keep/e.log"} {
		e.write("src/"+f, f)
	}
	e.write("rules", "# comment\n\n*.jpg\ntmp/*\n")
	e.write("list", "a.txt\nkeep/d.txt\nmissing\n")
	sync := func(args ...string) string {
		clear(e.s3.objects)
		e.call(0, append(append([]string{"sync"}, args...), "src/", "s3://bkt")...)
		return strings.ReplaceAll(e.s3.keys(), "bkt/", "")
	}
	for _, c := range []struct{ args, want string }{
		{"--exclude-from=rules", "a.txt keep/d.txt keep/e.log"},
		{"--exclude=* --include=*.txt", "a.txt keep/d.txt tmp/c.txt"},
		{`--rexclude=^keep/ --rinclude=\.log$`, "a.txt b.jpg keep/e.log tmp/c.txt"},
		{"--files-from=list --files-from=none", "keep/d.txt src/a.txt"}, // sic, upstream does the same
	} {
		if got := sync(strings.Fields(c.args)...); got != c.want {
			t.Errorf("%s: got %s, want %s", c.args, got, c.want)
		}
	}
	e.call(74, "sync", "--exclude-from=none", "src/", "s3://bkt")
	e.contains(e.call(1, "sync", "--rexclude=(", "src/", "none"), "invalid regular expression")
}

func TestSyncSymlinks(t *testing.T) {
	e := newEnv(t)
	e.write("src/a", "1")
	e.write("elsewhere/b", "2")
	for link, target := range map[string]string{"link": "../elsewhere", "loop": "."} {
		if err := os.Symlink(target, filepath.Join(e.dir, "src", link)); err != nil {
			t.Skip(err)
		}
	}
	e.call(0, "sync", "src/", "s3://bkt")
	if got := e.s3.keys(); got != "bkt/a" {
		t.Errorf("without --follow-symlinks: %s", got)
	}
	e.contains(e.call(0, "sync", "--follow-symlinks", "src/", "s3://bkt"), "Skipping recursively symlinked directory loop")
	if e.s3.get("bkt/link/b") != "2" {
		t.Errorf("with --follow-symlinks: %s", e.s3.keys())
	}
}

func TestSyncDownload(t *testing.T) {
	e := newEnv(t)
	e.s3.put("bkt/d/a", "content")
	e.s3.put("bkt/d/copy", "content")
	e.s3.put("bkt/d/sub/x", "x").header["x-amz-meta-s3cmd-attrs"] = "mode:33184/mtime:1500000000/atime:1500000001"
	e.s3.put("bkt/d/dir/", "")
	e.write("out/extra", "?")

	e.contains(e.call(0, "-n", "sync", "--delete-removed", "s3://bkt/d/", "out/"), "delete: 'out/extra'",
		"download: 's3://bkt/d/a' -> 'out/a'")
	if e.read("out/extra") != "?" || e.read("out/a") != "" {
		t.Fatal("--dry-run changed something")
	}
	e.contains(e.call(0, "sync", "--stats", "--delete-removed", "s3://bkt/d/", "out/"), "Stats: Number of files copied: 1",
		"Stats: Number of files deleted: 1 (1 bytes)")
	if e.read("out/a") != "content" || e.read("out/copy") != "content" || e.read("out/extra") != "" {
		t.Error("files are not in sync")
	}
	fi, err := os.Stat(filepath.Join(e.dir, "out/sub/x"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 || fi.ModTime().Unix() != 1500000000 {
		t.Errorf("attributes were not restored: %s %s", fi.Mode(), fi.ModTime())
	}
	if out := e.call(0, "sync", "s3://bkt/d/", "out/"); strings.Contains(out, "download") {
		t.Errorf("nothing to do expected: %s", out)
	}

	e.call(64, "sync", "s3://bkt/d/", "noslash")
	e.call(0, "sync", "s3://bkt/d/a", "single")
	if e.read("single") != "content" {
		t.Error("sync of a single file failed")
	}
	e.write("file", "")
	e.contains(e.call(74, "sync", "s3://bkt/d/", "file/"), "File exists")
}

func TestSyncRemote(t *testing.T) {
	e := newEnv(t)
	e.s3.buckets["other"] = true
	for k, v := range map[string]string{"bkt/a": "1", "bkt/b": "22", "bkt/b2": "22", "other/b": "33", "other/old": "4"} {
		e.s3.put(k, v)
	}
	e.contains(e.call(0, "-n", "sync", "--delete-removed", "s3://bkt/", "s3://other/"), "delete: 's3://other/old'",
		"remote copy: 's3://bkt/a' -> 's3://other/a'")
	e.contains(e.call(0, "sync", "--delete-removed", "s3://bkt/", "s3://other/"), "Summary: ", "Done. Copied ")
	if got := e.s3.keys(); got != "bkt/a bkt/b bkt/b2 other/a other/b other/b2" || e.s3.get("other/b") != "22" {
		t.Errorf("objects: %s, b=%s", got, e.s3.get("other/b"))
	}
	e.call(0, "sync", "s3://bkt/", "s3://other/")
}

// Each destination is served by another process.
func TestAddDestination(t *testing.T) {
	e := newEnv(t)
	t.Setenv("S3CMD_TEST_MAIN", "1")
	e.write("src/a", "1")
	e.call(0, "sync", "--add-destination=s3://bkt/two/", "src/", "s3://bkt/one/")
	if got := e.s3.keys(); got != "bkt/one/a bkt/two/a" {
		t.Errorf("objects: %s", got)
	}
	e.call(12, "sync", "--add-destination=s3://none/", "src/", "s3://bkt/one/")
}

// The stand-in for gpg swaps upper and lower case.
func TestEncryption(t *testing.T) {
	e := newEnv(t)
	e.write("gpg", "#!/bin/sh\ntr a-zA-Z A-Za-z <\"$2\" >\"$1\"\n")
	if err := os.Chmod(filepath.Join(e.dir, "gpg"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMP", e.dir)
	const cmd = "%(gpg_command)s %(output_file)s %(input_file)s\n"
	plain := e.read("cfg")
	e.write("cfg", plain+"gpg_passphrase = pw\ngpg_command = ./gpg\ngpg_encrypt = "+cmd+"gpg_decrypt = "+cmd)
	e.write("a", "Hello")
	e.call(0, "put", "-e", "a", "s3://bkt")
	if got := e.s3.get("bkt/a"); got != "hELLO" {
		t.Errorf("encrypted: %q", got)
	}
	e.call(0, "get", "s3://bkt/a", "back")
	if got := e.read("back"); got != "Hello" {
		t.Errorf("decrypted: %q", got)
	}
	e.contains(e.call(2, "get", "s3://bkt/a", "-"), "can't be decrypted on the way to stdout")
	if l, _ := filepath.Glob(filepath.Join(e.dir, "tmpfile-*")); len(l) != 0 {
		t.Errorf("temporary files left: %q", l)
	}

	e.write("gpg", "#!/bin/sh\nexit 3\n")
	e.contains(e.call(2, "put", "-e", "a", "s3://bkt/b"), "Encryption failed with exit code 3")
	e.contains(e.call(2, "get", "s3://bkt/a", "bad"), "The file is left encrypted")
	if e.s3.get("bkt/b") != "<missing>" || e.read("bad") != "hELLO" {
		t.Error("wrong state after gpg failed")
	}
	e.write("cfg", plain)
	e.contains(e.call(78, "put", "-e", "a", "s3://bkt"), "no passphrase set")
}

func TestInterrupt(t *testing.T) {
	e := newEnv(t)
	e.s3.fault = func(_ http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("location") {
			intMu.Lock()
			h := intHandler
			intMu.Unlock()
			if h() {
				t.Error("du should not end the program")
			}
			<-r.Context().Done()
		}
		return false
	}
	e.contains(e.call(0, "du", "s3://bkt"), "0 objects s3://bkt/ [interrupted]")
}

func TestLimitRate(t *testing.T) {
	e := newEnv(t)
	e.write("a", strings.Repeat("x", 200*1024))
	e.call(0, "put", "--limit-rate=100k", "a", "s3://bkt")
	if e.slept < time.Second || e.slept > 2*time.Second {
		t.Errorf("upload waited %s", e.slept)
	}
	e.slept = 0
	e.call(0, "get", "--limit-rate=100k", "s3://bkt/a", "b")
	if e.slept < 1500*time.Millisecond || e.slept > 2500*time.Millisecond {
		t.Errorf("download waited %s", e.slept)
	}
}
