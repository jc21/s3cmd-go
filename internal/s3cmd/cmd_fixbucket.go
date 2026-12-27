package s3cmd

import (
	"html"
	"regexp"
	"strconv"
	"unicode/utf8"
)

var (
	reXMLEntity = regexp.MustCompile(`&#?[\p{L}\p{N}_]+;`)
	reHexEntity = regexp.MustCompile(`&#x[\da-fA-F]+;`)
	reKeyTag    = regexp.MustCompile(`<Key>(.*?)</Key>`)
)

// unescapeXML resolves character references, including those for control
// characters that a regular XML parser rejects.
func unescapeXML(s string) string {
	return reXMLEntity.ReplaceAllStringFunc(s, func(m string) string {
		if m[1] != '#' {
			return html.UnescapeString(m)
		}
		num, base := m[2:len(m)-1], 10
		if num[0] == 'x' {
			num, base = num[1:], 16
		}
		n, err := strconv.ParseInt(num, base, 32)
		if err != nil || !utf8.ValidRune(rune(n)) {
			return m
		}
		return string(rune(n))
	})
}

func cmdFixbucket(args []string) (int, error) {
	cfg.UrlencodingMode = modeFixbucket
	s := newS3()
	count := 0
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return 0, err
		}
		if u.kind != kindS3 {
			return 0, paramErr("Expecting S3Uri instead of: %s", a)
		}
		resp, err := s.bucketListNoparse(u.bucket, u.object, true, map[string]string{}, -1)
		if err != nil {
			return 0, err
		}
		for _, m := range reKeyTag.FindAllStringSubmatch(validUTF8(string(resp.data)), -1) {
			key := m[1]
			debugf("Key: %s", pyRepr(key))
			if !reHexEntity.MatchString(key) {
				continue
			}
			infof("Fixing: %s", key)
			debugf("Step 1: Transforming %s", key)
			old := unescapeXML(key)
			debugf("Step 2:       ... to %s", old)
			fixed := replaceNonprintables(old)
			debugf("Step 3:  ... then to %s", fixed)
			if cfg.DryRun {
				output("[--dry-run] File %s would be renamed to %s", pyRepr(old), fixed)
				continue
			}
			src := &s3URI{kind: kindS3, bucket: u.bucket, object: old}
			dst := &s3URI{kind: kindS3, bucket: u.bucket, object: fixed}
			resp, err := s.objectMove(src, dst, nil, -1, "")
			if err != nil && asS3Error(err) == nil {
				return 0, err
			}
			if err != nil || resp.status != 200 {
				errorf("Something went wrong for: %s", pyRepr(key))
				errorf("Please report the problem to %s/issues", projectURL)
				continue
			}
			output("File '%s' renamed to '%s'", pyRepr(old), fixed)
			count++
		}
	}
	if count > 0 {
		warningf("Fixed %d files' names. Their ACL were reset to Private.", count)
		warningf("Use 's3cmd setacl --acl-public s3://...' to make")
		warningf("them publicly readable if required.")
	}
	return exOK, nil
}
