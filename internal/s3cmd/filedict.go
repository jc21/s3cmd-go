package s3cmd

import (
	"os"
	"slices"
)

// fileItem describes a local file or a remote object.
type fileItem struct {
	fullName      string
	isDir         bool
	size          int64
	hasSize       bool
	mtime         int64
	dev, inode    uint64
	uid, gid      int
	hasOwner      bool
	stat          *statInfo
	timestamp     int64
	md5           string
	hasMD5        bool
	objectKey     string
	objectURI     string
	remoteURI     string
	destName      string
	targetURI     string
	localFilename string
	copySrc       string
	markFailed    bool
}

const zeroLengthMD5 = "d41d8cd98f00b204e9800998ecf8427e"

// fileDict maps relative names to files and iterates in sorted order.
type fileDict struct {
	items     map[string]*fileItem
	hardlinks map[[2]uint64]string // {dev, inode} -> md5
	byMD5     map[string]string    // md5 -> relative name
}

func newFileDict() *fileDict {
	return &fileDict{items: map[string]*fileItem{}, hardlinks: map[[2]uint64]string{}, byMD5: map[string]string{}}
}

func (d *fileDict) len() int { return len(d.items) }

func (d *fileDict) keys() []string {
	k := make([]string, 0, len(d.items))
	for n := range d.items {
		k = append(k, n)
	}
	slices.Sort(k)
	return k
}

func (d *fileDict) has(k string) bool { _, ok := d.items[k]; return ok }

// first returns the item that sorts first; the dict must not be empty.
func (d *fileDict) first() (string, *fileItem) {
	k := d.keys()[0]
	return k, d.items[k]
}

func (d *fileDict) recordMD5(name, md5 string) {
	if name == "" || md5 == "" || md5 == zeroLengthMD5 {
		return
	}
	if _, ok := d.byMD5[md5]; !ok {
		d.byMD5[md5] = name
	}
}

// getMD5 returns the checksum of a file, reading it if necessary. The result
// is empty when MD5 checks are disabled.
func (d *fileDict) getMD5(name string) (string, error) {
	it := d.items[name]
	if it.hasMD5 {
		return it.md5, nil
	}
	md5 := ""
	if it.stat != nil {
		md5 = d.hardlinks[[2]uint64{it.dev, it.inode}]
	}
	if md5 == "" && cfg.checkMD5 {
		if it.isDir {
			return "", &os.PathError{Op: opRead, Path: it.fullName, Err: errIsDir}
		}
		debugf("doing file I/O to read md5 of %s", name)
		var err error
		if md5, err = hashFileMD5(it.fullName); err != nil {
			return "", err
		}
	}
	d.recordMD5(name, md5)
	it.md5, it.hasMD5 = md5, true
	return md5, nil
}

func (d *fileDict) recordHardlink(dev, inode uint64, md5 string, size int64) {
	if md5 == "" || size == 0 || dev == 0 || inode == 0 {
		return
	}
	k := [2]uint64{dev, inode}
	if _, ok := d.hardlinks[k]; !ok {
		d.hardlinks[k] = md5
	}
}
