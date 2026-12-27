package s3cmd

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

func gpgCommand(template, input, output string) (int, error) {
	args := strings.Split(template, " ")
	for i, a := range args {
		args[i] = expandTemplate(a, map[string]string{
			"gpg_command":   cfg.GpgCommand, //nolint:goconst // see configPrompts
			"passphrase_fd": "0", "input_file": input, "output_file": output,
		})
	}
	debugf("GPG command: %s", strings.Join(args, " "))
	for i := range args {
		args[i] = deunicodise(args[i])
	}
	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // running the configured program is the point
	cmd.Stdin = strings.NewReader(deunicodise(cfg.GpgPassphrase + "\n"))
	out, err := cmd.CombinedOutput()
	debugf("GPG output:")
	for l := range strings.SplitSeq(unicodise(string(out)), "\n") {
		debugf("GPG: %s", l)
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode(), nil
	}
	return 0, err
}

func gpgEncrypt(file string) (code int, tmp string, err error) {
	if tmp, err = mkTmpFile(""); err != nil {
		return 0, "", err
	}
	infof("Encrypting file %s to %s...", file, tmp)
	code, err = gpgCommand(cfg.GpgEncrypt, file, tmp)
	return code, tmp, err
}

func gpgDecrypt(file string, inPlace bool) (code int, tmp string, err error) {
	if tmp, err = mkTmpFile(file); err != nil {
		return 0, "", err
	}
	infof("Decrypting file %s to %s...", file, tmp)
	code, err = gpgCommand(cfg.GpgDecrypt, file, tmp)
	if err != nil || code != 0 {
		if inPlace {
			removeQuietly(tmp)
		}
		return code, tmp, err
	}
	if inPlace {
		debugf("Renaming %s to %s", tmp, file)
		if err := os.Rename(deunicodise(tmp), deunicodise(file)); err != nil {
			return code, tmp, err
		}
		tmp = file
	}
	return code, tmp, nil
}

type configPrompt struct{ option, label, help string }

//nolint:goconst // the option names read best as literals
var configPrompts = []configPrompt{
	{
		"access_key",
		"Access Key",
		"Access key and Secret key are your identifiers for Amazon S3. Leave them empty for using the env variables.",
	},
	{"secret_key", "Secret Key", ""},
	{"bucket_location", "Default Region", ""},
	{"host_base", "S3 Endpoint", `Use "s3.amazonaws.com" for S3 Endpoint and not modify it to the target Amazon S3.`},
	{
		"host_bucket",
		"DNS-style bucket+hostname:port template for accessing a bucket",
		`Use "%(bucket)s.s3.amazonaws.com" to the target Amazon S3. "%(bucket)s" and "%(location)s" vars can be ` +
			`used` + "\nif the target S3 system supports dns based buckets.",
	},
	{
		"gpg_passphrase",
		"Encryption password",
		"Encryption password is used to protect your files from reading\nby unauthorized persons while in transfer to S3",
	},
	{"gpg_command", "Path to GPG program", ""},
	{
		"use_https",
		"Use HTTPS protocol",
		"When using secure HTTPS protocol all communication with Amazon S3\nservers is protected from 3rd party " +
			"eavesdropping. This method is\nslower than plain HTTP.",
	},
	{
		"proxy_host",
		"HTTP Proxy server name",
		"On some networks all internet access must go through a HTTP proxy.\nTry setting it here if you can't connect " +
			"to S3 directly",
	},
	{"proxy_port", "HTTP Proxy server port", ""},
}

var reProxyEnv = regexp.MustCompile(`^(http://)?([^:]+):(\d+)`)

func isYes(s string) bool { return s == "" || strings.HasPrefix(strings.ToLower(s), "y") }

// runConfigure is the interactive configuration dialog.
func runConfigure(configFile string, args []string) (int, error) {
	const aborted = "\nConfiguration aborted. Changes were NOT saved."
	restore := setIntHandler(func() bool { output(aborted); os.Exit(exOK); return true })
	defer restore()

	if cfg.GpgCommand == "" {
		if p, err := exec.LookPath("gpg"); err == nil {
			cfg.GpgCommand = p
		}
	}
	if cfg.ProxyHost == "" {
		if m := reProxyEnv.FindStringSubmatch(os.Getenv("http_proxy")); m != nil {
			cfg.ProxyHost = m[2]
			cfg.ProxyPort, _ = strconv.Atoi(m[3])
		}
	}
	stdin := bufio.NewReader(os.Stdin)
	ask := func(prompt string) (string, error) {
		writeOut(prompt)
		l, err := stdin.ReadString('\n')
		if err != nil && l == "" {
			return "", io.EOF
		}
		return unicodise(strings.TrimRight(l, "\r\n")), nil
	}
	err := configDialog(ask, args)
	if err == io.EOF {
		output(aborted)
		return exOK, nil
	}
	if err != nil {
		return 0, err
	}
	if err := writeConfig(configFile); err != nil {
		errorf("Writing config file failed: %s: %s", configFile, ioReason(err))
		return exIOErr, nil
	}
	output("Configuration saved to '%s'", configFile)
	return exOK, nil
}

// configDialog returns nil once the user wants the settings to be saved.
func configDialog(ask func(string) (string, error), args []string) error {
	for {
		output("\nEnter new values or accept defaults in brackets with Enter.")
		output("Refer to user manual for detailed description of all options.")
		for _, p := range configPrompts {
			if p.option == "proxy_port" && cfg.ProxyHost == "" {
				cfg.ProxyPort = 0
				continue
			}
			cur := fieldString(p.option)
			if b, ok := configFields[p.option].(*bool); ok {
				cur = "No"
				if *b {
					cur = "Yes"
				}
			}
			prompt := p.label
			if cur != "" {
				prompt += " [" + cur + "]"
			}
			if p.help != "" {
				output("%s", "\n"+p.help)
			}
			val, err := ask(prompt + ": ")
			if err != nil {
				return err
			}
			if val == "" {
				continue
			}
			switch f := configFields[p.option].(type) {
			case *string:
				*f = val
			case *bool:
				*f = strings.HasPrefix(strings.ToLower(val), "y")
			case *int:
				n, err := strconv.Atoi(strings.TrimSpace(val))
				if err != nil {
					errorf("'%s' is not a number, ignored.", val)
					continue
				}
				*f = n
			}
		}
		output("\nNew settings:")
		for _, p := range configPrompts {
			output("  %s: %s", p.label, fieldString(p.option))
		}
		val, err := ask("\nTest access with supplied credentials? [Y/n] ")
		if err != nil {
			return err
		}
		if isYes(val) {
			if err := testConfig(args); err != nil {
				errorf("Test failed: %s", pyErr(err))
				if e := asS3Error(err); e != nil && e.code == codeAccessDenied {
					errorf("Are you sure your keys have s3:ListAllMyBuckets permissions?")
				}
				if val, err = ask("\nRetry configuration? [Y/n] "); err != nil {
					return err
				}
				if isYes(val) {
					continue
				}
			}
		}
		if val, err = ask("\nSave settings? [y/N] "); err != nil {
			return err
		}
		if val != "" && isYes(val) {
			return nil
		}
		if val, err = ask("Retry configuration? [Y/n] "); err != nil {
			return err
		}
		if strings.HasPrefix(strings.ToLower(val), "n") {
			return io.EOF
		}
	}
}

func testConfig(args []string) error {
	resetTransport()
	bucket := ""
	if len(args) == 0 {
		output("Please wait, attempting to list all buckets...")
	} else {
		output("Please wait, attempting to list bucket: %s", args[0])
		u, err := parseURI(args[0])
		if err != nil {
			return err
		}
		if !u.hasBucket() {
			return errors.New("Invalid bucket uri: " + args[0])
		}
		bucket = u.bucket
	}
	if _, err := newS3().bucketList(bucket, "", cfg.Recursive, -1); err != nil {
		return err
	}
	output("Success. Your access key and secret key worked fine :-)")

	output("\nNow verifying that encryption works...")
	if cfg.GpgCommand == "" || cfg.GpgPassphrase == "" {
		output("Not configured. Never mind.")
		return nil
	}
	if !isFile(cfg.GpgCommand) {
		return errors.New("GPG program not found")
	}
	plain, err := mkTmpFile("")
	if err != nil {
		return err
	}
	defer removeQuietly(plain)
	if err := os.WriteFile(deunicodise(plain), []byte("s3cmd encryption test: "+rndStr(40)+"\n"), 0o600); err != nil {
		return err
	}
	_, encrypted, err := gpgEncrypt(plain)
	defer removeQuietly(encrypted)
	if err != nil {
		return err
	}
	_, decrypted, err := gpgDecrypt(encrypted, false)
	defer removeQuietly(decrypted)
	if err != nil {
		return err
	}
	var sums [3]string
	for i, f := range []string{plain, encrypted, decrypted} {
		if sums[i], err = hashFileMD5(f); err != nil {
			return err
		}
	}
	if sums[0] != sums[2] || sums[0] == sums[1] {
		return &unexpectedError{"Encryption verification error."}
	}
	output("Success. Encryption and decryption worked fine :-)")
	return nil
}

// writeConfig replaces the config file by one only its owner can read.
func writeConfig(file string) error {
	name := deunicodise(file)
	//nolint:gosec // the user chooses the config file
	if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	//nolint:gosec // see above
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := cfg.dump(f); err != nil {
		closeQuietly(f)
		return err
	}
	return f.Close()
}
