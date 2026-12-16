//go:build darwin || linux || freebsd

package main

import (
	"os"
	"syscall"
)

func lockState(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
}
