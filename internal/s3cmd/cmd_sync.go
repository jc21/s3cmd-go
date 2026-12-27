package s3cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// destinationEnv tells child processes started for --add-destination which
// one of the destinations is theirs.
const destinationEnv = "S3CMD_GO_SYNC_DESTINATION"

func cmdSync(args []string) (int, error) {
	if cfg.DelayUpdates {
		warningf("`delay-updates` is obsolete.")
	}
	if slices.Contains(args, "-") {
		return 0, paramErr("Stdin or stdout ('-') can't be used for a source or a destination with the sync command.")
	}
	src, err := parseURI(args[0])
	if err != nil {
		return 0, err
	}
	dst, err := parseURI(args[len(args)-1])
	if err != nil {
		return 0, err
	}
	switch {
	case src.kind == kindFile && dst.kind == kindS3:
		return syncLocalToRemote(args)
	case src.kind == kindS3 && dst.kind == kindFile:
		return syncRemoteToLocal(args)
	case src.kind == kindS3 && dst.kind == kindS3:
		return syncRemoteToRemote(args)
	}
	return 0, paramErr("Invalid source/destination: '%s'", strings.Join(args, "' '"))
}

func addUnique(list []string, s string) []string {
	if in(s, list...) {
		return list
	}
	return append(list, s)
}

// prepareDeletes makes sure that --delete-removed doesn't do any harm. It is
// called with the number of source files and of files about to be deleted.
func prepareDeletes(plan *syncPlan, sources, deletes int) {
	if plan.copies.len() > 0 {
		// One of the files to be deleted may be needed as source of a copy
		cfg.DeleteAfter = true
	}
	if cfg.DeleteRemoved && sources == 0 && deletes > 0 && !cfg.Force {
		warningf("delete: cowardly refusing to delete because no source files were found.  Use --force to override.")
		cfg.DeleteRemoved = false
	}
}

func finishSync(stats *statsInfo, msg string, show bool) {
	switch {
	case cfg.Stats:
		output("%s%s", msg, stats)
	case show:
		output("%s", msg)
	default:
		infof("%s", msg)
	}
}

func elapsedSince(t time.Time) float64 { return max(1, time.Since(t).Seconds()) }

func worst(ret, status int) int {
	if ret == exOK {
		return status
	}
	return ret
}

// copyWithinRemote does the copies found by compareLists. The files that
// can't be copied are returned.
func copyWithinRemote(
	s *s3Client,
	copies *fileDict,
	base string,
	uploaded *[]string,
	withAttrs bool,
) (saved int64, failed *fileDict, err error) {
	failed = newFileDict()
	for i, name := range copies.keys() {
		it := copies.items[name]
		debugf("Remote Copying from %s to %s", it.copySrc, name)
		src, err := parseURI(base + it.copySrc)
		if err != nil {
			return 0, nil, err
		}
		dst, err := parseURI(base + name)
		if err != nil {
			return 0, nil, err
		}
		label := seqLabel(i+1, copies.len())
		extra := cfg.extraHeaders.clone()
		if withAttrs {
			// The source is a local file with its own attributes
			extra.update(attrHeader(it, name, it.md5))
			if extra[hdrContentType], err = contentType(it.fullName, false); err != nil {
				return 0, nil, err
			}
		}
		if _, err := s.objectCopy(src, dst, extra, it.size, label, false); err != nil {
			if errors.Is(err, errInterrupted) {
				return 0, nil, err
			}
			debugf("copy failed: %s", err)
			warningf("Unable to remote copy files '%s' -> '%s'", src, dst)
			failed.items[name] = it
			continue
		}
		output("remote copy: '%s' -> '%s'  %s", it.copySrc, name, label)
		saved += it.size
		if uploaded != nil {
			*uploaded = append(*uploaded, name)
		}
	}
	return saved, failed, nil
}

// Remote to remote

func syncRemoteToRemote(args []string) (int, error) {
	s := newS3()
	sources := args[:len(args)-1]
	du, err := parseURI(args[len(args)-1])
	if err != nil {
		return 0, err
	}
	base := du.uri()
	var dstArgs []string
	for _, a := range sources {
		if strings.HasSuffix(a, "/") {
			dstArgs = addUnique(dstArgs, base)
		} else {
			dstArgs = addUnique(dstArgs, s3Join(base, s3Basename(a)))
		}
	}
	src, err := fetchRemoteList(sources, true, true)
	if err != nil {
		return 0, err
	}
	dst, err := fetchRemoteList(dstArgs, true, true)
	if err != nil {
		return 0, err
	}
	stats := newStats()
	stats.files, stats.size = int64(src.files.len()), src.size
	infof("Found %d source files, %d destination files", src.files.len(), dst.files.len())
	sourceCount := src.files.len()

	plan, err := compareLists(src.files, dst.files, true, true)
	if err != nil {
		return 0, err
	}
	total := src.files.len() + plan.update.len()
	output("Summary: %d source files to copy, %d files at destination to delete", total, dst.files.len())
	setTarget := func(d *fileDict) {
		for k, it := range d.items {
			it.targetURI = base + k
		}
	}
	setTarget(src.files)
	setTarget(plan.update)

	if cfg.DryRun {
		dryRunExcluded(src.excluded, dst.excluded)
		if cfg.DeleteRemoved {
			for _, k := range dst.files.keys() {
				output("delete: '%s'", dst.files.items[k].objectURI)
			}
		}
		for _, d := range []*fileDict{src.files, plan.update} {
			for _, k := range d.keys() {
				output("remote copy: '%s' -> '%s'", d.items[k].objectURI, d.items[k].targetURI)
			}
		}
		return dryRunExit()
	}

	prepareDeletes(plan, sourceCount, dst.files.len())
	stats.filesDeleted = 0
	if cfg.DeleteRemoved && !cfg.DeleteAfter {
		if err := batchDelList(dst.files); err != nil {
			return 0, err
		}
		stats.filesDeleted = int64(dst.files.len())
	}

	start := time.Now()
	seq := 0
	var copied, size int64
	copyAll := func(d *fileDict, total int) (int, error) {
		ret := exOK
		for _, k := range d.keys() {
			seq++
			it := d.items[k]
			from, err := parseURI(it.objectURI)
			if err != nil {
				return 0, err
			}
			to, err := parseURI(it.targetURI)
			if err != nil {
				return 0, err
			}
			label := seqLabel(seq, total)
			_, err = s.objectCopy(from, to, cfg.extraHeaders.clone(), it.knownSize(), label, false)
			if err == nil {
				output("remote copy: '%s' -> '%s'  %s", from, to, label)
				copied++
				size += it.size
				continue
			}
			if asS3Error(err) == nil && !isErr[*uploadError](err) {
				return 0, err
			}
			ret = exPartial
			errorf("File '%s' could not be copied: %s", from, err)
			if cfg.StopOnError {
				return 0, err
			}
		}
		return ret, nil
	}
	ret, err := copyAll(src.files, total)
	if err != nil {
		return 0, err
	}
	status, err := copyAll(plan.update, total)
	if err != nil {
		return 0, err
	}
	ret = worst(ret, status)
	saved, failed, err := copyWithinRemote(s, plan.copies, base, nil, false)
	if err != nil {
		return 0, err
	}
	copied += int64(plan.copies.len())
	size += saved
	debugf("Process files that were not remotely copied")
	setTarget(failed)
	if status, err = copyAll(failed, total+failed.len()); err != nil {
		return 0, err
	}
	ret = worst(ret, status)

	if cfg.DeleteRemoved && cfg.DeleteAfter {
		if err := batchDelList(dst.files); err != nil {
			return 0, err
		}
		stats.filesDeleted = int64(dst.files.len())
	}
	stats.filesCopied, stats.sizeCopied = copied, size
	elapsed := elapsedSince(start)
	finishSync(
		stats,
		fmt.Sprintf("Done. Copied %d files in %0.1f seconds, %0.2f files/s.", copied, elapsed, float64(seq)/elapsed),
		seq > 0,
	)
	return ret, nil
}

// Remote to local

func deleteLocal(list *fileDict) (count, size int64, err error) {
	if cfg.MaxDelete > 0 && list.len() > cfg.MaxDelete {
		warningf("delete: maximum requested number of deletes would be exceeded, none performed.")
		return 0, 0, nil
	}
	keys := list.keys()
	for _, key := range slices.Backward(keys) { // children before their parents
		it := list.items[key]
		remove := syscall.Unlink
		if it.isDir {
			remove = syscall.Rmdir
		}
		if err := remove(deunicodise(it.fullName)); err != nil {
			return 0, 0, &os.PathError{Op: "remove", Path: it.fullName, Err: err}
		}
		output("delete: '%s'", it.fullName)
		size += it.size
	}
	return int64(len(keys)), size, nil
}

// localNamer finds out where to put downloaded files.
type localNamer struct {
	base    string
	sources []string
	dirs    map[string]bool // directory -> is usable
}

func (n *localNamer) assign(list *fileDict) error {
	if list.len() == 0 {
		return nil
	}
	base := n.base
	if strings.HasSuffix(base, osSep) {
		if !exists(base) && !cfg.DryRun {
			//nolint:gosec // the umask decides, as for any other tool
			if err := os.MkdirAll(deunicodise(base), 0o777); err != nil {
				return err
			}
		}
		if !isDir(base) && (!cfg.DryRun || exists(base)) {
			return paramErr("Destination is not an existing directory")
		}
	} else if _, it := list.first(); list.len() == 1 && n.sources[0] == it.objectURI {
		if isDir(base) {
			return paramErr("Destination already exists and is a directory")
		}
		it.localFilename = base
		return nil
	} else {
		base += osSep
	}

	for _, key := range list.keys() {
		it := list.items[key]
		it.localFilename = strings.ReplaceAll(base+key, "/", osSep)
		keyDir := key
		if before, _, ok := strings.CutLast(key, "/"); ok {
			keyDir = before
		}
		dir := osDirname(it.localFilename)
		usable, known := n.dirs[keyDir]
		if !known {
			usable = cfg.DryRun || mkdirWithParents(dir)
			for p := keyDir; p != ""; {
				if _, ok := n.dirs[p]; ok {
					break
				}
				n.dirs[p] = usable
				i := strings.LastIndexByte(p, '/')
				if i <= 0 {
					break
				}
				p = p[:i]
			}
		}
		if !usable {
			msg := fmt.Sprintf("Download of '%s' failed (Reason: %s destination directory is not writable)", key, dir)
			if cfg.StopOnError {
				errorf("Exiting now because of --stop-on-error")
				return &os.PathError{Op: "mkdir", Path: dir, Err: errors.New(msg)}
			}
			errorf("%s", msg)
			it.markFailed = true
		}
	}
	return nil
}

func syncRemoteToLocal(args []string) (int, error) {
	s := newS3()
	base, sources := args[len(args)-1], args[:len(args)-1]
	if !strings.HasSuffix(base, osSep) && (strings.HasSuffix(sources[0], "/") || len(sources) > 1) {
		return 0, paramErr("Destination must be a directory and end with '/' when downloading multiple sources.")
	}
	src, err := fetchRemoteList(sources, true, true)
	if err != nil {
		return 0, err
	}
	// With a source like s3://bucket/dir only DESTINATION/dir is of interest,
	// but with s3://bucket/dir/ all of the destination
	var dstArgs []string
	for _, a := range sources {
		switch {
		case !strings.HasSuffix(a, "/"):
			dstArgs = addUnique(dstArgs, osJoin(base, s3Basename(a)))
		case strings.HasSuffix(base, osSep):
			dstArgs = addUnique(dstArgs, base)
		default:
			dstArgs = addUnique(dstArgs, base+osSep)
		}
	}
	dst, err := fetchLocalList(dstArgs, localListOpts{recursive: true, withDirs: true})
	if err != nil {
		return 0, err
	}
	stats := newStats()
	stats.files, stats.size = int64(src.files.len()), src.size
	sourceCount := src.files.len()
	infof("Found %d remote file objects, %d local files and directories", sourceCount, dst.files.len())

	plan, err := compareLists(src.files, dst.files, true, false)
	if err != nil {
		return 0, err
	}
	namer := &localNamer{base: base, sources: sources, dirs: map[string]bool{}}
	for _, d := range []*fileDict{src.files, plan.update} {
		if err := namer.assign(d); err != nil {
			return 0, err
		}
	}
	total := src.files.len() + plan.update.len()
	infof(
		"Summary: %d remote files to download, %d local files to delete, %d local files to hardlink",
		total,
		dst.files.len(),
		plan.copies.len(),
	)

	if cfg.DryRun {
		dryRunExcluded(src.excluded, dst.excluded)
		if cfg.DeleteRemoved {
			for _, k := range dst.files.keys() {
				output("delete: '%s'", dst.files.items[k].fullName)
			}
		}
		for _, d := range []*fileDict{src.files, plan.update} {
			for _, k := range d.keys() {
				output("download: '%s' -> '%s'", d.items[k].objectURI, d.items[k].localFilename)
			}
		}
		return dryRunExit()
	}

	prepareDeletes(plan, sourceCount, dst.files.len())
	stats.filesDeleted, stats.sizeDeleted = 0, 0
	if cfg.DeleteRemoved && !cfg.DeleteAfter {
		if stats.filesDeleted, stats.sizeDeleted, err = deleteLocal(dst.files); err != nil {
			return 0, err
		}
	}

	start := time.Now()
	d := &downloader{s: s, umask: currentUmask(), total: total}
	ret, err := d.all(src.files)
	if err != nil {
		return 0, err
	}
	status, err := d.all(plan.update)
	if err != nil {
		return 0, err
	}
	ret = worst(ret, status)

	if err := namer.assign(plan.copies); err != nil {
		return 0, err
	}
	saved, failed := copyWithinLocal(plan.copies, base)
	d.total += failed.len()
	if status, err = d.all(failed); err != nil {
		return 0, err
	}
	ret = worst(ret, status)

	if cfg.DeleteRemoved && cfg.DeleteAfter {
		if stats.filesDeleted, stats.sizeDeleted, err = deleteLocal(dst.files); err != nil {
			return 0, err
		}
	}
	stats.filesTransferred, stats.sizeTransferred = int64(d.total), d.size
	stats.filesCopied, stats.sizeCopied = int64(plan.copies.len()), saved
	elapsed := elapsedSince(start)
	speed, unit := formatSize(float64(d.size) / elapsed)
	finishSync(
		stats,
		fmt.Sprintf("Done. Downloaded %d bytes in %0.1f seconds, %0.2f %sB/s.", d.size, elapsed, speed, unit),
		d.size > 0,
	)
	return ret, nil
}

// copyWithinLocal copies files with the same content instead of downloading
// them again. They are not linked, as a later change shall only affect one.
func copyWithinLocal(copies *fileDict, base string) (saved int64, failed *fileDict) {
	failed = newFileDict()
	if !strings.HasSuffix(base, osSep) {
		base += osSep
	}
	for _, k := range copies.keys() {
		it := copies.items[k]
		src := strings.ReplaceAll(base+it.copySrc, "/", osSep)
		debugf("Copying %s to %s", src, it.localFilename)
		if err := copyLocalFile(src, it.localFilename); err != nil {
			warningf("Unable to copy or hardlink files %s -> %s (Reason: %s)", src, it.localFilename, pyErr(err))
			failed.items[k] = it
			continue
		}
		saved += it.size
	}
	return saved, failed
}

func copyLocalFile(src, dst string) error {
	st, err := statFile(src)
	if err != nil {
		return err
	}
	if fi, err := fsStat(dst); err == nil {
		if sfi, err := fsStat(src); err == nil && os.SameFile(fi, sfi) {
			return fmt.Errorf("%s and %s are the same file", pyRepr(src), pyRepr(dst))
		}
	}
	in, err := openLocal(src)
	if err != nil {
		return err
	}
	defer closeQuietly(in)
	out, err := os.Create(deunicodise(dst))
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		closeQuietly(out)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chtimes(deunicodise(dst), time.Unix(st.atime, 0), time.Unix(st.mtime, 0)); err != nil {
		return err
	}
	return chmodFile(dst, st.mode)
}

// downloader fetches files for "sync".
type downloader struct {
	s          *s3Client
	umask      uint32
	seq, total int
	size       int64 // downloaded so far
}

func (d *downloader) all(list *fileDict) (int, error) {
	ret := exOK
	for _, k := range list.keys() {
		d.seq++
		it := list.items[k]
		if it.markFailed {
			continue // there was a problem with its directory
		}
		ok, err := d.one(k, it)
		if err != nil {
			return 0, err
		}
		if !ok {
			ret = exPartial
		}
	}
	return ret, nil
}

// fetch downloads to a temporary file next to dst and renames it when done.
func (d *downloader) fetch(u *s3URI, dst, label string) (*response, error) {
	debugf("dst_file=%s", dst)
	dir := osDirname(dst)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(deunicodise(dir), ".s3cmd.*.tmp")
	if err != nil {
		return nil, err
	}
	tmp := unicodise(f.Name())
	debugf("created chkptfname=%s", tmp)
	resp, err := d.s.objectGet(u, &outputStream{name: tmp, w: f}, dst, 0, label)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = renameFile(tmp, dst)
	}
	if err != nil {
		if rerr := os.Remove(f.Name()); rerr != nil {
			warningf("Error deleting temporary file %s (Reason: %s)", tmp, pyErr(rerr))
		}
		return nil, err
	}
	debugf("renamed chkptfname=%s to dst_file=%s", tmp, dst)
	return resp, nil
}

// fetchProblem describes a failed download. fatal is set for problems which
// are likely to affect all other files, too.
func fetchProblem(err error, name, dst string) (msg string, fatal bool) {
	why := ""
	switch {
	case hasErrno(err, syscall.EISDIR):
		why = dst + " is a directory"
	case hasErrno(err, syscall.ETXTBSY):
		why = dst + " is currently open for execute, cannot be overwritten"
	case hasErrno(err, syscall.EPERM, syscall.EACCES):
		why = dst + " permission denied"
	case hasErrno(err, syscall.EBUSY):
		why = dst + " is busy"
	case hasErrno(err, syscall.EFBIG):
		why = dst + " is too big"
	case hasErrno(err, syscall.ENAMETOOLONG):
		why = "File Name is too long"
	case hasErrno(err, syscall.ENOSPC, syscall.EDQUOT):
		why, fatal = "No space left", true
	default:
		var en syscall.Errno
		errors.As(err, &en)
		why, fatal = fmt.Sprintf("Unknown OsError %d", int(en)), true
	}
	return fmt.Sprintf("Download of '%s' failed (Reason: %s)", name, why), fatal
}

// one downloads a file, or creates a directory. It returns false if that
// didn't work completely, and an error if it makes no sense to go on.
func (d *downloader) one(name string, it *fileItem) (bool, error) {
	u, err := parseURI(it.objectURI)
	if err != nil {
		return false, err
	}
	dst := it.localFilename
	label := seqLabel(d.seq, d.total)

	var resp *response
	if !it.isDir {
		if resp, err = d.fetch(u, dst, label); err != nil {
			switch {
			case errors.Is(err, errInterrupted),
				isErr[*valueError](err),
				isErr[*responseError](err),
				isErr[*parameterError](err):
				return false, err
			case isErr[*downloadError](err):
				errorf(
					"Download of '%s' failed too many times (Last Reason: %s). This is usually a transient error, please try "+
						"again later.",
					name,
					err,
				)
				return stopOrSkip(err)
			case asS3Error(err) != nil:
				warningf("Remote file '%s'. S3Error: %s", asS3Error(err).resource, err)
				if cfg.StopOnError {
					return false, err
				}
				return false, nil
			}
			msg, fatal := fetchProblem(err, name, dst)
			errorf("%s", msg)
			if fatal {
				errorf("Exiting now because of fatal error")
				return false, err
			}
			return stopOrSkip(err)
		}
	}

	mode := uint32(0o775)
	if !it.isDir {
		mode = 0o777 &^ d.umask
	}
	debugf("mode=0o%o", mode)
	if err := chmodFile(dst, mode); err != nil {
		return false, err
	}
	if it.isDir && cfg.PreserveAttrs {
		if resp, err = d.s.objectInfo(u); err != nil {
			if asS3Error(err) == nil {
				return false, err
			}
			errorf("Retrieving directory metadata for '%s' failed (Reason: %s)", dst, err)
			return stopOrSkip(err)
		}
	}
	if err := setAttrs(dst, it, resp); err != nil {
		var ae *attrError
		if !errors.As(err, &ae) {
			errorf("%s: %s", name, err)
			if cfg.StopOnError {
				return false, err
			}
			return false, nil
		}
		if !hasErrno(err, syscall.EPERM, syscall.EACCES) {
			return false, err
		}
		what := "Attrs not writable"
		if ae.chown {
			what = "Can't set owner/group"
		}
		warningf("%s: '%s' (%s)", what, dst, ioReason(err))
		if cfg.StopOnError {
			return false, err
		}
		return false, nil
	}

	if it.isDir {
		output("mkdir: '%s' -> '%s' %s", u, dst, label)
	} else {
		if !cfg.ProgressMeter {
			output("download: '%s' -> '%s' %s %s", u, dst, transferStats(resp), label)
		}
		d.size += resp.size
	}
	if cfg.DeleteAfterFetch {
		if err := d.s.objectDelete(u); err != nil {
			return false, err
		}
		output("File '%s' removed after syncing", u)
	}
	return true, nil
}

// attrError is a failure of the operating system to set an attribute.
type attrError struct {
	err   error
	chown bool
}

func (e *attrError) Error() string { return e.err.Error() }
func (e *attrError) Unwrap() error { return e.err }

// setAttrs restores the attributes stored by attrHeader, or at least the time.
func setAttrs(dst string, it *fileItem, resp *response) error {
	file := deunicodise(dst)
	if resp == nil || resp.attrs == nil || !cfg.PreserveAttrs {
		mtime := it.timestamp
		if resp != nil {
			if lm, ok := resp.headers["last-modified"]; ok {
				var err error
				if mtime, err = lastModifiedLocal(lm); err != nil {
					return err
				}
			}
		}
		if mtime != 0 {
			t := time.Unix(mtime, 0)
			if err := os.Chtimes(file, t, t); err != nil {
				return &attrError{err: err}
			}
			debugf("set mtime to %d", mtime)
		}
		return nil
	}

	var badValue error
	num := func(name string) (int64, bool) {
		v, ok := resp.attrs[name]
		if !ok {
			return 0, false
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil && badValue == nil {
			badValue = valueErr("invalid literal for int() with base 10: %s", pyRepr(v))
		}
		return n, true
	}
	mode, hasMode := num("mode")
	mtime, hasMtime := num("mtime")
	atime, hasAtime := num("atime")
	uid, hasUID := num("uid")
	gid, hasGID := num("gid")
	if badValue != nil {
		return badValue
	}
	if hasMode {
		if err := chmodFile(dst, uint32(mode&0o7777)); err != nil {
			return &attrError{err: err}
		}
	}
	if hasMtime || hasAtime {
		nowSec := time.Now().Unix()
		if mtime == 0 {
			mtime = nowSec
		}
		if atime == 0 {
			atime = nowSec
		}
		if err := os.Chtimes(file, time.Unix(atime, 0), time.Unix(mtime, 0)); err != nil {
			return &attrError{err: err}
		}
	}
	if hasUID && hasGID {
		if err := os.Lchown(file, int(uid), int(gid)); err != nil {
			return &attrError{err: err, chown: true}
		}
	}
	return nil
}

// Local to remote

func syncLocalToRemote(args []string) (int, error) {
	if cfg.Encrypt {
		errorf("S3cmd 'sync' doesn't yet support GPG encryption, sorry.")
		errorf("Either use unconditional 's3cmd put --recursive'")
		errorf("or disable encryption with --no-encrypt parameter.")
		return exUsage, nil
	}
	sources := args[:len(args)-1]
	for _, a := range sources {
		if !exists(a) {
			return 0, paramErr("Invalid source: '%s' is not an existing file or directory", a)
		}
	}
	dests := []string{args[len(args)-1]}
	child := false
	if d, ok := os.LookupEnv(destinationEnv); ok {
		dests, child = []string{d}, true
	} else {
		dests = append(dests, cfg.additionalDestinations...)
	}
	var uris []*s3URI
	for _, d := range dests {
		u, err := parseURI(d)
		if err != nil {
			return 0, err
		}
		if u.kind != kindS3 {
			return 0, paramErr("Destination must be S3Uri. Got: %s", u)
		}
		uris = append(uris, u)
	}
	if len(uris) > 1 {
		ret, err := syncToAll(uris)
		if err == nil && cfg.InvalidateOnCf {
			errorf("You cannot use both --cf-invalidate and --add-destination.")
			ret = exUsage
		}
		return ret, err
	}

	s := newS3()
	var uploaded []string
	ret, err := uploadTree(s, sources, uris[0].uri(), &uploaded)
	if err != nil || !cfg.InvalidateOnCf || child {
		return ret, err
	}
	if len(uploaded) == 0 {
		infof("Nothing to invalidate in CloudFront")
		return ret, nil
	}
	return ret, invalidateUploaded(s, uris[0], uploaded)
}

// syncToAll runs one process per destination in parallel.
func syncToAll(dests []*s3URI) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	var children []*exec.Cmd
	for _, d := range dests {
		c := exec.Command(exe, os.Args[1:]...) //nolint:gosec // this program itself
		c.Args[0] = os.Args[0]
		c.Env = append(os.Environ(), destinationEnv+"="+d.uri())
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := c.Start(); err != nil {
			return 0, err
		}
		children = append(children, c)
	}
	ret := exOK
	for _, c := range children {
		if err := c.Wait(); err != nil {
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				return 0, err
			}
			code := ee.ExitCode()
			if code < 0 { // killed by a signal
				code = exGeneral
			}
			ret = worst(ret, code)
		}
	}
	return ret, nil
}

func setRemoteURIs(list *fileDict, base string, single bool) error {
	if list.len() == 0 {
		return nil
	}
	if !strings.HasSuffix(base, "/") {
		if !single {
			return paramErr("Destination S3 URI must end with '/' (ie must refer to a directory on the remote side).")
		}
		_, it := list.first()
		it.remoteURI = base
		return nil
	}
	for k, it := range list.items {
		it.remoteURI = base + k
	}
	return nil
}

// uploader sends files for "sync".
type uploader struct {
	s        *s3Client
	seq      int
	size     int64     // uploaded so far
	uploaded *[]string // keys of the uploaded objects
}

func (up *uploader) all(d *fileDict, total int) (int, error) {
	ret := exOK
	for _, k := range d.keys() {
		up.seq++
		it := d.items[k]
		u, err := parseURI(it.remoteURI)
		if err != nil {
			return 0, err
		}
		md5, _ := d.getMD5(k) // failures show up when uploading
		label := seqLabel(up.seq, total)
		extra := cfg.extraHeaders.clone()
		extra.update(attrHeader(it, k, md5))
		resp, err := up.s.objectPut(it.fullName, u, extra, label)
		if err != nil {
			switch {
			case isErr[*uploadError](err):
				errorf("Upload of '%s' failed too many times (Last reason: %s)", it.fullName, err)
			case isErr[*invalidFileError](err):
				errorf("Upload of '%s' is not possible (Reason: %s)", it.fullName, err)
			default:
				return 0, err
			}
			if _, err := stopOrSkip(err); err != nil {
				return 0, err
			}
			ret = exPartial
			continue
		}
		if resp == nil {
			continue // already there, found by --continue-put
		}
		if !cfg.ProgressMeter {
			output("upload: '%s' -> '%s' %s %s", it.fullName, u, transferStats(resp), label)
		}
		up.size += resp.size
		*up.uploaded = append(*up.uploaded, u.object)
	}
	return ret, nil
}

// showUploadPlan is the output of --dry-run.
func showUploadPlan(added *fileDict, plan *syncPlan, deletes *fileDict) {
	for _, d := range []*fileDict{added, plan.update} {
		for _, k := range d.keys() {
			output("upload: '%s' -> '%s'", d.items[k].fullName, d.items[k].remoteURI)
		}
	}
	for _, k := range plan.copies.keys() {
		output("remote copy: '%s' -> '%s'", plan.copies.items[k].copySrc, k)
	}
	if cfg.DeleteRemoved {
		for _, k := range deletes.keys() {
			output("delete: '%s'", deletes.items[k].objectURI)
		}
	}
}

func uploadTree(s *s3Client, sources []string, base string, uploaded *[]string) (int, error) {
	src, err := fetchLocalList(sources, localListOpts{isSrc: true, recursive: true, withDirs: cfg.KeepDirs})
	if err != nil {
		return 0, err
	}
	// With a source like "dir" only DESTINATION/dir is of interest, but with
	// "dir/" all of the destination
	var dstArgs []string
	for _, a := range sources {
		if !strings.HasSuffix(a, "/") && osBasename(a) != "." && !src.single {
			dstArgs = addUnique(dstArgs, s3Join(base, osBasename(a)))
		} else {
			dstArgs = addUnique(dstArgs, base)
		}
	}
	dst, err := fetchRemoteList(dstArgs, true, true)
	if err != nil {
		return 0, err
	}
	sourceCount := src.files.len()
	stats := newStats()
	stats.files, stats.size = int64(sourceCount), src.size
	infof("Found %d local files, %d remote files", sourceCount, dst.files.len())

	remote := dst.files
	if src.single && sourceCount == 1 && remote.len() == 1 {
		// Same key for both, so that they can be compared
		name, _ := src.files.first()
		_, it := remote.first()
		remote = newFileDict()
		remote.items[name] = it
	}
	plan, err := compareLists(src.files, remote, false, true)
	if err != nil {
		return 0, err
	}
	total := src.files.len() + plan.update.len()
	infof(
		"Summary: %d local files to upload, %d files to remote copy, %d remote files to delete",
		total,
		plan.copies.len(),
		remote.len(),
	)
	for _, d := range []*fileDict{src.files, plan.update} {
		if err := setRemoteURIs(d, base, src.single); err != nil {
			return 0, err
		}
	}

	if cfg.DryRun {
		dryRunExcluded(src.excluded, dst.excluded)
		showUploadPlan(src.files, plan, remote)
		return dryRunExit()
	}

	prepareDeletes(plan, sourceCount, remote.len())
	if cfg.DeleteRemoved && !cfg.DeleteAfter {
		if err := batchDelList(remote); err != nil {
			return 0, err
		}
	}

	start := time.Now()
	up := &uploader{s: s, uploaded: uploaded}
	ret, err := up.all(src.files, total)
	if err != nil {
		return 0, err
	}
	status, err := up.all(plan.update, total)
	if err != nil {
		return 0, err
	}
	ret = worst(ret, status)
	saved, failed, err := copyWithinRemote(s, plan.copies, base, uploaded, true)
	if err != nil {
		return 0, err
	}
	debugf("Process files that were not remotely copied")
	if err := setRemoteURIs(failed, base, src.single); err != nil {
		return 0, err
	}
	if status, err = up.all(failed, total+failed.len()); err != nil {
		return 0, err
	}
	ret = worst(ret, status)
	if cfg.DeleteRemoved && cfg.DeleteAfter {
		if err := batchDelList(remote); err != nil {
			return 0, err
		}
	}

	stats.filesTransferred, stats.sizeTransferred = int64(total+failed.len()), up.size
	stats.filesCopied, stats.sizeCopied = int64(plan.copies.len()), saved
	stats.filesDeleted = int64(remote.len())
	elapsed := elapsedSince(start)
	speed, unit := formatSize(float64(up.size) / elapsed)
	msg := fmt.Sprintf("Done. Uploaded %d bytes in %0.1f seconds, %0.2f %sB/s.", up.size, elapsed, speed, unit)
	finishSync(stats, msg, up.size+saved > 0)
	return ret, nil
}

func invalidateUploaded(s *s3Client, u *s3URI, uploaded []string) error {
	index, err := defaultIndexFile(s, u)
	if err != nil {
		return err
	}
	results, err := cfInvalidate(u, uploaded, index)
	if err != nil {
		return err
	}
	for _, r := range results {
		if r.status == 201 {
			output("Created invalidation request for %d paths", len(uploaded))
			output("Check progress with: s3cmd cfinvalinfo cf://%s/%s", r.distID, r.requests)
		}
	}
	return nil
}
