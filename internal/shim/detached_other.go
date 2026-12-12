//go:build !unix

package shim

import (
	"errors"
	"syscall"
)

var errDetachedUnsupported = errors.New("detached steps are not supported on this platform")

// ExecDetached is only supported on unix platforms.
func ExecDetached(dir string, attachOnly bool, argv []string) error {
	return errDetachedUnsupported
}

// PrepareStepsDir is only supported on unix platforms.
func PrepareStepsDir(dir string) error { return errDetachedUnsupported }

// LockToolsDir is only supported on unix platforms.
func LockToolsDir(dir string) (bool, error) { return false, errDetachedUnsupported }

// Supervise is only supported on unix platforms.
func Supervise(dir string, argv []string) int { return 1 }

// Signal is only supported on unix platforms.
func Signal(dir string, sig syscall.Signal) error { return errDetachedUnsupported }

// pidAlive is unsupported off unix; assume alive so nothing is reported dead.
func pidAlive(pid int) bool { return true }
