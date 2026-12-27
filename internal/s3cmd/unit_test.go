//nolint:goconst // test data reads best inline
package s3cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// withConfig runs a test with changed settings.
func withConfig(t *testing.T, change func()) {
	t.Helper()
	saved := *cfg
	t.Cleanup(func() { *cfg = saved })
	change()
}

// The example of the "Signature Version 4" chapter of the S3 API reference.
func TestSignatureV4(t *testing.T) {
	withConfig(t, func() {
		cfg.AccessKey, cfg.SecretKey = "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	})
	timeNow = func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }
	defer func() { timeNow = time.Now }()
	h := signRequestV4("GET", "examplebucket.s3.amazonaws.com", "/test.txt", nil, "us-east-1", headers{"range": "bytes=0-9"}, sha256Hex(nil))
	const want = "Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := h["authorization"]; !strings.HasSuffix(got, want) {
		t.Errorf("got %s, want %s", got, want)
	}
}

// The expected URL was made by the Python version.
func TestSignURL(t *testing.T) {
	withConfig(t, func() {
		cfg.AccessKey, cfg.SecretKey = "minioadmin", "minioadmin"
		cfg.HostBase, cfg.HostBucket = "127.0.0.1:19002", "127.0.0.1:19002"
	})
	got, err := signURLV2(&s3URI{kind: "s3", bucket: "mppy", object: "big"}, "1893456000")
	const want = "http://127.0.0.1:19002/mppy/big?AWSAccessKeyId=minioadmin&Expires=1893456000&Signature=7%2Be9ZmTxM%2FO89fQks1sYmkOnAJY%3D"
	if err != nil || got != want {
		t.Errorf("got %s (%v), want %s", got, err, want)
	}
}

func TestParseURI(t *testing.T) {
	for in, want := range map[string]s3URI{
		"s3://bucket":            {kind: "s3", bucket: "bucket"},
		"s3://bucket/":           {kind: "s3", bucket: "bucket"},
		"S3://bucket/some/key/":  {kind: "s3", bucket: "bucket", object: "some/key/"},
		"s3://bucket//odd//name": {kind: "s3", bucket: "bucket", object: "/odd//name"},
	} {
		u, err := parseURI(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
		} else if u.kind != want.kind || u.bucket != want.bucket || u.object != want.object {
			t.Errorf("%s: got %+v", in, *u)
		}
	}
	if u, err := parseURI("some/file"); err != nil || u.kind != "file" {
		t.Errorf("some/file: %+v, %v", u, err)
	}
}

func TestGlobRules(t *testing.T) {
	for _, c := range []struct {
		glob, name string
		want       bool
	}{
		{"*.txt", "a/b.txt", true},
		{"*.txt", "a/b.txt.gz", false},
		{"foo", "barfoo", true}, // rules are not anchored at the start
		{"foo", "foobar", false},
		{"[!a]x", "bx", true},
		{"[!a]x", "ax", false},
		{"dir/*", "dir/with\nnewline", true},
	} {
		p, err := compileGlob(c.glob)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.match(c.name); got != c.want {
			t.Errorf("%q on %q: got %v", c.glob, c.name, got)
		}
	}
}

func TestParseArgs(t *testing.T) {
	o, args, err := parseArgs([]string{"put", "--recur", "-c", "file", "--exclude=a", "--exclude", "b", "x", "--", "-y"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.flag("recursive") || o.strOr("config") != "file" || strings.Join(o.list("exclude"), ",") != "a,b" {
		t.Errorf("options: %v", o)
	}
	if strings.Join(args, " ") != "put x -y" {
		t.Errorf("arguments: %q", args)
	}
	for _, bad := range []string{"--no-such-option", "--max-delete", "--acl"} {
		if _, _, err := parseArgs([]string{bad}); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestHashCache(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cache")
	c := newHashCache()
	c.add(64768, 1<<40, 1577898245, 1<<33, "0123")
	c.add(64768, 7, 1, 2, "4567")
	if err := c.save(file); err != nil {
		t.Fatal(err)
	}
	c = newHashCache()
	if err := c.load(file); err != nil {
		t.Fatal(err)
	}
	if c.md5(64768, 1<<40, 1577898245, 1<<33) != "0123" || c.md5(64768, 7, 1, 2) != "4567" {
		t.Error("entries got lost")
	}
	if c.md5(64768, 7, 1, 3) != "" {
		t.Error("a file of different size must not match")
	}
}

// Caches written by Python with pickle protocol 0 (text), 2 and 4 (current).
func TestHashCachePython(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cache")
	for i, pickle := range []string{
		"\x28\x64\x70\x30\x0a\x56\x69\x6e\x6f\x64\x65\x73\x0a\x70\x31\x0a\x28\x64\x70\x32\x0a\x49\x35\x0a\x28\x64\x70\x33\x0a\x49\x37\x0a\x28\x64\x70\x34\x0a\x49\x39\x0a\x28\x64\x70\x35\x0a\x56\x6d\x64\x35\x0a\x70\x36\x0a\x56\x61\x62\x63\x0a\x70\x37\x0a\x73\x56\x73\x69\x7a\x65\x0a\x70\x38\x0a\x49\x32\x0a\x73\x73\x73\x73\x73\x56\x76\x65\x72\x73\x69\x6f\x6e\x0a\x70\x39\x0a\x49\x31\x0a\x73\x2e",
		"\x80\x02\x7d\x71\x00\x28\x58\x06\x00\x00\x00\x69\x6e\x6f\x64\x65\x73\x71\x01\x7d\x71\x02\x4b\x05\x7d\x71\x03\x4b\x07\x7d\x71\x04\x4b\x09\x7d\x71\x05\x28\x58\x03\x00\x00\x00\x6d\x64\x35\x71\x06\x58\x03\x00\x00\x00\x61\x62\x63\x71\x07\x58\x04\x00\x00\x00\x73\x69\x7a\x65\x71\x08\x4b\x02\x75\x73\x73\x73\x58\x07\x00\x00\x00\x76\x65\x72\x73\x69\x6f\x6e\x71\x09\x4b\x01\x75\x2e",
		"\x80\x04\x95\x42\x00\x00\x00\x00\x00\x00\x00\x7d\x94\x28\x8c\x06\x69\x6e\x6f\x64\x65\x73\x94\x7d\x94\x4b\x05\x7d\x94\x4b\x07\x7d\x94\x4b\x09\x7d\x94\x28\x8c\x03\x6d\x64\x35\x94\x8c\x03\x61\x62\x63\x94\x8c\x04\x73\x69\x7a\x65\x94\x4b\x02\x75\x73\x73\x73\x8c\x07\x76\x65\x72\x73\x69\x6f\x6e\x94\x4b\x01\x75\x2e",
	} {
		if err := os.WriteFile(file, []byte(pickle), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newHashCache()
		if err := c.load(file); err != nil {
			t.Errorf("%d: %v", i, err)
		} else if got := c.md5(5, 7, 9, 2); got != "abc" {
			t.Errorf("%d: got %q", i, got)
		}
	}
}
