//go:build !windows

package main

import (
	"os"
	"syscall"
)

// renderLock: only one render at a time; the OS drops the lock if the process dies.
func renderLock() (func(), bool) {
	f, err := os.OpenFile(rootPath("render.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, false
	}
	return func() { f.Close() }, true
}
