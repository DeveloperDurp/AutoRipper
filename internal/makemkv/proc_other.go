//go:build !linux

package makemkv

import "os/exec"

func configureProcessGroup(_ *exec.Cmd) {}
