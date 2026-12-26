//go:build unix

package llvm

import (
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
}
