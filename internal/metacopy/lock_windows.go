//go:build windows

package metacopy

import (
	"os"

	"golang.org/x/sys/windows"
)

// tryLock takes f's lock exclusively, failing at once when another
// process holds it (MC-6): LockFileEx on the file's first byte.
func tryLock(f *os.File) error {
	ol := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
}

func unlockFile(f *os.File) {
	ol := new(windows.Overlapped)
	windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
}
