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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// withRoleServer replaces the STS and EC2 metadata services.
func withRoleServer(t *testing.T, answer func(r *http.Request) (int, string)) {
	t.Helper()
	old := roleTransport
	t.Cleanup(func() { roleTransport = old })
	roleTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := answer(r)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
}

// clearAWSEnv makes tests independent of the environment.
func clearAWSEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "AWS_") {
			t.Setenv(k, "") // to have it restored
			if err := os.Unsetenv(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	resetGlobals()
	t.Cleanup(resetGlobals)
}

func TestDumpConfig(t *testing.T) {
	e := newEnv(t)
	t.Setenv("MY_TOKEN", "tok")
	e.write("cfg", "[default]\n# comment\naccess_key = \"quoted\"\nsecret_key = b\naccess_token = $MY_TOKEN\nverbosity = ERROR\n"+
		"limitrate = 2m\nhost_base = https://example.org\nmax_delete = 5\nacl_public = yes\nnot a setting\n")
	out := e.call(0, "--dump-config", "--no-preserve", "--storage-class=GLACIER", "--no-access-logging")
	e.contains(out, "Ignoring invalid line in 'cfg': not a setting", "[default]\naccess_key = quoted\n", "access_token = tok\n",
		"verbosity = ERROR\n", "limitrate = 2097152\n", "max_delete = 5\n", "preserve_attrs = False\n", "storage_class = GLACIER\n",
		"log_target_prefix = False\n", "acl_public = True\n")

	for _, line := range []string{"verbosity = LOUD", "limitrate = fast", "recursive = maybe", "max_delete = many", "add_headers = x",
		"kms_key = k\nsignature_v2 = True", "encoding = klingon"} {
		e.write("cfg", "access_key = a\nsecret_key = b\n"+line+"\n")
		out = e.callAny("--dump-config")
		if strings.Contains(out, "[default]") {
			t.Errorf("%q was accepted", line)
		}
	}
	e.write("cfg", "access_key = a\nsecret_key = b\nuse_https = no\nadd_headers = X-Amz-Meta-A: 1, X-Amz-Meta-B:2\n")
	e.write("f", "")
	e.call(0, "put", "f", "s3://bkt")
	if h := e.s3.objects["bkt/f"].header; h["x-amz-meta-a"] != "1" || h["x-amz-meta-b"] != "2" {
		t.Errorf("add_headers was ignored: %q", h)
	}
}

// callAny is call for commands that fail in different ways.
func (e *env) callAny(args ...string) string {
	resetGlobals()
	defer resetGlobals()
	var out strings.Builder
	old := os.Args
	defer func() { os.Args, stdout, stderr = old, os.Stdout, os.Stderr }()
	stdout, stderr = &out, &out
	args = append([]string{"-c", filepath.Join(e.dir, "cfg")}, args...)
	os.Args = append([]string{"s3cmd"}, args...)
	if _, err := run(args); err != nil {
		reportError(err)
	}
	return out.String()
}

func TestCredentialsFromEnvironment(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "envkey")
	if err := cfg.load("/none", nil, nil, nil); !isErr[*valueError](err) {
		t.Errorf("missing secret key: got %v", err)
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "envsecret")
	t.Setenv("AWS_SESSION_TOKEN", "envtoken")
	if err := cfg.load("/none", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.AccessKey != "envkey" || cfg.SecretKey != "envsecret" || cfg.AccessToken != "envtoken" {
		t.Errorf("got %q %q %q", cfg.AccessKey, cfg.SecretKey, cfg.AccessToken)
	}
	ak, sk, tok := "optkey", "optsecret", "opttoken"
	if err := cfg.load("/none", &ak, &sk, &tok); err != nil || cfg.AccessKey != ak || cfg.AccessToken != tok {
		t.Errorf("options should win: %q %q (%v)", cfg.AccessKey, cfg.AccessToken, err)
	}
}

func TestCredentialsFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "credentials")
	const data = "[default]\naws_access_key_id = k0\naws_secret_access_key = s0\ns3 =\n  nested = 1\n; comment\n" +
		"[work]\naws_access_key_id=k1\naws_secret_access_key=s1\naws_session_token=t1\n"
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	for profile, want := range map[string]string{"": "k0/s0/", "work": "k1/s1/t1"} {
		clearAWSEnv(t)
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", file)
		if profile != "" {
			t.Setenv("AWS_PROFILE", profile)
		}
		if err := cfg.load("/none", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := cfg.AccessKey + "/" + cfg.SecretKey + "/" + cfg.AccessToken; got != want {
			t.Errorf("profile %q: got %s, want %s", profile, got, want)
		}
	}

	// the deprecated format
	if err := os.WriteFile(file, []byte("AWSAccessKeyId=old\nAWSSecretKey=olds\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	clearAWSEnv(t)
	t.Setenv("AWS_CREDENTIAL_FILE", file)
	logLevel = levelError
	if err := cfg.load("/none", nil, nil, nil); err != nil || cfg.AccessKey != "old" || cfg.SecretKey != "olds" {
		t.Errorf("legacy format: %q %q (%v)", cfg.AccessKey, cfg.SecretKey, err)
	}
	if err := os.WriteFile(file, []byte("[default]\ngarbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resetGlobals()
	if err := cfg.load("/none", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "Error reading aws_credential_file") {
		t.Errorf("broken file: got %v", err)
	}
}

func TestRoleFromSTS(t *testing.T) {
	clearAWSEnv(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ROLE_ARN", "arn:role")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", token)
	t.Setenv("AWS_STS_REGIONAL_ENDPOINTS", "regional")
	t.Setenv("AWS_REGION", "eu-west-3")
	calls := 0
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	withRoleServer(t, func(r *http.Request) (int, string) {
		calls++
		q := r.URL.Query()
		if r.URL.Host != "sts.eu-west-3.amazonaws.com" || q.Get("RoleArn") != "arn:role" || q.Get("WebIdentityToken") != "jwt" ||
			q.Get("Action") != "AssumeRoleWithWebIdentity" {
			t.Errorf("request: %s", r.URL)
		}
		return 200, `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Result><Credentials>` +
			`<AccessKeyId>rk</AccessKeyId><SecretAccessKey>rs</SecretAccessKey><SessionToken>rt</SessionToken>` +
			`<Expiration>` + expires + `</Expiration></Credentials></Result></AssumeRoleWithWebIdentityResponse>`
	})
	if err := cfg.load("/none", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.AccessKey != "rk" || cfg.SecretKey != "rs" || cfg.AccessToken != "rt" {
		t.Errorf("got %q %q %q", cfg.AccessKey, cfg.SecretKey, cfg.AccessToken)
	}
	cfg.roleRefresh()
	if calls != 1 {
		t.Error("the role was refreshed although it is still valid")
	}
	cfg.tokenExpiration = time.Now()
	cfg.roleRefresh()
	if calls != 2 {
		t.Error("the expired role was not refreshed")
	}
	withRoleServer(t, func(*http.Request) (int, string) { return 200, "<Other/>" })
	if err := cfg.roleConfig(); err == nil || !strings.Contains(err.Error(), "<Other />") {
		t.Errorf("unexpected answer: got %v", err)
	}
}

func TestRoleFromMetadataService(t *testing.T) {
	clearAWSEnv(t)
	withRoleServer(t, func(r *http.Request) (int, string) {
		if r.Method == http.MethodPut {
			return 200, "imds"
		}
		if r.Header.Get("X-Aws-Ec2-Metadata-Token") != "imds" {
			return 401, ""
		}
		if strings.HasSuffix(r.URL.Path, "/security-credentials/") {
			return 200, "myrole"
		}
		if !strings.HasSuffix(r.URL.Path, "/security-credentials/myrole") {
			return 404, ""
		}
		return 200, `{"AccessKeyId":"ik","SecretAccessKey":"is","Token":"it","Expiration":"2030-01-01T00:00:00Z"}`
	})
	if err := cfg.load("/none", nil, nil, nil); err != nil || cfg.AccessKey != "ik" || cfg.AccessToken != "it" {
		t.Errorf("got %q %q (%v)", cfg.AccessKey, cfg.AccessToken, err)
	}
}

func TestConfigureDialog(t *testing.T) {
	e := newEnv(t)
	e.write("gpg", "#!/bin/sh\ntr a-zA-Z A-Za-z <\"$2\" >\"$1\"\n")
	if err := os.Chmod(filepath.Join(e.dir, "gpg"), 0o755); err != nil {
		t.Fatal(err)
	}
	const cmd = "%(gpg_command)s %(output_file)s %(input_file)s\n"
	e.write("cfg", e.read("cfg")+"gpg_encrypt = "+cmd+"gpg_decrypt = "+cmd)
	t.Setenv("http_proxy", "")
	// access key, secret, region, endpoint, bucket host, passphrase, gpg, https, proxy, then: test, save
	out := e.callWithInput(0, "newkey\nnewsecret\n\n\n\npw\n"+e.dir+"/gpg\nno\n\ny\ny\n", "--configure")
	e.contains(out, "Access Key [a]: ", "Success. Your access key and secret key worked fine", "Encryption and decryption worked fine",
		"Configuration saved to 'cfg'")
	e.contains(e.read("cfg"), "access_key = newkey\n", "gpg_passphrase = pw\n", "use_https = False\n")
	fi, err := os.Stat(filepath.Join(e.dir, "cfg"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("config file mode: %s", fi.Mode())
	}

	before := e.read("cfg")
	e.contains(e.callWithInput(0, "other\n", "--configure"), "Configuration aborted. Changes were NOT saved.")
	e.contains(e.callWithInput(0, strings.Repeat("\n", 9)+"y\nn\nn\nn\n", "--configure", "s3://none"), "Test failed: 404 (NoSuchBucket)", "NOT saved")
	if e.read("cfg") != before {
		t.Error("the config file was changed")
	}
	t.Setenv("http_proxy", "http://proxy.test:8080")
	e.contains(e.callWithInput(0, strings.Repeat("\n", 10)+"n\ny\n", "--configure"), "HTTP Proxy server name [proxy.test]", "HTTP Proxy server port [8080]")
}
