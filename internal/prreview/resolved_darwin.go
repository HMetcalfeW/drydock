package prreview

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// resolvedPath returns the path the filesystem reports for an open directory. APFS and HFS+ fold
// names the caller did not spell exactly, such as a ligature in place of its letters.
func resolvedPath(dir *os.File) (string, error) {
	var buf [unix.PathMax]byte
	// x/sys/unix has no pointer-argument fcntl wrapper for F_GETPATH, and the libSystem wrapper it
	// offers takes an int, so the call goes through Syscall, which keeps the buffer alive.
	//nolint:gosec,staticcheck // The buffer is local and F_GETPATH writes at most PathMax bytes into it.
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, dir.Fd(), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", &os.PathError{Op: "fcntl F_GETPATH", Path: dir.Name(), Err: errno}
	}
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i]), nil
		}
	}
	return string(buf[:]), nil
}
