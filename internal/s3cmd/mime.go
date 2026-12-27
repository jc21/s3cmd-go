package s3cmd

import (
	"bufio"
	"os"
	"strings"
	"sync"

	"github.com/gabriel-vasile/mimetype"
)

var mimeKnownFiles = []string{"/etc/mime.types", "/etc/httpd/mime.types", "/etc/httpd/conf/mime.types",
	"/etc/apache/mime.types", "/etc/apache2/mime.types", "/usr/local/etc/httpd/conf/mime.types",
	"/usr/local/lib/netscape/mime.types", "/usr/local/etc/mime.types"}

//nolint:goconst // a table of extensions
var mimeSuffixMap = map[string]string{".svgz": ".svg.gz", ".tgz": ".tar.gz", ".taz": ".tar.gz", ".tz": ".tar.gz",
	".tbz2": ".tar.bz2", ".txz": ".tar.xz"}

var mimeEncodings = map[string]string{".gz": "gzip", ".Z": "compress", ".bz2": "bzip2", ".xz": "xz", ".br": "br"}

var loadMimeFiles = sync.OnceFunc(func() {
	for _, name := range mimeKnownFiles {
		f, err := os.Open(name) //nolint:gosec // from the fixed list above
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line, _, _ := strings.Cut(sc.Text(), "#")
			w := strings.Fields(line)
			for i := 1; i < len(w); i++ {
				mimeTypesMap["."+w[i]] = w[0]
			}
		}
		closeQuietly(f)
	}
})

func splitExt(p string) (string, string) {
	base := strings.LastIndex(p, "/") + 1
	dot := strings.LastIndexByte(p, '.')
	if dot <= base || strings.Trim(p[base:dot], ".") == "" {
		return p, ""
	}
	return p[:dot], p[dot:]
}

// mimeByExtension is Python's mimetypes.guess_type().
func mimeByExtension(name string) (typ, enc string) {
	loadMimeFiles()
	base, ext := splitExt(name)
	for {
		alias, ok := mimeSuffixMap[strings.ToLower(ext)]
		if !ok {
			break
		}
		base, ext = splitExt(base + alias)
	}
	if e, ok := mimeEncodings[ext]; ok {
		enc = e
		_, ext = splitExt(base)
	}
	return mimeTypesMap[strings.ToLower(ext)], enc
}

// mimeByContent inspects the file contents, like libmagic does for upstream.
func mimeByContent(name string) string {
	fi, err := fsStat(name)
	if err != nil {
		return ""
	}
	if fi.Size() == 0 {
		return "inode/x-empty"
	}
	m, err := mimetype.DetectFile(deunicodise(name))
	if err != nil {
		return ""
	}
	typ, _, _ := strings.Cut(m.String(), ";")
	return typ
}
