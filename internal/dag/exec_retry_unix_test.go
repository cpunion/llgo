//go:build unix

package dag_test

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/xgo-dev/llgo/internal/testrun"
)

func TestETXTBSYRetry_TransientThenSuccess(t *testing.T) {
	t.Parallel()
	attempts := 0
	err := testrun.RunWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		if attempts < 3 {
			return &os.PathError{Op: "fork/exec", Path: "/tmp/calc.test", Err: syscall.ETXTBSY}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWithETXTBSYRetry returned error: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestETXTBSYRetry_NonETXTBSYFailsImmediately(t *testing.T) {
	t.Parallel()
	attempts := 0
	wantErr := &os.PathError{Op: "fork/exec", Path: "/tmp/missing.test", Err: syscall.EACCES}
	err := testrun.RunWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}
