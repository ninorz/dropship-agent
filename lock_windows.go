//go:build windows

package main

import (
	"syscall"
)

// renderLock: only one render at a time (Task Scheduler + the UI button). The file is opened with no sharing,
// so a second process cannot open it; Windows closes the handle if the process dies.
func renderLock() (func(), bool) {
	p, _ := syscall.UTF16PtrFromString(rootPath("render.lock"))
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, false
	}
	return func() { syscall.CloseHandle(h) }, true
}
