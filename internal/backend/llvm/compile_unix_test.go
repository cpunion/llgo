//go:build unix

package llvm

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestConfigureCompileAsmProcUnix(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	configureCompileAsmProc(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("expected Unix process-group SysProcAttr{Setpgid: true}, got %+v", cmd.SysProcAttr)
	}
	if cmd.Cancel == nil {
		t.Fatal("expected Unix Cancel hook for process-group termination")
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("unstarted cmd.Cancel() = %v, want os.ErrProcessDone", err)
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("cmd.Run(true): %v", err)
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("reaped cmd.Cancel() = %v, want os.ErrProcessDone", err)
	}
}
