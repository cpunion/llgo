package gotest

import "testing"

func addBorrowedScalar(values <-chan uint64, word *uint64, depth int) {
	if depth != 0 {
		addBorrowedScalar(values, word, depth-1)
		return
	}
	*word += <-values
}

func TestBorrowedScalarResetsAcrossIterationsAndSuspends(t *testing.T) {
	ch := make(chan uint64)
	go func() {
		for i := 0; i < 64; i++ {
			ch <- uint64(i + 1)
		}
	}()
	for i := 0; i < 64; i++ {
		var word uint64
		addBorrowedScalar(ch, &word, i%5)
		if want := uint64(i + 1); word != want {
			t.Fatalf("iteration %d received %d, want %d", i, word, want)
		}
	}
}
