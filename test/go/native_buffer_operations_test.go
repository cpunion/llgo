package gotest

import (
	"slices"
	"testing"
)

//go:noinline
func copyBuffer[T any](dst, src []T) int {
	return copy(dst, src)
}

//go:noinline
func copyStringBuffer(dst []byte, src string) int {
	return copy(dst, src)
}

func TestNativeCopyBuffer(t *testing.T) {
	numbers := []int{1, 2, 3, 4}
	if n := copyBuffer(numbers[1:], numbers[:3]); n != 3 || !slices.Equal(numbers, []int{1, 1, 2, 3}) {
		t.Fatalf("overlapping copy returned %d, buffer %v", n, numbers)
	}
	if n := copyBuffer[byte](nil, nil); n != 0 {
		t.Fatalf("nil copy returned %d", n)
	}
	if n := copyBuffer(make([]struct{}, 3), make([]struct{}, 2)); n != 2 {
		t.Fatalf("zero-sized copy returned %d", n)
	}
	buf := make([]byte, 3, 8)
	if n := copyStringBuffer(buf, "abcdef"); n != len(buf) || string(buf) != "abc" {
		t.Fatalf("string copy returned %d, buffer %q", n, buf)
	}
}

//go:noinline
func sliceStringSigned(s string, low, high int64) string {
	return s[low:high]
}

//go:noinline
func sliceStringUnsigned(s string, low, high uint64) string {
	return s[low:high]
}

func TestNativeStringSliceBounds(t *testing.T) {
	if got := sliceStringSigned("abc", 1, 3); got != "bc" {
		t.Fatalf("string slice returned %q", got)
	}
	if got := sliceStringUnsigned("abc", 3, 3); got != "" {
		t.Fatalf("empty suffix returned %q", got)
	}
	expectFullSlicePanic(t, "runtime error: slice bounds out of range [-1:]", func() {
		_ = sliceStringSigned("abc", -1, 2)
	})
	expectFullSlicePanic(t, "runtime error: slice bounds out of range [3:2]", func() {
		_ = sliceStringSigned("abc", 3, 2)
	})
	expectFullSlicePanic(t, "runtime error: slice bounds out of range [:18446744073709551615] with length 3", func() {
		_ = sliceStringUnsigned("abc", 0, ^uint64(0))
	})
}
