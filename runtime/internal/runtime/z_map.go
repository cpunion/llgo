/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/runtime/internal/runtime/goarch"
)

// Map represents a Go map.
type Map = hmap
type maptype = abi.MapType
type arraytype = abi.ArrayType
type structtype = abi.StructType

type slice struct {
	array unsafe.Pointer
	len   int
	cap   int
}

func typedmemmove(typ *_type, dst, src unsafe.Pointer) {
	Typedmemmove(typ, dst, src)
}

// MakeSmallMap creates a new small map.
func MakeSmallMap() *Map {
	return makemap_small()
}

func MakeMap(t *maptype, hint int) *hmap {
	return makemap(t, hint, nil)
}

func MapAssign(t *maptype, h *Map, key unsafe.Pointer) unsafe.Pointer {
	return mapassign(t, h, key)
}

func MapAccess1(t *maptype, h *hmap, key unsafe.Pointer) unsafe.Pointer {
	return mapaccess1(t, h, key)
}

func MapAccess2(t *maptype, h *hmap, key unsafe.Pointer) (unsafe.Pointer, bool) {
	return mapaccess2(t, h, key)
}

func MapAccess1Fat(t *maptype, h *hmap, key, zero unsafe.Pointer) unsafe.Pointer {
	return mapaccess1_fat(t, h, key, zero)
}

func MapAccess2Fat(t *maptype, h *hmap, key, zero unsafe.Pointer) (unsafe.Pointer, bool) {
	return mapaccess2_fat(t, h, key, zero)
}

func MapDelete(t *maptype, h *hmap, key unsafe.Pointer) {
	mapdelete(t, h, key)
}

func MapAccess1Fast32(t *maptype, h *hmap, key uint32) unsafe.Pointer {
	return mapaccess1_fast32(t, h, key)
}

func MapAccess2Fast32(t *maptype, h *hmap, key uint32) (unsafe.Pointer, bool) {
	return mapaccess2_fast32(t, h, key)
}

func MapAssignFast32(t *maptype, h *hmap, key uint32) unsafe.Pointer {
	return mapassign_fast32(t, h, key)
}

func MapAssignFast32Ptr(t *maptype, h *hmap, key unsafe.Pointer) unsafe.Pointer {
	return mapassign_fast32ptr(t, h, key)
}

func MapDeleteFast32(t *maptype, h *hmap, key uint32) {
	mapdelete_fast32(t, h, key)
}

func MapAccess1Fast64(t *maptype, h *hmap, key uint64) unsafe.Pointer {
	return mapaccess1_fast64(t, h, key)
}

func MapAccess2Fast64(t *maptype, h *hmap, key uint64) (unsafe.Pointer, bool) {
	return mapaccess2_fast64(t, h, key)
}

func MapAssignFast64(t *maptype, h *hmap, key uint64) unsafe.Pointer {
	return mapassign_fast64(t, h, key)
}

func MapAssignFast64Ptr(t *maptype, h *hmap, key unsafe.Pointer) unsafe.Pointer {
	return mapassign_fast64ptr(t, h, key)
}

func MapDeleteFast64(t *maptype, h *hmap, key uint64) {
	mapdelete_fast64(t, h, key)
}

// mapaccessSmallFastStr searches a single-bucket (h.B == 0) string map for a
// short key (n <= 16). Returning a single pointer (&zeroVal[0] on miss) lets
// MapAccess1FastStr tail-call directly with zero stack frame; keeping this
// helper free of calls (no memequal) lets LLVM compile it without spilling
// callee-saved registers, and loading all 8 tophash bytes once eliminates
// per-slot bounds/nil checks.
func mapaccessSmallFastStr(t *maptype, b *bmap, kstr unsafe.Pointer, n uintptr, cnt uintptr) unsafe.Pointer {
	elemBase := dataOffset + cnt*2*goarch.PtrSize
	tops := readUnaligned64(unsafe.Pointer(b))
	if goarch.BigEndian {
		tops = (tops&0xff)<<56 | (tops&0xff00)<<40 | (tops&0xff0000)<<24 | (tops&0xff000000)<<8 |
			(tops>>8)&0xff000000 | (tops>>24)&0xff0000 | (tops>>40)&0xff00 | (tops>>56)&0xff
	}
	if n >= 4 {
		if n >= 8 {
			tailOff := n - 8
			kw0 := readUnaligned64(kstr)
			kw1 := readUnaligned64(add(kstr, tailOff))
			for i, kptr := uintptr(0), b.keys(); i < cnt; i, kptr = i+1, add(kptr, 2*goarch.PtrSize) {
				top := byte(tops)
				tops >>= 8
				if top < minTopHash {
					if top == emptyRest {
						break
					}
					continue
				}
				k := (*stringStruct)(kptr)
				if uintptr(k.len) != n {
					continue
				}
				ks := k.str
				if ks == kstr || (readUnaligned64(ks) == kw0 && readUnaligned64(add(ks, tailOff)) == kw1) {
					return add(unsafe.Pointer(b), elemBase+i*uintptr(t.ValueSize))
				}
			}
			return unsafe.Pointer(&zeroVal[0])
		}
		tailOff := n - 4
		kw0 := readUnaligned32(kstr)
		kw1 := readUnaligned32(add(kstr, tailOff))
		for i, kptr := uintptr(0), b.keys(); i < cnt; i, kptr = i+1, add(kptr, 2*goarch.PtrSize) {
			top := byte(tops)
			tops >>= 8
			if top < minTopHash {
				if top == emptyRest {
					break
				}
				continue
			}
			k := (*stringStruct)(kptr)
			if uintptr(k.len) != n {
				continue
			}
			ks := k.str
			if ks == kstr || (readUnaligned32(ks) == kw0 && readUnaligned32(add(ks, tailOff)) == kw1) {
				return add(unsafe.Pointer(b), elemBase+i*uintptr(t.ValueSize))
			}
		}
		return unsafe.Pointer(&zeroVal[0])
	}
	if n == 1 {
		kb0 := *(*byte)(kstr)
		for i, kptr := uintptr(0), b.keys(); i < cnt; i, kptr = i+1, add(kptr, 2*goarch.PtrSize) {
			top := byte(tops)
			tops >>= 8
			if top < minTopHash {
				if top == emptyRest {
					break
				}
				continue
			}
			k := (*stringStruct)(kptr)
			if uintptr(k.len) != 1 {
				continue
			}
			ks := k.str
			if ks == kstr || *(*byte)(ks) == kb0 {
				return add(unsafe.Pointer(b), elemBase+i*uintptr(t.ValueSize))
			}
		}
		return unsafe.Pointer(&zeroVal[0])
	}
	if n > 0 {
		lastOff := n - 1
		kb0 := *(*byte)(kstr)
		kbLast := *(*byte)(add(kstr, lastOff))
		kbMid := *(*byte)(add(kstr, 1))
		for i, kptr := uintptr(0), b.keys(); i < cnt; i, kptr = i+1, add(kptr, 2*goarch.PtrSize) {
			top := byte(tops)
			tops >>= 8
			if top < minTopHash {
				if top == emptyRest {
					break
				}
				continue
			}
			k := (*stringStruct)(kptr)
			if uintptr(k.len) != n {
				continue
			}
			ks := k.str
			if ks == kstr || (*(*byte)(ks) == kb0 && *(*byte)(add(ks, lastOff)) == kbLast && *(*byte)(add(ks, 1)) == kbMid) {
				return add(unsafe.Pointer(b), elemBase+i*uintptr(t.ValueSize))
			}
		}
		return unsafe.Pointer(&zeroVal[0])
	}
	for i, kptr := uintptr(0), b.keys(); i < cnt; i, kptr = i+1, add(kptr, 2*goarch.PtrSize) {
		top := byte(tops)
		tops >>= 8
		if top < minTopHash {
			if top == emptyRest {
				break
			}
			continue
		}
		if (*stringStruct)(kptr).len == 0 {
			return add(unsafe.Pointer(b), elemBase+i*uintptr(t.ValueSize))
		}
	}
	return unsafe.Pointer(&zeroVal[0])
}

func MapAccess1FastStr(t *maptype, h *hmap, ky string) unsafe.Pointer {
	if h == nil || h.count == 0 {
		return unsafe.Pointer(&zeroVal[0])
	}
	if h.flags&hashWriting == 0 && h.B == 0 {
		key := stringStructOf(&ky)
		if uintptr(key.len) <= 16 {
			cnt := uintptr(abi.MapBucketCount)
			if h.flags&small4 != 0 {
				cnt = small4BucketCnt
			}
			return mapaccessSmallFastStr(t, (*bmap)(h.buckets), key.str, uintptr(key.len), cnt)
		}
	}
	return mapaccess1_faststr(t, h, ky)
}

func MapAccess2FastStr(t *maptype, h *hmap, ky string) (unsafe.Pointer, bool) {
	if h == nil || h.count == 0 {
		return unsafe.Pointer(&zeroVal[0]), false
	}
	if h.flags&hashWriting == 0 && h.B == 0 {
		key := stringStructOf(&ky)
		if uintptr(key.len) <= 16 {
			cnt := uintptr(abi.MapBucketCount)
			if h.flags&small4 != 0 {
				cnt = small4BucketCnt
			}
			v := mapaccessSmallFastStr(t, (*bmap)(h.buckets), key.str, uintptr(key.len), cnt)
			return v, v != unsafe.Pointer(&zeroVal[0])
		}
	}
	return mapaccess2_faststr(t, h, ky)
}

func MapAssignFastStr(t *maptype, h *hmap, key string) unsafe.Pointer {
	return mapassign_faststr(t, h, key)
}

func MapDeleteFastStr(t *maptype, h *hmap, key string) {
	mapdelete_faststr(t, h, key)
}

func MapClear(t *maptype, h *hmap) {
	mapclear(t, h)
}

type llgoMapIter struct {
	hiter
	// ready reports whether hiter.key/elem is still waiting to be yielded.
	// Advancing is delayed until the next call so mutation after yield can stop
	// iteration before mapiternext touches cleared map state.
	ready bool
}

// MapIter is exported for compiler stack-allocated map range iterators.
type MapIter = llgoMapIter

func InitMapIter(t *maptype, h *hmap, it *llgoMapIter) *llgoMapIter {
	if h == nil || h.count == 0 {
		it.h = nil
		it.key = nil
		it.elem = nil
		it.ready = true
		return it
	}
	if h.flags&small4 != 0 {
		it.key = nil
		it.elem = nil
		it.t = t
		it.h = h
		it.buckets = h.buckets
		it.bptr = (*bmap)(h.buckets)
		it.overflow = nil
		it.oldoverflow = nil
		it.startBucket = 0
		it.offset = uint8(fastrand()) & (small4BucketCnt - 1)
		it.wrapped = false
		it.B = small4IterB
		it.i = 0
		it.bucket = 0
		it.checkBucket = noCheck
		if old := h.flags; old&(iterator|oldIterator) != iterator|oldIterator {
			atomicOr8(&h.flags, iterator|oldIterator)
		}
		it.ready = false
		return it
	}
	if h.B == 0 && h.oldbuckets == nil && t.Bucket.PtrBytes != 0 {
		it.key = nil
		it.elem = nil
		it.t = t
		it.h = h
		it.buckets = h.buckets
		it.bptr = (*bmap)(h.buckets)
		it.overflow = nil
		it.oldoverflow = nil
		it.startBucket = 0
		it.offset = uint8(fastrand()) & (bucketCnt - 1)
		it.wrapped = false
		it.B = 0
		it.i = 0
		it.bucket = 0
		it.checkBucket = noCheck
		if old := h.flags; old&(iterator|oldIterator) != iterator|oldIterator {
			atomicOr8(&h.flags, iterator|oldIterator)
		}
		it.ready = false
		return it
	}
	*it = llgoMapIter{}
	mapiterinit(t, h, &it.hiter)
	it.ready = true
	return it
}

func NewMapIter(t *maptype, h *hmap) *llgoMapIter {
	var it llgoMapIter
	mapiterinit(t, h, &it.hiter)
	it.ready = true
	return &it
}

func MapIterNext(it *llgoMapIter) (ok bool, k unsafe.Pointer, v unsafe.Pointer) {
	h := it.h
	if h == nil || h.count == 0 {
		it.key = nil
		it.elem = nil
		return
	}
	if !it.ready {
		b := it.bptr
		if b != nil && it.checkBucket == noCheck && h.flags&hashWriting == 0 {
			t := it.t
			off := it.offset
			if it.B == small4IterB {
				if it.buckets == h.buckets {
					for i := it.i; i < small4BucketCnt; i++ {
						offi := (i + off) & (small4BucketCnt - 1)
						if isEmpty(b.tophash[offi]) {
							continue
						}
						kp := add(unsafe.Pointer(b), dataOffset+uintptr(offi)*uintptr(t.KeySize))
						ep := add(unsafe.Pointer(b), dataOffset+small4BucketCnt*uintptr(t.KeySize)+uintptr(offi)*uintptr(t.ValueSize))
						it.i = i + 1
						it.key = kp
						it.elem = ep
						return true, kp, ep
					}
					it.i = small4BucketCnt
					it.key = nil
					it.elem = nil
					return
				}
			} else {
				for i := it.i; i < bucketCnt; i++ {
					offi := (i + off) & (bucketCnt - 1)
					top := b.tophash[offi]
					if top < minTopHash {
						if top == evacuatedX || top == evacuatedY {
							break
						}
						continue
					}
					kp := add(unsafe.Pointer(b), dataOffset+uintptr(offi)*uintptr(t.KeySize))
					if t.Flags&1 != 0 {
						kp = *((*unsafe.Pointer)(kp))
					}
					ep := add(unsafe.Pointer(b), dataOffset+bucketCnt*uintptr(t.KeySize)+uintptr(offi)*uintptr(t.ValueSize))
					if t.Flags&2 != 0 {
						ep = *((*unsafe.Pointer)(ep))
					}
					it.i = i + 1
					it.key = kp
					it.elem = ep
					return true, kp, ep
				}
				if it.B == 0 && b.overflow(t) == nil && it.buckets == h.buckets {
					it.i = bucketCnt
					it.bptr = nil
					it.key = nil
					it.elem = nil
					return
				}
			}
		}
		mapiternext(&it.hiter)
		it.ready = true
	}
	if it.key == nil {
		return
	}
	ok = true
	k, v = it.key, it.elem
	it.ready = false
	return
}

func MapLen(h *Map) int {
	if h == nil {
		return 0
	}
	return h.count
}
