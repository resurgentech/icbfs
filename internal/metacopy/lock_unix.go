//go:build !windows

package metacopy

import (
	"os"
	"syscall"
)

// tryLock takes f's lock exclusively, failing at once when another
// process holds it (MC-6).
func tryLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func unlockFile(f *os.File) {
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
