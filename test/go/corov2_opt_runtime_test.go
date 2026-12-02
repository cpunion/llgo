package gotest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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

func TestCoroV2Small4LongStringMiddleDiffAndLazySymtab(t *testing.T) {
	// Long (>16B) string keys sharing identical 8-byte prefix and 8-byte suffix
	// must NOT falsely match in small4 faststr lookup.
	k1 := "01234567AAAA89abcdef"
	k2 := "01234567BBBB89abcdef"
	k3 := "01234567CCCC89abcdef"
	m := map[string]int{k1: 11, k2: 22}
	if got, ok := m[k1]; !ok || got != 11 {
		t.Fatalf("m[k1] = (%d, %v), want (11, true)", got, ok)
	}
	if got, ok := m[k2]; !ok || got != 22 {
		t.Fatalf("m[k2] = (%d, %v), want (22, true)", got, ok)
	}
	if got, ok := m[k3]; ok || got != 0 {
		t.Fatalf("m[k3] = (%d, %v), want (0, false)", got, ok)
	}

	// Verify lazy compact PTRFREE runtimePCLineFrames resolves file, line, and function.
	pc, file, line, ok := runtime.Caller(0)
	if !ok || pc == 0 || line <= 0 || !strings.HasSuffix(file, "corov2_opt_runtime_test.go") {
		t.Fatalf("runtime.Caller(0) = (%#x, %q, %d, %v)", pc, file, line, ok)
	}
	fn := runtime.FuncForPC(pc)
	if fn == nil || !strings.Contains(fn.Name(), "TestCoroV2Small4LongStringMiddleDiffAndLazySymtab") {
		t.Fatalf("FuncForPC(%#x) = %v", pc, fn)
	}
	frames := runtime.CallersFrames([]uintptr{pc})
	fr, _ := frames.Next()
	if fr.Line <= 0 || !strings.HasSuffix(fr.File, "corov2_opt_runtime_test.go") {
		t.Fatalf("CallersFrames frame = %+v", fr)
	}
}

func TestCoroV2SyncPoolPeerStealAndColdPCLineTransition(t *testing.T) {
	// Verify sync.Pool cross-P stealing reuses pooled objects under GOMAXPROCS=4.
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	var created atomic.Int64
	pool := sync.Pool{
		New: func() any {
			created.Add(1)
			b := make([]byte, 64)
			return &b
		},
	}
	const workers = 8
	const iters = 200
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				p := pool.Get().(*[]byte)
				(*p)[0] = byte(id + i)
				runtime.Gosched()
				pool.Put(p)
			}
		}(w)
	}
	wg.Wait()
	if got := created.Load(); got <= 0 || got > workers*iters/2 {
		t.Fatalf("sync.Pool created %d objects across %d gets (expected strong reuse)", got, workers*iters)
	}

	// Exercise >32 runtime.Caller calls to verify seamless coldPCLineScan -> full table transition.
	var wantFile string
	var wantLine int
	for i := 0; i < 40; i++ {
		pc, file, line, ok := runtime.Caller(0)
		if !ok || pc == 0 || line <= 0 || !strings.HasSuffix(file, "corov2_opt_runtime_test.go") {
			t.Fatalf("iter %d runtime.Caller(0) = (%#x, %q, %d, %v)", i, pc, file, line, ok)
		}
		if i == 0 {
			wantFile, wantLine = file, line
		} else if file != wantFile || line != wantLine {
			t.Fatalf("iter %d Caller(0) = (%q, %d), want (%q, %d)", i, file, line, wantFile, wantLine)
		}
	}

	// Verify hint=4 map (8-slot contiguous fast path) handles 5+ string keys without data loss.
	hm := make(map[string][]string, 4)
	keys := []string{"Content-Type", "Content-Length", "User-Agent", "Accept-Encoding", "Host", "X-Req-Id"}
	for i, k := range keys {
		hm[k] = []string{fmt.Sprintf("v-%d", i)}
	}
	if len(hm) != len(keys) {
		t.Fatalf("len(hm) = %d, want %d", len(hm), len(keys))
	}
	for i, k := range keys {
		if got := hm[k]; len(got) != 1 || got[0] != fmt.Sprintf("v-%d", i) {
			t.Fatalf("hm[%q] = %v, want [v-%d]", k, got, i)
		}
	}
}

type suspendJSONValue struct {
	Val  int
	Gate chan struct{}
	Boom bool
}

func (s *suspendJSONValue) MarshalJSON() ([]byte, error) {
	if s.Gate != nil {
		<-s.Gate
	}
	if s.Boom {
		panic("marshal-boom")
	}
	return fmt.Appendf(nil, "%d", s.Val), nil
}

func (s *suspendJSONValue) UnmarshalJSON(b []byte) error {
	if s.Gate != nil {
		<-s.Gate
	}
	if s.Boom {
		panic("unmarshal-boom")
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	s.Val = n
	return nil
}

func TestCoroV2MultiCallOSRJSONSuspendPanicAndTimers(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	// 1. JSON Marshal/Unmarshal OSR sync, cold suspend, and panic-with-defer paths.
	gate := make(chan struct{})
	go func() {
		time.Sleep(2 * time.Millisecond)
		close(gate)
	}()
	v := &suspendJSONValue{Val: 42, Gate: gate}
	raw, err := json.Marshal(v)
	if err != nil || string(raw) != "42" {
		t.Fatalf("Marshal with suspend = (%q, %v), want (\"42\", nil)", raw, err)
	}

	gate2 := make(chan struct{})
	go func() {
		time.Sleep(2 * time.Millisecond)
		close(gate2)
	}()
	dst := &suspendJSONValue{Gate: gate2}
	if err := json.Unmarshal([]byte("99"), dst); err != nil || dst.Val != 99 {
		t.Fatalf("Unmarshal with suspend = (%d, %v), want (99, nil)", dst.Val, err)
	}

	func() {
		defer func() {
			r := recover()
			if r != "marshal-boom" {
				t.Fatalf("Marshal panic recover = %v, want marshal-boom", r)
			}
		}()
		_, _ = json.Marshal(&suspendJSONValue{Boom: true})
	}()

	func() {
		defer func() {
			r := recover()
			if r != "unmarshal-boom" {
				t.Fatalf("Unmarshal panic recover = %v, want unmarshal-boom", r)
			}
		}()
		_ = json.Unmarshal([]byte("7"), &suspendJSONValue{Boom: true})
	}()

	// Verify pooled encoder/decoder remain healthy after panic unwind.
	type frame struct {
		Seq int    `json:"seq"`
		Msg string `json:"msg"`
	}
	enc, err := json.Marshal(&frame{Seq: 7, Msg: "ok"})
	if err != nil {
		t.Fatalf("post-panic Marshal failed: %v", err)
	}
	var dec frame
	if err := json.Unmarshal(enc, &dec); err != nil || dec.Seq != 7 || dec.Msg != "ok" {
		t.Fatalf("post-panic Unmarshal = (%+v, %v), want ({7 ok}, nil)", dec, err)
	}

	// 2. Compact Go 1.23+ timeTimer: NewTimer / Reset / Stop / AfterFunc / WithTimeout under P=4.
	var afterCount atomic.Int32
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tm := time.NewTimer(time.Hour)
			for i := 0; i < 50; i++ {
				tm.Reset(time.Hour)
				if !tm.Stop() {
					t.Errorf("worker %d iter %d: Stop() = false on 1h timer", id, i)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				cancel()
				<-ctx.Done()
			}
			tm.Reset(time.Millisecond)
			<-tm.C
			af := time.AfterFunc(time.Millisecond, func() {
				afterCount.Add(1)
			})
			time.Sleep(10 * time.Millisecond)
			af.Stop()
		}(w)
	}
	wg.Wait()
	if got := afterCount.Load(); got != 8 {
		t.Fatalf("AfterFunc count = %d, want 8", got)
	}

	// 3. Lock-free MakeSliceAtomic: zero-init and GC safety under P=4.
	var swg sync.WaitGroup
	for w := 0; w < 4; w++ {
		swg.Add(1)
		go func(id int) {
			defer swg.Done()
			for i := 0; i < 200; i++ {
				sz := 16 + (i%8)*32
				b := make([]byte, sz)
				for j, v := range b {
					if v != 0 {
						t.Errorf("worker %d iter %d byte %d = %d, want 0", id, i, j, v)
						return
					}
					b[j] = byte(id + j)
				}
				if i%50 == 0 {
					runtime.GC()
				}
			}
		}(w)
	}
	swg.Wait()
}

func TestCoroV2Wave32ProcPinSmall4AndPollOSR(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	// 1. Concurrent atomic.Value.Store (exercises lock-free CoroV2 procPin).
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				var v atomic.Value
				v.Store(id*1000 + i)
				if got := v.Load().(int); got != id*1000+i {
					t.Errorf("atomic.Value.Load = %d, want %d", got, id*1000+i)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	// 2. Hint=4 map[string][]string (HTTP Header shape) stays valid at 4 entries
	// and promotes cleanly at 5+ entries.
	hdr := make(map[string][]string, 4)
	hdr["Host"] = []string{"localhost"}
	hdr["User-Agent"] = []string{"llgo-test"}
	hdr["Content-Type"] = []string{"application/json"}
	hdr["Content-Length"] = []string{"42"}
	if len(hdr) != 4 || hdr["Content-Type"][0] != "application/json" {
		t.Fatalf("hint=4 small4 header mismatch: %v", hdr)
	}
	hdr["X-Extra"] = []string{"promoted"}
	if len(hdr) != 5 || hdr["Host"][0] != "localhost" || hdr["X-Extra"][0] != "promoted" {
		t.Fatalf("promoted header mismatch: %v", hdr)
	}

	// 3. os.File Seek + Write + Read (exercises internal/poll FD.Read/FD.Seek OSR).
	f, err := os.CreateTemp("", "corov2-w32-poll-osr-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	path := f.Name()
	defer os.Remove(path)
	defer f.Close()

	payload := []byte("hello-corov2-wave32-fd-read-seek-osr")
	if n, err := f.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write = (%d, %v)", n, err)
	}
	if off, err := f.Seek(0, io.SeekStart); err != nil || off != 0 {
		t.Fatalf("Seek = (%d, %v)", off, err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(f, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("ReadFull got %q, want %q", got, payload)
	}
}

//go:noinline
func w33OSRStep(ch chan int, wait bool, v int) (int, error) {
	if wait {
		v += <-ch
	}
	return v + 1, nil
}

//go:noinline
func w33OSRTail(ch chan int, wait bool, v int) (int, error) {
	if wait {
		v += <-ch
	}
	return v * 2, nil
}

//go:noinline
func w33UserAcyclicMultiCall(ch chan int, w1, w2, w3 bool, base int) (int, error) {
	a, err := w33OSRStep(ch, w1, base)
	if err != nil {
		return 0, err
	}
	b, err := w33OSRStep(ch, w2, a)
	if err != nil {
		return 0, err
	}
	return w33OSRTail(ch, w3, b)
}

func TestCoroV2Wave33FastStrMapAndUserAcyclicOSR(t *testing.T) {
	// 1. Exercise leaf/tail-call mapaccessSmallFastStr across all length classes
	// (0, 1, 2, 3, 4, 5, 7, 8, 12, 16, 17, 32) on both small4 and 8-slot maps,
	// including deleted-slot tombstones and misses.
	checkMap := func(keys []string) {
		m := make(map[string]int, len(keys))
		for i, k := range keys {
			m[k] = i + 100
		}
		// Delete one key (if >= 3) to create an emptyOne tombstone before live keys.
		deleted := ""
		if len(keys) >= 3 {
			deleted = keys[1]
			delete(m, deleted)
		}
		for i, k := range keys {
			// Fresh heap copy prevents pointer-equality shortcut (ks == kstr).
			fresh := string([]byte(k))
			v1 := m[fresh]
			v2, ok := m[fresh]
			if k == deleted {
				if v1 != 0 || ok || v2 != 0 {
					t.Fatalf("deleted key %q: v1=%d v2=%d ok=%v", k, v1, v2, ok)
				}
				continue
			}
			want := i + 100
			if v1 != want || !ok || v2 != want {
				t.Fatalf("key %q (len=%d): v1=%d v2=%d ok=%v, want %d", k, len(k), v1, v2, ok, want)
			}
		}
		// Misses across every length class (skip any key present in this map).
		present := make(map[string]bool, len(keys))
		for _, k := range keys {
			if k != deleted {
				present[k] = true
			}
		}
		for _, miss := range []string{"", "z", "zz", "zzz", "zzzz", "zzzzz", "zzzzzzz", "zzzzzzzz", "zzzzzzzzzzzz", "0123456789abcdeZ", "0123456789abcdefZ"} {
			if present[miss] {
				continue
			}
			if v, ok := m[miss]; ok || v != 0 || m[miss] != 0 {
				t.Fatalf("miss key %q matched: v=%d ok=%v", miss, v, ok)
			}
		}
	}
	// small4 (<= 4 entries)
	checkMap([]string{"", "m", "id", "seq"})
	checkMap([]string{"side", "price", "symbol", "12345678"})
	// B=0 full 8-slot bucket (5..8 entries) covering 1..16B and >16B fallback
	checkMap([]string{"m", "k", "v", "p", "seq", "side", "symbol", "Content-Type"})
	checkMap([]string{"0123456789abcdef", "0123456789abcdefX", "01234567890123456789012345678901", "a", "ab", "abc"})

	// 2. User-package acyclic multi-call OSR: synchronous fast path and every
	// suspending call point (call 1, call 2, tail call 3).
	ch := make(chan int)
	if got, err := w33UserAcyclicMultiCall(ch, false, false, false, 10); err != nil || got != 24 {
		t.Fatalf("sync path = (%d, %v), want (24, nil)", got, err)
	}
	for _, tc := range []struct {
		w1, w2, w3 bool
		send       []int
		want       int
	}{
		{true, false, false, []int{5}, 34},
		{false, true, false, []int{7}, 38},
		{false, false, true, []int{9}, 42},
		{true, true, true, []int{3, 4, 5}, 48},
	} {
		done := make(chan int, 1)
		go func() {
			got, err := w33UserAcyclicMultiCall(ch, tc.w1, tc.w2, tc.w3, 10)
			if err != nil {
				done <- -1
				return
			}
			done <- got
		}()
		for _, v := range tc.send {
			ch <- v
		}
		if got := <-done; got != tc.want {
			t.Fatalf("suspend(%v,%v,%v) = %d, want %d", tc.w1, tc.w2, tc.w3, got, tc.want)
		}
	}
}

type w34PtrErr struct{ tag string }

func (e *w34PtrErr) Error() string { return e.tag }

func TestCoroV2Wave34FaceConcreteCmpAndNonblockIO(t *testing.T) {
	// 1. Concrete scalar & pointer interface equality edge cases.
	var nilErr error
	if nilErr == syscall.EINTR || !(nilErr != syscall.EINTR) {
		t.Fatal("nil error must not equal syscall.EINTR")
	}
	eintr := error(syscall.EINTR)
	eagain := error(syscall.EAGAIN)
	if eintr != syscall.EINTR || eintr == syscall.EAGAIN || eagain != syscall.EAGAIN {
		t.Fatal("syscall.Errno interface comparison mismatch")
	}
	var anyInt any = int(42)
	if anyInt != int(42) || anyInt == int(43) || anyInt == int64(42) {
		t.Fatal("int concrete interface comparison mismatch")
	}
	var nilPtr *w34PtrErr
	var typedNilErr error = nilPtr
	p1 := &w34PtrErr{tag: "a"}
	p2 := &w34PtrErr{tag: "b"}
	if typedNilErr == nil || typedNilErr != nilPtr || typedNilErr == p1 {
		t.Fatal("typed-nil pointer interface comparison mismatch")
	}
	if error(p1) != p1 || error(p1) == p2 || nilErr == nilPtr {
		t.Fatal("pointer interface comparison mismatch")
	}

	// 2. Non-blocking TCP pollable Read/Write path + concurrent EAGAIN wakeups.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()
	srvDone := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			srvDone <- err
			return
		}
		defer c.Close()
		buf := make([]byte, 128)
		for i := 0; i < 64; i++ {
			if _, err := io.ReadFull(c, buf); err != nil {
				srvDone <- err
				return
			}
			if _, err := c.Write(buf); err != nil {
				srvDone <- err
				return
			}
		}
		srvDone <- nil
	}()
	cc, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	defer cc.Close()
	tx := make([]byte, 128)
	rx := make([]byte, 128)
	for i := 0; i < 64; i++ {
		tx[0] = byte(i)
		tx[127] = byte(255 - i)
		if _, err := cc.Write(tx); err != nil {
			t.Fatalf("tcp write %d: %v", i, err)
		}
		if _, err := io.ReadFull(cc, rx); err != nil {
			t.Fatalf("tcp read %d: %v", i, err)
		}
		if rx[0] != tx[0] || rx[127] != tx[127] {
			t.Fatalf("tcp echo mismatch at %d", i)
		}
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("tcp server: %v", err)
	}

	// 3. Unpollable regular file Read/Write + lazy runtime.Callers/FuncForPC caches.
	f, err := os.CreateTemp(t.TempDir(), "w34io-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	defer f.Close()
	msg := []byte("wave34-unpollable-file-io")
	if n, err := f.Write(msg); err != nil || n != len(msg) {
		t.Fatalf("file Write = (%d, %v)", n, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("file Seek: %v", err)
	}
	got := make([]byte, len(msg))
	if n, err := io.ReadFull(f, got); err != nil || n != len(msg) || string(got) != string(msg) {
		t.Fatalf("file ReadFull = (%q, %v)", string(got), err)
	}
	pcs := make([]uintptr, 8)
	if n := runtime.Callers(1, pcs); n == 0 {
		t.Fatal("runtime.Callers returned 0")
	} else if fn := runtime.FuncForPC(pcs[0]); fn == nil || fn.Name() == "" {
		t.Fatalf("runtime.FuncForPC(%#x) returned nil/empty", pcs[0])
	}
}

func TestCoroV2Wave35AllocAtomicZAndFileIO(t *testing.T) {
	// 1. Stress per-P PTRFREE AllocAtomicZ across all small size classes (1..400 B)
	// across multiple goroutines and forced GC cycles to verify zero-init,
	// no premature sweeping of unpopped freelist nodes, and no object aliasing.
	const workers = 4
	const iters = 200
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			keep := make([][]byte, 0, 64)
			for i := 0; i < iters; i++ {
				sz := 1 + ((id*37 + i*19) % 400)
				b := make([]byte, sz)
				for j, v := range b {
					if v != 0 {
						errCh <- io.ErrShortBuffer
						return
					}
					b[j] = byte((id + i + j) & 0xff)
				}
				keep = append(keep, b)
				if len(keep) == 64 {
					runtime.GC()
					for k, kb := range keep {
						want0 := byte((id + (i - 63 + k)) & 0xff)
						if kb[0] != want0 {
							errCh <- io.ErrUnexpectedEOF
							return
						}
					}
					keep = keep[:0]
				}
			}
			errCh <- nil
		}(w)
	}
	for w := 0; w < workers; w++ {
		if err := <-errCh; err != nil {
			t.Fatalf("AllocAtomicZ stress failed: %v", err)
		}
	}

	// 2. Verify os.File Read/Write/Seek fast paths including non-zero Seek and
	// directory Seek returning EISDIR after ReadDir populates f.dirinfo.
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "w35file-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	payload := []byte("0123456789abcdef-wave35")
	if n, err := f.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write = (%d, %v)", n, err)
	}
	if off, err := f.Seek(10, io.SeekStart); err != nil || off != 10 {
		t.Fatalf("Seek(10) = (%d, %v)", off, err)
	}
	buf := make([]byte, len(payload)-10)
	if n, err := io.ReadFull(f, buf); err != nil || n != len(buf) || string(buf) != string(payload[10:]) {
		t.Fatalf("ReadFull after Seek(10) = (%q, %v)", string(buf), err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	df, err := os.Open(dir)
	if err != nil {
		t.Fatalf("Open dir: %v", err)
	}
	defer df.Close()
	if _, err := df.ReadDir(1); err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	// Seek(0, 0) on a directory clears cached dirinfo and succeeds.
	if off, err := df.Seek(0, io.SeekStart); err != nil || off != 0 {
		t.Fatalf("dir Seek(0) = (%d, %v)", off, err)
	}
}

// TestCoroV2StringRangeAndColdSectionStackTrace verifies Wave 36:
//  1. CoroV2 inline ASCII fast-path for range string matches Go UTF-8 decoding
//     across empty, pure ASCII, multi-byte UTF-8, and malformed byte sequences.
//  2. Cold-section (.osr/.susp/.destroy/init) functions preserve runtime.Callers,
//     FuncForPC, and panic/recover unwind semantics.
func TestCoroV2StringRangeAndColdSectionStackTrace(t *testing.T) {
	type step struct {
		idx int
		r   rune
	}
	cases := []struct {
		name string
		s    string
		want []step
	}{
		{"empty", "", nil},
		{"ascii", "aZ0!", []step{{0, 'a'}, {1, 'Z'}, {2, '0'}, {3, '!'}}},
		{"utf8_mixed", "aé中😀b", []step{
			{0, 'a'}, {1, 'é'}, {3, '中'}, {6, '😀'}, {10, 'b'},
		}},
		{"invalid_utf8", "x\xff\xc0\xafy\xe2\x82z", []step{
			{0, 'x'}, {1, '\uFFFD'}, {2, '\uFFFD'}, {3, '\uFFFD'},
			{4, 'y'}, {5, '\uFFFD'}, {6, '\uFFFD'}, {7, 'z'},
		}},
	}
	for _, tc := range cases {
		var got []step
		for i, r := range tc.s {
			got = append(got, step{i, r})
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%s: len=%d, want %d (%v vs %v)", tc.name, len(got), len(tc.want), got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%s[%d]: got %+v, want %+v", tc.name, i, got[i], tc.want[i])
			}
		}
	}

	// Suspend and resume across a channel, then inspect runtime.Callers and
	// verify panic/recover cleanup works through cold .destroy functions.
	ch := make(chan int, 1)
	done := make(chan string, 1)
	go func() {
		var recovered string
		defer func() {
			if r := recover(); r != nil {
				recovered = r.(string)
			}
			done <- recovered
		}()
		v := <-ch
		var pcs [8]uintptr
		n := runtime.Callers(1, pcs[:])
		if n == 0 {
			panic("empty Callers")
		}
		if fn := runtime.FuncForPC(pcs[0]); fn == nil || fn.Name() == "" {
			panic("nil FuncForPC")
		}
		if v == 7 {
			panic("wave36-unwind-ok")
		}
	}()
	ch <- 7
	if got := <-done; got != "wave36-unwind-ok" {
		t.Fatalf("recover through cold .destroy = %q, want %q", got, "wave36-unwind-ok")
	}
}
