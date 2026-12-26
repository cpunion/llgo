//go:build unix

package testrun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestRunWithETXTBSYRetry_TransientThenSuccess(t *testing.T) {
	t.Parallel()
	attempts := 0
	var sleeps []time.Duration
	err := runWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		if attempts <= 3 {
			return &os.PathError{Op: "fork/exec", Path: "/tmp/calc.test", Err: syscall.ETXTBSY}
		}
		return nil
	}, func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4", attempts)
	}
	wantSleeps := []time.Duration{
		2 * time.Millisecond,
		4 * time.Millisecond,
		8 * time.Millisecond,
	}
	if !slices.Equal(sleeps, wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
	}
}

func TestRunWithETXTBSYRetry_NonETXTBSYFailsImmediately(t *testing.T) {
	t.Parallel()
	attempts := 0
	sleepCalls := 0
	wantErr := &os.PathError{Op: "fork/exec", Path: "/tmp/missing.test", Err: syscall.ENOENT}
	err := runWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		return wantErr
	}, func(_ context.Context, _ time.Duration) error {
		sleepCalls++
		return nil
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	if sleepCalls != 0 {
		t.Fatalf("sleepCalls = %d, want 0", sleepCalls)
	}
}

func TestRunWithETXTBSYRetry_ExhaustsBoundedAttempts(t *testing.T) {
	t.Parallel()
	attempts := 0
	var sleeps []time.Duration
	err := runWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		return &os.PathError{Op: "fork/exec", Path: "/tmp/busy.test", Err: syscall.ETXTBSY}
	}, func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	})
	if !errors.Is(err, syscall.ETXTBSY) {
		t.Fatalf("err = %v, want syscall.ETXTBSY", err)
	}
	if attempts != etxtbsyMaxAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, etxtbsyMaxAttempts)
	}
	wantSleeps := []time.Duration{
		2 * time.Millisecond,
		4 * time.Millisecond,
		8 * time.Millisecond,
		16 * time.Millisecond,
		32 * time.Millisecond,
		64 * time.Millisecond,
		128 * time.Millisecond,
	}
	if !slices.Equal(sleeps, wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
	}
}

func TestRunWithETXTBSYRetry_RespectsContextCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	attempts := 0
	err := RunWithETXTBSYRetry(ctx, func() error {
		attempts++
		return &os.PathError{Op: "fork/exec", Path: "/tmp/busy.test", Err: syscall.ETXTBSY}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !errors.Is(err, syscall.ETXTBSY) {
		t.Fatalf("err = %v, want syscall.ETXTBSY", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestRunWithETXTBSYRetry_ExitErrorFailsImmediately(t *testing.T) {
	t.Parallel()
	attempts := 0
	sleepCalls := 0
	err := runWithETXTBSYRetry(context.Background(), func() error {
		attempts++
		return exec.Command("/bin/sh", "-c", "exit 1").Run()
	}, func(_ context.Context, _ time.Duration) error {
		sleepCalls++
		return nil
	})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("err = %v, want *exec.ExitError", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	if sleepCalls != 0 {
		t.Fatalf("sleepCalls = %d, want 0", sleepCalls)
	}
}
