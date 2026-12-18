//go:build !unix

package cli

import (
	"os"
	"os/exec"
)

func execReplace(argv0 string, argv, envv []string) error {
	c := exec.Command(argv0, argv[1:]...)
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Env = envv
	return c.Run()
}
