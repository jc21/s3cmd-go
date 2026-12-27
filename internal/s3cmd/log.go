package s3cmd

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"
)

// Log levels use the numeric values of Python's logging module, because they
// are user visible through the "verbosity" config option.
const (
	levelDebug   = 10
	levelInfo    = 20
	levelWarning = 30
	levelError   = 40
)

var levelNames = map[int]string{0: nameNotSet, 10: "DEBUG", 20: "INFO", 30: "WARNING", 40: "ERROR", 50: "CRITICAL"}
var levelValues = map[string]int{
	nameNotSet: 0, "DEBUG": 10, "INFO": 20, "WARN": 30, "WARNING": 30, "ERROR": 40, "CRITICAL": 50, "FATAL": 50,
}

var (
	logLevel           = levelWarning
	stdout   io.Writer = os.Stdout
	stderr   io.Writer = os.Stderr
	outMu    sync.Mutex
)

func logf(level int, format string, args ...any) {
	if level < logLevel {
		return
	}
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	if level == levelDebug && cfg != nil && cfg.AccessToken != "" {
		msg = strings.ReplaceAll(msg, cfg.AccessToken, "...")
	}
	outMu.Lock()
	defer outMu.Unlock()
	writeErr(encodeOutput(levelNames[level] + ": " + msg + "\n"))
}

func debugf(format string, args ...any)   { logf(levelDebug, format, args...) }
func infof(format string, args ...any)    { logf(levelInfo, format, args...) }
func warningf(format string, args ...any) { logf(levelWarning, format, args...) }
func errorf(format string, args ...any)   { logf(levelError, format, args...) }

// writeErr writes to stderr. If that fails there is no way to tell anybody.
func writeErr(s string) { _, _ = io.WriteString(stderr, s) }

// writeOut writes to stdout. A reader that went away is not worth a report:
// like upstream, exit quietly with EX_IOERR.
func writeOut(s string) {
	outMu.Lock()
	_, err := io.WriteString(stdout, encodeOutput(s))
	outMu.Unlock()
	if err != nil {
		if !errors.Is(err, syscall.EPIPE) {
			writeErr("ERROR: " + pyErr(err) + "\n")
		}
		os.Exit(exIOErr)
	}
}

func output(format string, args ...any) {
	if len(args) > 0 {
		format = fmt.Sprintf(format, args...)
	}
	writeOut(format + "\n")
}

// pyBool renders a bool the way Python prints it.
func pyBool(b bool) string {
	if b {
		return pyTrue
	}
	return "False"
}

// pyRepr renders a string like Python's repr().
func pyRepr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f || (r > 0x7f && r < 0x100 && !unicode.IsPrint(r)):
			fmt.Fprintf(&b, `\x%02x`, r)
		case r >= 0x100 && r < 0x10000 && !unicode.IsPrint(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		case r >= 0x10000 && !unicode.IsPrint(r):
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// strerror returns the libc style message for an errno ("Permission denied").
func strerror(e syscall.Errno) string {
	s := e.Error()
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ioReason is the counterpart of Python's OSError.strerror.
func ioReason(err error) string {
	if en, ok := errors.AsType[syscall.Errno](err); ok {
		return strerror(en)
	}
	return err.Error()
}

// pyErr formats OS level errors like Python: "[Errno 2] No such file ...: 'x'".
func pyErr(err error) string {
	if en, ok := errors.AsType[syscall.Errno](err); ok {
		s := fmt.Sprintf("[Errno %d] %s", int(en), strerror(en))
		if pe, ok := errors.AsType[*os.PathError](err); ok {
			s += ": " + pyRepr(pe.Path)
		}
		return s
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	var de *net.DNSError
	if errors.As(err, &de) && de.IsNotFound {
		return "[Errno -2] Name or service not known"
	}
	if errors.Is(err, io.EOF) {
		return "Remote end closed connection without response"
	}
	return err.Error()
}

func hasErrno(err error, codes ...syscall.Errno) bool {
	var en syscall.Errno
	if !errors.As(err, &en) {
		return false
	}
	return slices.Contains(codes, en)
}
