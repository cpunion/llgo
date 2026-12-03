package x509_test

import (
	"crypto/x509"
	"fmt"
	"runtime"
	"sync"
	"testing"
)

type sysRootNode struct {
	id   int
	tag  string
	next *sysRootNode
}

var (
	sysRootGlobalHead *sysRootNode
	sysRootGlobalMap  map[string]*sysRootNode
)

// TestGlobalRootsSurviveGCWithSystemFrameworks verifies that excluding Apple
// dyld-shared-cache system framework segments from BDWGC static roots on Darwin
// preserves all main-executable package globals, maps, sync.Map entries, and
// goroutine-held pointers across repeated GC cycles even when system frameworks
// (CoreFoundation / Security via crypto/x509) are linked in.
func TestGlobalRootsSurviveGCWithSystemFrameworks(t *testing.T) {
	// Ensure crypto/x509 (which links Security/CoreFoundation on Darwin) is live.
	pool := x509.NewCertPool()
	if pool == nil {
		t.Fatal("NewCertPool returned nil")
	}

	sysRootGlobalMap = make(map[string]*sysRootNode, 64)
	var head *sysRootNode
	var sm sync.Map
	for i := 0; i < 64; i++ {
		n := &sysRootNode{
			id:   i,
			tag:  fmt.Sprintf("node-%03d", i),
			next: head,
		}
		head = n
		sysRootGlobalMap[n.tag] = n
		sm.Store(i, n)
	}
	sysRootGlobalHead = head

	// Churn heap allocations and force repeated GC cycles across goroutines.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for iter := 0; iter < 16; iter++ {
				garbage := make([][]byte, 64)
				for j := range garbage {
					garbage[j] = make([]byte, 1024)
					garbage[j][0] = byte(gid + iter + j)
				}
				runtime.GC()
			}
		}(g)
	}
	wg.Wait()
	runtime.GC()

	// Verify linked list rooted solely in package global survived intact.
	cnt := 0
	for cur := sysRootGlobalHead; cur != nil; cur = cur.next {
		wantID := 63 - cnt
		wantTag := fmt.Sprintf("node-%03d", wantID)
		if cur.id != wantID || cur.tag != wantTag {
			t.Fatalf("corrupted global list node at %d: got (%d, %q), want (%d, %q)", cnt, cur.id, cur.tag, wantID, wantTag)
		}
		if got := sysRootGlobalMap[wantTag]; got != cur {
			t.Fatalf("global map mismatch for %s: got %p, want %p", wantTag, got, cur)
		}
		if v, ok := sm.Load(wantID); !ok || v.(*sysRootNode) != cur {
			t.Fatalf("sync.Map mismatch for %d", wantID)
		}
		cnt++
	}
	if cnt != 64 {
		t.Fatalf("expected 64 global nodes, got %d", cnt)
	}
	sysRootGlobalHead = nil
	sysRootGlobalMap = nil
}
