// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.
// See LICENSES/Go-BSD-3-Clause.txt at this module root for license terms.

//go:build go1.26

//llgo:skipall
package sync

import (
	"sync/atomic"
	"unsafe"
)

type hashFunc func(unsafe.Pointer, uintptr) uintptr
type equalFunc func(unsafe.Pointer, unsafe.Pointer) bool

const (
	nChildrenLog2 = 4
	nChildren     = 1 << nChildrenLog2
)

type node[K comparable, V any] struct {
	isEntry bool
}

type indirect[K comparable, V any] struct {
	node[K, V]
	dead     atomic.Bool
	mu       Mutex
	parent   *indirect[K, V]
	children [nChildren]atomic.Pointer[node[K, V]]
}

type entry[K comparable, V any] struct {
	node[K, V]
	overflow atomic.Pointer[entry[K, V]]
	key      K
	value    V
}

// HashTrieMap is a lock-free-read compatibility implementation for llgo.
// Reads hit an immutable atomic read-only map snapshot in O(1) without locking
// (matching Go's read/dirty sync.Map design), while mutations serialize under mu.
type HashTrieMap[K comparable, V any] struct {
	// Keep the leading field layout compatible with the upstream type so
	// imported stdlib code that still selects these fields by index can build.
	inited   atomic.Uint32
	initMu   Mutex
	root     atomic.Pointer[indirect[K, V]]
	keyHash  hashFunc
	valEqual equalFunc
	seed     uintptr

	read   atomic.Pointer[hashTrieReadOnly[K, V]]
	mu     Mutex
	dirty  map[K]*hashTrieSlot[V]
	misses int
}

type hashTrieSlot[V any] struct {
	val atomic.Pointer[V]
}

type hashTrieReadOnly[K comparable, V any] struct {
	m       map[K]*hashTrieSlot[V]
	amended bool
}

type hashTrieEntry[K comparable, V any] struct {
	key   K
	value V
}

func (ht *HashTrieMap[K, V]) dirtyLocked() {
	if ht.dirty != nil {
		return
	}
	snap := ht.read.Load()
	if snap == nil {
		ht.dirty = make(map[K]*hashTrieSlot[V])
		ht.read.Store(&hashTrieReadOnly[K, V]{amended: true})
		return
	}
	ht.dirty = make(map[K]*hashTrieSlot[V], len(snap.m)+1)
	for k, slot := range snap.m {
		if slot.val.Load() != nil {
			ht.dirty[k] = slot
		}
	}
	if !snap.amended {
		ht.read.Store(&hashTrieReadOnly[K, V]{m: snap.m, amended: true})
	}
}

func (ht *HashTrieMap[K, V]) missLocked() {
	ht.misses++
	if ht.misses < len(ht.dirty) {
		return
	}
	ht.read.Store(&hashTrieReadOnly[K, V]{m: ht.dirty, amended: false})
	ht.dirty = nil
	ht.misses = 0
}

func (ht *HashTrieMap[K, V]) Load(key K) (value V, ok bool) {
	snap := ht.read.Load()
	if snap == nil {
		return
	}
	if slot, found := snap.m[key]; found {
		if p := slot.val.Load(); p != nil {
			return *p, true
		}
		return
	}
	if !snap.amended {
		return
	}
	return ht.loadSlow(key)
}

func (ht *HashTrieMap[K, V]) loadSlow(key K) (value V, ok bool) {
	ht.mu.Lock()
	snap := ht.read.Load()
	if snap != nil {
		if slot, found := snap.m[key]; found {
			ht.mu.Unlock()
			if p := slot.val.Load(); p != nil {
				return *p, true
			}
			return
		}
		if snap.amended && ht.dirty != nil {
			if slot, found := ht.dirty[key]; found {
				if p := slot.val.Load(); p != nil {
					value, ok = *p, true
				}
			}
			ht.missLocked()
		}
	}
	ht.mu.Unlock()
	return
}

func (ht *HashTrieMap[K, V]) LoadOrStore(key K, value V) (result V, loaded bool) {
	if snap := ht.read.Load(); snap != nil {
		if slot, found := snap.m[key]; found {
			if p := slot.val.Load(); p != nil {
				return *p, true
			}
		}
	}
	return ht.loadOrStoreSlow(key, value)
}

func (ht *HashTrieMap[K, V]) loadOrStoreSlow(key K, value V) (result V, loaded bool) {
	ht.mu.Lock()
	if snap := ht.read.Load(); snap != nil {
		if slot, found := snap.m[key]; found {
			if p := slot.val.Load(); p != nil {
				ht.mu.Unlock()
				return *p, true
			}
			v := value
			slot.val.Store(&v)
			if ht.dirty != nil {
				ht.dirty[key] = slot
			}
			ht.mu.Unlock()
			return value, false
		}
	}
	ht.dirtyLocked()
	if slot, found := ht.dirty[key]; found {
		if p := slot.val.Load(); p != nil {
			ht.mu.Unlock()
			return *p, true
		}
		v := value
		slot.val.Store(&v)
		ht.mu.Unlock()
		return value, false
	}
	slot := &hashTrieSlot[V]{}
	v := value
	slot.val.Store(&v)
	ht.dirty[key] = slot
	ht.mu.Unlock()
	return value, false
}

func (ht *HashTrieMap[K, V]) Store(key K, value V) {
	_, _ = ht.Swap(key, value)
}

func (ht *HashTrieMap[K, V]) Swap(key K, new V) (previous V, loaded bool) {
	ht.mu.Lock()
	if snap := ht.read.Load(); snap != nil {
		if slot, found := snap.m[key]; found {
			v := new
			old := slot.val.Swap(&v)
			if ht.dirty != nil {
				ht.dirty[key] = slot
			}
			ht.mu.Unlock()
			if old != nil {
				return *old, true
			}
			return
		}
	}
	ht.dirtyLocked()
	if slot, found := ht.dirty[key]; found {
		v := new
		old := slot.val.Swap(&v)
		ht.mu.Unlock()
		if old != nil {
			return *old, true
		}
		return
	}
	slot := &hashTrieSlot[V]{}
	v := new
	slot.val.Store(&v)
	ht.dirty[key] = slot
	ht.mu.Unlock()
	return
}

func (ht *HashTrieMap[K, V]) CompareAndSwap(key K, old, new V) bool {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	var slot *hashTrieSlot[V]
	if snap := ht.read.Load(); snap != nil {
		slot = snap.m[key]
	}
	if slot == nil && ht.dirty != nil {
		slot = ht.dirty[key]
	}
	if slot == nil {
		return false
	}
	cur := slot.val.Load()
	if cur == nil {
		return false
	}
	if !hashTrieValueEqual(*cur, old) {
		return false
	}
	v := new
	slot.val.Store(&v)
	return true
}

func (ht *HashTrieMap[K, V]) LoadAndDelete(key K) (value V, loaded bool) {
	ht.mu.Lock()
	if snap := ht.read.Load(); snap != nil {
		if slot, found := snap.m[key]; found {
			old := slot.val.Swap(nil)
			if ht.dirty != nil {
				delete(ht.dirty, key)
			}
			ht.mu.Unlock()
			if old != nil {
				return *old, true
			}
			return
		}
	}
	if ht.dirty != nil {
		if slot, found := ht.dirty[key]; found {
			old := slot.val.Swap(nil)
			delete(ht.dirty, key)
			ht.mu.Unlock()
			if old != nil {
				return *old, true
			}
			return
		}
	}
	ht.mu.Unlock()
	return
}

func (ht *HashTrieMap[K, V]) Delete(key K) {
	_, _ = ht.LoadAndDelete(key)
}

func (ht *HashTrieMap[K, V]) CompareAndDelete(key K, old V) bool {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	var slot *hashTrieSlot[V]
	inRead := false
	if snap := ht.read.Load(); snap != nil {
		if s, ok := snap.m[key]; ok {
			slot = s
			inRead = true
		}
	}
	if slot == nil && ht.dirty != nil {
		slot = ht.dirty[key]
	}
	if slot == nil {
		return false
	}
	cur := slot.val.Load()
	if cur == nil {
		return false
	}
	if !hashTrieValueEqual(*cur, old) {
		return false
	}
	slot.val.Store(nil)
	if !inRead || ht.dirty != nil {
		delete(ht.dirty, key)
	}
	return true
}

func (ht *HashTrieMap[K, V]) All() func(yield func(K, V) bool) {
	return func(yield func(K, V) bool) {
		entries := ht.snapshot()
		for _, entry := range entries {
			if !yield(entry.key, entry.value) {
				return
			}
		}
	}
}

func (ht *HashTrieMap[K, V]) Range(yield func(K, V) bool) {
	ht.All()(yield)
}

func (ht *HashTrieMap[K, V]) Clear() {
	ht.mu.Lock()
	ht.read.Store(&hashTrieReadOnly[K, V]{})
	ht.dirty = nil
	ht.misses = 0
	ht.mu.Unlock()
}

func (ht *HashTrieMap[K, V]) snapshot() []hashTrieEntry[K, V] {
	snap := ht.read.Load()
	if snap == nil {
		return nil
	}
	if snap.amended {
		ht.mu.Lock()
		snap = ht.read.Load()
		if snap != nil && snap.amended {
			snap = &hashTrieReadOnly[K, V]{m: ht.dirty, amended: false}
			ht.read.Store(snap)
			ht.dirty = nil
			ht.misses = 0
		}
		ht.mu.Unlock()
	}
	if snap == nil || len(snap.m) == 0 {
		return nil
	}
	entries := make([]hashTrieEntry[K, V], 0, len(snap.m))
	for k, slot := range snap.m {
		if p := slot.val.Load(); p != nil {
			entries = append(entries, hashTrieEntry[K, V]{key: k, value: *p})
		}
	}
	return entries
}

func hashTrieValueEqual[V any](a, b V) bool {
	// Match upstream sync.Map CompareAndSwap/CompareAndDelete behavior:
	// non-comparable values panic during equality comparison.
	return any(a) == any(b)
}
