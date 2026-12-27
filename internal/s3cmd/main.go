// Package s3cmd is a Go port of s3cmd (https://github.com/s3tools/s3cmd), a
// command line tool for Amazon S3 and CloudFront.
package s3cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

const (
	upstreamURL = "http://s3tools.org" //nolint:revive // as printed by upstream
	projectURL  = "https://github.com/jc21/s3cmd-go"
)

var Version = "0.0.0" // overridden at build time

type cmdDef struct {
	name, label, param string
	argc               int
	fn                 func(args []string) (int, error)
}

// Main runs the program and does not return.
func Main(version string) {
	Version = version
	ignorePipeSignal()
	handleInterrupts()
	rc, err := run(os.Args[1:])
	if err != nil {
		rc = reportError(err)
	}
	os.Exit(rc)
}

// Control-C handling. The current handler returns true if the program should
// be terminated.
var (
	intMu      sync.Mutex
	intHandler func() bool
)

func handleInterrupts() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	go func() {
		for range ch {
			intMu.Lock()
			h := intHandler
			intMu.Unlock()
			if h == nil || h() {
				writeErr("See ya!\n")
				os.Exit(exBreak)
			}
		}
	}()
}

func setIntHandler(h func() bool) (restore func()) {
	intMu.Lock()
	defer intMu.Unlock()
	old := intHandler
	intHandler = h
	return func() {
		intMu.Lock()
		defer intMu.Unlock()
		intHandler = old
	}
}

// onInterrupt runs fn before the program is terminated by Control-C.
func onInterrupt(fn func()) (restore func()) {
	return setIntHandler(func() bool { fn(); return true })
}

// catchInterrupt makes Control-C cancel the running request instead of
// terminating the program; it then fails with errInterrupted.
func catchInterrupt() (restore func()) {
	ctx, cancel := context.WithCancel(context.Background())
	old := rootCtx
	rootCtx = ctx
	undo := setIntHandler(func() bool { cancel(); return false })
	return func() {
		undo()
		rootCtx = old
		cancel()
	}
}

func defaultConfigFile() string {
	if f := os.Getenv("S3CMD_CONFIG"); f != "" {
		return unicodise(f)
	}
	if runtime.GOOS == "windows" && os.Getenv("USERPROFILE") != "" {
		app := os.Getenv("APPDATA")
		if app == "" {
			app = "Application Data"
		}
		return osJoin(osJoin(os.Getenv("USERPROFILE"), app), "s3cmd.ini")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/"
	}
	return filepath.Join(unicodise(home), ".s3cfg")
}

var reNotHeaderChar = regexp.MustCompile(`[a-zA-Z0-9\-.!#$%&*+^_|]`)

func run(argv []string) (int, error) {
	o, args, err := parseArgs(argv)
	if err != nil {
		if oe, ok := errors.AsType[*optError](err); ok {
			writeErr(usageLine() + "\n" + progName() + ": error: " + oe.msg + "\n")
			return 2, nil
		}
		return 0, err
	}
	verbosity, hasVerbosity := o["verbosity"].(int)
	logLevel = cfg.Verbosity
	if hasVerbosity {
		logLevel = verbosity
	}
	if o.flag("show_version") {
		output("s3cmd version %s", Version)
		return exOK, nil
	}
	debugf("s3cmd version %s", Version)
	if o.flag("quiet") {
		stdout = io.Discard
	}

	configFile := defaultConfigFile()
	if c := o.str("config"); c != nil {
		configFile = unicodise(*c)
	}
	if configFile == "" {
		errorf("Can't find a config file. Please use --config option.")
		return exConfig, nil
	}
	if err := cfg.load(configFile, o.str("access_key"), o.str("secret_key"), o.str("access_token")); err != nil {
		var re *roleError
		switch {
		case isErr[*valueError](err):
			return 0, paramErr("%s", err)
		case !errors.As(err, &re):
			return 0, err
		case !o.flag("run_configure"):
			reason := "None"
			if en, ok := errors.AsType[syscall.Errno](re.err); ok {
				reason = strerror(en)
			}
			errorf("%s: %s", configFile, reason)
			errorf("Configuration file not available.")
			errorf("Consider using --configure parameter to create one.")
			return exConfig, nil
		}
	}
	if err := applyOptions(o, verbosity, hasVerbosity); err != nil {
		return 0, err
	}

	if cfg.Encrypt && cfg.GpgPassphrase == "" {
		errorf("Encryption requested but no passphrase set in config file.")
		errorf("Please re-run 's3cmd --configure' and supply it.")
		return exConfig, nil
	}
	if o.flag("dump_config") {
		return exOK, cfg.dump(stdout)
	}
	if o.flag("run_configure") {
		return runConfigure(configFile, args)
	}
	if o.flag("stop_on_error") {
		cfg.StopOnError = true
	}
	if len(args) < 1 {
		writeOut(formatHelp())
		return exUsage, nil
	}
	for i := range args {
		args[i] = unicodise(args[i])
	}
	name := args[0]
	args = args[1:]
	for _, c := range commandTable {
		if c.name != name {
			continue
		}
		debugf("Command: %s", name)
		if len(args) < c.argc {
			errorf("Not enough parameters for command '%s'", name)
			return exUsage, nil
		}
		return c.fn(args)
	}
	errorf("Invalid command: %s", name)
	return exUsage, nil
}

// applyOptions lets the command line override the config file.
func applyOptions(o options, verbosity int, hasVerbosity bool) error {
	if hasVerbosity {
		cfg.Verbosity = verbosity
	}
	logLevel = cfg.Verbosity
	if runtime.GOOS == "windows" {
		if cfg.PreserveAttrs {
			errorf("Option --preserve is not yet supported on MS Windows platform. Assuming --no-preserve.")
			cfg.PreserveAttrs = false
		}
		if cfg.ProgressMeter {
			errorf("Option --progress is not yet supported on MS Windows platform. Assuming --no-progress.")
			cfg.ProgressMeter = false
		}
	}

	for _, h := range o.list("add_header") {
		h = unicodise(h)
		key, val, ok := strings.Cut(h, ":")
		if !ok {
			return paramErr("Invalid header format: %s", h)
		}
		if bad := reNotHeaderChar.ReplaceAllString(key, ""); bad != "" {
			return paramErr("Invalid character(s) in header name '%s': \"%s\"", key,
				strings.NewReplacer(" ", "<space>", "\t", "<tab>").Replace(bad))
		}
		key, val = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(val)
		debugf("Updating Config.Config extra_headers[%s] -> %s", key, val)
		cfg.extraHeaders[key] = val
	}
	cfg.removeHeaders = o.list("remove_headers")
	cfg.aclGrants, _ = o["acl_grants"].([]aclArg)
	cfg.aclRevokes, _ = o["acl_revokes"].([]aclArg)

	if check, ok := o["check_md5"].(bool); ok {
		cfg.checkMD5 = check
		if !check {
			var keep []string
			for _, a := range cfg.preserveAttrsList {
				if a != "md5" {
					keep = append(keep, a)
				}
			}
			cfg.preserveAttrsList = keep
		}
	}

	update := func(name string) error {
		val, ok := o[name]
		if !ok {
			return nil
		}
		s := ""
		switch v := val.(type) {
		case string:
			s = unicodise(v)
		case bool:
			s = pyBool(v)
			if name == optLogTarget { // --no-access-logging
				cfg.LogTargetPrefix, cfg.noAccessLogging = "", true
				return nil
			}
		case int:
			s = fmt.Sprint(v)
		}
		shown := s
		if in(name, secretFields...) {
			shown = maskSecret(s)
		}
		debugf("Updating Config.Config %s -> %s", name, shown)
		return cfg.updateOption(name, s)
	}
	for _, name := range optionList() {
		if err := update(name); err != nil {
			return err
		}
	}
	cfg.Enable = nil
	for _, name := range []string{argEnable, optACLPublic} {
		if err := update(name); err != nil {
			return err
		}
	}

	if n := cfg.MultipartChunkSizeMB; n < minChunkSizeMB {
		return paramErr(
			"Chunk size %d MB is too small, must be >= %d MB. Please adjust --multipart-chunk-size-mb",
			n,
			minChunkSizeMB,
		)
	} else if n > maxChunkSizeMB {
		return paramErr(
			"Chunk size %d MB is too large, must be <= %d MB. Please adjust --multipart-chunk-size-mb",
			n,
			maxChunkSizeMB,
		)
	}
	if o.strOr("upload_id") != "" {
		cfg.PutContinue = true
	}

	cf = cfOptions{cnamesAdd: o.list("cf_cnames_add"), cnamesRemove: o.list("cf_cnames_remove"),
		comment: o.str("cf_comment"), defaultRootObject: o.str("cf_default_root_object"), logging: o.str(optLogTarget)}
	if e, ok := o[argEnable].(bool); ok {
		cf.enable = &e
	}
	if _, off := o[optLogTarget].(bool); off {
		cf.noLogging = true
	}
	cfg.additionalDestinations = o.list("additional_destinations")
	cfg.filesFrom = o.list("files_from")

	for _, r := range []struct {
		name   string
		isGlob bool
		dst    *[]*pattern
	}{
		{"exclude", true, &cfg.exclude},
		{"rexclude", false, &cfg.exclude},
		{"include", true, &cfg.include},
		{"rinclude", false, &cfg.include},
	} {
		p, err := compilePatterns(o.list(r.name), o.list(r.name+"_from"), r.isGlob, r.name)
		if err != nil {
			return err
		}
		*r.dst = append(*r.dst, p...)
	}
	return nil
}

// reportError prints a message for an error that ends the program and
// returns the matching exit code.
func reportError(err error) int {
	var (
		exit *exitError
		dns  *net.DNSError
	)
	switch {
	case errors.As(err, &exit):
		return exit.code
	case isErr[*parameterError](err), isErr[*invalidFileError](err):
		errorf("Parameter problem: %s", err)
		return exUsage
	case isErr[*downloadError](err), isErr[*uploadError](err), isErr[*requestError](err):
		errorf("S3 Temporary Error: %s.  Please try again later.", err)
		return exTempFail
	case asS3Error(err) != nil:
		errorf("S3 error: %s", err)
		return asS3Error(err).exitCode()
	case isErr[*responseError](err):
		reportUnexpected("S3ResponseError", err)
		return exSoftware
	case errors.Is(err, errInterrupted):
		writeErr("See ya!\n")
		return exBreak
	case isSSLError(err):
		errorf("SSL certificate verification failure: %s", err)
		return exAccessDenied
	case hasErrno(err, syscall.ECONNREFUSED, syscall.EHOSTUNREACH):
		errorf("Could not connect to server: %s", pyErr(err))
		return exConnectionRefused
	case errors.As(err, &dns):
		errorf("%s", pyErr(err))
		errorf("Connection Error: Error resolving a server hostname.\n" +
			"Please check the servers address specified in 'host_base', 'host_bucket', 'cloudfront_host', 'website_endpoint'")
		return exIOErr
	case hasErrno(err, syscall.EPIPE):
		return exIOErr
	case isDisappeared(err) || isErr[net.Error](err):
		reportUnexpected("OSError", err)
		return exIOErr
	case isErr[*valueError](err):
		reportUnexpected("ValueError", err)
	default:
		reportUnexpected("Exception", err)
	}
	return exGeneral
}

func reportUnexpected(class string, err error) {
	const line = "!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!\n"
	alert := func(which string) string {
		return "\n" + line +
			"    An unexpected error has occurred.\n" +
			"  If the error persists with the latest version,\n" +
			"  please report the " + which + " (removing any private\n" +
			"  info as necessary) to:\n" +
			"    " + projectURL + "/issues\n" + line
	}
	lang, ok := os.LookupEnv("LANG")
	if !ok {
		lang = nameNotSet
	}
	writeErr(encodeOutput(alert("following lines") +
		"Invoked as: " + maskedCommandLine() + "\n" +
		"Problem: " + class + ": " + pyErr(err) + "\n" +
		"S3cmd:   " + Version + " (Go port)\n" +
		"go:   " + runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n" +
		"environment LANG=" + lang + "\n" +
		alert("above lines")))
}

// maskedCommandLine is the command line without credentials, as the output is
// meant to be shared.
func maskedCommandLine() string {
	secret := func(name string) bool { return in(name, "--access_key", "--secret_key", "--access_token") }
	out := make([]string, 0, len(os.Args))
	hide := false
	for _, a := range os.Args {
		name, _, hasValue := strings.Cut(a, "=")
		switch {
		case hide:
			a, hide = "***", false
		case secret(name) && hasValue:
			a = name + "=***"
		case secret(name):
			hide = true
		}
		out = append(out, unicodise(a))
	}
	return strings.Join(out, " ")
}
