package gotest

import (
	"fmt"
	"maps"
	"testing"
)

type directKeyIface interface {
	keyID() int
}

type directPtrKey struct{ id int }

func (k *directPtrKey) keyID() int { return k.id }

type largeStructKey struct {
	a, b, c int64
}

func (k largeStructKey) keyID() int { return int(k.a + k.b + k.c) }

func TestCoroV2Small4MapAndPromote(t *testing.T) {
	// 1. String map: empty -> small4 (1..4) -> overwrite -> delete -> reinsert -> promote (>4).
	ms := make(map[string]int)
	if v, ok := ms["missing"]; ok || v != 0 {
		t.Fatalf("empty map lookup = (%d, %v)", v, ok)
	}
	ms["alpha"] = 1
	ms["beta"] = 2
	ms["gamma"] = 3
	ms["delta"] = 4
	ms["beta"] = 20
	if ms["beta"] != 20 || len(ms) != 4 {
		t.Fatalf("small4 overwrite failed: beta=%d len=%d", ms["beta"], len(ms))
	}
	delete(ms, "gamma")
	if _, ok := ms["gamma"]; ok || len(ms) != 3 {
		t.Fatalf("small4 delete failed: len=%d", len(ms))
	}
	ms["epsilon"] = 5
	// 5th distinct key promotes small4 -> B=0 bucket and must recompute real tophash!
	ms["zeta"] = 6
	ms["eta"] = 7
	ms["theta"] = 8
	ms["iota"] = 9 // grows past B=0 -> B=1
	want := map[string]int{
		"alpha": 1, "beta": 20, "delta": 4, "epsilon": 5,
		"zeta": 6, "eta": 7, "theta": 8, "iota": 9,
	}
	for k, wv := range want {
		if got, ok := ms[k]; !ok || got != wv {
			t.Fatalf("post-promote lookup %q = (%d, %v), want (%d, true)", k, got, ok, wv)
		}
	}
	if len(ms) != len(want) {
		t.Fatalf("len(ms) = %d, want %d", len(ms), len(want))
	}

	// Verify iteration and clone on small4, B=0, and B>0.
	small := map[string]int{"a": 1, "b": 2, "c": 3}
	cloned := maps.Clone(small)
	if len(cloned) != 3 || cloned["a"] != 1 || cloned["b"] != 2 || cloned["c"] != 3 {
		t.Fatalf("small4 clone mismatch: %v", cloned)
	}
	// Promote during iteration of small4.
	seen := make(map[string]int)
	promoted := false
	for k, v := range small {
		seen[k] = v
		if !promoted {
			promoted = true
			small["d"] = 4
			small["e"] = 5
			small["f"] = 6
		}
	}
	for _, k := range []string{"a", "b", "c"} {
		if _, ok := seen[k]; !ok {
			t.Fatalf("missing pre-existing key %q during small4 promote-in-iter", k)
		}
	}
	if small["e"] != 5 || small["f"] != 6 {
		t.Fatalf("keys inserted during small4 iteration missing: %v", small)
	}

	clear(small)
	if len(small) != 0 {
		t.Fatalf("clear failed: len=%d", len(small))
	}
	small["fresh"] = 42
	if small["fresh"] != 42 {
		t.Fatalf("post-clear insert failed: %v", small)
	}

	// 2. Non-string generic map (int keys): small4 -> promote -> B>0.
	mi := make(map[int]int)
	for i := 1; i <= 32; i++ {
		mi[i] = i * 10
	}
	for i := 1; i <= 32; i++ {
		if mi[i] != i*10 {
			t.Fatalf("mi[%d] = %d, want %d", i, mi[i], i*10)
		}
	}
}

func TestCoroV2DirectIfaceMapKeys(t *testing.T) {
	// Test both eface (map[any]int) and non-empty iface (map[directKeyIface]int)
	// across small4, B=0, and B>0 tables, including nil, direct ptr, and indirect struct keys.
	ma := make(map[any]int)
	mi := make(map[directKeyIface]int)
	ptrs := make([]*directPtrKey, 16)
	for i := range ptrs {
		ptrs[i] = &directPtrKey{id: i + 1}
		ma[ptrs[i]] = i + 100
		mi[ptrs[i]] = i + 200
	}
	ma[nil] = 999
	mi[nil] = 888
	lk := largeStructKey{a: 1, b: 2, c: 3}
	ma[lk] = 777
	mi[lk] = 666

	if ma[nil] != 999 || mi[nil] != 888 {
		t.Fatalf("nil iface key lookup failed: ma=%d mi=%d", ma[nil], mi[nil])
	}
	if ma[lk] != 777 || mi[lk] != 666 {
		t.Fatalf("indirect struct iface key lookup failed: ma=%d mi=%d", ma[lk], mi[lk])
	}
	for i, p := range ptrs {
		if got, ok := ma[p]; !ok || got != i+100 {
			t.Fatalf("ma[ptrs[%d]] = (%d, %v), want (%d, true)", i, got, ok, i+100)
		}
		if got, ok := mi[p]; !ok || got != i+200 {
			t.Fatalf("mi[ptrs[%d]] = (%d, %v), want (%d, true)", i, got, ok, i+200)
		}
	}

	// Uncomparable key lookup in map[any]int must still panic even on small4 maps!
	smallAny := map[any]int{ptrs[0]: 1}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic indexing small4 map[any]int with uncomparable slice key")
			}
		}()
		var uncmp any = []int{1, 2}
		_ = smallAny[uncmp]
	}()
}

type ctorBox struct {
	a int
	b int
	s string
}

func newCtorBox(a int, s string) *ctorBox {
	return &ctorBox{a: a, s: s}
}

//go:noinline
func readOnlyVarargs(xs ...int) int {
	sum := 0
	for _, x := range xs {
		sum += x
	}
	return sum
}

//go:noinline
func mutateVarargs(xs ...int) int {
	xs[0] += 10
	return xs[0]
}

func TestCoroV2CtorInlineConstVarargsAndAllocSizes(t *testing.T) {
	// Single-alloc ctor in a loop: b.b MUST be zero-initialized on every iteration!
	total := 0
	for i := 1; i <= 10; i++ {
		b := newCtorBox(i, "hi")
		if b.b != 0 {
			t.Fatalf("iter %d: ctorBox.b was not zero-initialized: %d", i, b.b)
		}
		b.b = i * 100
		total += b.a + b.b + len(b.s)
	}
	if total != 55+5500+20 {
		t.Fatalf("loop ctor total = %d, want %d", total, 55+5500+20)
	}

	// Static const varargs vs mutated varargs across repeated calls.
	for i := 0; i < 5; i++ {
		if got := readOnlyVarargs(1, 2, 3, 4); got != 10 {
			t.Fatalf("readOnlyVarargs = %d, want 10", got)
		}
		if got := mutateVarargs(1, 2, 3); got != 11 {
			t.Fatalf("iter %d: mutateVarargs = %d, want 11 (backing array must not be shared across calls)", i, got)
		}
	}

	// Exercise per-P AllocU LUT and AllocAtomicU/Z bump slab across sizes 1..512.
	bufs := make([][]byte, 0, 128)
	for sz := 1; sz <= 512; sz += 7 {
		b := make([]byte, sz)
		for j := range b {
			b[j] = byte(sz + j)
		}
		bufs = append(bufs, b)
	}
	idx := 0
	for sz := 1; sz <= 512; sz += 7 {
		b := bufs[idx]
		idx++
		for j := range b {
			if b[j] != byte(sz+j) {
				t.Fatalf("corrupted alloc of size %d at byte %d: got %d, want %d", sz, j, b[j], byte(sz+j))
			}
		}
	}

	// Defer without recover vs defer with recover.
	ch := make(chan int, 2)
	var recVal any
	func() {
		defer func() {
			ch <- 1
			recVal = recover()
		}()
		defer func() {
			ch <- 2
		}()
		panic("boom")
	}()
	if fmt.Sprint(recVal) != "boom" || <-ch != 2 || <-ch != 1 {
		t.Fatalf("defer/recover mismatch: recVal=%v", recVal)
	}
}
