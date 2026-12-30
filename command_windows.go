package main

import (
	"context"
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// command évite qu'une console clignote à chaque appel de gh ou docker.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return cmd
}
