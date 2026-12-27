package s3cmd

import (
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
)

// Internally every string is UTF-8. File names, terminal output and
// command line arguments use the configured encoding, which only needs a
// conversion when it is something else than UTF-8.
var (
	charsetName string
	charset     encoding.Encoding // nil means UTF-8
)

func isUTF8Name(name string) bool {
	return in(strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(name)), "utf8", "")
}

func lookupCharset(name string) (encoding.Encoding, error) {
	if isUTF8Name(name) {
		return nil, nil
	}
	switch strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(name)) {
	case "iso88591", "latin1", "l1": // htmlindex would answer windows-1252
		return charmap.ISO8859_1, nil
	}
	if e, err := ianaindex.IANA.Encoding(name); err == nil && e != nil {
		return e, nil
	}
	e, err := htmlindex.Get(name)
	if err != nil {
		return nil, valueErr("unknown encoding: %s", name)
	}
	return e, nil
}

func setCharset(name string) error {
	if name == charsetName {
		return nil
	}
	e, err := lookupCharset(name)
	if err != nil {
		return err
	}
	charsetName, charset = name, e
	return nil
}

// localeEncoding is locale.getpreferredencoding().
func localeEncoding() string {
	for _, v := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		l := os.Getenv(v)
		if l == "" {
			continue
		}
		if _, after, ok := strings.Cut(l, "."); ok {
			cs, _, _ := strings.Cut(after, "@")
			if isUTF8Name(cs) {
				return "UTF-8"
			}
			return cs
		}
		break
	}
	return "UTF-8"
}

func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return string([]rune(s))
}

func decodeWith(e encoding.Encoding, s string) string {
	if e == nil {
		return validUTF8(s)
	}
	r, err := e.NewDecoder().String(s)
	if err != nil {
		return validUTF8(s)
	}
	return r
}

func encodeWith(e encoding.Encoding, s string) string {
	if e == nil {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		enc, err := e.NewEncoder().String(string(r))
		if err != nil {
			enc = "?"
		}
		b.WriteString(enc)
	}
	return b.String()
}

// unicodise converts from the local encoding, deunicodise back to it.
func unicodise(s string) string   { return decodeWith(charset, s) }
func deunicodise(s string) string { return encodeWith(charset, s) }

func encodeOutput(s string) string { return encodeWith(charset, s) }

// unicodiseSafe makes sure s survives a round trip in the current encoding.
func unicodiseSafe(s string) string {
	return strings.ReplaceAll(unicodise(deunicodise(s)), "\ufffd", "?")
}
