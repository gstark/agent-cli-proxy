//go:build unix

package client

import "syscall"

func execProcess(binaryPath string, argv []string, env []string) error {
	return syscall.Exec(binaryPath, argv, env)
}
