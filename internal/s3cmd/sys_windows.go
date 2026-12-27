//go:build windows

package s3cmd

import (
	"os"
	"syscall"
)

var errIsDir error = syscall.EISDIR

type statInfo struct {
	mode                uint32
	uid, gid            int
	size                int64
	atime, mtime, ctime int64
	dev, inode          uint64
}

const (
	sIFMT  = 0o170000
	sIFDIR = 0o040000
	sIFREG = 0o100000
)

func statFile(name string) (*statInfo, error) {
	fi, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	s := &statInfo{mode: uint32(fi.Mode().Perm()), size: fi.Size(), mtime: fi.ModTime().Unix()}
	s.atime, s.ctime = s.mtime, s.mtime
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		s.atime = d.LastAccessTime.Nanoseconds() / 1e9
		s.ctime = d.CreationTime.Nanoseconds() / 1e9
	}
	switch {
	case fi.IsDir():
		s.mode |= sIFDIR
	case fi.Mode().IsRegular():
		s.mode |= sIFREG
	}
	return s, nil
}

func (s *statInfo) isDir() bool     { return s.mode&sIFMT == sIFDIR }
func (s *statInfo) isRegular() bool { return s.mode&sIFMT == sIFREG }

func currentUmask() uint32 { return 0 }

func renameFile(src, dst string) error { return os.Rename(src, dst) }

func chmodFile(name string, mode uint32) error { return os.Chmod(name, os.FileMode(mode&0o777)) }

func ignorePipeSignal() {}
