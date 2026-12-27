package s3cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A port of the parts of Python's optparse that s3cmd relies on, including
// abbreviated long options, option clusters and the help layout.

type optAction int

const (
	actStore optAction = iota
	actTrue
	actFalse
	actAppend
	actConst
)

type optDef struct {
	names    []string
	dest     string
	action   optAction
	typ      string // "", "int", "mimetype" or "s3acl"
	constVal any
	choices  []string
	metavar  string
	help     string
}

type aclArg struct{ name, permission string }

// options maps a destination to its value: string, bool, int, []string or
// []aclArg. Unset options are absent.
type options map[string]any

func (o options) str(name string) *string {
	if s, ok := o[name].(string); ok {
		return &s
	}
	return nil
}

func (o options) strOr(name string) string {
	s, _ := o[name].(string)
	return s
}

func (o options) flag(name string) bool { b, _ := o[name].(bool); return b }
func (o options) list(name string) []string {
	l, _ := o[name].([]string)
	return l
}

func progName() string { return filepath.Base(os.Args[0]) }

func usageLine() string {
	return "Usage: " + progName() + " [options] COMMAND [parameters]\n"
}

type optError struct{ msg string }

func (e *optError) Error() string { return e.msg }

var (
	reMimeType = regexp.MustCompile(`(?i)^[a-z0-9]+/[a-z0-9+.-]+(;.*)?$`)
	reS3Acl    = regexp.MustCompile(`^([\p{L}\p{N}_]+):(.+)$`)
)

func (d *optDef) convert(name, value string) (any, error) {
	if d.choices != nil && !in(value, d.choices...) {
		q := make([]string, len(d.choices))
		for i, c := range d.choices {
			q[i] = pyRepr(c)
		}
		return nil, &optError{
			fmt.Sprintf("option %s: invalid choice: %s (choose from %s)", name, pyRepr(value), strings.Join(q, ", ")),
		}
	}
	switch d.typ {
	case "int":
		n, err := strconv.ParseInt(strings.TrimSpace(value), 0, 64)
		if err != nil {
			return nil, &optError{fmt.Sprintf("option %s: invalid integer value: %s", name, pyRepr(value))}
		}
		return int(n), nil
	case optTypMimeType:
		if !reMimeType.MatchString(value) {
			return nil, &optError{fmt.Sprintf("option %s: invalid MIME-Type format: %s", name, pyRepr(value))}
		}
	case optTypS3ACL:
		m := reS3Acl.FindStringSubmatch(value)
		if m == nil {
			return nil, &optError{fmt.Sprintf("option %s: invalid S3 ACL format: %s", name, pyRepr(value))}
		}
		perms := []string{"read", "write", "read_acp", "write_acp", "full_control", "all"}
		if !in(m[1], perms...) {
			return nil, &optError{
				fmt.Sprintf("option %s: invalid S3 ACL permission: %s (valid values: %s)", name, m[1], strings.Join(perms, ", ")),
			}
		}
		return aclArg{m[2], strings.ToUpper(m[1])}, nil
	}
	return value, nil
}

func (d *optDef) takesValue() bool { return d.action == actStore || d.action == actAppend }

func (d *optDef) apply(o options, name, value string) error {
	switch d.action {
	case actTrue:
		o[d.dest] = true
	case actFalse:
		o[d.dest] = false
	case actConst:
		o[d.dest] = d.constVal
	default:
		v, err := d.convert(name, value)
		if err != nil {
			return err
		}
		if d.action == actStore {
			o[d.dest] = v
		} else if a, ok := v.(aclArg); ok {
			l, _ := o[d.dest].([]aclArg)
			o[d.dest] = append(l, a)
		} else {
			o[d.dest] = append(o.list(d.dest), v.(string))
		}
	}
	return nil
}

var helpOption = &optDef{
	names:  []string{"-h", "--help"},
	dest:   "help",
	action: actTrue,
	help:   "show this help message and exit",
}

func parseArgs(argv []string) (options, []string, error) {
	byName := map[string]*optDef{"-h": helpOption, "--help": helpOption}
	for i := range optionTable {
		for _, n := range optionTable[i].names {
			byName[n] = &optionTable[i]
		}
	}
	// These have explicit defaults upstream, which therefore override the
	// config file even when not given on the command line.
	o := options{optFollowLinks: false, optCacheFile: "", "quiet": false}
	var args []string
	matchLong := func(name string) (string, *optDef, error) {
		if d := byName[name]; d != nil {
			return name, d, nil
		}
		var cand []string
		for n := range byName {
			if strings.HasPrefix(n, "--") && strings.HasPrefix(n, name) {
				cand = append(cand, n)
			}
		}
		slices.Sort(cand)
		switch len(cand) {
		case 0:
			return "", nil, &optError{"no such option: " + name}
		case 1:
			return cand[0], byName[cand[0]], nil
		}
		return "", nil, &optError{fmt.Sprintf("ambiguous option: %s (%s?)", name, strings.Join(cand, ", "))}
	}
	missing := func(name string) error { return &optError{name + " option requires 1 argument"} }

	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--":
			return o, append(args, argv[i+1:]...), nil
		case strings.HasPrefix(a, "--"):
			name, value, hasValue := strings.Cut(a, "=")
			name, d, err := matchLong(name)
			if err != nil {
				return o, nil, err
			}
			if d.takesValue() && !hasValue {
				if i+1 >= len(argv) {
					return o, nil, missing(name)
				}
				i++
				value = argv[i] //nolint:gosec // i+1 was checked above
			} else if !d.takesValue() && hasValue {
				return o, nil, &optError{name + " option does not take a value"}
			}
			if d == helpOption {
				writeOut(formatHelp())
				return o, nil, &exitError{exOK}
			}
			if err := d.apply(o, name, value); err != nil {
				return o, nil, err
			}
		case len(a) > 1 && a[0] == '-':
			for rest := a[1:]; rest != ""; {
				_, n := utf8.DecodeRuneInString(rest)
				name := "-" + rest[:n]
				rest = rest[n:]
				d := byName[name]
				if d == nil {
					return o, nil, &optError{"no such option: " + name}
				}
				if d == helpOption {
					writeOut(formatHelp())
					return o, nil, &exitError{exOK}
				}
				value := ""
				if d.takesValue() {
					value, rest = rest, ""
					if value == "" {
						if i+1 >= len(argv) {
							return o, nil, missing(name)
						}
						i++
						value = argv[i]
					}
				}
				if err := d.apply(o, name, value); err != nil {
					return o, nil, err
				}
			}
		default:
			args = append(args, a)
		}
	}
	return o, args, nil
}

// wrapText is Python's textwrap.wrap() with default settings.
func wrapText(text string, width int) []string {
	var chunks []string
	for w := range strings.SplitSeq(strings.NewReplacer("\t", "        ", "\n", " ").Replace(text), " ") {
		if len(chunks) > 0 {
			chunks = append(chunks, " ")
		}
		if w != "" {
			chunks = append(chunks, splitHyphens(w)...)
		}
	}
	// merge runs of blanks
	var toks []string
	for _, c := range chunks {
		if c == " " && len(toks) > 0 && strings.TrimSpace(toks[len(toks)-1]) == "" {
			toks[len(toks)-1] += " "
		} else {
			toks = append(toks, c)
		}
	}
	var lines []string
	for len(toks) > 0 {
		if len(lines) > 0 && strings.TrimSpace(toks[0]) == "" {
			toks = toks[1:]
			continue
		}
		var cur []string
		n := 0
		for len(toks) > 0 && n+utf8.RuneCountInString(toks[0]) <= width {
			n += utf8.RuneCountInString(toks[0])
			cur = append(cur, toks[0])
			toks = toks[1:]
		}
		if len(toks) > 0 && utf8.RuneCountInString(toks[0]) > width {
			r := []rune(toks[0])
			space := max(width-n, 1)
			// Python >= 3.10 prefers breaking after a hyphen
			end := space
			for h := space - 1; h > 0; h-- {
				if r[h] == '-' && strings.Trim(string(r[:h]), "-") != "" {
					end = h + 1
					break
				}
			}
			cur = append(cur, string(r[:end]))
			toks[0] = string(r[end:])
		}
		if len(cur) > 0 && strings.TrimSpace(cur[len(cur)-1]) == "" {
			cur = cur[:len(cur)-1]
		}
		if len(cur) > 0 {
			lines = append(lines, strings.Join(cur, ""))
		}
	}
	return lines
}

func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}
func isWordPunct(c byte) bool {
	return isLetter(c) || c >= '0' && c <= '9' || strings.IndexByte(`!"'&.,?`, c) >= 0
}

// splitHyphens breaks a word at the places textwrap considers breakable:
// after hyphens inside of words, and around em-dashes.
func splitHyphens(w string) []string {
	var out []string
	start := 0
	for i := 0; i < len(w); i++ {
		if w[i] != '-' {
			continue
		}
		j := i
		for j < len(w) && w[j] == '-' {
			j++
		}
		if j-i >= 2 {
			if i > start && isWordPunct(w[i-1]) && j < len(w) && (isLetter(w[j]) || w[j] >= '0' && w[j] <= '9') {
				out = append(out, w[start:i], w[i:j])
				start = j
			}
			i = j - 1
			continue
		}
		lettersBefore := i-start >= 2 && isLetter(w[i-1]) && isLetter(w[i-2]) ||
			i-start >= 3 && isLetter(w[i-1]) && w[i-2] == '-' && isLetter(w[i-3])
		lettersAfter := i+2 < len(w) && isLetter(w[i+1]) &&
			(isLetter(w[i+2]) || w[i+2] == '-' && i+3 < len(w) && isLetter(w[i+3]))
		if lettersBefore && lettersAfter {
			out = append(out, w[start:i+1])
			start = i + 1
		}
	}
	if start < len(w) {
		out = append(out, w[start:])
	}
	return out
}

func formatHelp() string {
	width := 80
	if n, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil {
		width = n
	}
	width -= 2
	vars := strings.NewReplacer("{HOST_BASE}", cfg.HostBase, "{HOST_BUCKET}", cfg.HostBucket,
		"{ENCODING}", localeEncoding(), "{VERSION}", Version)

	defs := make([]*optDef, 0, 1+len(optionTable))
	defs = append(defs, helpOption)
	for i := range optionTable {
		defs = append(defs, &optionTable[i])
	}
	strs := make([]string, len(defs))
	maxLen := 0
	for i, d := range defs {
		var short, long []string
		meta := d.metavar
		if meta == "" {
			meta = strings.ToUpper(d.dest)
		}
		for _, n := range d.names {
			if strings.HasPrefix(n, "--") {
				if d.takesValue() {
					n += "=" + meta
				}
				long = append(long, n)
			} else {
				if d.takesValue() {
					n += " " + meta
				}
				short = append(short, n)
			}
		}
		strs[i] = strings.Join(append(short, long...), ", ")
		maxLen = max(maxLen, len(strs[i])+2)
	}
	const indent = 2
	maxHelpPos := min(24, max(width-20, indent*2))
	helpPos := min(maxLen+2, maxHelpPos)
	helpWidth := max(width-helpPos, 11)
	optWidth := helpPos - indent - 2

	var b strings.Builder
	b.WriteString(usageLine() + "\n")
	desc := `S3cmd is a tool for managing objects in Amazon S3 storage. It allows for making and removing ` +
		`"buckets" and uploading, downloading and removing "objects" from these buckets.`
	b.WriteString(strings.Join(wrapText(desc, max(width, 11)), "\n") + "\n\nOptions:\n")
	for i, d := range defs {
		first := 0
		if len(strs[i]) > optWidth {
			b.WriteString("  " + strs[i] + "\n")
			first = helpPos
		} else {
			fmt.Fprintf(&b, "  %-*s  ", optWidth, strs[i])
		}
		for j, l := range wrapText(vars.Replace(d.help), helpWidth) {
			if j > 0 {
				first = helpPos
			}
			b.WriteString(strings.Repeat(" ", first) + l + "\n")
		}
	}
	b.WriteString("\nCommands:\n")
	for _, c := range commandTable {
		fmt.Fprintf(&b, "  %s\n      %s %s %s\n", c.label, progName(), c.name, c.param)
	}
	b.WriteString("\nFor more information, updates and news, visit the s3cmd website:\n" + upstreamURL + "\n\n")
	return b.String()
}
