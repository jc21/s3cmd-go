package s3cmd

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Commands working on objects: put, get, del, restore, cp, mv, modify.

func dryRunExcluded(excluded ...*fileDict) {
	names := map[string]bool{}
	for _, d := range excluded {
		for k := range d.items {
			names[k] = true
		}
	}
	keys := make([]string, 0, len(names))
	for k := range names {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		output("exclude: %s", k)
	}
}

func dryRunExit() (int, error) {
	warningf("Exiting now because of --dry-run")
	return exOK, nil
}

func seqLabel(seq, total int) string { return fmt.Sprintf("[%d of %d]", seq, total) }

// transferStats is the "(... bytes in ... seconds, ... B/s)" part of messages.
func transferStats(r *response) string {
	speed, unit := formatSize(r.speed)
	return fmt.Sprintf("(%d bytes in %0.1f seconds, %0.2f %sB/s)", r.size, r.elapsed, speed, unit)
}

// attrHeader stores file attributes for a later restore by "sync".
func attrHeader(it *fileItem, name, md5 string) headers {
	attrs := map[string]string{}
	wants := func(a string) bool { return in(a, cfg.preserveAttrsList...) }
	if cfg.PreserveAttrs {
		if it.hasOwner {
			if user, ok := userName(it.uid); ok {
				attrs["uname"] = s3Quote(user, false)
			} else {
				if it.uid != 0 {
					warningf("%s: Owner username not known. Storing UID=%d instead.", name, it.uid)
				}
				attrs["uid"] = strconv.Itoa(it.uid)
			}
			if group, ok := groupName(it.gid); ok {
				attrs["gname"] = s3Quote(group, false)
			} else {
				if it.gid != 0 {
					warningf("%s: Owner groupname not known. Storing GID=%d instead.", name, it.gid)
				}
				attrs["gid"] = strconv.Itoa(it.gid)
			}
		}
		if st := it.stat; st != nil {
			attrs["uid"], attrs["gid"] = strconv.Itoa(st.uid), strconv.Itoa(st.gid)
			attrs["mode"] = strconv.FormatUint(uint64(st.mode), 10)
			attrs["atime"] = strconv.FormatInt(st.atime, 10)
			attrs["mtime"] = strconv.FormatInt(st.mtime, 10)
			attrs["ctime"] = strconv.FormatInt(st.ctime, 10)
		}
	}
	if md5 != "" && wants("md5") {
		attrs["md5"] = md5
	}
	if len(attrs) == 0 {
		return nil
	}
	var parts []string
	for k, v := range attrs {
		parts = append(parts, k+":"+v)
	}
	slices.Sort(parts)
	h := headers{"x-amz-meta-s3cmd-attrs": strings.Join(parts, "/")}
	debugf("attr_header: %s", h)
	return h
}

// checkStdinUpload refuses combinations that don't work with stdin.
func checkStdinUpload(list *localList, base string) error {
	switch {
	case !list.files.has("-"):
		return nil
	case !list.single:
		return paramErr("Cannot specify multiple local files if uploading from '-' (ie stdin)")
	case strings.HasSuffix(base, "/"):
		return paramErr("Destination S3 URI must not end with '/' when uploading from stdin.")
	case cfg.Encrypt:
		return paramErr("Encryption is not supported when uploading from stdin.")
	}
	return nil
}

// putObject uploads one file for the "put" command, encrypted if requested.
func putObject(s *s3Client, it *fileItem, u *s3URI, extra headers, label string) (*response, error) {
	if !cfg.Encrypt {
		return s.objectPut(it.fullName, u, extra, label)
	}
	code, tmp, err := gpgEncrypt(it.fullName)
	defer func() {
		debugf("Removing temporary encrypted file: %s", tmp)
		removeQuietly(tmp)
	}()
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fileErr("Encryption failed with exit code %d of GPG", code)
	}
	extra["x-amz-meta-s3tools-gpgenc"] = "gpg"
	return s.objectPut(tmp, u, extra, label)
}

func cmdObjectPut(args []string) (int, error) {
	s := newS3()
	dst, err := parseURI(args[len(args)-1])
	if err != nil {
		return 0, err
	}
	args = args[:len(args)-1]
	if dst.kind != kindS3 {
		return 0, paramErr("Destination must be S3Uri. Got: %s", dst)
	}
	base := dst.uri()
	if len(args) == 0 {
		return 0, paramErr("Nothing to upload. Expecting a local file or directory.")
	}
	list, err := fetchLocalList(args, localListOpts{isSrc: true, recursive: cfg.Recursive, withDirs: cfg.KeepDirs})
	if err != nil {
		return 0, err
	}
	files, count := list.files, list.files.len()
	infof("Summary: %d local files to upload", count)
	if count == 0 {
		return 0, paramErr("Nothing to upload.")
	}
	if err := checkStdinUpload(list, base); err != nil {
		return 0, err
	}
	if err := setRemoteURIs(files, base, list.single); err != nil {
		return 0, err
	}
	nice := func(name string) string {
		if name == "-" {
			return "<stdin>"
		}
		return name
	}
	if cfg.DryRun {
		dryRunExcluded(list.excluded)
		for _, k := range files.keys() {
			output("upload: '%s' -> '%s'", nice(files.items[k].fullName), files.items[k].remoteURI)
		}
		return dryRunExit()
	}

	ret := exOK
	for i, k := range files.keys() {
		label := seqLabel(i+1, count)
		it := files.items[k]
		u, err := parseURI(it.remoteURI)
		if err != nil {
			return 0, err
		}
		md5 := ""
		if k != "-" {
			md5, _ = files.getMD5(k) // failures show up when uploading
		}
		extra := cfg.extraHeaders.clone()
		extra.update(attrHeader(it, k, md5))
		resp, err := putObject(s, it, u, extra, label)
		if err != nil {
			var stop int
			switch {
			case isErr[*uploadError](err):
				errorf("Upload of '%s' failed too many times (Last reason: %s)", it.fullName, err)
				stop = exDataErr
			case isErr[*invalidFileError](err):
				errorf("Upload of '%s' is not possible (Reason: %s)", it.fullName, err)
				stop = exOSFile
			default:
				return 0, err
			}
			if cfg.StopOnError {
				errorf("Exiting now because of --stop-on-error")
				return stop, nil
			}
			ret = exPartial
			continue
		}
		if resp != nil && !cfg.ProgressMeter {
			output("upload: '%s' -> '%s' %s %s", nice(it.fullName), u, transferStats(resp), label)
		}
		if isPublic() {
			output("Public URL of the object is: %s", u.publicURL())
		}
	}
	return ret, nil
}

func cmdObjectGet(args []string) (int, error) {
	s := newS3()
	last, err := parseURI(args[len(args)-1])
	if err != nil {
		return 0, err
	}
	base := "."
	if last.kind == kindFile {
		base = args[len(args)-1]
		args = args[:len(args)-1]
	}
	if len(args) == 0 {
		return 0, paramErr("Nothing to download. Expecting S3 URI.")
	}
	list, err := fetchRemoteList(args, cfg.Recursive, true)
	if err != nil {
		if e := asS3Error(err); e != nil && e.code == codeNoSuchKey {
			return 0, paramErr("Source object '%s' does not exist.", e.resource)
		}
		return 0, err
	}
	files, count := list.files, list.files.len()
	infof("Summary: %d remote files to download", count)
	switch {
	case count == 0:
	case base == "-":
		for _, it := range files.items {
			it.localFilename = "-"
		}
	case !isDir(base):
		if count > 1 {
			return 0, paramErr("Destination must be a directory or stdout when downloading multiple sources.")
		}
		_, it := files.first()
		it.localFilename = base
	default:
		if !strings.HasSuffix(base, osSep) {
			base += osSep
		}
		for k, it := range files.items {
			it.localFilename = strings.ReplaceAll(base+k, "/", osSep)
		}
	}
	if cfg.DryRun {
		dryRunExcluded(list.excluded)
		for _, k := range files.keys() {
			output("download: '%s' -> '%s'", files.items[k].objectURI, files.items[k].localFilename)
		}
		return dryRunExit()
	}

	ret := exOK
	for i, k := range files.keys() {
		ok, err := getObject(s, files.items[k], seqLabel(i+1, count))
		if err != nil {
			return 0, err
		}
		if !ok {
			ret = exPartial
		}
	}
	return ret, nil
}

// openDownload opens the destination of a download. A nil file without an
// error means that the existing file shall be kept.
func openDownload(dst string, it *fileItem) (f *os.File, existed bool, start int64, err error) {
	name := deunicodise(dst)
	existed = exists(dst)
	open := func() (*os.File, error) {
		//nolint:gosec // the user chooses the destination, and the umask the permissions
		return os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
	}
	if f, err = open(); errors.Is(err, syscall.ENOENT) {
		dir := osDirname(dst)
		infof("Creating directory: %s", dir)
		if err = makeDirs(dir); err == nil {
			f, err = open()
		}
	}
	if err != nil || !existed {
		return f, existed, 0, err
	}
	keep := false
	switch {
	case cfg.GetContinue:
		fi, err := f.Stat()
		if err != nil {
			closeQuietly(f)
			return nil, existed, 0, err
		}
		start = fi.Size()
		if start == it.size {
			keep = true
		} else if start > it.size {
			infof("Download forced for '%s' as source is smaller than local file", dst)
			start = 0
		}
	case cfg.Force:
	case cfg.SkipExisting:
		keep = true
	default:
		closeQuietly(f)
		return nil, existed, 0, paramErr(
			"File '%s' already exists. Use either of --force / --continue / --skip-existing or give it a new name.",
			dst,
		)
	}
	if keep {
		closeQuietly(f)
		infof("Skipping over existing file: '%s'", dst)
		return nil, existed, 0, nil
	}
	if start == 0 {
		if err = f.Truncate(0); err != nil {
			closeQuietly(f)
			return nil, existed, 0, err
		}
	}
	return f, existed, start, nil
}

// stopOrSkip is what to do about a file that failed: go on with the next one,
// unless --stop-on-error was given.
func stopOrSkip(err error) (bool, error) {
	if cfg.StopOnError {
		errorf("Exiting now because of --stop-on-error")
		return false, err
	}
	return false, nil
}

// decryptDownload decrypts a file in place. Like getObject it returns false
// if this failed, and an error if that's a reason to stop.
func decryptDownload(u *s3URI, dst string, resp *response) (bool, error) {
	if dst == "-" {
		errorf("'%s' is encrypted and can't be decrypted on the way to stdout.", u)
		return stopOrSkip(errors.New("decryption not possible"))
	}
	code, _, err := gpgDecrypt(dst, true)
	if err != nil {
		return false, err
	}
	if code != 0 {
		errorf("Decryption of '%s' failed with exit code %d of GPG. The file is left encrypted.", dst, code)
		return stopOrSkip(errors.New("decryption failed"))
	}
	if fi, err := fsStat(dst); err == nil {
		resp.size = fi.Size()
	}
	return true, nil
}

// getObject downloads one object for the "get" command. It returns false if
// this failed, and an error if that's a reason to stop.
func getObject(s *s3Client, it *fileItem, label string) (bool, error) {
	u, err := parseURI(it.objectURI)
	if err != nil {
		return false, err
	}
	dst := unicodiseSafe(it.localFilename)
	mtime := it.timestamp
	existed := true

	var resp *response
	if it.isDir && dst != "-" {
		if exists(dst) {
			if !cfg.Force {
				return true, nil
			}
		} else {
			infof("Creating directory: %s", dst)
			if err := makeDirs(dst); err != nil {
				errorf("Creation of directory '%s' failed (Reason: %s)", dst, ioReason(err))
				return stopOrSkip(err)
			}
		}
	} else {
		out := &outputStream{name: "<stdout>", w: os.Stdout}
		var start int64
		var f *os.File
		if dst != "-" {
			f, existed, start, err = openDownload(dst, it)
			if isErr[*parameterError](err) {
				return false, err
			}
			if err != nil {
				errorf("Creation of file '%s' failed (Reason: %s)", dst, ioReason(err))
				return stopOrSkip(err)
			}
			if f == nil {
				return true, nil
			}
			out = &outputStream{name: dst, w: f}
		}
		resp, err = s.objectGet(u, out, dst, start, label)
		if f != nil {
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			isDownload := isErr[*downloadError](err)
			if !isDownload && asS3Error(err) == nil {
				return false, err
			}
			errorf("Download of '%s' failed (Reason: %s)", dst, err)
			if !existed {
				debugf("object_get failed for '%s', deleting...", dst)
				removeQuietly(dst)
			}
			if isDownload {
				return stopOrSkip(err)
			}
			return false, err
		}

		if _, encrypted := resp.headers["x-amz-meta-s3tools-gpgenc"]; encrypted {
			if ok, err := decryptDownload(u, dst, resp); !ok {
				return false, err
			}
		}
		if lm, ok := resp.headers["last-modified"]; ok {
			if mtime, err = lastModifiedLocal(lm); err != nil {
				return false, err
			}
		}
	}

	if mtime != 0 && dst != "-" {
		t := time.Unix(mtime, 0)
		if err := os.Chtimes(deunicodise(dst), t, t); err != nil {
			return false, err
		}
		debugf("set mtime to %d", mtime)
	}
	if !cfg.ProgressMeter && dst != "-" && !it.isDir {
		output("download: '%s' -> '%s' %s", u, dst, transferStats(resp))
	}
	if cfg.DeleteAfterFetch {
		if err := s.objectDelete(u); err != nil {
			return false, err
		}
		output("File '%s' removed after fetch", u)
	}
	return true, nil
}

func cmdObjectDel(args []string) (int, error) {
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return 0, err
		}
		if u.kind != kindS3 {
			return 0, paramErr("Expecting S3 URI instead of '%s'", a)
		}
		if !u.hasObject() {
			if !cfg.Recursive {
				return 0, paramErr("File name required, not only the bucket name. Alternatively use --recursive")
			}
			if !cfg.Force {
				return 0, paramErr("Please use --force to delete ALL contents of %s", a)
			}
		}
		if cfg.Recursive {
			// Upstream always stops after the first URI here
			if len(cfg.exclude) > 0 || len(cfg.include) > 0 || cfg.MaxDelete > 0 {
				return exOK, batchDel(a)
			}
			return exOK, batchDelStreaming(u)
		}
		if ok, err := deleteMatching(a); err != nil || !ok {
			return exOK, err
		}
	}
	return exOK, nil
}

// batchDelStreaming deletes page by page, without knowing the total number
// beforehand and thus without support for --exclude and --max-delete.
func batchDelStreaming(u *s3URI) error {
	s := newS3()
	var size, count int64
	err := s.bucketListStreaming(u.bucket, u.object, true, -1, func(page *bucketListing) error {
		if len(page.objects) == 0 {
			return nil
		}
		uris := make([]string, len(page.objects))
		lines := make([]string, len(page.objects))
		for i, o := range page.objects {
			uris[i] = composeURI(u.bucket, o["Key"])
			lines[i] = "delete: '" + uris[i] + "'"
			n, err := pyInt(o["Size"])
			if err != nil {
				return err
			}
			size += n
			count++
		}
		if !cfg.DryRun {
			if err := s.batchDelete(uris); err != nil {
				return err
			}
		}
		output("%s", strings.Join(lines, "\n"))
		return nil
	})
	switch {
	case err != nil:
		return err
	case count == 0:
		warningf("Remote list is empty.")
	case cfg.Stats:
		st := newStats()
		st.filesDeleted, st.sizeDeleted = count, size
		output("%s", st)
	default:
		infof("Deleted %d objects (%s) from %s", count, sizeStr(size, cfg.HumanReadableSizes), u)
	}
	return nil
}

// batchDel deletes everything matching the URI.
func batchDel(uri string) error {
	list, err := fetchRemoteList([]string{uri}, cfg.Recursive, false)
	if err != nil {
		return err
	}
	if list.files.len() == 0 {
		warningf("Remote list is empty.")
		return nil
	}
	return batchDelList(list.files)
}

func batchDelList(list *fileDict) error {
	keys := list.keys()
	if len(keys) == 0 {
		return nil
	}
	if cfg.MaxDelete > 0 && len(keys) > cfg.MaxDelete {
		warningf("delete: maximum requested number of deletes would be exceeded, none performed.")
		return nil
	}
	s := newS3()
	for len(keys) > 0 {
		n := min(len(keys), 1000)
		debugf("Batch delete %d, remaining %d", n, len(keys)-n)
		uris := make([]string, n)
		lines := make([]string, n)
		for i, k := range keys[:n] {
			uris[i] = list.items[k].objectURI
			lines[i] = "delete: '" + uris[i] + "'"
		}
		if !cfg.DryRun {
			if err := s.batchDelete(uris); err != nil {
				return err
			}
		}
		output("%s", strings.Join(lines, "\n"))
		keys = keys[n:]
	}
	if cfg.DryRun {
		warningf("Exiting now because of --dry-run")
	}
	return nil
}

// deleteMatching deletes objects one by one, for "del" without --recursive.
func deleteMatching(uri string) (bool, error) {
	list, err := fetchRemoteList([]string{uri}, false, false)
	if err != nil {
		return false, err
	}
	n := list.files.len()
	infof("Summary: %d remote files to delete", n)
	if cfg.MaxDelete > 0 && n > cfg.MaxDelete {
		warningf("delete: maximum requested number of deletes would be exceeded, none performed.")
		return false, nil
	}
	if cfg.DryRun {
		dryRunExcluded(list.excluded)
		for _, k := range list.files.keys() {
			output("delete: %s", list.files.items[k].objectURI)
		}
		_, err := dryRunExit()
		return true, err
	}
	s := newS3()
	for _, k := range list.files.keys() {
		it := list.files.items[k]
		u, err := parseURI(it.objectURI)
		if err != nil {
			return false, err
		}
		if err := s.objectDelete(u); err != nil {
			return false, err
		}
		output("delete: '%s'", it.objectURI)
	}
	return true, nil
}

func cmdObjectRestore(args []string) (int, error) {
	if cfg.RestoreDays < 1 {
		return 0, paramErr("You must restore a file for 1 or more days")
	}
	switch strings.ToLower(cfg.RestorePriority) {
	case "standard":
		cfg.RestorePriority = "Standard"
	case "expedited":
		cfg.RestorePriority = "Expedited"
	case "bulk":
		cfg.RestorePriority = "Bulk"
	default:
		return 0, paramErr("Valid restoration priorities: bulk, standard, expedited")
	}
	list, err := fetchRemoteList(args, cfg.Recursive, false)
	if err != nil {
		return 0, err
	}
	infof(
		"Summary: Restoring %d remote files for %d days at %s priority",
		list.files.len(),
		cfg.RestoreDays,
		cfg.RestorePriority,
	)
	if cfg.DryRun {
		dryRunExcluded(list.excluded)
		for _, k := range list.files.keys() {
			output("restore: '%s'", list.files.items[k].objectURI)
		}
		return dryRunExit()
	}
	s := newS3()
	ret := exOK
	for _, k := range list.files.keys() {
		uri := list.files.items[k].objectURI
		if strings.HasSuffix(uri, "/") {
			debugf("Skipping directory since only files may be restored")
			continue
		}
		u, err := parseURI(uri)
		if err != nil {
			return 0, err
		}
		err = s.objectRestore(u)
		e := asS3Error(err)
		switch {
		case err == nil:
			output("restore: '%s'", uri)
		case e != nil && in(e.code, "RestoreAlreadyInProgress", "InvalidObjectState"):
			warningf("%s: %s", e.message, uri)
		case e == nil || cfg.StopOnError:
			return 0, err
		default:
			errorf("restore failed for: '%s' (%s)", uri, err)
			ret = exPartial
		}
	}
	return ret, nil
}

type copyFunc func(src, dst *s3URI, extra headers, size int64, label string) (*response, error)

func copyOrMove(
	args []string,
	action string,
	fn copyFunc,
	message func(src, dst *s3URI, label string) string,
) (int, error) {
	base := ""
	if action != "modify" {
		if len(args) < 2 {
			return 0, paramErr("Expecting two or more S3 URIs for %s", action)
		}
		u, err := parseURI(args[len(args)-1])
		if err != nil {
			return 0, err
		}
		if u.kind != kindS3 {
			return 0, paramErr("Destination must be S3 URI. To download a file use 'get' or 'sync'.")
		}
		base = u.uri()
		args = args[:len(args)-1]
	}
	list, err := fetchRemoteList(args, cfg.Recursive, false)
	if err != nil {
		return 0, err
	}
	files, count := list.files, list.files.len()
	infof("Summary: %d remote files to %s", count, action)
	isPrefix := strings.HasSuffix(base, "/")
	if base != "" && !isPrefix && (count > 1 || cfg.Recursive) {
		return 0, paramErr(
			"Destination must be a directory and end with '/' when acting on a folder content or on multiple sources.",
		)
	}
	for k, it := range files.items {
		switch {
		case base == "":
			it.destName = it.objectURI
		case isPrefix:
			it.destName = base + k
		default:
			it.destName = base
		}
	}
	if cfg.DryRun {
		dryRunExcluded(list.excluded)
		for _, k := range files.keys() {
			output("%s: '%s' -> '%s'", action, files.items[k].objectURI, files.items[k].destName)
		}
		return dryRunExit()
	}

	var score exitScoreboard
	for i, k := range files.keys() {
		it := files.items[k]
		src, err := parseURI(it.objectURI)
		if err != nil {
			return 0, err
		}
		dst, err := parseURI(it.destName)
		if err != nil {
			return 0, err
		}
		label := seqLabel(i+1, count)
		_, err = fn(src, dst, cfg.extraHeaders.clone(), it.knownSize(), label)
		if err == nil {
			output("%s", message(src, dst, label))
			if isPublic() {
				infof("Public URL is: %s", dst.publicURL())
			}
			score.success++
			continue
		}
		e := asS3Error(err)
		switch {
		case e != nil && e.code == codeNoSuchKey:
			score.notfound++
			warningf("Key not found %s", it.objectURI)
		case e != nil || isErr[*uploadError](err):
			score.failed++
			errorf("Copy failed for: '%s' (%s)", it.objectURI, err)
		default:
			return 0, err
		}
		if cfg.StopOnError {
			break
		}
	}
	return score.rc(), nil
}

// knownSize is the size, or -1 if it is unknown.
func (it *fileItem) knownSize() int64 {
	if it.hasSize {
		return it.size
	}
	return -1
}

func cmdCp(args []string) (int, error) {
	s := newS3()
	cp := func(src, dst *s3URI, extra headers, size int64, label string) (*response, error) {
		return s.objectCopy(src, dst, extra, size, label, false)
	}
	return copyOrMove(args, "copy", cp, func(src, dst *s3URI, label string) string {
		return fmt.Sprintf("remote copy: '%s' -> '%s'  %s", src, dst, label)
	})
}

func cmdModify(args []string) (int, error) {
	return copyOrMove(args, "modify", newS3().objectModify, func(src, _ *s3URI, label string) string {
		return fmt.Sprintf("modify: '%s'  %s", src, label)
	})
}

func cmdMv(args []string) (int, error) {
	return copyOrMove(args, "move", newS3().objectMove, func(src, dst *s3URI, label string) string {
		return fmt.Sprintf("move: '%s' -> '%s'  %s", src, dst, label)
	})
}
