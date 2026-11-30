package gotest

import "testing"

func mutateAndCheckCopy(b []byte) (int, bool) {
	if len(b) != 0 {
		b[0] ^= 0xff
	}
	return len(b), b != nil && cap(b) >= len(b)
}

func copyShortStringBetweenSuspensions(s string, ready <-chan struct{}) (int, bool) {
	<-ready
	n, valid := mutateAndCheckCopy([]byte(s))
	<-ready
	return n, valid
}

func TestCoroShortStringCopyRetainsWritableSnapshot(t *testing.T) {
	for _, s := range []string{"", "a", "世界", "1234567890abcdef", "1234567890abcdefg"} {
		ch := make(chan struct{})
		go func() {
			ch <- struct{}{}
			ch <- struct{}{}
		}()
		var first byte
		if len(s) != 0 {
			first = s[0]
		}
		if n, valid := copyShortStringBetweenSuspensions(s, ch); n != len(s) || !valid {
			t.Fatalf("invalid conversion of %q: length %d, valid %v", s, n, valid)
		}
		if len(s) != 0 && s[0] != first {
			t.Fatalf("a mutable byte copy changed its source string: %q", s)
		}
	}
}
