package s3cmd

import (
	"bufio"
	"regexp"
	"strings"

	"github.com/dlclark/regexp2"
)

// pattern is a compiled --(r)exclude or --(r)include rule.
type pattern struct {
	text  string // as shown in debug messages
	match func(string) bool
	isDir bool // the rule ends in "/" and so can prune whole directories
}

// dirPatternEnds identify rules meant for directories by the end of their
// regular expression, in the notations of the different Python versions.
var dirPatternEnds = []string{"/)$", `/)\Z`, `\/$`, `\/\Z(?ms)`}

func hasDirEnd(re string) bool {
	for _, e := range dirPatternEnds {
		if strings.HasSuffix(re, e) {
			return true
		}
	}
	return false
}

// globToRegexp is fnmatch.translate() without the anchors.
func globToRegexp(glob string) string {
	const never = `[^\x00-\x{10FFFF}]`
	r := []rune(glob)
	var b strings.Builder
	for i := 0; i < len(r); i++ {
		switch r[i] {
		case '*':
			for i+1 < len(r) && r[i+1] == '*' {
				i++
			}
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			j := i + 1
			if j < len(r) && r[j] == '!' {
				j++
			}
			if j < len(r) && r[j] == ']' {
				j++
			}
			for j < len(r) && r[j] != ']' {
				j++
			}
			if j >= len(r) {
				b.WriteString(`\[`)
				continue
			}
			set := r[i+1 : j]
			i = j
			negate := set[0] == '!'
			if negate {
				set = set[1:]
			}
			var c strings.Builder
			quote := func(x rune) string {
				if strings.ContainsRune(`\]-^[&~|`, x) {
					return `\` + string(x)
				}
				return string(x)
			}
			for k := 0; k < len(set); k++ {
				if k+2 < len(set) && set[k+1] == '-' {
					if set[k] <= set[k+2] {
						c.WriteString(quote(set[k]) + "-" + quote(set[k+2]))
					}
					k += 2 // reversed ranges match nothing
				} else {
					c.WriteString(quote(set[k]))
				}
			}
			switch {
			case c.Len() == 0 && negate:
				b.WriteString(".")
			case c.Len() == 0:
				b.WriteString(never)
			case negate:
				b.WriteString("[^" + c.String() + "]")
			default:
				b.WriteString("[" + c.String() + "]")
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(r[i])))
		}
	}
	return b.String()
}

// compileGlob makes a --exclude/--include rule. It has to match up to the end
// of a name, but may start anywhere: "foo" matches "barfoo", too.
func compileGlob(glob string) (*pattern, error) {
	re := globToRegexp(glob)
	c, err := regexp.Compile("(?s:" + re + `)\z`)
	if err != nil {
		return nil, err
	}
	return &pattern{text: "(?s:" + re + `)\Z`, match: c.MatchString, isDir: strings.HasSuffix(re, "/")}, nil
}

// fnmatch matches the whole name against a shell pattern.
func fnmatch(name, glob string) bool {
	c, err := regexp.Compile(`\A(?s:` + globToRegexp(glob) + `)\z`)
	return err == nil && c.MatchString(name)
}

// pythonRegexp translates the notation of Python's re module to that of
// regexp2, for the few things that are different.
func pythonRegexp(re string) string {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(re); i++ {
		rest := re[i:]
		switch {
		case re[i] == '\\' && i+1 < len(re):
			i++
			if re[i] == 'Z' && !inClass {
				b.WriteString(`\z`)
			} else {
				b.WriteString(re[i-1 : i+1])
			}
		case inClass:
			switch re[i] {
			case ']':
				inClass = false
			case '[':
				b.WriteByte('\\')
			}
			b.WriteByte(re[i])
		case re[i] == '[':
			inClass = true
			b.WriteByte('[')
			if strings.HasPrefix(re[i+1:], "^") {
				b.WriteByte('^')
				i++
			}
			if strings.HasPrefix(re[i+1:], "]") {
				b.WriteString(`\]`)
				i++
			}
		case strings.HasPrefix(rest, "(?P<"):
			b.WriteString("(?<")
			i += 3
		case strings.HasPrefix(rest, "(?P="):
			name, _, ok := strings.Cut(rest[4:], ")")
			if !ok {
				b.WriteString(rest)
				return b.String()
			}
			b.WriteString(`\k<` + name + ">")
			i += 4 + len(name)
		case strings.HasPrefix(rest, "{,"):
			b.WriteString("{0")
		default:
			b.WriteByte(re[i])
		}
	}
	return b.String()
}

func compileRegexp(re string) (*pattern, error) {
	c, err := regexp2.Compile(pythonRegexp(re), regexp2.None)
	if err != nil {
		return nil, valueErr("invalid regular expression %s: %s", pyRepr(re), err)
	}
	match := func(s string) bool { ok, err := c.MatchString(s); return ok && err == nil }
	return &pattern{text: re, match: match, isDir: hasDirEnd(re)}, nil
}

func pyList(l []string) string {
	q := make([]string, len(l))
	for i, s := range l {
		q[i] = pyRepr(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func patternsFromFile(name string) ([]string, error) {
	fail := func(err error) error {
		errorf("%s", pyErr(err))
		return &exitError{exIOErr}
	}
	f, err := openLocal(name)
	if err != nil {
		return nil, fail(err)
	}
	defer closeQuietly(f)
	var list []string
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		p := strings.TrimSpace(unicodise(sc.Text()))
		if p == "" || p[0] == '#' {
			continue
		}
		debugf("%s: adding rule: %s", name, p)
		list = append(list, p)
	}
	if err := sc.Err(); err != nil {
		return nil, fail(err)
	}
	return list, nil
}

// compilePatterns processes one of --exclude, --include, --rexclude and
// --rinclude together with its -from counterpart.
func compilePatterns(rules, from []string, isGlob bool, option string) ([]*pattern, error) {
	for _, name := range from {
		debugf("processing --%s-from %s", option, name)
		l, err := patternsFromFile(name)
		if err != nil {
			return nil, err
		}
		rules = append(rules, l...)
	}
	var res []*pattern
	for _, r := range rules {
		debugf("processing %s rule: %s", option, pyList(rules))
		compile := compileRegexp
		if isGlob {
			compile = compileGlob
		}
		p, err := compile(r)
		if err != nil {
			return nil, err
		}
		res = append(res, p)
	}
	return res, nil
}

// isExcluded applies the rules to a name. Include rules only matter for what
// an exclude rule matched before.
func isExcluded(name string, dirRulesOnly bool) bool {
	debugf("CHECK: '%s'", name)
	first := func(rules []*pattern, label string) bool {
		for _, p := range rules {
			if (p.isDir || !dirRulesOnly) && p.match(name) {
				debugf("%s: '%s'", label, p.text)
				return true
			}
		}
		return false
	}
	if first(cfg.exclude, "EXCL-MATCH") && !first(cfg.include, "INCL-MATCH") {
		debugf("EXCLUDE: '%s'", name)
		return true
	}
	debugf("PASS: '%s'", name)
	return false
}

// filterExcluded moves excluded files from list to the returned dict.
func filterExcluded(list *fileDict) *fileDict {
	debugf("Applying --exclude/--include")
	excluded := newFileDict()
	for _, k := range list.keys() {
		if isExcluded(k, false) {
			excluded.items[k] = list.items[k]
			delete(list.items, k)
		}
	}
	return excluded
}
