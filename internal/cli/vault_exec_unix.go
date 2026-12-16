//go:build unix

package cli

import (
	"os/exec"
	"syscall"
)

func execReplace(argv0 string, argv, envv []string) error {
	path, err := exec.LookPath(argv0)
	if err != nil {
		return err
	}
	return syscall.Exec(path, argv, envv)
}
