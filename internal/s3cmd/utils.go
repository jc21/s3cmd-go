package s3cmd

import (
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const osSep = string(os.PathSeparator)

// The helpers below follow Python's os.path semantics, which unlike
// path/filepath never clean up their arguments.

func joinWith(sep, a, b string) string {
	switch {
	case strings.HasPrefix(b, sep):
		return b
	case a == "" || strings.HasSuffix(a, sep):
		return a + b
	}
	return a + sep + b
}

func dirnameWith(sep, p string) string {
	head := p[:strings.LastIndex(p, sep)+1]
	if t := strings.TrimRight(head, sep); t != "" {
		return t
	}
	return head
}

func osJoin(a, b string) string  { return joinWith(osSep, a, b) }
func osDirname(p string) string  { return dirnameWith(osSep, p) }
func osBasename(p string) string { return p[strings.LastIndex(p, osSep)+1:] }
func s3Join(a, b string) string  { return joinWith("/", a, b) }
func s3Basename(p string) string { return p[strings.LastIndex(p, "/")+1:] }
func fsStat(p string) (os.FileInfo, error) {
	return os.Stat(deunicodise(p)) //nolint:gosec // the user chooses the files
}

func isDir(p string) bool  { fi, err := fsStat(p); return err == nil && fi.IsDir() }
func isFile(p string) bool { fi, err := fsStat(p); return err == nil && fi.Mode().IsRegular() }
func exists(p string) bool { _, err := fsStat(p); return err == nil }
func isLink(p string) bool {
	fi, err := os.Lstat(deunicodise(p)) //nolint:gosec // the user chooses the files
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// openLocal opens a local file for reading.
func openLocal(name string) (*os.File, error) {
	return os.Open(deunicodise(name)) //nolint:gosec // the user chooses the files
}

// readLocal reads a whole local file.
func readLocal(name string) ([]byte, error) {
	return os.ReadFile(deunicodise(name)) //nolint:gosec // the user chooses the files
}

// closeQuietly is for files that were only read, and for cleaning up after
// another error, where a failure to close has no consequences.
func closeQuietly(c io.Closer) { _ = c.Close() }

// removeQuietly deletes a file that may not exist.
func removeQuietly(name string) { _ = os.Remove(deunicodise(name)) }

// randInt is for names and references that only have to be unique.
func randInt(n int) int { return rand.IntN(n) } //nolint:gosec // not security relevant

// formatSize scales size like upstream: only above 2048 of the current unit.
func formatSize(size float64) (float64, string) {
	coeff := ""
	for _, c := range []string{"K", "M", "G", "T"} {
		if size <= 2048 {
			break
		}
		size /= 1024
		coeff = c
	}
	return size, coeff
}

func formatSizeInt(size int64, human bool) (int64, string) {
	if !human {
		return size, ""
	}
	f, c := formatSize(float64(size))
	return int64(f), c
}

func sizeStr(size int64, human bool) string {
	n, c := formatSizeInt(size, human)
	return fmt.Sprintf("%d%s", n, c)
}

// transferSpeed is -1 when there is nothing to calculate.
func transferSpeed(size int64, elapsed float64) float64 {
	if elapsed == 0 || size == 0 {
		return -1
	}
	return float64(size) / elapsed
}

const rndChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func rndStr(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = rndChars[randInt(len(rndChars))]
	}
	return string(b)
}

func mkTmpFile(prefix string) (string, error) {
	if prefix == "" {
		tmp := os.Getenv("TMP")
		if tmp == "" {
			tmp = os.TempDir()
		}
		prefix = tmp + "/tmpfile-"
	}
	for tries := 5; ; tries-- {
		name := prefix + rndStr(20)
		//nolint:gosec // O_EXCL makes sure that nothing gets overwritten
		f, err := os.OpenFile(deunicodise(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			return name, f.Close()
		}
		if !os.IsExist(err) || tries <= 1 {
			return "", err
		}
	}
}

// makeDirs is os.makedirs(): it fails if the directory exists already.
func makeDirs(dir string) error {
	if exists(dir) {
		return &os.PathError{Op: "mkdir", Path: dir, Err: syscall.EEXIST}
	}
	return os.MkdirAll(deunicodise(dir), 0o777) //nolint:gosec // the umask decides
}

func mkdirWithParents(dir string) bool {
	members := strings.Split(dir, osSep)
	n := len(members)
	for n > 0 && !isDir(strings.Join(members[:n], osSep)) {
		n--
	}
	for n < len(members) {
		n++
		cur := strings.Join(members[:n], osSep)
		if cur == "" {
			continue
		}
		debugf("mkdir(%s)", cur)
		//nolint:gosec // the umask decides
		if err := os.Mkdir(deunicodise(cur), 0o777); err != nil {
			debugf("Can not make directory '%s' (Reason: %s)", cur, ioReason(err))
			return false
		}
	}
	return true
}

// replaceNonprintables replaces control characters with ^@, ^A, ... ^Z.
func replaceNonprintables(s string) string {
	var b strings.Builder
	modified := 0
	for _, r := range s {
		switch {
		case r <= 31:
			b.WriteByte('^')
			b.WriteRune('@' + r)
			modified++
		case r == 127:
			b.WriteString("^?")
			modified++
		default:
			b.WriteRune(r)
		}
	}
	if modified > 0 && cfg.UrlencodingMode != modeFixbucket {
		warningf("%d non-printable characters replaced in: %s", modified, b.String())
	}
	return b.String()
}

// timeToEpoch understands epoch times, relative times ("+60") and ctime
// strings.
func timeToEpoch(t string) (int64, error) {
	if strings.HasPrefix(t, "+") {
		if n, err := pyInt(t[1:]); err == nil {
			return time.Now().Unix() + n, nil
		}
	} else if n, err := pyInt(t); err == nil {
		return n, nil
	}
	if d, err := time.ParseInLocation(time.ANSIC, strings.Join(strings.Fields(t), " "), time.Local); err == nil {
		return d.Unix(), nil
	}
	return 0, paramErr(
		"Unable to convert %s to an epoch time. Pass an epoch time. Try `date -d 'now + 1 year' +%%s` (shell) or "+
			"time.mktime (Python).",
		pyRepr(t),
	)
}

func pyInt(s string) (int64, error) { return strconv.ParseInt(strings.TrimSpace(s), 10, 64) }

var (
	reNotDNSChar   = regexp.MustCompile(`[^a-z0-9.-]`)
	reNotLooseChar = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	reAlnumFirst   = regexp.MustCompile(`^[0-9a-z]`)
	reAlnumLast    = regexp.MustCompile(`[0-9a-z]$`)
)

func checkBucketName(bucket string, dnsStrict bool) error {
	if dnsStrict {
		if m := reNotDNSChar.FindString(bucket); m != "" {
			return paramErr(
				"Bucket name '%s' contains disallowed character '%s'. The only supported ones are: lowercase us-ascii "+
					"letters (a-z), digits (0-9), dot (.) and hyphen (-).",
				bucket,
				m,
			)
		}
	} else if m := reNotLooseChar.FindString(bucket); m != "" {
		return paramErr(
			"Bucket name '%s' contains disallowed character '%s'. The only supported ones are: us-ascii letters (a-z, "+
				"A-Z), digits (0-9), dot (.), hyphen (-) and underscore (_).",
			bucket,
			m,
		)
	}
	n := utf8.RuneCountInString(bucket)
	if n < 3 {
		return paramErr("Bucket name '%s' is too short (min 3 characters)", bucket)
	}
	if n > 255 {
		return paramErr("Bucket name '%s' is too long (max 255 characters)", bucket)
	}
	if dnsStrict {
		switch {
		case n > 63:
			return paramErr("Bucket name '%s' is too long (max 63 characters)", bucket)
		case strings.Contains(bucket, "-."):
			return paramErr("Bucket name '%s' must not contain sequence '-.' for DNS compatibility", bucket)
		case strings.Contains(bucket, ".."):
			return paramErr("Bucket name '%s' must not contain sequence '..' for DNS compatibility", bucket)
		case !reAlnumFirst.MatchString(bucket):
			return paramErr("Bucket name '%s' must start with a letter or a digit", bucket)
		case !reAlnumLast.MatchString(bucket):
			return paramErr("Bucket name '%s' must end with a letter or a digit", bucket)
		}
	}
	return nil
}

// bucketDNSSupport tells whether bucket can be addressed DNS style: both the
// host_bucket template and the bucket name have to allow it.
func bucketDNSSupport(hostBucket, bucket string) bool {
	return strings.Contains(hostBucket, "%(bucket)s") && checkBucketName(bucket, true) == nil
}

// expandTemplate substitutes Python style %(name)s placeholders.
func expandTemplate(tpl string, vars map[string]string) string {
	for k, v := range vars {
		tpl = strings.ReplaceAll(tpl, "%("+k+")s", v)
	}
	return tpl
}

func hostnameFromBucket(bucket string) string {
	return expandTemplate(strings.ToLower(cfg.HostBucket), map[string]string{
		tplLocation: strings.ToLower(cfg.BucketLocation), tplBucket: bucket})
}

func bucketFromHostname(hostname string) (string, bool) {
	if !strings.Contains(cfg.HostBucket, "%(bucket)s") {
		return hostname, false
	}
	tpl := expandTemplate(
		strings.ToLower(cfg.HostBucket),
		map[string]string{tplLocation: strings.ToLower(cfg.BucketLocation)},
	)
	pre, post, _ := strings.Cut(tpl, "%(bucket)s")
	re, err := regexp.Compile("^" + regexp.QuoteMeta(pre) + "(.*)" + regexp.QuoteMeta(post))
	if err != nil {
		return hostname, false
	}
	m := re.FindStringSubmatch(hostname)
	if m == nil {
		return hostname, false
	}
	return m[1], true
}

func userName(uid int) (string, bool) {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", false
	}
	return unicodise(u.Username), true
}

func groupName(gid int) (string, bool) {
	g, err := user.LookupGroupId(strconv.Itoa(gid))
	if err != nil {
		return "", false
	}
	return unicodise(g.Name), true
}

// Dates

var dateLayouts = []string{
	time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04Z07:00", "2006-01-02",
	time.RFC1123, time.RFC1123Z, time.RFC850, time.ANSIC,
	"Mon, 2 Jan 2006 15:04:05 MST", "Mon, 2 Jan 2006 15:04:05 -0700",
}

func parseDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, valueErr("Unknown string format: %s", s)
}

func dateToUnix(s string) (int64, error) {
	t, err := parseDate(s)
	return t.Unix(), err
}

func formatDateTime(s string) (string, error) {
	t, err := parseDate(s)
	if err != nil {
		return "", err
	}
	return t.Format("2006-01-02 15:04"), nil
}

// lastModifiedLocal converts a Last-Modified header for use as a file mtime.
// Upstream interprets the GMT wall clock time as local time; kept for parity.
func lastModifiedLocal(s string) (int64, error) {
	t, err := time.Parse("Mon, 02 Jan 2006 15:04:05 GMT", s)
	if err != nil {
		return 0, valueErr("time data %s does not match format '%%a, %%d %%b %%Y %%H:%%M:%%S GMT'", pyRepr(s))
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.Local).Unix(), nil
}
