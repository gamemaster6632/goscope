//go:build windows

package adapter

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

const (
	winLockfileFailImmediately = 0x00000001
	winLockfileExclusiveLock   = 0x00000002
	winErrSharingViolation     = syscall.Errno(32)
	winErrLockViolation        = syscall.Errno(33)
)

func lockFile(f *os.File) error {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	lockFileEx := kernel32.NewProc("LockFileEx")
	var ol syscall.Overlapped
	r1, _, callErr := lockFileEx.Call(
		f.Fd(),
		uintptr(winLockfileExclusiveLock|winLockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 != 0 {
		return nil
	}
	if errors.Is(callErr, winErrLockViolation) || errors.Is(callErr, winErrSharingViolation) {
		return ErrLocked
	}
	return callErr
}

func unlockFile(f *os.File) error {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	unlockFileEx := kernel32.NewProc("UnlockFileEx")
	var ol syscall.Overlapped
	r1, _, callErr := unlockFileEx.Call(
		f.Fd(),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 != 0 {
		return nil
	}
	return callErr
}
