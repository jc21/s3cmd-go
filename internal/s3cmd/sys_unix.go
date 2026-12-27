//go:build unix

package s3cmd

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

var errIsDir error = syscall.EISDIR

// statInfo is what is kept of a stat() call, with times in whole seconds.
type statInfo struct {
	mode                uint32 // st_mode, including the file type
	uid, gid            int
	size                int64
	atime, mtime, ctime int64
	dev, inode          uint64
}

func statFile(name string) (*statInfo, error) {
	var st unix.Stat_t
	path := deunicodise(name)
	for {
		err := unix.Stat(path, &st)
		if err == nil {
			break
		}
		if err != unix.EINTR {
			return nil, &os.PathError{Op: "stat", Path: name, Err: err}
		}
	}
	//nolint:unconvert // the types differ between platforms
	return &statInfo{
		mode: uint32(st.Mode), uid: int(st.Uid), gid: int(st.Gid), size: st.Size,
		atime: int64(st.Atim.Sec), mtime: int64(st.Mtim.Sec), ctime: int64(st.Ctim.Sec),
		dev: uint64(st.Dev), inode: uint64(st.Ino),
	}, nil
}

func (s *statInfo) isDir() bool     { return s.mode&unix.S_IFMT == unix.S_IFDIR }
func (s *statInfo) isRegular() bool { return s.mode&unix.S_IFMT == unix.S_IFREG }

func currentUmask() uint32 {
	old := unix.Umask(0)
	unix.Umask(old)
	return uint32(old) //nolint:gosec // at most 0o777
}

// renameFile replaces dst atomically. Unlike os.Rename it reports EISDIR when
// dst is a directory, which callers rely on.
func renameFile(src, dst string) error {
	if err := syscall.Rename(deunicodise(src), deunicodise(dst)); err != nil {
		return &os.PathError{Op: "rename", Path: src, Err: err}
	}
	return nil
}

// chmodFile sets all twelve permission bits.
func chmodFile(name string, mode uint32) error {
	if err := unix.Chmod(deunicodise(name), mode&0o7777); err != nil {
		return &os.PathError{Op: "chmod", Path: name, Err: err}
	}
	return nil
}

func ignorePipeSignal() { signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) }
