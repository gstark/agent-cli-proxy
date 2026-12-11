//go:build !unix

package client

import (
	"os"
	"os/exec"
)

func execProcess(binaryPath string, argv []string, env []string) error {
	cmd := exec.Command(binaryPath, argv[1:]...)
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
