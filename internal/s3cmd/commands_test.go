//nolint:goconst // test data reads best inline
package s3cmd

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuckets(t *testing.T) {
	e := newEnv(t)
	e.contains(e.call(0, "mb", "s3://second", "--region=EU"), "Bucket 's3://second/' created")
	e.contains(e.call(13, "mb", "s3://second"), "Bucket 'second' already exists")
	e.contains(e.call(64, "mb", "s3://Upper_Case", "--region=EU"), "disallowed character")
	e.call(64, "mb", "s3://bkt/key")
	e.s3.put("bkt/a", "12345")
	e.s3.put("second/dir/b", "123")

	if got, want := e.call(0, "ls"), "2020-01-02 03:04  s3://bkt\n2020-01-02 03:04  s3://second\n"; got != want {
		t.Errorf("ls: got %q, want %q", got, want)
	}
	e.contains(e.call(0, "la"), "s3://bkt/a\n", "DIR  s3://second/dir/\n")
	e.contains(e.call(0, "du"), "           5       1 objects s3://bkt/\n", "------------\n8            Total\n")
	e.contains(e.call(0, "du", "-H", "s3://second/dir"), "    3       1 objects s3://second/dir\n")
	e.contains(e.call(12, "du", "s3://nowhere"), "Bucket 'nowhere' does not exist")

	e.contains(e.call(13, "rb", "s3://second"), "BucketNotEmpty")
	e.contains(e.call(64, "rb", "--force", "s3://second"), "or --recursive") // as upstream
	e.contains(e.call(0, "rb", "--recursive", "s3://second"), "Bucket is not empty", "delete: 's3://second/dir/b'", "removed")
	e.contains(e.call(12, "rb", "s3://second"), "NoSuchBucket")
	e.call(64, "rb", "s3://bkt/a")
	if got := e.s3.keys(); got != "bkt/a" {
		t.Errorf("objects left: %s", got)
	}
}

func TestList(t *testing.T) {
	e := newEnv(t)
	for _, k := range []string{"a", "b", "c/1", "c/2", "d/"} {
		e.s3.put("bkt/"+k, strings.Repeat("x", 3000))
	}
	e.s3.pageSize = 2 // continues with markers
	const line = "2020-01-01 00:00"
	want := "                          DIR  s3://bkt/c/\n" +
		"                          DIR  s3://bkt/d/\n" +
		line + "         3000  s3://bkt/a\n" + line + "         3000  s3://bkt/b\n"
	if got := e.call(0, "ls", "s3://bkt"); got != want {
		t.Errorf("got:\n%swant:\n%s", got, want)
	}
	e.contains(e.call(0, "ls", "-r", "-H", "s3://bkt"), "    2K  s3://bkt/c/2\n", "DIROBJ  s3://bkt/d/\n")
	e.contains(e.call(0, "ls", "-l", "s3://bkt/a*"), "STANDARD     s3://bkt/a\n")
	e.contains(e.call(0, "ls", "--limit=1", "s3://bkt"), "The list is truncated")

	o := e.s3.put("bkt/multi", "x")
	o.etag, o.header["x-amz-meta-s3cmd-attrs"] = "abc-2", "md5:0123"
	e.contains(e.call(0, "ls", "--list-md5", "s3://bkt/multi"), " 0123 ")
}

func TestInfo(t *testing.T) {
	e := newEnv(t)
	e.contains(e.call(0, "info", "s3://bkt"), "s3://bkt/ (bucket):", "Location:  us-east-1", "Payer:     none",
		"Expiration rule: none", "Policy:    none", "CORS:      none")

	e.s3.region = "eu-central-1"
	for k, v := range map[string]string{
		"requestPayment":    "<R><Payer>BucketOwner</Payer></R>",
		"versioning":        "<V><Status>Enabled</Status></V>",
		"ownershipControls": "<O><Rule><ObjectOwnership>ObjectWriter</ObjectOwnership></Rule></O>",
		"publicAccessBlock": "<P><BlockPublicAcls>true</BlockPublicAcls><IgnorePublicAcls>false</IgnorePublicAcls></P>",
		"lifecycle": "<LifecycleConfiguration><Rule><Prefix>tmp/</Prefix><Expiration><Days>7</Days></Expiration>" +
			"</Rule></LifecycleConfiguration>",
		"policy": `{"p":1}`,
		"cors":   "<CORS/>",
		"acl": "<AccessControlPolicy>" + fakeOwner + `<AccessControlList><Grant><Grantee ` +
			`xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="Group"><URI>` + allUsersURI +
			"</URI></Grantee><Permission>READ</Permission></Grant></AccessControlList></AccessControlPolicy>",
	} {
		e.s3.settings["bkt/?"+k] = v
	}
	e.contains(e.call(0, "info", "s3://bkt"), "Location:  eu-central-1", "Payer:     BucketOwner",
		"Ownership: ObjectWriter", "Versioning:Enabled",
		"Expiration Rule: objects with key prefix 'tmp/' will expire in '7' day(s) after creation",
		"Block Public Access: BlockPublicAcls\n", `Policy:    {"p":1}`, "CORS:      <CORS/>", "ACL:       *anon*: READ", "URL:       http://")

	o := e.s3.put("bkt/f", "12345")
	o.header["content-type"], o.header["x-amz-meta-s3cmd-attrs"] = "text/x-test", "md5:cafe/mode:33188"
	e.contains(e.call(0, "info", "s3://bkt/f"), "s3://bkt/f (object):", "File size: 5", "MIME type: text/x-test",
		"Storage:   STANDARD", "MD5 sum:   cafe", "x-amz-meta-s3cmd-attrs: md5:cafe/mode:33188")
	e.call(12, "info", "s3://bkt/none")
	e.contains(e.call(12, "info", "s3://none"), "Bucket 'none' does not exist")
	e.call(64, "info", "s3://")
}

// TestSettings checks the simple commands which upload, show, and delete
// something, and that --dry-run leaves everything alone.
func TestSettings(t *testing.T) {
	e := newEnv(t)
	e.write("doc", "<Doc>\r\n<A>1</A></Doc>")
	for _, c := range []struct {
		args  string
		key   string // the changed setting
		value string // expected in it; "" if it must be gone
		out   string
		rc    int
	}{
		{"setversioning s3://bkt enable", "bkt/?versioning", "<Status>Enabled</Status>", "Versioning status updated", 0},
		{"setversioning s3://bkt disable", "bkt/?versioning", "<Status>Suspended</Status>", "updated", 0},
		{"setownership s3://bkt objectwriter", "bkt/?ownershipControls", ">ObjectWriter<", "Ownership updated", 0},
		{"setblockpublicaccess s3://bkt blockpublicacls,,BlockPublicPolicy", "bkt/?publicAccessBlock",
			"<BlockPublicAcls>true</BlockPublicAcls><IgnorePublicAcls>false</IgnorePublicAcls><BlockPublicPolicy>true", "updated", 0},
		{"setobjectlegalhold ON s3://bkt/k", "bkt/k?legal-hold", "<Status>ON</Status>", "Legal Hold updated", 0},
		{"setobjectretention GOVERNANCE 2030-01-02T03:04:05Z s3://bkt/k", "bkt/k?retention",
			"<Mode>GOVERNANCE</Mode><RetainUntilDate>2030-01-02T03:04:05Z<", "Retention updated", 1},
		{"setpolicy doc s3://bkt", "bkt/?policy", "<Doc>\n<A>1", "Policy updated", 0},
		{"getpolicy s3://bkt", "bkt/?policy", "Doc", "Policy:    <Doc>", 0},
		{"delpolicy s3://bkt", "bkt/?policy", "", "Policy deleted", 0},
		{"getpolicy s3://bkt", "bkt/?policy", "", "Policy:    none", 0},
		{"setcors doc s3://bkt", "bkt/?cors", "<Doc>", "CORS updated", 0},
		{"delcors s3://bkt", "bkt/?cors", "", "CORS deleted", 0},
		{"payer --requester-pays s3://bkt", "bkt/?requestPayment", "<Payer>Requester</Payer>", "Payer updated", 0},
		{"setlifecycle doc s3://bkt", "bkt/?lifecycle", "<Doc>", "Lifecycle Policy updated", 0},
		{"getlifecycle s3://bkt", "bkt/?lifecycle", "<Doc>", "<?xml version=\"1.0\" ?>\n<Doc>\n", 0},
		{"dellifecycle s3://bkt", "bkt/?lifecycle", "", "Lifecycle Policy deleted", 0},
		{"expire --expiry-days=3 --expiry-prefix=x s3://bkt", "bkt/?lifecycle", "<Prefix>x</Prefix>", "is set", 0},
		{"expire --expiry-date=2030-01-01 s3://bkt", "bkt/?lifecycle", "<Date>2030-01-01</Date>", "is set", 0},
		{"expire s3://bkt", "bkt/?lifecycle", "", "configuration is deleted", 0},
		{"setnotification --skip-destination-validation doc s3://bkt", "bkt/?notification", "<Doc>", "updated", 0},
		{"getnotification s3://bkt", "bkt/?notification", "<Doc>", "<A>1</A>", 0},
		{"delnotification s3://bkt", "bkt/?notification", "<NotificationConfiguration></N", "deleted", 0},
		{"settagging s3://bkt/k a=1&b=2", "bkt/k?tagging", "<Key>b</Key>    <Value>2</Value>", "Tagging updated", 0},
		{"gettagging s3://bkt/k", "bkt/k?tagging", "a", "s3://bkt/k (object):\n\ta:\t1\n\tb:\t2\n", 0},
		{"deltagging s3://bkt/k", "bkt/k?tagging", "", "Tagging deleted", 0},
		{"ws-info s3://bkt", "bkt/?website", "", "No website configuration found", 0},
		{"ws-create --ws-index=i.html --ws-error=e.html s3://bkt", "bkt/?website", "<Key>e.html</Key>", "created", 0},
		{"ws-info s3://bkt", "bkt/?website", "i.html", "Index document:   i.html\nError document:   e.html", 0},
		{"ws-delete s3://bkt", "bkt/?website", "", "deleted", 0},
	} {
		args := strings.Fields(c.args)
		if strings.HasPrefix(c.args, "set") && args[0] != "setversioning" && args[0] != "setownership" &&
			args[0] != "setblockpublicaccess" {
			before := e.s3.settings[c.key]
			e.call(0, append([]string{"--dry-run"}, args...)...)
			if e.s3.settings[c.key] != before {
				t.Errorf("%s: --dry-run changed something", c.args)
			}
		}
		e.contains(e.call(c.rc, args...), c.out)
		got, exists := e.s3.settings[c.key]
		if exists != (c.value != "") || !strings.Contains(got, c.value) {
			t.Errorf("%s: setting is %q", c.args, got)
		}
	}
}

func TestSettingsUsageErrors(t *testing.T) {
	e := newEnv(t)
	for _, args := range []string{
		"setversioning s3://bkt maybe", "setversioning s3://bkt/key enable", "setownership s3://bkt nobody",
		"setblockpublicaccess s3://bkt nothing", "setobjectlegalhold MAYBE s3://bkt/k",
		"setobjectretention NONE 2030-01-02T03:04:05Z s3://bkt/k", "setobjectretention COMPLIANCE tomorrow s3://bkt/k",
		"settagging s3://bkt =1", "expire --expiry-days=1 --expiry-date=2030-01-01 s3://bkt", "expire --expiry-prefix=x s3://bkt",
		"getpolicy file", "payer file", "gettagging file", "abortmp s3://bkt id", "getacl file", "setcors cfg cfg",
		"put", "nonsense", "cp s3://bkt/a file", "del s3://bkt", "del -r s3://bkt", "del file", "get cfg", "put cfg cfg",
		"put none s3://bkt", "restore -D 0 s3://bkt/a", "sync cfg - s3://bkt",
		"sync cfg cfg", "sync none s3://bkt", "signurl cfg 1", "signurl s3://bkt/a someday", "--add-header=x put cfg s3://bkt",
		"--add-header=a(b:c put cfg s3://bkt", "--multipart-chunk-size-mb=1 ls", "--multipart-chunk-size-mb=9999 ls", "fixbucket cfg", "",
	} {
		e.call(64, strings.Fields(args)...)
	}
	if n := e.s3.count("PUT") + e.s3.count("DELETE") + e.s3.count("POST"); n != 0 {
		t.Errorf("changing requests were sent: %q", e.s3.requests)
	}
	e.contains(e.call(74, "setpolicy", "none", "s3://bkt"), "No such file or directory")
}

func TestPolicyDenied(t *testing.T) {
	e := newEnv(t)
	status := 403
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("policy") {
			return false
		}
		fakeError(w, status, "AccessDenied")
		return true
	}
	e.contains(e.call(77, "getpolicy", "s3://bkt"), "GetPolicy permission is needed")
	e.contains(e.call(0, "info", "s3://bkt"), "GetPolicy permission is needed")
	status = 405
	e.contains(e.call(77, "getpolicy", "s3://bkt"), "Only the bucket owner can read the policy")
}

func TestACL(t *testing.T) {
	e := newEnv(t)
	e.s3.put("bkt/d/a", "1")
	e.s3.put("bkt/d/b", "2")
	e.contains(e.call(0, "getacl", "s3://bkt"), "s3://bkt/ (bucket):", "Owner:     owner-id (Nick: Olive)")
	e.contains(e.call(0, "setacl", "--acl-public", "s3://bkt/d/a"), "s3://bkt/d/a: ACL set to Public  [1 of 1]")
	e.contains(e.call(0, "getacl", "s3://bkt/d/a"), "(object):", "ACL:       *anon*: READ", "URL:       http://")
	if out := e.call(0, "setacl", "--acl-public", "s3://bkt/d/a"); out != "" {
		t.Errorf("ACL was already public: %s", out)
	}
	e.contains(e.call(0, "setacl", "--acl-private", "-r", "s3://bkt/d/"), "a: ACL set to Private  [1 of 2]")
	if got := e.s3.settings["bkt/d/a?acl"]; strings.Contains(got, "AllUsers") {
		t.Errorf("ACL is still public: %s", got)
	}

	e.call(0, "setacl", "--acl-grant=read:Joe@Example.com", "--acl-grant=all:user1", "s3://bkt")
	got := e.s3.settings["bkt/?acl"]
	e.contains(got, "<EmailAddress>joe@example.com</EmailAddress></Grantee><Permission>READ</Permission>",
		"<ID>user1</ID></Grantee><Permission>FULL_CONTROL</Permission>")
	e.call(0, "setacl", "--acl-revoke=all:USER1", "s3://bkt")
	if got = e.s3.settings["bkt/?acl"]; strings.Contains(got, "user1") {
		t.Errorf("not revoked: %s", got)
	}

	n := e.s3.count("PUT")
	e.contains(e.call(0, "-n", "setacl", "--acl-public", "s3://bkt", "s3://bkt/d/a"), "setacl: 's3://bkt/d/a'")
	if e.s3.count("PUT") != n {
		t.Error("--dry-run changed something")
	}
	e.call(0, "setacl", "s3://bkt") // no change requested
}

func TestAccessLog(t *testing.T) {
	e := newEnv(t)
	e.s3.buckets["logs"] = true
	e.contains(e.call(12, "accesslog", "s3://bkt"), "NoSuchConfiguration")
	refused := false
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && r.URL.RawQuery == "logging" && !refused {
			refused = true
			fakeError(w, 400, "InvalidTargetBucketForLogging")
			return true
		}
		return false
	}
	out := e.call(0, "accesslog", "--access-logging-target-prefix=s3://logs/p-", "--acl-public", "s3://bkt")
	e.contains(out, "Logging Enabled: True", "Target prefix: s3://logs/p-")
	e.contains(e.s3.settings["logs/?acl"], logDeliveryURI, "READ_ACP", "WRITE")
	e.contains(e.s3.settings["bkt/?logging"], "<TargetBucket>logs</TargetBucket>", "TargetGrants")
	e.contains(e.call(0, "accesslog", "s3://bkt"), "Target prefix: s3://logs/p-")
	e.contains(e.call(0, "accesslog", "--no-access-logging", "s3://bkt"), "Logging Enabled: False")
	e.contains(e.call(0, "accesslog", "s3://bkt"), "Logging Enabled: False")
	e.call(64, "accesslog", "--access-logging-target-prefix=dir", "s3://bkt")
}

func TestCopyMoveModify(t *testing.T) {
	e := newEnv(t)
	e.s3.buckets["other"] = true
	e.s3.put("bkt/d/a", "1").header["x-amz-meta-color"] = "red"
	e.s3.put("bkt/d/b", "2")

	e.contains(e.call(0, "cp", "s3://bkt/d/a", "s3://other/copy"), "remote copy: 's3://bkt/d/a' -> 's3://other/copy'")
	if got := e.s3.objects["other/copy"].header["x-amz-meta-color"]; got != "red" {
		t.Errorf("metadata was not copied: %q", got)
	}
	e.call(0, "cp", "-r", "--acl-public", "s3://bkt/d/", "s3://other/tree/")
	e.contains(e.call(0, "mv", "s3://bkt/d/b", "s3://other/moved"), "move: 's3://bkt/d/b' -> 's3://other/moved'")
	if got := e.s3.keys(); got != "bkt/d/a other/copy other/moved other/tree/a other/tree/b" {
		t.Errorf("objects: %s", got)
	}

	e.contains(e.call(0, "modify", "--add-header=x-amz-meta-size:big", "--remove-header=x-amz-meta-color",
		"--mime-type=text/x-new", "s3://bkt/d/a"), "modify: 's3://bkt/d/a'")
	h := e.s3.objects["bkt/d/a"].header
	if h["x-amz-meta-size"] != "big" || h["x-amz-meta-color"] != "" || h["content-type"] != "text/x-new" {
		t.Errorf("headers after modify: %q", h)
	}

	e.contains(e.call(12, "cp", "s3://bkt/none", "s3://other/x"), "Key not found s3://bkt/none")
	e.call(1, "cp", "s3://bkt/none", "s3://bkt/d/a", "s3://other/new/")
	e.call(64, "cp", "-r", "s3://bkt/d/", "s3://other/x")
	e.contains(e.call(0, "-n", "mv", "s3://bkt/d/*", "s3://other/y/"), "move: 's3://bkt/d/a' -> 's3://other/y/a'")
	if e.s3.objects["bkt/d/a"] == nil {
		t.Error("--dry-run moved the object")
	}
}

func TestCopyErrorWithStatus200(t *testing.T) {
	e := newEnv(t)
	e.s3.put("bkt/a", "1")
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("X-Amz-Copy-Source") == "" {
			return false
		}
		fakeError(w, 200, "InternalError")
		return true
	}
	e.contains(e.call(1, "mv", "s3://bkt/a", "s3://bkt/b"), "Copy failed for: 's3://bkt/a' (500 (InternalError)")
	if e.s3.get("bkt/a") != "1" {
		t.Error("the source is gone although the copy failed")
	}
}

func TestDelete(t *testing.T) {
	e := newEnv(t)
	fill := func() {
		for _, k := range []string{"a", "d/1", "d/2", "d/x.txt"} {
			e.s3.put("bkt/"+k, "123")
		}
	}
	fill()
	e.contains(e.call(0, "-n", "del", "-r", "s3://bkt/d/"), "delete: 's3://bkt/d/1'")
	e.contains(e.call(0, "-n", "del", "s3://bkt/a"), "delete: s3://bkt/a", "Exiting now because of --dry-run")
	e.contains(e.call(0, "del", "-r", "--max-delete=1", "s3://bkt/d/"), "none performed")
	if got := e.s3.keys(); got != "bkt/a bkt/d/1 bkt/d/2 bkt/d/x.txt" {
		t.Fatalf("objects were deleted: %s", got)
	}
	e.call(0, "del", "-r", "--exclude=*.txt", "s3://bkt/d/")
	if got := e.s3.keys(); got != "bkt/a bkt/d/x.txt" {
		t.Errorf("after del --exclude: %s", got)
	}
	fill()
	e.contains(e.call(0, "del", "s3://bkt/d/*.txt"), "delete: 's3://bkt/d/x.txt'")
	e.s3.pageSize = 2
	e.contains(e.call(0, "del", "-r", "-f", "--stats", "s3://bkt"), "Stats: Number of files deleted: 3 (9 bytes)")
	if got := e.s3.keys(); got != "" {
		t.Errorf("objects left: %s", got)
	}
	e.contains(e.call(0, "del", "-r", "-f", "s3://bkt"), "Remote list is empty")
}

func TestRestore(t *testing.T) {
	e := newEnv(t)
	e.s3.put("bkt/d/", "")
	e.s3.put("bkt/d/a", "1")
	e.s3.put("bkt/d/b", "1")
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/b") {
			return false
		}
		fakeError(w, 409, "RestoreAlreadyInProgress")
		return true
	}
	e.contains(e.call(0, "restore", "-r", "--restore-priority=bulk", "s3://bkt/d/"), "restore: 's3://bkt/d/a'",
		"message of RestoreAlreadyInProgress: s3://bkt/d/b")
	e.contains(e.call(0, "-n", "restore", "s3://bkt/d/a"), "restore: 's3://bkt/d/a'")
	e.s3.fault = nil
	e.s3.buckets["bkt"] = false
	e.contains(e.call(2, "restore", "s3://bkt/d/a"), "restore failed for: 's3://bkt/d/a'")
}

func TestFixbucket(t *testing.T) {
	e := newEnv(t)
	sent := map[string]string{}
	e.s3.fault = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/bkt/" && r.URL.Query().Has("location"):
			return false
		case r.URL.Path == "/bkt/":
			io.WriteString(w, "<ListBucketResult><Contents><Key>bad&#x1;name</Key></Contents><Key>fine</Key></ListBucketResult>")
		case r.URL.Query().Has("acl"):
			return false
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Length", "3")
		case r.Method == http.MethodPut:
			sent[r.URL.Path] = r.Header.Get("X-Amz-Copy-Source")
		}
		return true
	}
	e.contains(e.call(0, "-n", "fixbucket", "s3://bkt"), `[--dry-run] File 'bad\x01name' would be renamed to bad^Aname`)
	if len(sent) != 0 {
		t.Error("--dry-run changed something")
	}
	e.contains(e.call(0, "fixbucket", "s3://bkt"), `File ''bad\x01name'' renamed to 'bad^Aname'`, "Fixed 1 files' names")
	if sent["/bkt/bad^Aname"] != "/bkt/bad%01name" {
		t.Errorf("copies: %q", sent)
	}
}

func TestSignCommands(t *testing.T) {
	e := newEnv(t)
	e.contains(e.call(0, "sign", "text"), "Signature: ")
	out := e.call(0, "signurl", "--content-disposition=attachment", "--content-type=text/x", "s3://bkt/a b", "1893456000")
	e.contains(out, "http://"+e.host+"/bkt/a%20b?AWSAccessKeyId=a&Expires=1893456000&Signature=",
		"&response-content-disposition=attachment&response-content-type=text%2Fx")
}

func TestHelpAndVersion(t *testing.T) {
	e := newEnv(t)
	e.contains(e.call(0, "--version"), "s3cmd version "+Version)
	t.Setenv("COLUMNS", "100")
	help := e.call(0, "--help")
	e.contains(help, "Usage: s3cmd [options] COMMAND [parameters]", "\nOptions:\n", "\nCommands:\n", "s3cmd cfinvalinfo cf://DIST_ID")
	options, _, _ := strings.Cut(help, "\nCommands:")
	for l := range strings.SplitSeq(options, "\n") {
		if len(l) > 98 {
			t.Errorf("line is too long: %q", l)
		}
	}
	e.contains(e.call(2, "restore", "--restore-priority=x", "s3://bkt/a"), "invalid choice: 'x' (choose from 'standard'")
	e.contains(e.call(2, "--no-such-option"), "s3cmd: error: no such option: --no-such-option")
	e.contains(e.call(0, "--quiet", "ls"), "")
}

func TestNoConfigFile(t *testing.T) {
	e := newEnv(t)
	for _, v := range []string{"AWS_ACCESS_KEY", "AWS_ACCESS_KEY_ID", "AWS_ROLE_ARN", "AWS_PROFILE"} {
		t.Setenv(v, "")
	}
	withRoleServer(t, func(*http.Request) (int, string) { return 404, "" })
	if err := os.Remove(filepath.Join(e.dir, "cfg")); err != nil {
		t.Fatal(err)
	}
	e.contains(e.call(78, "ls"), "Configuration file not available", "Consider using --configure")
}
