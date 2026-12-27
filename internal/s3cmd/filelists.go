package s3cmd

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// walkEntry is one directory and what it contains, like in os.walk().
type walkEntry struct {
	root        string
	dirs, files []string
}

func walkDir(top string, fn func(walkEntry)) {
	entries, err := os.ReadDir(deunicodise(top))
	if err != nil && len(entries) == 0 {
		return
	}
	e := walkEntry{root: top}
	for _, de := range entries {
		// Names which are invalid in the current encoding get mangled here.
		// As no such file exists they are ignored later on, as upstream does.
		name := unicodise(de.Name())
		if !isDir(osJoin(top, name)) {
			e.files = append(e.files, name)
		} else if !isExcluded(osJoin(osJoin(top, name), ""), true) {
			e.dirs = append(e.dirs, name)
		}
	}
	fn(e)
	for _, name := range e.dirs {
		if p := osJoin(top, name); !isLink(p) {
			walkDir(p, fn)
		}
	}
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(deunicodise(p)); err == nil {
		p = unicodise(r)
	}
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// walkFollowingSymlinks also descends into directories linked from the tree,
// but only one level deep: links found inside of these are not followed.
func walkFollowingSymlinks(path string, fn func(walkEntry)) {
	tops := []string{path}
	seen := map[string]bool{path: true}
	walkDir(path, func(e walkEntry) {
		realRoot := realPath(e.root)
		for _, d := range e.dirs {
			cur := osJoin(e.root, d)
			if !isLink(cur) {
				continue
			}
			realCur := realPath(cur)
			if realRoot == realCur || strings.HasPrefix(realRoot, realCur+osSep) {
				warningf("Skipping recursively symlinked directory %s", d)
			} else if !seen[cur] {
				seen[cur] = true
				tops = append(tops, cur)
			}
		}
	})
	for _, t := range tops {
		walkDir(t, fn)
	}
}

// listFromFiles implements --files-from.
func listFromFiles(localPath string) ([]walkEntry, error) {
	byDir := map[string][]string{}
	read := func(in io.Reader) error {
		sc := bufio.NewScanner(in)
		sc.Buffer(nil, 16<<20)
		for sc.Scan() {
			p := filepath.Clean(osJoin(localPath, strings.TrimSpace(unicodise(sc.Text()))))
			byDir[osDirname(p)] = append(byDir[osDirname(p)], osBasename(p))
		}
		return sc.Err()
	}
	for _, name := range cfg.filesFrom {
		if name == "-" {
			if err := read(os.Stdin); err != nil {
				return nil, err
			}
			continue
		}
		f, err := openLocal(name)
		if err != nil {
			warningf("--files-from input file %s could not be opened for reading (%s), skipping.", name, ioReason(err))
			continue
		}
		err = read(f)
		closeQuietly(f)
		if err != nil {
			return nil, err
		}
	}
	list := make([]walkEntry, 0, len(byDir))
	for d, files := range byDir {
		slices.Sort(files)
		list = append(list, walkEntry{root: d, files: files})
	}
	slices.SortFunc(list, func(a, b walkEntry) int { return strings.Compare(a.root, b.root) })
	return list, nil
}

// localList is the outcome of scanning local files.
type localList struct {
	files, excluded *fileDict
	single          bool // exactly one file (not directory) was given
	size            int64
}

type localListOpts struct{ isSrc, recursive, withDirs bool }

func addLocalFiles(list *fileDict, u *s3URI, o localListOpts) (single bool, err error) {
	infof("Compiling list of local files...")
	path := u.object
	if osBasename(path) == "-" {
		list.items["-"] = &fileItem{fullName: "-", size: -1, hasSize: true, mtime: -1,
			uid: max(os.Geteuid(), 0), gid: max(os.Getegid(), 0), hasOwner: true}
		return true, nil
	}

	base := ""
	add := func(e walkEntry) {
		relRoot := strings.Replace(e.root, path, base, 1)
		addNames := func(names []string, dirs bool) {
			for _, f := range names {
				full := osJoin(e.root, f)
				if !dirs && !isFile(full) {
					if exists(full) {
						warningf("Skipping over non regular file: %s", full)
					}
					continue
				}
				if !cfg.FollowSymlinks && isLink(full) {
					warningf("Skipping over symbolic link: %s", full)
					continue
				}
				rel := strings.ReplaceAll(osJoin(relRoot, f), osSep, "/")
				if cfg.UrlencodingMode == "normal" {
					rel = replaceNonprintables(rel)
				}
				rel = strings.TrimPrefix(rel, "./")
				if dirs && rel != "" && !strings.HasSuffix(rel, "/") {
					rel += "/"
				}
				list.items[rel] = &fileItem{fullName: full, isDir: dirs}
			}
		}
		if o.withDirs {
			addNames(e.dirs, true)
		}
		addNames(e.files, false)
	}

	switch {
	case !isDir(path):
		name := osBasename(path)
		path = osDirname(path)
		add(walkEntry{root: path, files: []string{name}})
		return true, nil
	case o.isSrc && len(cfg.filesFrom) > 0:
		base = osBasename(path)
		entries, err := listFromFiles(path)
		if err != nil {
			return false, err
		}
		for _, e := range entries {
			add(e)
		}
	case cfg.FollowSymlinks:
		base = osBasename(path)
		walkFollowingSymlinks(path, add)
	default:
		base = osBasename(path)
		walkDir(path, add)
	}
	return false, nil
}

// statLocalFiles fills in the file attributes and checksums.
func statLocalFiles(list *fileDict, cache *hashCache) (total int64, err error) {
	infof("Running stat() and reading/calculating MD5 values on %d files, this may take some time...", list.len())
	for i, name := range list.keys() {
		if (i+1)%1000 == 0 {
			infof("[%d/%d]", i+1, list.len())
		}
		if name == "-" {
			continue
		}
		it := list.items[name]
		st, err := statFile(it.fullName)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // removed since the directory was read
			}
			return 0, err
		}
		it.stat, it.hasSize = st, true
		if !it.isDir {
			it.size = st.size
		}
		it.mtime, it.dev, it.inode = st.mtime, st.dev, st.inode
		it.uid, it.gid, it.hasOwner = st.uid, st.gid, true
		total += st.size

		if it.isDir || !cfg.checkMD5 {
			continue
		}
		md5 := cache.md5(st.dev, st.inode, st.mtime, st.size)
		if md5 == "" {
			if md5, err = list.getMD5(name); err != nil {
				continue // reported when trying to upload it
			}
			cache.add(st.dev, st.inode, st.mtime, st.size, md5)
		}
		list.recordHardlink(st.dev, st.inode, md5, st.size)
	}
	return total, nil
}

func saveCache(cache *hashCache, list *fileDict) error {
	// With --files-from the list is just a part of the tree, so there is no
	// telling if other cache entries are still valid.
	if cfg.CacheFile == "" || len(cfg.filesFrom) > 0 {
		return nil
	}
	cache.markAllForPurge()
	for _, it := range list.items {
		if it.inode != 0 {
			cache.unmarkForPurge(it.dev, it.inode, it.mtime, it.size)
		}
	}
	cache.purge()
	return cache.save(cfg.CacheFile)
}

func fetchLocalList(args []string, o localListOpts) (*localList, error) {
	cache := newHashCache()
	if fi, err := fsStat(cfg.CacheFile); cfg.CacheFile != "" && err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
		if err := cache.load(cfg.CacheFile); err != nil {
			return nil, err
		}
	} else {
		infof("Cache file not found or empty, creating/populating it.")
	}

	var uris []*s3URI
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return nil, err
		}
		if u.kind != kindFile {
			return nil, paramErr("Expecting filename or directory instead of: %s", a)
		}
		if !o.recursive && isDir(u.object) {
			return nil, paramErr("Use --recursive to upload a directory: %s", a)
		}
		uris = append(uris, u)
	}
	res := &localList{files: newFileDict()}
	var err error
	for _, u := range uris {
		if res.single, err = addLocalFiles(res.files, u, o); err != nil {
			return nil, err
		}
	}
	if res.files.len() > 1 {
		res.single = false
	}
	res.excluded = filterExcluded(res.files)
	if res.size, err = statLocalFiles(res.files, cache); err != nil {
		return nil, err
	}
	return res, saveCache(cache, res.files)
}

// remoteList is the outcome of listing objects.
type remoteList struct {
	files, excluded *fileDict
	size            int64
}

func (it *fileItem) loadRemoteAttribs() error {
	u, err := parseURI(it.objectURI)
	if err != nil {
		return err
	}
	resp, err := newS3().objectInfo(u)
	if err != nil {
		return err
	}
	if it.size, err = strconv.ParseInt(resp.headers[hdrContentLength], 10, 64); err != nil {
		return responseErr("The server did not send the size of the object")
	}
	it.hasSize = true
	it.md5, it.hasMD5 = unquoteETag(resp.headers["etag"]), true
	if it.timestamp, err = dateToUnix(resp.headers["last-modified"]); err != nil {
		return err
	}
	if m, ok := resp.attrs["md5"]; ok {
		it.md5 = m
		debugf("retrieved md5=%s from headers", m)
	}
	return nil
}

// listRemote lists the objects starting with the URI. If it ends with a
// slash the resulting names are relative to it, otherwise the last path
// component becomes part of the names.
func listRemote(u *s3URI, recursive bool) (*fileDict, int64, error) {
	infof("Retrieving list of remote files for %s ...", u)
	listing, err := newS3().bucketList(u.bucket, u.object, recursive, -1)
	if err != nil {
		return nil, 0, err
	}
	base := u.object[:strings.LastIndexByte(u.object, '/')+1]
	list := newFileDict()
	var total int64
	for _, o := range listing.objects {
		key := o["Key"]
		it := &fileItem{objectKey: key, isDir: strings.HasSuffix(key, "/")}
		single := key == u.object && !it.isDir
		name := strings.TrimPrefix(key, base)
		it.objectURI = composeURI(u.bucket, base) + name
		if single {
			// Asked for one file and got it. Forget the others, which only
			// have the same prefix.
			name = s3Basename(key)
			it.objectURI = u.uri()
			list = newFileDict()
		}
		if name == "" {
			warningf("Found empty root object name on S3, ignoring.")
			continue
		}
		if it.size, err = strconv.ParseInt(o["Size"], 10, 64); err != nil {
			return nil, 0, valueErr("invalid literal for int() with base 10: %s", pyRepr(o["Size"]))
		}
		listedSize := it.size
		it.hasSize = true
		if it.timestamp, err = dateToUnix(o["LastModified"]); err != nil { // the upload time, sadly
			return nil, 0, err
		}
		it.md5, it.hasMD5 = unquoteETag(o["ETag"]), true
		if strings.Contains(it.md5, "-") { // multipart upload
			if err := it.loadRemoteAttribs(); err != nil {
				return nil, 0, err
			}
		}
		list.items[name] = it
		list.recordMD5(name, it.md5)
		total += listedSize
		if single {
			break
		}
	}
	return list, total, nil
}

func fetchRemoteList(args []string, recursive, needAttribs bool) (*remoteList, error) {
	var uris []*s3URI
	for _, a := range args {
		u, err := parseURI(a)
		if err != nil {
			return nil, err
		}
		if u.kind != kindS3 {
			return nil, paramErr("Expecting S3 URI instead of '%s'", a)
		}
		uris = append(uris, u)
	}
	res := &remoteList{files: newFileDict()}
	for _, u := range uris {
		s := u.uri()
		wild := strings.IndexAny(s, "*?")
		switch {
		case recursive:
			l, size, err := listRemote(u, true)
			if err != nil {
				return nil, err
			}
			res.size += size
			for _, k := range l.keys() {
				res.files.items[k] = l.items[k]
				res.files.recordMD5(k, l.items[k].md5)
			}
		case wild >= 0:
			pre, err := parseURI(s[:wild])
			if err != nil {
				return nil, err
			}
			// A full listing is only needed if there is a slash after the
			// first wildcard
			l, size, err := listRemote(pre, strings.Contains(s[wild:], "/"))
			if err != nil {
				return nil, err
			}
			res.size += size
			for k, it := range l.items {
				if fnmatch(it.objectURI, s) {
					res.files.items[k] = it
				}
			}
		default:
			name := s3Basename(u.object)
			if name == "" {
				return nil, paramErr("Expecting S3 URI with a filename or --recursive: %s", s)
			}
			it := &fileItem{objectURI: s, objectKey: u.object}
			if needAttribs {
				if err := it.loadRemoteAttribs(); err != nil {
					return nil, err
				}
			}
			res.files.items[name] = it
			res.files.recordMD5(name, it.md5)
			res.size += it.size
		}
	}
	res.excluded = filterExcluded(res.files)
	return res, nil
}

func isDisappeared(err error) bool {
	var pe *os.PathError
	var en syscall.Errno
	return errors.As(err, &pe) || errors.As(err, &en)
}

// sameFile compares the entries called name in both lists.
func sameFile(src, dst *fileDict, srcRemote, dstRemote bool, name string) (bool, error) {
	s, d := src.items[name], dst.items[name]
	if cfg.checkSize && s.hasSize && d.hasSize && s.size != d.size {
		debugf("xfer: %s (size mismatch: src=%d dst=%d)", name, s.size, d.size)
		return false, nil
	}
	if !cfg.checkMD5 {
		return true, nil
	}
	// The ETag of multipart uploads is no MD5 sum, it ends with "-nn"
	if srcRemote && strings.Contains(s.md5, "-") || dstRemote && strings.Contains(d.md5, "-") {
		infof("disabled md5 check for %s", name)
		return true, nil
	}
	if s.isDir {
		return true, nil // nothing to do for existing directories
	}
	sm, err := src.getMD5(name)
	if err != nil {
		return false, err
	}
	dm, err := dst.getMD5(name)
	if err != nil {
		return false, err
	}
	if sm != dm {
		debugf("XFER: %s (md5 mismatch: src=%s dst=%s)", name, sm, dm)
		return false, nil
	}
	return true, nil
}

// syncPlan is what compareLists came up with.
type syncPlan struct {
	update *fileDict // changed files, to be transferred after the new ones
	copies *fileDict // can be copied from a file already at the destination
}

// compareLists reduces src to the files that have to be transferred and dst
// to those that can be deleted.
func compareLists(src, dst *fileDict, srcRemote, dstRemote bool) (*syncPlan, error) {
	infof("Verifying attributes...")
	side := func(remote bool) string {
		if remote {
			return "remote"
		}
		return "local"
	}
	debugf("Comparing filelists (direction: %s -> %s)", side(srcRemote), side(dstRemote))
	plan := &syncPlan{update: newFileDict(), copies: newFileDict()}
	// Directories usually have no object of their own, so derive them from
	// the keys to not consider their local counterparts superfluous.
	srcDirs := map[string]bool{}

	for _, name := range src.keys() {
		debugf("CHECK: '%s'", name)
		if srcRemote {
			for i := strings.LastIndexByte(name, '/'); i > 0; i = strings.LastIndexByte(name[:i], '/') {
				if srcDirs[name[:i+1]] {
					break
				}
				srcDirs[name[:i+1]] = true
			}
		}

		inDst := dst.has(name)
		if inDst {
			if cfg.SkipExisting {
				debugf("IGNR: '%s' (used --skip-existing)", name)
				delete(src.items, name)
				delete(dst.items, name)
				continue
			}
			same, err := sameFile(src, dst, srcRemote, dstRemote, name)
			if err != nil {
				if !isDisappeared(err) {
					return nil, err
				}
				debugf("IGNR: %s (disappeared)", name)
				warningf("%s: file disappeared, ignoring.", name)
				debugf("IGNR: '%s' (disappeared)", name)
				warningf("%s: file disappeared, ignoring.", name)
			} else if same {
				debugf("IGNR: '%s' (transfer not needed)", name)
			}
			if err != nil || same {
				delete(src.items, name)
				delete(dst.items, name)
				continue
			}
		}

		md5, err := src.getMD5(name)
		if err != nil {
			md5 = "" // unreadable; reported on transfer
		}
		from, found := dst.byMD5[md5]
		it := src.items[name]
		switch {
		case found && md5 != "":
			debugf("DST COPY: '%s' -> '%s'", from, name)
			it.md5, it.hasMD5, it.copySrc = md5, true, from
			plan.copies.items[name] = it
			delete(src.items, name)
		case inDst:
			dst.recordMD5(name, md5)
			plan.update.items[name] = it
			delete(src.items, name)
		default:
			// Files with the same content can be copied from this one later on
			dst.recordMD5(name, md5)
		}
		delete(dst.items, name)
	}

	for _, name := range dst.keys() {
		if src.has(name) || plan.update.has(name) || srcDirs[name] {
			delete(dst.items, name)
		}
	}
	return plan, nil
}
