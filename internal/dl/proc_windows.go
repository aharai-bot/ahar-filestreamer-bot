//go:build windows

package dl

import "os/exec"

func setGroup(*exec.Cmd) {}
