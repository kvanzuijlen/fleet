//go:build !unix

package transport

import "os/exec"

func configureExecProcessGroup(*exec.Cmd) {}
