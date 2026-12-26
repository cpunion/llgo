package testrun

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

const (
	etxtbsyMaxAttempts = 8
	etxtbsyBaseBackoff = 2 * time.Millisecond
)

// RunWithETXTBSYRetry runs fn and retries transient Unix ETXTBSY ("text file
// busy") errors caused by concurrent fork/exec races on newly written binaries
// (golang/go#22315). Each attempt must build a fresh *exec.Cmd and reset any
// output buffers; non-ETXTBSY errors (including *exec.ExitError once the child
// has started) return immediately.
func RunWithETXTBSYRetry(ctx context.Context, fn func() error) error {
	return runWithETXTBSYRetry(ctx, fn, sleepWithContext)
}

func runWithETXTBSYRetry(
	ctx context.Context,
	fn func() error,
	sleep func(context.Context, time.Duration) error,
) error {
	backoff := etxtbsyBaseBackoff
	var err error
	for attempt := 0; attempt < etxtbsyMaxAttempts; attempt++ {
		err = fn()
		if err == nil {
			return nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) || !isETXTBSY(err) {
			return err
		}
		if attempt == etxtbsyMaxAttempts-1 {
			break
		}
		if serr := sleep(ctx, backoff); serr != nil {
			return errors.Join(err, serr)
		}
		backoff *= 2
	}
	return err
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		time.Sleep(d)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
