package main

import (
	"os"
	"syscall"
)

// held keeps the files open; a closed file loses its lock.
var held []*os.File

// lockFile makes sure only one repokeep writes to a backup folder.
// The kernel drops the lock when the process ends, so it can never go stale.
func lockFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return err
	}
	held = append(held, f)
	return nil
}
