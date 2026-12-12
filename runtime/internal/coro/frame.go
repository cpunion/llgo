/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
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

// Package coro implements the target-neutral core of llgo's stackless
// coroutine scheduler. It deliberately depends only on unsafe: allocation and
// LLVM coroutine handle operations belong to the runtime adapter.
package coro

import "unsafe"

// HeaderV1 is the runtime view of cl.coroHeaderType. Keep this layout
// pointer-size neutral: compiler-generated code shares it with native, wasm32,
// embedded, and bare-metal runtimes.
type HeaderV1 struct {
	G              unsafe.Pointer
	Parent         unsafe.Pointer
	Descriptor     unsafe.Pointer
	AllocationBase unsafe.Pointer
	ResultSlot     unsafe.Pointer
	SuspendReason  uint16
	Lifecycle      uint16
	Line           uint32
}

// FrameDescriptorV1 is the runtime prefix emitted for every physical
// coroutine frame. SpawnCommit validates the descriptor result layout; a Go
// spawn requires a nil ResultSlot and discards any values returned by the
// target function.
type FrameDescriptorV1 struct {
	Version     uint32
	Flags       uint32
	HashLo      uint64
	HashHi      uint64
	ResultSize  uintptr
	ResultAlign uintptr
	Function    string
	File        string
}

const (
	FrameDescriptorTraceHiddenV1           uint32 = 1 << 0
	FrameDescriptorNoRuntimeContextV1      uint32 = 1 << 1
	FrameDescriptorNoNativeFaultBoundaryV1 uint32 = 1 << 2
	frameDescriptorAllowedFlagsV1                 = FrameDescriptorTraceHiddenV1 | FrameDescriptorNoRuntimeContextV1 | FrameDescriptorNoNativeFaultBoundaryV1
)

// SuspendReason describes why a coroutine returned control to its scheduler.
type SuspendReason uint16

const (
	SuspendNone SuspendReason = iota
	SuspendCall
	SuspendFrameComplete
	// SuspendYield returns the active stackless frame to the ready queue. It is
	// shared by explicit yields and compiler-inserted preemption polls: neither
	// path changes the frame chain or transfers ownership of the LLVM handle.
	SuspendYield
	// SuspendPark returns the active frame to the scheduler until an exact
	// versioned WaitTicket is completed. The platform event source owns only
	// the ticket; it never resumes an LLVM handle or mutates scheduler queues.
	SuspendPark
	// SuspendPanic is the terminal-only ExplicitStatus prototype. The active
	// frame has published its two-word panic value into its owning G and reached
	// final suspend. It is never used for cleanup, recover, Goexit, or an
	// implicit hardware fault in this first fail-closed slice.
	SuspendPanic
)

// FrameState values deliberately match the lifecycle field emitted by cl.
// FrameState has eight values and is scheduler-private. Keep it byte-sized so
// the lifecycle/context/retention flags fill one pointer-aligned word after
// panicLine instead of forcing a padding word in every physical frame. The
// compiler-facing HeaderV1 lifecycle remains uint16 and is converted at the
// validation boundary.
type FrameState uint8

const (
	FrameAllocated FrameState = iota
	FrameInitialSuspended
	FrameActive
	FrameSuspended
	FrameFinalSuspended
	FrameDestroyPending
	FrameDestroyed
	// FrameTraceRetained is no longer schedulable. Its dead header word carries
	// the immutable descriptor while handle carries the raw allocation base;
	// this avoids two duplicate pointers in every live physical frame.
	FrameTraceRetained
)

// frameRuntimeContextMode is a publication-time cache of the immutable
// compiler descriptor capability. Generated frames are always published via
// PublishFrameV2/V3, so their hot resume path never has to decode Go strings
// and descriptor flags again. Legacy/test PublishFrame callers retain the
// unknown value and are validated from the live descriptor when queried.
type frameRuntimeContextMode uint8

const (
	frameRuntimeContextUnknown frameRuntimeContextMode = iota
	frameRuntimeContextRequired
	frameRuntimeContextNotRequired
)

// The same publication byte also caches the function-local negative native
// fault capability. Exact recognized modes alone can omit a runtime boundary;
// legacy/unknown or malformed values keep the conservative behavior.
const frameRuntimeContextNoNativeFault frameRuntimeContextMode = 4

func (mode frameRuntimeContextMode) requiresRuntimeContext() bool {
	return mode != frameRuntimeContextNotRequired && mode != (frameRuntimeContextNotRequired|frameRuntimeContextNoNativeFault)
}

func (mode frameRuntimeContextMode) excludesNativeFaultBoundary() bool {
	return mode == (frameRuntimeContextRequired|frameRuntimeContextNoNativeFault) || mode == (frameRuntimeContextNotRequired|frameRuntimeContextNoNativeFault)
}

func descriptorRuntimeContextMode(descriptor unsafe.Pointer) (frameRuntimeContextMode, bool) {
	if descriptor == nil {
		return frameRuntimeContextUnknown, false
	}
	value := (*FrameDescriptorV1)(descriptor)
	// Runtime-context installation is an execution capability, independent of
	// optional trace names. Legacy PublishFrame callers may legally publish an
	// anonymous descriptor; panic-trace readers retain their separate, stricter
	// Function validation at the point where that diagnostic string is needed.
	if value.Version != 1 || value.Flags&^frameDescriptorAllowedFlagsV1 != 0 {
		return frameRuntimeContextUnknown, false
	}
	mode := frameRuntimeContextRequired
	if value.Flags&FrameDescriptorNoRuntimeContextV1 != 0 {
		mode = frameRuntimeContextNotRequired
	}
	if value.Flags&FrameDescriptorNoNativeFaultBoundaryV1 != 0 {
		mode |= frameRuntimeContextNoNativeFault
	}
	return mode, true
}

const gMagic uint32 = 0x434f524f // "CORO"

type pendingKind uint8

const (
	pendingNone pendingKind = iota
	pendingAwait
	// pendingInlineStart exists only between BeginInlineAwait selecting an
	// initial-suspended child and that child's compiler resume prologue taking
	// its synthetic zero decision. It is never observable at a scheduler
	// boundary and therefore is not handled by dispatchPending.
	pendingInlineStart
	// pendingInlineDestroy is the compiler-private receipt between an inline
	// child's normal final suspend and the adjacent llvm.coro.destroy commit.
	// from is the restored parent. target is the child until a dynamic
	// coro.free callback validates and unlinks it, then becomes nil; a borrowed
	// child keeps target until the commit unlinks its embedded metadata. Like
	// pendingInlineStart, this phase cannot cross a scheduler boundary.
	pendingInlineDestroy
	pendingComplete
	pendingYield
	pendingParkSet
	pendingPanic
	// Owner-only proof from the complete compiler root return gate. It can
	// survive only the adjacent generated final-suspend/resume return suffix.
	pendingCompilerRootComplete
	pendingCompilerYield
)

type pendingTransition struct {
	kind pendingKind
	// directChannel is a one-resume capability produced only by the compact
	// compiler/runtime channel transaction. It certifies that from, its wait
	// record, and the adjacent ParkState were constructed together before the
	// hchan waiter became visible. The bit is owner-only and is consumed on the
	// immediately following llvm.coro.resume return; generic parks leave it
	// clear and retain their complete graph audit.
	directChannel bool
	from          *Frame
	target        *Frame
}

// Frame is scheduler-owned metadata. Compiler-created dynamic and elided
// coroutines place it in BorrowedFrameStorageV2 inside LLVM frame storage;
// compatibility constructors may still place it at the allocation base. A
// back-pointer immediately before storage keeps lookup independent of maps,
// TLS, pthreads, libuv, and any particular garbage collector.
type Frame struct {
	owner  *G
	handle unsafe.Pointer
	header *HeaderV1
	// completion is owned by this frame while it is suspended awaiting one
	// direct child.  The child publishes a terminal outcome before it becomes
	// destroy-pending; the parent consumes it only after the child allocation
	// has been released and the parent is active again.  Keeping the record in
	// scheduler metadata makes panic payload lifetime independent of the child
	// LLVM frame and gives every managed call shape one reconciliation point.
	completion CompletionRecord
	// parkWait points to caller-owned storage only from PrepareParkSet until
	// the matching V2 park is promoted. The record itself is spilled into the
	// direct-parking LLVM coroutine frame; ordinary frames pay only this
	// metadata pointer during the first migration stage.
	parkWait       *WaitSetRecord
	allocationSize uintptr
	panicLine      uint32
	state          FrameState
	runtimeContext frameRuntimeContextMode
	// retainPanicTrace is set only after a managed child publishes
	// CompletionPanic. It occupies the padding before parent on pointer-aligned
	// targets and transfers the destroyed allocation to the task trace chain.
	retainPanicTrace bool
	// borrowedStorage identifies scheduler metadata injected into an LLVM
	// coroutine frame by the compiler. Its LLVM storage is owned by the exact
	// static parent frame, so llvm.coro.free deliberately skips the ordinary
	// ReleaseFrame callback after CoroAnnotationElide. The runtime still links,
	// validates, and destroys this metadata through the same Frame protocol.
	properties frameProperties
	parent     *Frame
	next       *Frame
}

// These private facts share the existing borrowed-storage byte. In particular
// a negative deferred-panic query costs no ancestry walk and no extra storage
// in G, HeaderV1 or Frame. CompletionRecord remains the recovery authority.
type frameProperties uint8

const (
	frameBorrowedStorage frameProperties = 1 << iota
	frameDeferredPanicScope
	frameBorrowedReleasePrepared
)

func (frame *Frame) borrowedStorage() bool {
	return frame.properties&frameBorrowedStorage != 0
}

// linkAwaitChild is the publication point for both ordinary and eager awaits,
// including foreign reentry. A suspended parent's scope cannot change while
// its child runs. Terminal return restores that parent's own inherited fact;
// nested recoveries therefore need neither a counter nor a separate stack.
func linkAwaitChild(parent, child *Frame) {
	child.parent = parent
	child.properties &^= frameDeferredPanicScope
	status := parent.completion.status
	if status == completionRecoverArmed || status == completionRecoverTaken ||
		status == completionArmed && parent.properties&frameDeferredPanicScope != 0 {
		child.properties |= frameDeferredPanicScope
	}
}

// BorrowedFrameStorageV2 is the compiler/runtime capacity contract for one
// Frame stored inside an elidable coroutine. It is intentionally opaque to
// generated code: the compiler only reserves and forwards this pointer, while
// the runtime initializes and remains the sole owner of Frame's private
// layout. The compile-time assertion fails if runtime metadata ever outgrows
// the ABI capacity. Twelve words exactly cover the native layout. Pointer-32 targets
// need one additional word because CompletionRecord's uint32 status cannot
// share pointer alignment padding; the compiler mirrors this formula from the
// target pointer width. Dynamic frames record only the exact allocation size; their raw
// base stays in HeaderV1 until destruction and moves into the dead handle word
// only for the rare retained-panic trace. Keeping that pointer out of every
// live Frame preserves the compact layout on native, wasm, and bare metal.
type BorrowedFrameStorageV2 [12 + 4/unsafe.Sizeof(uintptr(0))]uintptr

var _ [int(unsafe.Sizeof(BorrowedFrameStorageV2{})) - int(unsafe.Sizeof(Frame{}))]byte
var _ [int(unsafe.Sizeof(Frame{})) - int(unsafe.Sizeof(BorrowedFrameStorageV2{}))]byte

// ValidG reports whether g has been initialized as a coroutine task.
func ValidG(g *G) bool {
	return g != nil && g.magic == gMagic
}

// FrameAllocationSize returns the single-allocation size needed for Frame,
// the storage back-pointer, alignment padding, and the LLVM coroutine frame.
func FrameAllocationSize(size, align uintptr) (uintptr, bool) {
	overhead := unsafe.Sizeof(Frame{}) + unsafe.Sizeof(uintptr(0))
	return frameStorageAllocationSize(size, align, overhead)
}

func frameStorageAllocationSize(size, align, overhead uintptr) (uintptr, bool) {
	if align == 0 || align&(align-1) != 0 {
		return 0, false
	}
	max := ^uintptr(0)
	if overhead > max-(align-1) {
		return 0, false
	}
	overhead += align - 1
	if size > max-overhead {
		return 0, false
	}
	return overhead + size, true
}

// compilerFrameAllocationReceiptV1 is the temporary prefix immediately before
// dynamically allocated LLVM storage. Before publication it carries the raw
// allocator receipt; publication moves total into the compiler-injected Frame
// metadata and replaces the last word with FrameFromStorage's back-pointer.
// The raw base remains in HeaderV1.AllocationBase until physical destruction.
type compilerFrameAllocationReceiptV1 struct {
	raw   unsafe.Pointer
	total uintptr
}

// CompilerFrameAllocationReceiptSize is the compile-time size of the compact
// two-word prefix prepended to dynamic compiler coroutine frame allocations.
const CompilerFrameAllocationReceiptSize = unsafe.Sizeof(compilerFrameAllocationReceiptV1{})

// CompilerFrameAllocationSize is the compact compiler-owned allocation shape.
// Every coroutine already reserves BorrowedFrameStorageV2 inside its LLVM
// frame for allocation elision. Dynamic frames use that same storage instead
// of prepending a second Frame, leaving only this two-word allocation receipt.
func CompilerFrameAllocationSize(size, align uintptr) (uintptr, bool) {
	return frameStorageAllocationSize(
		size, align, unsafe.Sizeof(compilerFrameAllocationReceiptV1{}),
	)
}

// AlignedStorage locates LLVM frame storage within a combined allocation.
func AlignedStorage(raw unsafe.Pointer, align uintptr) (unsafe.Pointer, bool) {
	if raw == nil || align == 0 || align&(align-1) != 0 {
		return nil, false
	}
	offset, ok := alignedStorageOffset(uintptr(raw), align)
	if !ok {
		return nil, false
	}
	return unsafe.Add(raw, offset), true
}

func alignedStorageOffset(base, align uintptr) (uintptr, bool) {
	offset := unsafe.Sizeof(Frame{}) + unsafe.Sizeof(uintptr(0))
	return frameStorageOffset(base, align, offset)
}

func frameStorageOffset(base, align, offset uintptr) (uintptr, bool) {
	if offset > ^uintptr(0)-base {
		return 0, false
	}
	start := base + offset
	padding := -start & (align - 1)
	if padding > ^uintptr(0)-start {
		return 0, false
	}
	return offset + padding, true
}

func compilerAlignedStorage(raw unsafe.Pointer, align uintptr) (unsafe.Pointer, bool) {
	if raw == nil || align == 0 || align&(align-1) != 0 {
		return nil, false
	}
	base := uintptr(raw)
	offset, ok := frameStorageOffset(
		base, align, unsafe.Sizeof(compilerFrameAllocationReceiptV1{}),
	)
	if !ok {
		return nil, false
	}
	return unsafe.Add(raw, offset), true
}

func compilerFrameReceipt(storage unsafe.Pointer) (*compilerFrameAllocationReceiptV1, bool) {
	if storage == nil {
		return nil, false
	}
	size := unsafe.Sizeof(compilerFrameAllocationReceiptV1{})
	if uintptr(storage) < size {
		return nil, false
	}
	return (*compilerFrameAllocationReceiptV1)(unsafe.Add(storage, -int(size))), true
}

func allocationContains(raw unsafe.Pointer, total uintptr, value unsafe.Pointer, size uintptr) bool {
	if raw == nil || value == nil {
		return false
	}
	base, address := uintptr(raw), uintptr(value)
	if total > ^uintptr(0)-base || address < base || address > base+total {
		return false
	}
	return size <= base+total-address
}

func validFrameAllocationIdentity(frame *Frame) bool {
	if frame == nil || frame.header == nil {
		return false
	}
	if frame.borrowedStorage() {
		return frame.allocationSize == 0 &&
			frame.header.AllocationBase == unsafe.Pointer(frame)
	}
	return frame.allocationSize != 0 &&
		allocationContains(
			frame.header.AllocationBase, frame.allocationSize,
			unsafe.Pointer(frame), unsafe.Sizeof(Frame{}),
		)
}

func rangesOverlap(first unsafe.Pointer, firstSize uintptr, second unsafe.Pointer, secondSize uintptr) bool {
	firstAddress, secondAddress := uintptr(first), uintptr(second)
	if firstSize > ^uintptr(0)-firstAddress || secondSize > ^uintptr(0)-secondAddress {
		return true
	}
	return firstAddress < secondAddress+secondSize && secondAddress < firstAddress+firstSize
}

// Zero clears size bytes beginning at ptr without introducing a libc/runtime
// dependency into the scheduler core.
func Zero(ptr unsafe.Pointer, size uintptr) {
	for offset := uintptr(0); offset < size; offset++ {
		*(*byte)(unsafe.Add(ptr, offset)) = 0
	}
}

// RegisterFrame initializes a zero-filled combined allocation and links it
// into g. raw must be the base returned by the target runtime allocator, whose
// contract guarantees the complete range is cleared, and total must be exactly
// FrameAllocationSize(size, align).
func RegisterFrame(g *G, raw unsafe.Pointer, total, size, align uintptr, descriptor unsafe.Pointer) (unsafe.Pointer, bool) {
	want, ok := FrameAllocationSize(size, align)
	if !ValidG(g) || raw == nil || descriptor == nil || !ok || total != want ||
		uintptr(raw)%unsafe.Alignof(Frame{}) != 0 {
		return nil, false
	}
	storage, ok := AlignedStorage(raw, align)
	if !ok {
		return nil, false
	}
	frame := (*Frame)(raw)
	frame.owner = g
	// FrameAllocated has no compiler header yet. Stage the descriptor in the
	// header word; PublishFrame consumes it before the frame can run.
	frame.header = (*HeaderV1)(descriptor)
	frame.allocationSize = total
	frame.state = FrameAllocated
	frame.next = g.frames
	g.frames = frame
	back := (**Frame)(unsafe.Add(storage, -int(unsafe.Sizeof(uintptr(0)))))
	*back = frame
	return storage, true
}

// RegisterFrameCompiler prepares a compact, zero-filled compiler allocation.
// No scheduler action can occur between this call and PublishFrameV3Compiler,
// so the Frame embedded in LLVM storage is linked only once its handle and
// header exist. The two-word receipt is then replaced by the normal storage
// back-pointer without a map or a second allocation.
func RegisterFrameCompiler(
	g *G, raw unsafe.Pointer, total, size, align uintptr, descriptor unsafe.Pointer,
) (unsafe.Pointer, bool) {
	want, layoutOK := CompilerFrameAllocationSize(size, align)
	if !layoutOK || total != want {
		return nil, false
	}
	return RegisterFrameCompilerPrepared(g, raw, total, size, align, descriptor)
}

// RegisterFrameCompilerPreparedPtr is the single-pointer variant of
// RegisterFrameCompilerPrepared for __llgo_coro_frame_alloc_v1. Valid frame
// storage is never nil, so returning nil on failure eliminates the multi-return
// aggregate alloca and allows LLVM to inline the hot receipt store directly.
func RegisterFrameCompilerPreparedPtr(
	g *G, raw unsafe.Pointer, total, size, align uintptr, descriptor unsafe.Pointer,
) unsafe.Pointer {
	if !AuditEnabled {
		if g == nil || raw == nil || descriptor == nil || total == 0 ||
			align == 0 || align&(align-1) != 0 {
			return nil
		}
		storage := unsafe.Add(raw, unsafe.Sizeof(compilerFrameAllocationReceiptV1{}))
		if uintptr(storage)&(align-1) != 0 {
			return registerFrameCompilerPreparedMisalignedPtr(raw, total, align)
		}
		receipt := (*compilerFrameAllocationReceiptV1)(unsafe.Add(storage, -int(unsafe.Sizeof(compilerFrameAllocationReceiptV1{}))))
		*receipt = compilerFrameAllocationReceiptV1{raw: raw, total: total}
		return storage
	}
	return registerFrameCompilerPreparedAuditPtr(g, raw, total, size, align, descriptor)
}

//go:noinline
func registerFrameCompilerPreparedMisalignedPtr(raw unsafe.Pointer, total, align uintptr) unsafe.Pointer {
	storage, ok := registerFrameCompilerPreparedMisaligned(raw, total, align)
	if !ok {
		return nil
	}
	return storage
}

//go:noinline
func registerFrameCompilerPreparedAuditPtr(
	g *G, raw unsafe.Pointer, total, size, align uintptr, descriptor unsafe.Pointer,
) unsafe.Pointer {
	storage, ok := registerFrameCompilerPreparedAudit(g, raw, total, size, align, descriptor)
	if !ok {
		return nil
	}
	return storage
}

// RegisterFrameCompilerPrepared consumes the exact total returned by the
// adjacent CompilerFrameAllocationSize call in the runtime allocator adapter.
// It still validates every address it will write, but does not recompute the
// same overflow-safe size formula after the allocator has returned that exact
// range. Independent callers retain RegisterFrameCompiler's full equality
// check.
func RegisterFrameCompilerPrepared(
	g *G, raw unsafe.Pointer, total, size, align uintptr, descriptor unsafe.Pointer,
) (unsafe.Pointer, bool) {
	if !AuditEnabled {
		if g == nil || raw == nil || descriptor == nil || total == 0 ||
			align == 0 || align&(align-1) != 0 {
			return nil, false
		}
		storage := unsafe.Add(raw, unsafe.Sizeof(compilerFrameAllocationReceiptV1{}))
		if uintptr(storage)&(align-1) != 0 {
			return registerFrameCompilerPreparedMisaligned(raw, total, align)
		}
		receipt := (*compilerFrameAllocationReceiptV1)(unsafe.Add(storage, -int(unsafe.Sizeof(compilerFrameAllocationReceiptV1{}))))
		*receipt = compilerFrameAllocationReceiptV1{raw: raw, total: total}
		return storage, true
	}
	return registerFrameCompilerPreparedAudit(g, raw, total, size, align, descriptor)
}

//go:noinline
func registerFrameCompilerPreparedMisaligned(raw unsafe.Pointer, total, align uintptr) (unsafe.Pointer, bool) {
	storage, ok := compilerAlignedStorage(raw, align)
	if !ok {
		return nil, false
	}
	receipt := (*compilerFrameAllocationReceiptV1)(unsafe.Add(storage, -int(unsafe.Sizeof(compilerFrameAllocationReceiptV1{}))))
	*receipt = compilerFrameAllocationReceiptV1{raw: raw, total: total}
	return storage, true
}

//go:noinline
func registerFrameCompilerPreparedAudit(
	g *G, raw unsafe.Pointer, total, size, align uintptr, descriptor unsafe.Pointer,
) (unsafe.Pointer, bool) {
	if !ValidG(g) || raw == nil || descriptor == nil || total == 0 ||
		align == 0 || align&(align-1) != 0 ||
		uintptr(raw)%unsafe.Alignof(Frame{}) != 0 {
		return nil, false
	}
	// AllocFrame is naturally pointer-aligned and the compact receipt is two
	// words, so the overwhelmingly common pointer/16-byte LLVM alignments need
	// no general offset calculation. Wider target-specific alignments retain the
	// overflow-safe helper.
	storage := unsafe.Add(raw, unsafe.Sizeof(compilerFrameAllocationReceiptV1{}))
	ok := uintptr(storage)&(align-1) == 0
	if !ok {
		storage, ok = compilerAlignedStorage(raw, align)
	}
	base, address := uintptr(raw), uintptr(storage)
	if !ok || address < base || address-base >= total || size > total-(address-base) {
		return nil, false
	}
	receipt, ok := compilerFrameReceipt(storage)
	if !ok {
		return nil, false
	}
	*receipt = compilerFrameAllocationReceiptV1{raw: raw, total: total}
	return storage, true
}

// FrameFromStorage obtains scheduler metadata through the back-pointer stored
// immediately before LLVM coroutine frame storage.
func FrameFromStorage(storage unsafe.Pointer) *Frame {
	if storage == nil {
		return nil
	}
	back := (**Frame)(unsafe.Add(storage, -int(unsafe.Sizeof(uintptr(0)))))
	return *back
}

func findFrame(g *G, handle unsafe.Pointer) *Frame {
	if g == nil || handle == nil {
		return nil
	}
	for frame := g.frames; frame != nil; frame = frame.next {
		if frame.handle == handle {
			return frame
		}
	}
	return nil
}

// PublishFrame binds an LLVM handle/header to newly allocated storage after
// the coroutine has reached its initial suspend point.
func PublishFrame(g *G, handle unsafe.Pointer, header *HeaderV1, storage unsafe.Pointer) bool {
	if !ValidG(g) || handle == nil || header == nil || storage == nil {
		return false
	}
	frame := FrameFromStorage(storage)
	if frame == nil {
		return false
	}
	descriptor := unsafe.Pointer(frame.header)
	if frame.owner != g || frame.state != FrameAllocated ||
		frame.handle != nil || descriptor == nil || header.G != unsafe.Pointer(g) ||
		header.Descriptor != descriptor || header.Lifecycle != uint16(FrameInitialSuspended) ||
		header.SuspendReason != uint16(SuspendNone) {
		return false
	}
	if existing := findFrame(g, handle); existing != nil && existing != frame {
		return false
	}
	frame.handle = handle
	frame.header = header
	frame.state = FrameInitialSuspended
	header.AllocationBase = unsafe.Pointer(frame)
	return true
}

// PublishFrameV2 binds either an ordinary dynamically allocated LLVM frame or
// compiler-injected metadata for an allocation-elided static child. metadata
// is ignored on the dynamic V1-compatible path; keeping that path unchanged
// makes the first elision gate reversible and isolates its lifetime rules.
func PublishFrameV2(
	g *G, handle unsafe.Pointer, header *HeaderV1, storage, metadata unsafe.Pointer,
) bool {
	if header == nil {
		return false
	}
	mode, modeOK := descriptorRuntimeContextMode(header.Descriptor)
	if !modeOK {
		return false
	}
	if storage != nil {
		if metadata == nil || !PublishFrame(g, handle, header, storage) {
			return false
		}
		frame := FrameFromStorage(storage)
		if frame == nil {
			return false
		}
		frame.runtimeContext = mode
		return true
	}
	if !ValidG(g) || handle == nil || header == nil || metadata == nil ||
		metadata == unsafe.Pointer(g) || metadata == unsafe.Pointer(header) ||
		uintptr(metadata)%unsafe.Alignof(Frame{}) != 0 ||
		header.G != unsafe.Pointer(g) || header.Descriptor == nil ||
		header.Lifecycle != uint16(FrameInitialSuspended) ||
		header.SuspendReason != uint16(SuspendNone) || findFrame(g, handle) != nil {
		return false
	}
	Zero(metadata, unsafe.Sizeof(Frame{}))
	frame := (*Frame)(metadata)
	frame.owner = g
	frame.handle = handle
	frame.header = header
	frame.state = FrameInitialSuspended
	frame.runtimeContext = mode
	frame.properties = frameBorrowedStorage
	frame.next = g.frames
	g.frames = frame
	header.AllocationBase = metadata
	return true
}

// PublishFrameV3 initializes the complete compiler/runtime header and then
// publishes either dynamic storage or compiler-borrowed metadata. Keeping the
// initialization in this shared helper makes coroutine ramps small: generated
// code supplies only immutable descriptor/result operands and never duplicates
// the scheduler header's eight-field initialization sequence.
func PublishFrameV3(
	g *G, handle unsafe.Pointer, header *HeaderV1, storage, metadata,
	descriptor, resultSlot unsafe.Pointer,
) bool {
	if !ValidG(g) || handle == nil || header == nil || metadata == nil || descriptor == nil {
		return false
	}
	*header = HeaderV1{
		G:             unsafe.Pointer(g),
		Descriptor:    descriptor,
		ResultSlot:    resultSlot,
		SuspendReason: uint16(SuspendNone),
		Lifecycle:     uint16(FrameInitialSuspended),
	}
	return PublishFrameV2(g, handle, header, storage, metadata)
}

// PublishFrameV3Compiler is the adjacent generated-ramp publication lane.
// RegisterFrameCompiler has just prepended a dynamic frame, or metadata names
// the compiler-owned borrowed slot for this exact handle. No scheduler action
// can run between those operations, so the new head is an O(1) uniqueness
// certificate and a second findFrame walk establishes no additional safety.
func PublishFrameV3Compiler(
	g *G, handle unsafe.Pointer, header *HeaderV1, storage, metadata,
	descriptor, resultSlot unsafe.Pointer,
) bool {
	if !AuditEnabled {
		if g == nil || handle == nil || header == nil || metadata == nil || descriptor == nil {
			return false
		}
		desc := (*FrameDescriptorV1)(descriptor)
		if desc.Version != 1 || desc.Flags&^frameDescriptorAllowedFlagsV1 != 0 {
			return false
		}
		mode := frameRuntimeContextRequired
		if desc.Flags&FrameDescriptorNoRuntimeContextV1 != 0 {
			mode = frameRuntimeContextNotRequired
		}
		if desc.Flags&FrameDescriptorNoNativeFaultBoundaryV1 != 0 {
			mode |= frameRuntimeContextNoNativeFault
		}
		if storage == nil {
			return publishFrameV3CompilerBorrowed(g, handle, header, metadata, descriptor, resultSlot, mode)
		}
		receiptSize := unsafe.Sizeof(compilerFrameAllocationReceiptV1{})
		receipt := (*compilerFrameAllocationReceiptV1)(unsafe.Add(storage, -int(receiptSize)))
		frame := (*Frame)(metadata)
		*header = HeaderV1{
			G:              unsafe.Pointer(g),
			Descriptor:     descriptor,
			AllocationBase: receipt.raw,
			ResultSlot:     resultSlot,
			SuspendReason:  uint16(SuspendNone),
			Lifecycle:      uint16(FrameInitialSuspended),
		}
		frame.owner = g
		frame.handle = handle
		frame.header = header
		frame.allocationSize = receipt.total
		frame.state = FrameInitialSuspended
		frame.runtimeContext = mode
		frame.next = g.frames
		g.frames = frame
		receipt.total = uintptr(unsafe.Pointer(frame))
		return true
	}
	return publishFrameV3CompilerAudit(g, handle, header, storage, metadata, descriptor, resultSlot)
}

//go:noinline
func publishFrameV3CompilerBorrowed(
	g *G, handle unsafe.Pointer, header *HeaderV1, metadata,
	descriptor, resultSlot unsafe.Pointer, mode frameRuntimeContextMode,
) bool {
	*header = HeaderV1{
		G:              unsafe.Pointer(g),
		Descriptor:     descriptor,
		AllocationBase: metadata,
		ResultSlot:     resultSlot,
		SuspendReason:  uint16(SuspendNone),
		Lifecycle:      uint16(FrameInitialSuspended),
	}
	Zero(metadata, unsafe.Sizeof(Frame{}))
	frame := (*Frame)(metadata)
	frame.owner = g
	frame.handle = handle
	frame.header = header
	frame.state = FrameInitialSuspended
	frame.runtimeContext = mode
	frame.properties = frameBorrowedStorage
	frame.next = g.frames
	g.frames = frame
	return true
}

//go:noinline
func publishFrameV3CompilerAudit(
	g *G, handle unsafe.Pointer, header *HeaderV1, storage, metadata,
	descriptor, resultSlot unsafe.Pointer,
) bool {
	if !ValidG(g) || handle == nil || header == nil || metadata == nil || descriptor == nil {
		return false
	}
	mode, ok := descriptorRuntimeContextMode(descriptor)
	if !ok {
		return false
	}
	if storage != nil {
		receiptSize := unsafe.Sizeof(compilerFrameAllocationReceiptV1{})
		storageAddress := uintptr(storage)
		receipt := (*compilerFrameAllocationReceiptV1)(unsafe.Add(storage, -int(receiptSize)))
		base, total := uintptr(receipt.raw), receipt.total
		// RegisterFrameCompilerPrepared returned this exact storage pointer after
		// writing the adjacent raw/total receipt, and generated code can only run
		// the initial-suspend ramp before this publication call. Rechecking that
		// the receipt and storage describe their own allocation is circular. The
		// compiler-supplied header and metadata remain independently range-checked
		// below before either address is written.
		limit := base + total
		headerAddress := uintptr(unsafe.Pointer(header))
		metadataAddress := uintptr(metadata)
		headerSize, metadataSize := unsafe.Sizeof(HeaderV1{}), unsafe.Sizeof(Frame{})
		if headerAddress < storageAddress || headerAddress > limit || headerSize > limit-headerAddress ||
			metadataAddress < storageAddress || metadataAddress > limit || metadataSize > limit-metadataAddress ||
			headerAddress < metadataAddress+metadataSize && metadataAddress < headerAddress+headerSize {
			return false
		}
		frame := (*Frame)(metadata)
		*header = HeaderV1{
			G:              unsafe.Pointer(g),
			Descriptor:     descriptor,
			AllocationBase: receipt.raw,
			ResultSlot:     resultSlot,
			SuspendReason:  uint16(SuspendNone),
			Lifecycle:      uint16(FrameInitialSuspended),
		}
		// AllocFrame guarantees a zero-filled range. Initialize only live words;
		// unlike borrowed storage this dynamic metadata cannot contain state from
		// an earlier parent-frame activation.
		frame.owner = g
		frame.handle = handle
		frame.header = header
		frame.allocationSize = total
		frame.state = FrameInitialSuspended
		frame.runtimeContext = mode
		frame.next = g.frames
		g.frames = frame
		receipt.total = uintptr(unsafe.Pointer(frame))
		return true
	}
	if metadata == unsafe.Pointer(g) || metadata == unsafe.Pointer(header) ||
		uintptr(metadata)%unsafe.Alignof(Frame{}) != 0 {
		return false
	}
	*header = HeaderV1{
		G:             unsafe.Pointer(g),
		Descriptor:    descriptor,
		ResultSlot:    resultSlot,
		SuspendReason: uint16(SuspendNone),
		Lifecycle:     uint16(FrameInitialSuspended),
	}
	Zero(metadata, unsafe.Sizeof(Frame{}))
	frame := (*Frame)(metadata)
	frame.owner = g
	frame.handle = handle
	frame.header = header
	frame.state = FrameInitialSuspended
	frame.runtimeContext = mode
	frame.properties = frameBorrowedStorage
	frame.next = g.frames
	g.frames = frame
	header.AllocationBase = metadata
	return true
}

// PrepareAwait records a parent-to-child handoff. It never resumes either
// coroutine; only the runtime driver may perform handle operations requested
// by the scheduler action protocol.
func prepareAwait(
	g *G, parentHandle, childHandle unsafe.Pointer, completion bool,
	recoverType, recoverData unsafe.Pointer,
) bool {
	if !ValidG(g) || !resumeGateTaken(g) || g.pending.kind != pendingNone || g.spawnChild != nil ||
		!releasableParkState(&g.park) {
		return false
	}
	parent := findFrame(g, parentHandle)
	child := findFrame(g, childHandle)
	if parent == nil || child == nil || parent == child || g.active != parent ||
		parent.header == nil || child.header == nil || parent.state != FrameActive ||
		child.state != FrameInitialSuspended || parent.header.SuspendReason != uint16(SuspendCall) ||
		parent.header.Lifecycle != uint16(FrameSuspended) || child.header.Parent != parentHandle ||
		child.parent != nil || completion && !armAwaitCompletion(parent, child, recoverType, recoverData) ||
		!completion && (recoverType != nil || recoverData != nil) {
		return false
	}
	linkAwaitChild(parent, child)
	promoteFrameToHead(g, child)
	g.pending = pendingTransition{kind: pendingAwait, from: parent, target: child}
	return true
}

// compilerReleasableParkState consumes the owner-only certificate established
// when a park reaches a source-free phase. Compiler hooks run inside one
// already authenticated resume episode, so replaying the complete union audit
// at every ordinary Go call does not establish a new ownership boundary.
// Compatibility and lifecycle APIs continue to use releasableParkState.
func compilerReleasableParkState(state *ParkState) bool {
	if state == nil || state.resolving || state.directChannel || state.attached != 0 || state.head != nil ||
		!validTaskCancelState(state.taskCancelKind, state.taskCancelPhase) {
		return false
	}
	switch state.phase {
	case parkIdle, parkConsumed, parkDelivered:
		return true
	default:
		return false
	}
}

// PrepareAwaitCompletionCompiler is the private compiler-hook lane for an
// ordinary managed call. The child ramp has just published the newest frame
// and the current frame is the exact active parent, so both frame identities
// are available in O(1). If that certificate is absent, retain the complete
// compatibility validator and fail-closed behavior.
func PrepareAwaitCompletionCompiler(g *G, parentHandle, childHandle unsafe.Pointer) bool {
	if ValidG(g) && parentHandle != nil && childHandle != nil && resumeGateTaken(g) &&
		g.pending.kind == pendingNone && g.spawnChild == nil &&
		compilerReleasableParkState(&g.park) {
		parent, child := g.active, g.frames
		if parent != nil && child != nil && parent != child &&
			parent.handle == parentHandle && child.handle == childHandle &&
			parent.owner == g && child.owner == g &&
			parent.header != nil && child.header != nil &&
			parent.state == FrameActive && child.state == FrameInitialSuspended &&
			parent.header.SuspendReason == uint16(SuspendCall) &&
			parent.header.Lifecycle == uint16(FrameSuspended) &&
			child.header.Parent == parentHandle && child.parent == nil &&
			emptyCompletionRecord(&parent.completion) {
			parent.completion.child = child.handle
			parent.completion.status = completionArmed
			linkAwaitChild(parent, child)
			g.pending = pendingTransition{kind: pendingAwait, from: parent, target: child}
			return true
		}
	}
	return PrepareAwaitCompletion(g, parentHandle, childHandle)
}

// PrepareAwait preserves the original V1 scheduler transaction. It is kept for
// adapters and tests that intentionally have no child-outcome transport.
func PrepareAwait(g *G, parentHandle, childHandle unsafe.Pointer) bool {
	return prepareAwait(g, parentHandle, childHandle, false, nil, nil)
}

// PrepareAwaitCompletion is the V2 managed-call transaction. In addition to
// linking the child it arms the parent-owned CompletionRecord that must be
// published before the child is destroyed and consumed after parent resume.
func PrepareAwaitCompletion(g *G, parentHandle, childHandle unsafe.Pointer) bool {
	return prepareAwait(g, parentHandle, childHandle, true, nil, nil)
}

// PrepareAwaitCompletionRecover is the explicit-status defer transaction. A
// normalized non-nil panic type arms recover for this exact direct child while
// reusing the same CompletionRecord that will later publish Return, Recovered,
// or a replacement Panic outcome.
func PrepareAwaitCompletionRecover(
	g *G, parentHandle, childHandle, typeWord, dataWord unsafe.Pointer,
) bool {
	if typeWord == nil {
		return false
	}
	return prepareAwait(g, parentHandle, childHandle, true, typeWord, dataWord)
}

// PrepareCompleteStatus records a final-suspended frame and its exact cleanup
// base. Destruction remains owned by the scheduler and occurs only after the
// resume operation returns. Goexit is a payload-free language outcome;
// Abort/Shutdown are admitted only after the task cancellation token has
// entered cleanup, so a malformed compiler cannot manufacture a terminal stop
// outcome.
func PrepareCompleteStatus(g *G, handle unsafe.Pointer, header *HeaderV1, status CompletionStatus) bool {
	if !ValidG(g) || !resumeGateTaken(g) || handle == nil || header == nil || g.pending.kind != pendingNone || g.spawnChild != nil ||
		!releasableParkState(&g.park) || g.park.taskCancelPhase == taskCancelRequested {
		return false
	}
	switch status {
	case CompletionReturn:
	case CompletionGoexit:
	case CompletionAbort:
		if g.park.taskCancelPhase != taskCancelCleanup || g.park.taskCancelKind != TaskCancelAbort {
			return false
		}
	case CompletionShutdown:
		if g.park.taskCancelPhase != taskCancelCleanup || g.park.taskCancelKind != TaskCancelShutdown {
			return false
		}
	default:
		return false
	}
	frame := findFrame(g, handle)
	if frame == nil || frame != g.active || frame.header != header || frame.state != FrameActive ||
		header.SuspendReason != uint16(SuspendFrameComplete) ||
		header.Lifecycle != uint16(FrameFinalSuspended) ||
		(frame.parent != nil && awaitCompletionArmedForChild(frame) &&
			!validAwaitCompletionPublisher(g, frame, status)) {
		return false
	}
	if frame.parent != nil && awaitCompletionArmedForChild(frame) {
		if !publishAwaitCompletion(frame.parent, status, nil, nil) {
			return false
		}
	}
	g.pending = pendingTransition{kind: pendingComplete, from: frame}
	return true
}

// PrepareCompleteStatusCompiler handles the dominant ordinary-return suffix
// from compiler-generated code using the active-frame certificate and, for a
// managed child, the parent-completion certificate already established by
// PrepareAwaitCompletionCompiler. A root has no CompletionRecord publisher;
// its exact singleton frame chain is itself the corresponding certificate.
// Panic, Goexit, cancellation, and any uncertain shape retain the complete
// status validator below.
func PrepareCompleteStatusCompiler(g *G, handle unsafe.Pointer, header *HeaderV1, status CompletionStatus) bool {
	if !AuditEnabled && status == CompletionReturn && g != nil {
		frame := g.active
		p := g.runP
		if frame != nil && p != nil {
			if p.inlineAwaitDepth != 0 {
				parent := frame.parent
				if parent != nil && g.pending.kind == pendingNone &&
					g.park.taskCancelPhase != taskCancelRequested &&
					parent.completion.status == completionArmed {
					parent.completion.status = CompletionReturn
					g.pending = pendingTransition{kind: pendingComplete, from: frame}
					return true
				}
			} else {
				return prepareCompleteStatusDepthZeroCompiler(g, frame, handle, header)
			}
		}
	}
	return prepareCompleteStatusCompilerSlow(g, handle, header, status)
}

//go:noinline
func prepareCompleteStatusDepthZeroCompiler(g *G, frame *Frame, handle unsafe.Pointer, header *HeaderV1) bool {
	if frame == g.root && g.frames == frame && frame.next == nil &&
		g.pending.kind == pendingNone && g.park.taskCancelPhase != taskCancelRequested &&
		g.park.taskCancelKind == TaskCancelNone {
		if g.park == (ParkState{}) && loadGPreempt(g) == preemptIdle {
			g.pending = pendingTransition{kind: pendingCompilerRootComplete, from: frame}
			return true
		}
		if g.park.phase == parkDelivered {
			g.park = ParkState{}
		}
		g.pending = pendingTransition{kind: pendingComplete, from: frame}
		return true
	}
	if frame.parent != nil &&
		g.pending.kind == pendingNone &&
		g.park.taskCancelPhase != taskCancelRequested &&
		frame.parent.completion.status == completionArmed &&
		frame.parent.completion.child == handle {
		frame.parent.completion.status = CompletionReturn
		g.pending = pendingTransition{kind: pendingComplete, from: frame}
		return true
	}
	return prepareCompleteStatusCompilerSlow(g, handle, header, CompletionReturn)
}

//go:noinline
func prepareCompleteStatusCompilerSlow(g *G, handle unsafe.Pointer, header *HeaderV1, status CompletionStatus) bool {
	if status == CompletionReturn && g != nil && handle != nil && header != nil {
		frame := g.active
		if frame != nil && frame.handle == handle && frame.header == header &&
			frame.owner == g && frame.state == FrameActive &&
			header.SuspendReason == uint16(SuspendFrameComplete) &&
			header.Lifecycle == uint16(FrameFinalSuspended) {
			// inlineAwaitDepth is already part of the root episode proof. Consume
			// that same scalar once as the root/inline discriminator instead of
			// adding an independent parent branch to every root completion. A
			// child then skips the much larger root G/P/action/park audit, while a
			// root reaches the remaining proof with depth zero established.
			p := g.runP
			if p != nil && p.inlineAwaitDepth != 0 {
				parent := frame.parent
				if parent != nil && g.pending.kind == pendingNone &&
					g.park.taskCancelPhase != taskCancelRequested {
					record := &parent.completion
					if record.child == handle && record.status == completionArmed &&
						record.typeWord == nil && record.dataWord == nil {
						record.status = CompletionReturn
						g.pending = pendingTransition{kind: pendingComplete, from: frame}
						return true
					}
				}
				return PrepareCompleteStatus(g, handle, header, status)
			}

			// A compiler-created root which has not established any park or task-
			// cancellation state carries a stronger adjacent certificate than the
			// arbitrary-caller completion API needs. The current P owns this exact
			// active resume, the compiler prologue consumed its zero decision, and
			// the singleton frame graph names the same handle/header pair. Consume
			// that all-zero root episode directly; every resumed park, pending
			// preemption, nested frame, cancellation, or malformed graph falls
			// through to the complete validator below.
			if g.magic == gMagic && loadGPreempt(g) == preemptIdle &&
				g.state == GRunning && p != nil && p.current == g && p.inResume &&
				p.action.Kind == ActionResume &&
				p.action.Flags == 0 && p.action.Handle == handle &&
				p.runDecision == (RunDecision{}) && p.runDecisionTaken &&
				g.pending == (pendingTransition{}) && g.spawnChild == nil &&
				g.park == (ParkState{}) && frame == g.root &&
				g.frames == frame && frame.next == nil && header.Parent == nil &&
				frame.parkWait == nil && emptyCompletionRecord(&frame.completion) {
				g.pending = pendingTransition{kind: pendingCompilerRootComplete, from: frame}
				return true
			}
			if ValidG(g) && resumeGateTaken(g) && g.pending.kind == pendingNone &&
				g.park.taskCancelPhase != taskCancelRequested && g.spawnChild == nil &&
				compilerReleasableParkState(&g.park) &&
				frame == g.root && g.frames == frame && frame.next == nil &&
				header.Parent == nil && frame.parkWait == nil &&
				emptyCompletionRecord(&frame.completion) &&
				g.park.taskCancelKind == TaskCancelNone {
				// A delivered packet has no source, result lease, or remaining
				// continuation consumer. Once this root publishes its terminal
				// completion it can never begin another park, so retire the old
				// ticket/history into the same zero terminal certificate as a task
				// which never parked. Downstream destroy and task-release receipts
				// then share one compact path without weakening reusable-G tickets.
				if g.park.phase == parkDelivered {
					g.park = ParkState{}
				}
				g.pending = pendingTransition{kind: pendingComplete, from: frame}
				return true
			}
		}
	}
	return PrepareCompleteStatus(g, handle, header, status)
}

// PrepareComplete preserves the normal-return V1 adapter contract.
func PrepareComplete(g *G, handle unsafe.Pointer, header *HeaderV1) bool {
	return PrepareCompleteStatus(g, handle, header, CompletionReturn)
}

// PrepareYield records that the active frame reached a cooperative or
// compiler-inserted preemption suspend point. The frame and its opaque LLVM
// handle remain owned by g; Resumed commits the transition only after the
// direct llvm.coro.resume wrapper has returned to the scheduler.
func PrepareYield(g *G, handle unsafe.Pointer, header *HeaderV1) bool {
	if !ValidG(g) || !resumeGateTaken(g) || handle == nil || header == nil || g.pending.kind != pendingNone || g.spawnChild != nil ||
		!releasableParkState(&g.park) {
		return false
	}
	frame := findFrame(g, handle)
	if frame == nil || frame != g.active || frame.header != header || frame.state != FrameActive ||
		header.SuspendReason != uint16(SuspendYield) ||
		header.Lifecycle != uint16(FrameSuspended) {
		return false
	}
	g.pending = pendingTransition{kind: pendingYield, from: frame}
	return true
}

// PrepareParkSet records a V2 multi-source park. Every candidate operation is
// already attached and producer-visible; CommitParkSet is the exact owner-P
// claim that makes the logical ticket eligible for SourceSet resolution.
// Completion may have been published early in an OperationRecord, but no
// callback receives G, ParkState, or an LLVM handle.
func PrepareParkSet(g *G, handle unsafe.Pointer, header *HeaderV1, ticket ParkTicket, record *WaitSetRecord) bool {
	if !AuditEnabled {
		if g == nil || handle == nil || header == nil || g.pending.kind != pendingNone || g.spawnChild != nil ||
			g.isWaiting() || g.park.phase != parkSealed || ticket != g.park.ticket ||
			record == nil || record.g != g || record.ticket != ticket || record.state != waitSetRecordPreparing {
			return false
		}
		frame := g.active
		if frame == nil || frame.handle != handle || frame.header != header || frame.state != FrameActive ||
			frame.parkWait != nil ||
			header.SuspendReason != uint16(SuspendPark) ||
			header.Lifecycle != uint16(FrameSuspended) {
			return false
		}
		if !CommitParkSet(&g.park, ticket) {
			return false
		}
		record.state = waitSetRecordCommitted
		frame.parkWait = record
		g.pending = pendingTransition{kind: pendingParkSet, from: frame}
		return true
	}
	if !ValidG(g) || !resumeGateTaken(g) || handle == nil || header == nil || g.pending.kind != pendingNone || g.spawnChild != nil ||
		g.isWaiting() ||
		!validParkState(&g.park) || g.park.phase != parkSealed || ticket != g.park.ticket ||
		!validPreparingWaitSetRecord(record, &g.park, ticket) {
		return false
	}
	frame := findFrame(g, handle)
	if frame == nil || frame != g.active || frame.header != header || frame.state != FrameActive ||
		frame.parkWait != nil ||
		header.SuspendReason != uint16(SuspendPark) ||
		header.Lifecycle != uint16(FrameSuspended) {
		return false
	}
	for link := g.park.head; link != nil; link = link.next {
		if link.wait != record {
			return false
		}
	}
	if !CommitParkSet(&g.park, ticket) {
		return false
	}
	record.state = waitSetRecordCommitted
	frame.parkWait = record
	g.pending = pendingTransition{kind: pendingParkSet, from: frame}
	return true
}

func unlinkFrame(g *G, target *Frame) bool {
	if g == nil || target == nil {
		return false
	}
	if g.frames == target {
		g.frames = target.next
		target.next = nil
		return true
	}
	for previous := g.frames; previous != nil; previous = previous.next {
		if previous.next == target {
			previous.next = target.next
			target.next = nil
			return true
		}
	}
	return false
}

func promoteFrameToHead(g *G, target *Frame) bool {
	if g == nil || target == nil {
		return false
	}
	if g.frames == target {
		return true
	}
	if !unlinkFrame(g, target) {
		return false
	}
	target.next = g.frames
	g.frames = target
	return true
}

// ReleaseFrame validates the compiler deallocation callback and unlinks its
// combined allocation. The adapter must clear/free the returned range and
// must not dereference the Frame afterwards.
func ReleaseFrame(g *G, storage unsafe.Pointer, size, align uintptr, descriptor unsafe.Pointer) (unsafe.Pointer, uintptr, bool) {
	if !ValidG(g) || !gPreemptEnabledAtDepthZero(g) || storage == nil {
		return nil, 0, false
	}
	total, layoutOK := FrameAllocationSize(size, align)
	frame := FrameFromStorage(storage)
	aligned, storageOK := AlignedStorage(unsafe.Pointer(frame), align)
	if frame == nil || !layoutOK || !storageOK || aligned != storage ||
		frame.owner != g || frame.header == nil || frame.header.Descriptor != descriptor || frame.allocationSize != total ||
		frame.state != FrameDestroyPending ||
		g.destroyTarget != frame || frame.parkWait != nil ||
		frame.header.Lifecycle != uint16(FrameDestroyPending) {
		return nil, 0, false
	}
	raw := unsafe.Pointer(frame)
	if !unlinkFrame(g, frame) {
		return nil, 0, false
	}
	frame.state = FrameDestroyed
	frame.panicLine = frame.header.Line
	frame.header.Lifecycle = uint16(FrameDestroyed)
	g.destroyTarget = nil
	if g.pending.kind == pendingInlineDestroy && g.pending.target == frame &&
		g.pending.from == frame.parent {
		g.pending.target = nil
	}
	return raw, total, true
}

// ReleaseFrameCompiler consumes the exact llvm.coro.free callback adjacent to
// one scheduler-issued destroy. The destroy target and newest frame are the
// same dynamic allocation on the ordinary managed path. Exceptional or legacy
// shapes retain ReleaseFrame's complete unlink search and validation.
func ReleaseFrameCompiler(
	g *G, storage unsafe.Pointer, size, align uintptr, descriptor unsafe.Pointer,
) (metadata, raw unsafe.Pointer, total uintptr, ok bool) {
	if !AuditEnabled && g != nil {
		frame := g.destroyTarget
		if frame != nil && frame.header != nil && !frame.borrowedStorage() && g.frames == frame {
			g.frames = frame.next
			frame.next = nil
			allocationBase := frame.header.AllocationBase
			allocationSize := frame.allocationSize
			frame.state = FrameDestroyed
			frame.panicLine = frame.header.Line
			frame.header.Lifecycle = uint16(FrameDestroyed)
			g.destroyTarget = nil
			if g.pending.kind == pendingInlineDestroy && g.pending.target == frame &&
				g.pending.from == frame.parent {
				g.pending.target = nil
			}
			return unsafe.Pointer(frame), allocationBase, allocationSize, true
		}
	}
	return releaseFrameCompilerSlow(g, storage, size, align, descriptor)
}

// ReleaseOrRetainFrameCompiler fuses ReleaseFrameCompiler with the panic-trace
// retention check for __llgo_coro_frame_free_v1. On the ordinary non-panicking
// dynamic frame path under !AuditEnabled, this completes in a single leaf call
// without crossing the package boundary twice more to query panic retention.
func ReleaseOrRetainFrameCompiler(
	g *G, storage unsafe.Pointer, size, align uintptr, descriptor unsafe.Pointer,
) (raw unsafe.Pointer, total uintptr, retained, ok bool) {
	if !AuditEnabled && g != nil {
		frame := g.destroyTarget
		if frame != nil && frame.header != nil && !frame.borrowedStorage() && g.frames == frame {
			g.frames = frame.next
			frame.next = nil
			allocationBase := frame.header.AllocationBase
			allocationSize := frame.allocationSize
			frame.state = FrameDestroyed
			frame.panicLine = frame.header.Line
			frame.header.Lifecycle = uint16(FrameDestroyed)
			g.destroyTarget = nil
			if g.pending.kind == pendingInlineDestroy && g.pending.target == frame &&
				g.pending.from == frame.parent {
				g.pending.target = nil
			}
			if !frame.retainPanicTrace && !g.panicUnwind {
				return allocationBase, allocationSize, false, true
			}
			return retainReleasedFrameCompilerSlow(g, frame, allocationBase, allocationSize)
		}
	}
	return releaseOrRetainFrameCompilerSlow(g, storage, size, align, descriptor)
}

//go:noinline
func retainReleasedFrameCompilerSlow(
	g *G, frame *Frame, raw unsafe.Pointer, total uintptr,
) (unsafe.Pointer, uintptr, bool, bool) {
	metadata := unsafe.Pointer(frame)
	retained := RetainPendingPanicTraceFrameCompiler(g, metadata, raw, total) ||
		RetainPanicTraceFrameCompiler(g, metadata, raw, total)
	return raw, total, retained, true
}

//go:noinline
func releaseOrRetainFrameCompilerSlow(
	g *G, storage unsafe.Pointer, size, align uintptr, descriptor unsafe.Pointer,
) (unsafe.Pointer, uintptr, bool, bool) {
	metadata, raw, total, ok := ReleaseFrameCompiler(g, storage, size, align, descriptor)
	if !ok {
		return nil, 0, false, false
	}
	retained := RetainPendingPanicTraceFrameCompiler(g, metadata, raw, total) ||
		RetainPanicTraceFrameCompiler(g, metadata, raw, total)
	return raw, total, retained, true
}

//go:noinline
func releaseFrameCompilerSlow(
	g *G, storage unsafe.Pointer, size, align uintptr, descriptor unsafe.Pointer,
) (metadata, raw unsafe.Pointer, total uintptr, ok bool) {
	if !AuditEnabled && g != nil {
		frame := g.destroyTarget
		if frame != nil && frame.header != nil && !frame.borrowedStorage() && unlinkFrame(g, frame) {
			allocationBase := frame.header.AllocationBase
			allocationSize := frame.allocationSize
			frame.state = FrameDestroyed
			frame.panicLine = frame.header.Line
			frame.header.Lifecycle = uint16(FrameDestroyed)
			g.destroyTarget = nil
			if g.pending.kind == pendingInlineDestroy && g.pending.target == frame &&
				g.pending.from == frame.parent {
				g.pending.target = nil
			}
			return unsafe.Pointer(frame), allocationBase, allocationSize, true
		}
	}
	preempt := uint32(preemptDisabled)
	if g != nil {
		preempt = preemptLoad(&g.preempt)
	}
	if ValidG(g) && (preempt == preemptIdle || preempt == preemptRequested) && storage != nil &&
		align != 0 && align&(align-1) == 0 {
		frame := g.destroyTarget
		var allocationBase unsafe.Pointer
		var allocationSize uintptr
		if frame != nil && frame.header != nil {
			allocationBase = frame.header.AllocationBase
			allocationSize = frame.allocationSize
		}
		overhead := unsafe.Sizeof(compilerFrameAllocationReceiptV1{})
		layoutOK := align-1 <= ^uintptr(0)-overhead && allocationSize >= size &&
			allocationSize-size == overhead+align-1
		if frame != nil && layoutOK && uintptr(storage)%align == 0 &&
			FrameFromStorage(storage) == frame &&
			frame.owner == g && frame.header != nil && frame.header.Descriptor == descriptor &&
			frame.state == FrameDestroyPending && frame.parkWait == nil &&
			uintptr(allocationBase)%unsafe.Alignof(Frame{}) == 0 &&
			allocationContains(allocationBase, allocationSize, storage, size) &&
			allocationContains(allocationBase, allocationSize, unsafe.Pointer(frame), unsafe.Sizeof(Frame{})) &&
			frame.header.Lifecycle == uint16(FrameDestroyPending) {
			unlinked := false
			if g.frames == frame {
				g.frames = frame.next
				frame.next = nil
				unlinked = true
			} else {
				unlinked = unlinkFrame(g, frame)
			}
			if unlinked {
				frame.state = FrameDestroyed
				frame.panicLine = frame.header.Line
				frame.header.Lifecycle = uint16(FrameDestroyed)
				g.destroyTarget = nil
				if g.pending.kind == pendingInlineDestroy && g.pending.target == frame &&
					g.pending.from == frame.parent {
					g.pending.target = nil
				}
				return unsafe.Pointer(frame), allocationBase, allocationSize, true
			}
		}
	}
	legacyRaw, legacyTotal, legacyOK := ReleaseFrame(g, storage, size, align, descriptor)
	return legacyRaw, legacyRaw, legacyTotal, legacyOK
}

// PrepareBorrowedFrameReleaseCompiler validates and unlinks the exact child
// whose LLVM destruction callback supplies its complete borrowed storage span.
// The adapter must relocate retained trace metadata before clearing that span.
func PrepareBorrowedFrameReleaseCompiler(
	g *G, handle unsafe.Pointer, size, align uintptr, descriptor unsafe.Pointer,
) (metadata unsafe.Pointer, retained, ok bool) {
	if !ValidG(g) || handle == nil || !gPreemptEnabledAtDepthZero(g) ||
		align == 0 || align&(align-1) != 0 || uintptr(handle)%align != 0 {
		return nil, false, false
	}
	frame := g.destroyTarget
	if frame == nil || !frame.borrowedStorage() || frame.handle != handle ||
		frame.owner != g || frame.allocationSize != 0 || frame.header == nil ||
		frame.header.Descriptor != descriptor || descriptor == nil ||
		!allocationContains(handle, size, unsafe.Pointer(frame), unsafe.Sizeof(Frame{})) ||
		!allocationContains(handle, size, unsafe.Pointer(frame.header), unsafe.Sizeof(HeaderV1{})) {
		return nil, false, false
	}
	inline := g.pending.kind == pendingInlineDestroy && g.pending.target == frame &&
		g.pending.from == frame.parent
	previousTail := g.panicTraceTail
	if !CommitFrameDestroyV2(g, handle) {
		return nil, false, false
	}
	if inline {
		g.pending.target = nil
	}
	retained = frame.state == FrameTraceRetained
	if retained {
		// The LLVM handle is dead. Reuse its word for the exact previous tail
		// until the adjacent adapter relocates this node. The private property
		// makes this receipt distinct from legacy borrowed trace retention.
		frame.handle = unsafe.Pointer(previousTail)
		frame.properties |= frameBorrowedReleasePrepared
	}
	return unsafe.Pointer(frame), retained, true
}

// BorrowedPanicTraceAllocationSize is the owned metadata extent required only
// when a destroyed borrowed child contributes to an exceptional trace.
func BorrowedPanicTraceAllocationSize() uintptr {
	return unsafe.Sizeof(Frame{})
}

// RelocateBorrowedPanicTraceFrameCompiler moves the newly appended trace tail
// out of dead LLVM storage. No retained node may outlive its borrowed lifetime:
// LLVM can reuse that storage immediately after the destroy call returns.
func RelocateBorrowedPanicTraceFrameCompiler(
	g *G, metadata, raw unsafe.Pointer, total uintptr,
) bool {
	if !ValidG(g) || !activePanicTrace(g) || metadata == nil || raw == nil ||
		total != unsafe.Sizeof(Frame{}) || uintptr(raw)%unsafe.Alignof(Frame{}) != 0 ||
		allocationContains(raw, total, metadata, 1) ||
		allocationContains(metadata, unsafe.Sizeof(Frame{}), raw, 1) {
		return false
	}
	frame := (*Frame)(metadata)
	if g.destroyTarget != nil || g.panicTraceTail != frame || !frame.borrowedStorage() ||
		frame.owner != g || frame.state != FrameTraceRetained || frame.allocationSize != 0 ||
		frame.header == nil || frame.next != nil || frame.properties&frameBorrowedReleasePrepared == 0 {
		return false
	}
	// PrepareBorrowedFrameReleaseCompiler captured the previous tail in the
	// dead handle word. The compiler-owned no-suspend interval permits a
	// constant-time exact-tail proof; walking every retained ancestor here
	// would make a deep exceptional unwind quadratic.
	previous := (*Frame)(frame.handle)
	if previous == nil {
		if g.panicTraceCount != 1 || g.panicTraceHead != frame {
			return false
		}
	} else if g.panicTraceCount < 2 || g.panicTraceHead == frame ||
		previous.owner != g || previous.state != FrameTraceRetained ||
		previous.next != frame || previous.parent != frame {
		return false
	}
	relocated := (*Frame)(raw)
	*relocated = *frame
	relocated.properties &^= frameBorrowedStorage | frameBorrowedReleasePrepared
	relocated.handle = raw
	relocated.allocationSize = total
	if previous == nil {
		g.panicTraceHead = relocated
	} else {
		previous.next = relocated
		previous.parent = relocated
	}
	g.panicTraceTail = relocated
	return true
}

// CommitFrameDestroyV2 completes the physical destroy of an allocation-elided
// static frame. A dynamic frame has already been unlinked by ReleaseFrame and
// is accepted without a second mutation. The adapter invokes this immediately
// after every llvm.coro.destroy, before any logical Destroyed transition.
func CommitFrameDestroyV2(g *G, handle unsafe.Pointer) bool {
	if !ValidG(g) || handle == nil || !gPreemptEnabledAtDepthZero(g) {
		return false
	}
	frame := g.destroyTarget
	if frame == nil {
		// The dynamic free callback already consumed the exact target. A stale
		// schedulable frame with the same handle would make that receipt invalid.
		return findFrame(g, handle) == nil
	}
	if frame.handle != handle || !frame.borrowedStorage() ||
		frame.allocationSize != 0 || frame.owner != g ||
		frame.header == nil || frame.parkWait != nil || frame.state != FrameDestroyPending ||
		frame.header.AllocationBase != unsafe.Pointer(frame) ||
		frame.header.Lifecycle != uint16(FrameDestroyPending) || !unlinkFrame(g, frame) {
		return false
	}
	frame.state = FrameDestroyed
	frame.panicLine = frame.header.Line
	frame.header.Lifecycle = uint16(FrameDestroyed)
	g.destroyTarget = nil
	if retainDestroyedBorrowedPanicTraceFrame(g, frame) {
		return true
	}
	Zero(unsafe.Pointer(frame), unsafe.Sizeof(Frame{}))
	return true
}

// CommitFrameDestroyCompiler consumes the receipt produced synchronously by
// the immediately preceding compiler-owned llvm.coro.destroy. A dynamic frame
// can clear destroyTarget only through ReleaseFrame after validating the exact
// storage, descriptor, size, lifecycle, and target. Allocation-elided frames
// retain destroyTarget and therefore use the complete unlink transaction.
func CommitFrameDestroyCompiler(g *G, handle unsafe.Pointer) bool {
	if !AuditEnabled && g != nil && g.destroyTarget == nil {
		return true
	}
	if ValidG(g) && handle != nil && gPreemptEnabledAtDepthZero(g) &&
		g.destroyTarget == nil {
		return true
	}
	return CommitFrameDestroyV2(g, handle)
}

// PanicTraceFrameSnapshot is the allocation-free diagnostic prefix retained
// from one destroyed physical frame. Function and File point into immutable
// descriptor storage emitted by the compiler.
type PanicTraceFrameSnapshot struct {
	Function string
	File     string
	Line     uint32
	Hidden   bool
}

// LogicalPanicTraceMode distinguishes a language operation which starts a new
// panic from one synchronous outcome frame which merely forwards its child's
// panic. The distinction cannot be reconstructed from the interface words:
// panic(x) may replace an older panic(x) with bit-identical payloads.
type LogicalPanicTraceMode uint32

const (
	LogicalPanicTraceNew LogicalPanicTraceMode = iota
	LogicalPanicTracePropagate
	// LogicalPanicTraceAdoptPropagate is emitted only by the compiler's
	// synchronous-ramp outcome propagator coroutine. A sync-fast ramp runs
	// on its caller's physical frame, so a panicking $outcome callee leaves
	// the retained trace attached to that caller (or an outer ordinary-await
	// ancestor across SingleAwait ramps). Adopting carrier ownership validates
	// that exact suspended call chain and payload identity before moving tail
	// ownership to the active propagator frame.
	LogicalPanicTraceAdoptPropagate
)

// LogicalPanicTraceFrameAllocationSize is the exact target-neutral allocation
// required for one cold-path logical trace node. Logical outcome functions do
// not own an LLVM frame; allocating this private Frame only after a panic keeps
// their normal synchronous call path allocation-free.
func LogicalPanicTraceFrameAllocationSize() uintptr {
	return unsafe.Sizeof(Frame{})
}

func activeLogicalPanicTraceCarrier(g *G) (*Frame, bool) {
	if !ValidG(g) || !resumeGateTaken(g) || g.state != GRunning ||
		g.pending != (pendingTransition{}) || g.destroyTarget != nil || g.destroysRoot() ||
		g.isQueued() || g.nextReady != nil || g.isWaiting() ||
		g.spawnChild != nil || g.spawnParent != nil || g.spawnP != nil ||
		!releasableParkState(&g.park) || g.panicUnwind ||
		!emptyPanicRecord(&g.panicRecord) {
		return nil, false
	}
	frame := g.active
	if frame == nil || frame.owner != g || frame.handle == nil || frame.header == nil ||
		frame.state != FrameActive || frame.header.G != unsafe.Pointer(g) ||
		frame.header.SuspendReason != uint16(SuspendNone) ||
		frame.header.Lifecycle != uint16(FrameActive) {
		return nil, false
	}
	return frame, true
}

// adoptableLogicalPanicTraceAncestor proves that target is an ordinary
// suspended-await ancestor of child (crossing no recover-armed boundary).
func adoptableLogicalPanicTraceAncestor(g *G, child, target *Frame) bool {
	if g == nil || child == nil || target == nil || child == target {
		return false
	}
	for frame := child; frame.parent != nil; frame = frame.parent {
		parent := frame.parent
		if !validPanicAncestor(g, parent) || frame.header == nil ||
			frame.header.Parent != parent.handle {
			return false
		}
		record := &parent.completion
		if !emptyCompletionRecord(record) &&
			(record.child != frame.handle || record.status != completionArmed) {
			return false
		}
		if parent == target {
			return true
		}
	}
	return false
}

// PrepareLogicalPanicTrace validates one compiler-emitted cold-path logical
// frame. A new panic first detaches any older trace owned by the active
// physical carrier (or its active deferred recovery owner); the runtime adapter
// drains those allocations before it allocates the replacement node. Ordinary
// propagation is read-only and requires the exact child identity already
// retained on this carrier. Adopt-propagate transfers tail ownership from a
// validated ordinary-await ancestor to the active outcome-propagator carrier.
func PrepareLogicalPanicTrace(
	g *G, mode LogicalPanicTraceMode, typeWord, dataWord unsafe.Pointer,
) bool {
	carrier, ok := activeLogicalPanicTraceCarrier(g)
	if !ok || typeWord == nil || !emptyPanicTrace(g) && !activePanicTrace(g) {
		return false
	}
	switch mode {
	case LogicalPanicTraceNew:
		if activePanicTrace(g) && panicTraceCarrier(g) != carrier {
			recoveryOwner, validScope := panicTraceRecoveryOwner(carrier)
			if !validScope || recoveryOwner == nil || panicTraceCarrier(g) != recoveryOwner {
				return false
			}
		}
		return stagePanicTraceDiscard(g)
	case LogicalPanicTracePropagate:
		if !activePanicTrace(g) || panicTraceCarrier(g) != carrier {
			return false
		}
		existingType, existingData, valid := panicTraceIdentity(g.panicTraceHead)
		return valid && existingType == typeWord && existingData == dataWord
	case LogicalPanicTraceAdoptPropagate:
		if !activePanicTrace(g) {
			return false
		}
		existingType, existingData, valid := panicTraceIdentity(g.panicTraceHead)
		if !valid || existingType != typeWord || existingData != dataWord {
			return false
		}
		traceCarrier := panicTraceCarrier(g)
		if traceCarrier == carrier {
			return true
		}
		if !adoptableLogicalPanicTraceAncestor(g, carrier, traceCarrier) {
			return false
		}
		g.panicTraceTail.parent = carrier
		return true
	default:
		return false
	}
}

// RetainLogicalPanicTraceFrame initializes and appends one allocator-owned
// trace-only Frame for a synchronous outcome body. The tail's parent is the
// still-live physical carrier; when another logical node is appended, that
// ancestry edge becomes the trace next edge. This preserves the same chain
// invariant later used when llvm.coro.destroy appends the physical carrier.
func RetainLogicalPanicTraceFrame(
	g *G,
	raw unsafe.Pointer,
	total uintptr,
	descriptorPointer unsafe.Pointer,
	line uint32,
	mode LogicalPanicTraceMode,
	typeWord, dataWord unsafe.Pointer,
) bool {
	carrier, ok := activeLogicalPanicTraceCarrier(g)
	if !ok || raw == nil || total != LogicalPanicTraceFrameAllocationSize() ||
		uintptr(raw)%unsafe.Alignof(Frame{}) != 0 || descriptorPointer == nil ||
		typeWord == nil || g.panicTraceCount == ^uint32(0) {
		return false
	}
	descriptor := (*FrameDescriptorV1)(descriptorPointer)
	if descriptor.Version != 1 ||
		descriptor.Flags&^frameDescriptorAllowedFlagsV1 != 0 ||
		len(descriptor.Function) == 0 {
		return false
	}
	frame := (*Frame)(raw)
	if *frame != (Frame{}) {
		return false
	}
	switch mode {
	case LogicalPanicTraceNew:
		if !emptyPanicTrace(g) {
			return false
		}
	case LogicalPanicTracePropagate, LogicalPanicTraceAdoptPropagate:
		if !activePanicTrace(g) || panicTraceCarrier(g) != carrier {
			return false
		}
		existingType, existingData, valid := panicTraceIdentity(g.panicTraceHead)
		if !valid || existingType != typeWord || existingData != dataWord {
			return false
		}
	default:
		return false
	}

	frame.owner = g
	frame.handle = raw
	frame.header = (*HeaderV1)(descriptorPointer)
	frame.allocationSize = total
	frame.panicLine = line
	frame.state = FrameTraceRetained
	frame.parent = carrier
	if emptyPanicTrace(g) {
		frame.completion = CompletionRecord{
			status:   CompletionPanic,
			typeWord: typeWord,
			dataWord: dataWord,
		}
		g.panicTraceHead = frame
	} else {
		tail := g.panicTraceTail
		if tail == nil || tail.next != nil || tail.parent != carrier {
			Zero(raw, total)
			return false
		}
		tail.next = frame
		// LoadPanicTraceFrame requires every non-tail ancestry edge to equal
		// its iteration edge. The new tail remains attached to carrier.
		tail.parent = frame
	}
	g.panicTraceTail = frame
	g.panicTraceCount++
	return true
}

func descriptorTraceFrameSnapshot(
	descriptorPointer unsafe.Pointer,
	line uint32,
) (PanicTraceFrameSnapshot, bool) {
	if descriptorPointer == nil {
		return PanicTraceFrameSnapshot{}, false
	}
	descriptor := (*FrameDescriptorV1)(descriptorPointer)
	if descriptor.Version != 1 ||
		descriptor.Flags&^frameDescriptorAllowedFlagsV1 != 0 ||
		len(descriptor.Function) == 0 {
		return PanicTraceFrameSnapshot{}, false
	}
	return PanicTraceFrameSnapshot{
		Function: descriptor.Function,
		File:     descriptor.File,
		Line:     line,
		Hidden:   descriptor.Flags&FrameDescriptorTraceHiddenV1 != 0,
	}, true
}

func activeTraceFrameSnapshot(g *G, frame *Frame, active bool) (PanicTraceFrameSnapshot, bool) {
	if frame == nil || frame.owner != g || frame.handle == nil || frame.header == nil ||
		frame.header.G != unsafe.Pointer(g) || frame.header.Descriptor == nil {
		return PanicTraceFrameSnapshot{}, false
	}
	header := frame.header
	if active {
		activeHeader := frame.state == FrameActive &&
			header.SuspendReason == uint16(SuspendNone) &&
			header.Lifecycle == uint16(FrameActive)
		// In the narrow worker-result reconciliation window scheduler ownership
		// is already active while the spilled header still describes the
		// preceding park.
		parkResumeHeader := frame.state == FrameActive &&
			header.SuspendReason == uint16(SuspendPark) &&
			header.Lifecycle == uint16(FrameSuspended)
		if !activeHeader && !parkResumeHeader {
			return PanicTraceFrameSnapshot{}, false
		}
	} else if frame.state != FrameSuspended ||
		header.SuspendReason != uint16(SuspendCall) ||
		header.Lifecycle != uint16(FrameSuspended) {
		return PanicTraceFrameSnapshot{}, false
	}
	return descriptorTraceFrameSnapshot(header.Descriptor, header.Line)
}

func activeTraceOwner(g *G) bool {
	return ValidG(g) && resumeGateTaken(g) && g.state == GRunning &&
		g.active != nil && g.pending == (pendingTransition{}) && g.destroyTarget == nil &&
		!g.destroysRoot() && g.spawnChild == nil
}

func physicalTraceFrames(
	g *G,
	child *Frame,
	activeLeaf bool,
	snapshots []PanicTraceFrameSnapshot,
) (int, bool) {
	if child == nil || len(snapshots) == 0 {
		return 0, false
	}
	n := 0
	for frame := child; frame != nil; frame = frame.parent {
		if n == len(snapshots) {
			return 0, false
		}
		snapshot, ok := activeTraceFrameSnapshot(g, frame, activeLeaf && frame == child)
		if !ok {
			return 0, false
		}
		parent := frame.parent
		if parent == nil {
			if frame != g.root || frame.header.Parent != nil {
				return 0, false
			}
		} else if frame.header.Parent != parent.handle {
			return 0, false
		}
		snapshots[n] = snapshot
		n++
	}
	return n, true
}

// ActiveTraceFrames snapshots the current physical stackless ancestry from
// the executing leaf toward the command root. Every private parent pointer is
// checked against the independently spilled compiler handle before its
// descriptor is exposed. The operation is allocation-free and fail-closed:
// callers must discard the destination when the returned boolean is false.
//
// A foreign worker deliberately owns neither G nor this ancestry. Its result
// hook may call ActiveTraceFrames after the exact completion returns to the
// owning executor, joining bounded native fault identities to Go frames without
// reverse-looking-up function addresses or maintaining a shadow stack.
func ActiveTraceFrames(g *G, snapshots []PanicTraceFrameSnapshot) (int, bool) {
	if !activeTraceOwner(g) || len(snapshots) == 0 {
		return 0, false
	}
	return physicalTraceFrames(g, g.active, true, snapshots)
}

func emptyPanicTrace(g *G) bool {
	return g != nil && g.panicTraceHead == nil && g.panicTraceTail == nil &&
		g.panicTraceCount == 0
}

func activePanicTrace(g *G) bool {
	return g != nil && g.panicTraceHead != nil && g.panicTraceTail != nil &&
		g.panicTraceCount != 0
}

// panicTraceCarrier is the still-live frame which owns continued propagation
// of the retained trace. A retained frame preserves its logical parent, so the
// tail carries this fact without adding another pointer to every G.
func panicTraceCarrier(g *G) *Frame {
	if !activePanicTrace(g) {
		return nil
	}
	return g.panicTraceTail.parent
}

// A staged discard reuses the active head while tail=nil/count=0. The runtime
// adapter drains it synchronously before the compiler hook returns, so no
// second G pointer or target allocator dependency enters the scheduler core.
func stagedPanicTraceDiscard(g *G) bool {
	return g != nil && g.panicTraceHead != nil && g.panicTraceTail == nil &&
		g.panicTraceCount == 0
}

func panicTraceIdentity(frame *Frame) (typeWord, dataWord unsafe.Pointer, ok bool) {
	if frame == nil {
		return nil, nil, false
	}
	record := &frame.completion
	return record.typeWord, record.dataWord,
		record.status == CompletionPanic && record.child == nil && record.typeWord != nil
}

func canStagePanicTraceDiscard(g *G) bool {
	return emptyPanicTrace(g) || activePanicTrace(g)
}

func stagePanicTraceDiscard(g *G) bool {
	if !canStagePanicTraceDiscard(g) {
		return false
	}
	if emptyPanicTrace(g) {
		return true
	}
	g.panicTraceTail = nil
	g.panicTraceCount = 0
	return true
}

// ReplacePanicTrace applies the compiler's exact language-semantic signal that
// cleanup is about to replace the currently propagated panic. Payload identity
// is deliberately absent: panic(x) may replace an older panic(x) with identical
// interface words, which cannot be inferred after publication. The detached
// trace is released synchronously by the runtime adapter before it returns to
// generated code.
func ReplacePanicTrace(g *G, handle unsafe.Pointer) bool {
	if !ValidG(g) || !resumeGateTaken(g) || handle == nil ||
		g.pending != (pendingTransition{}) || g.destroyTarget != nil || g.destroysRoot() ||
		g.isQueued() || g.nextReady != nil || g.isWaiting() ||
		g.spawnChild != nil || g.spawnParent != nil || g.spawnP != nil ||
		!releasableParkState(&g.park) || g.panicUnwind ||
		!emptyPanicRecord(&g.panicRecord) {
		return false
	}
	frame := findFrame(g, handle)
	if frame == nil || frame != g.active || frame.owner != g ||
		frame.header == nil || frame.state != FrameActive ||
		frame.header.G != unsafe.Pointer(g) ||
		frame.header.SuspendReason != uint16(SuspendNone) ||
		frame.header.Lifecycle != uint16(FrameActive) {
		return false
	}
	if activePanicTrace(g) && panicTraceCarrier(g) != frame {
		return false
	}
	return stagePanicTraceDiscard(g)
}

func retainPanicTraceFrameMetadata(
	g *G, frame *Frame, raw unsafe.Pointer, total uintptr, typeWord, dataWord unsafe.Pointer,
) bool {
	if !ValidG(g) || frame == nil || typeWord == nil ||
		g.destroyTarget != nil || g.panicTraceCount == ^uint32(0) ||
		!emptyPanicTrace(g) && !activePanicTrace(g) {
		return false
	}
	if frame.borrowedStorage() {
		if raw != nil || total != 0 || frame.allocationSize != 0 {
			return false
		}
	} else {
		if raw == nil || total == 0 || frame.allocationSize != total {
			return false
		}
		// Compatibility frames live at raw. Compact compiler frames live inside
		// the LLVM range and carry raw in their still-live header until this
		// transaction deliberately clears it.
		if raw != unsafe.Pointer(frame) &&
			(frame.header == nil || frame.header.AllocationBase != raw ||
				!allocationContains(raw, total, unsafe.Pointer(frame), unsafe.Sizeof(Frame{}))) {
			return false
		}
	}
	if frame.owner != g || frame.state != FrameDestroyed || frame.next != nil || frame.header == nil ||
		!emptyCompletionRecord(&frame.completion) {
		return false
	}
	descriptorPointer := frame.header.Descriptor
	if descriptorPointer == nil {
		return false
	}
	descriptor := (*FrameDescriptorV1)(descriptorPointer)
	if descriptor.Version != 1 ||
		descriptor.Flags & ^frameDescriptorAllowedFlagsV1 != 0 ||
		len(descriptor.Function) == 0 {
		return false
	}
	if activePanicTrace(g) {
		existingType, existingData, ok := panicTraceIdentity(g.panicTraceHead)
		if !ok || existingType != typeWord || existingData != dataWord {
			return false
		}
		// Destroy order must extend the exact logical ancestry of the current
		// panic. A replacement trace is detached before its first new frame is
		// retained, so silently joining unrelated frame chains is never valid.
		if panicTraceCarrier(g) != frame {
			return false
		}
	}
	if !frame.borrowedStorage() {
		// The LLVM handle is dead and the frame is no longer schedulable. Reuse
		// its handle word for the physical allocation base so compact metadata
		// embedded inside LLVM storage can later release the whole allocation
		// without adding a permanent pointer to every live frame.
		frame.handle = raw
	}
	// The compiler header dies with the LLVM frame. Preserve only its immutable
	// descriptor in the same pointer word for diagnostic trace iteration.
	frame.header = (*HeaderV1)(descriptorPointer)
	frame.state = FrameTraceRetained
	frame.retainPanicTrace = false
	if emptyPanicTrace(g) {
		frame.completion = CompletionRecord{
			status:   CompletionPanic,
			typeWord: typeWord,
			dataWord: dataWord,
		}
		g.panicTraceHead = frame
	} else {
		g.panicTraceTail.next = frame
	}
	g.panicTraceTail = frame
	g.panicTraceCount++
	return true
}

func retainPanicTraceFrame(
	g *G,
	raw unsafe.Pointer,
	total uintptr,
	typeWord, dataWord unsafe.Pointer,
) bool {
	if raw == nil {
		return false
	}
	return retainPanicTraceFrameMetadata(g, (*Frame)(raw), raw, total, typeWord, dataWord)
}

func retainDestroyedBorrowedPanicTraceFrame(g *G, frame *Frame) bool {
	if frame == nil || !frame.borrowedStorage() {
		return false
	}
	if frame.retainPanicTrace && frame.parent != nil &&
		frame.parent.completion.status == CompletionPanic &&
		frame.parent.completion.child == frame.handle &&
		frame.parent.completion.typeWord != nil {
		record := frame.parent.completion
		return retainPanicTraceFrameMetadata(
			g, frame, nil, 0, record.typeWord, record.dataWord,
		)
	}
	if g.panicUnwind && publishedPanicRecord(&g.panicRecord) {
		return retainPanicTraceFrameMetadata(
			g, frame, nil, 0, g.panicRecord.typeWord, g.panicRecord.dataWord,
		)
	}
	return false
}

// RetainPendingPanicTraceFrame transfers one managed child frame whose panic
// remains owned by its resumed parent. The parent CompletionRecord supplies
// the stable panic identity; later propagation appends ancestors, while an
// exact recover/replacement stages the chain for adapter-owned release.
func RetainPendingPanicTraceFrame(g *G, raw unsafe.Pointer, total uintptr) bool {
	if !ValidG(g) || raw == nil {
		return false
	}
	return retainPendingPanicTraceFrame(g, (*Frame)(raw), raw, total)
}

func retainPendingPanicTraceFrame(
	g *G, frame *Frame, raw unsafe.Pointer, total uintptr,
) bool {
	if frame == nil || !frame.retainPanicTrace || raw == nil || !ValidG(g) {
		return false
	}
	if frame.parent == nil ||
		frame.parent.completion.status != CompletionPanic ||
		frame.parent.completion.child != frame.handle ||
		frame.parent.completion.typeWord == nil {
		return false
	}
	record := frame.parent.completion
	return retainPanicTraceFrameMetadata(
		g, frame, raw, total, record.typeWord, record.dataWord,
	)
}

// RetainPendingPanicTraceFrameCompiler retains metadata injected into the
// LLVM frame while preserving the distinct physical allocation base returned
// by the compact compiler allocator.
func RetainPendingPanicTraceFrameCompiler(
	g *G, metadata, raw unsafe.Pointer, total uintptr,
) bool {
	if metadata == nil {
		return false
	}
	return retainPendingPanicTraceFrame(g, (*Frame)(metadata), raw, total)
}

// RetainPanicTraceFrame transfers one terminal command-root frame allocation
// to the same trace chain. The LLVM handle is already destroyed and the frame
// is no longer schedulable; a caller which receives true must not clear or free
// raw. Runtime adapters must call this terminal form only when they own a
// no-return panic reporter.
func RetainPanicTraceFrame(g *G, raw unsafe.Pointer, total uintptr) bool {
	if g == nil || !g.panicUnwind || !ValidG(g) || !publishedPanicRecord(&g.panicRecord) {
		return false
	}
	record := &g.panicRecord
	return retainPanicTraceFrame(g, raw, total, record.typeWord, record.dataWord)
}

// RetainPanicTraceFrameCompiler is the compact-allocation form of
// RetainPanicTraceFrame. metadata may live inside raw rather than at its base.
func RetainPanicTraceFrameCompiler(
	g *G, metadata, raw unsafe.Pointer, total uintptr,
) bool {
	if g == nil || !g.panicUnwind || metadata == nil || !ValidG(g) ||
		!publishedPanicRecord(&g.panicRecord) {
		return false
	}
	record := &g.panicRecord
	return retainPanicTraceFrameMetadata(
		g, (*Frame)(metadata), raw, total, record.typeWord, record.dataWord,
	)
}

// PanicTraceDiscardPending reports the transient adapter-owned drain state.
// It is true only between a successful recovery/replacement transaction and
// the synchronous runtime hook that releases the detached allocations.
func PanicTraceDiscardPending(g *G) bool {
	return stagedPanicTraceDiscard(g) && ValidG(g)
}

// TakeDiscardedPanicTraceFrame pops one allocation from a trace staged by an
// exact recovery or panic replacement. A nil raw with ok=true means the drain
// is complete. The adapter owns zeroing/freeing each returned range.
func TakeDiscardedPanicTraceFrame(g *G) (raw unsafe.Pointer, total uintptr, ok bool) {
	if !ValidG(g) {
		return nil, 0, false
	}
	for {
		if emptyPanicTrace(g) {
			return nil, 0, true
		}
		if !stagedPanicTraceDiscard(g) {
			return nil, 0, false
		}
		frame := g.panicTraceHead
		if frame.owner != g || frame.state != FrameTraceRetained ||
			frame.header == nil {
			return nil, 0, false
		}
		if frame.borrowedStorage() {
			if frame.allocationSize != 0 {
				return nil, 0, false
			}
		} else if frame.allocationSize == 0 {
			return nil, 0, false
		}
		g.panicTraceHead = frame.next
		frame.next = nil
		frame.parent = nil
		frame.completion = CompletionRecord{}
		if frame.borrowedStorage() {
			Zero(unsafe.Pointer(frame), unsafe.Sizeof(Frame{}))
			continue
		}
		raw := frame.handle
		if raw == nil {
			return nil, 0, false
		}
		return raw, frame.allocationSize, true
	}
}

// FirstPanicTraceFrame returns the opaque cursor for the deepest retained
// physical frame. Frames are appended in llvm.coro.destroy order, so following
// Next walks from the panic site toward the command root.
func FirstPanicTraceFrame(g *G) unsafe.Pointer {
	if !ValidG(g) || !publishedPanicRecord(&g.panicRecord) ||
		!activePanicTrace(g) {
		return nil
	}
	return unsafe.Pointer(g.panicTraceHead)
}

func retainedPanicTraceFrame(
	g *G,
	frame *Frame,
) (snapshot PanicTraceFrameSnapshot, next *Frame, ok bool) {
	if frame == nil || frame.owner != g || frame.state != FrameTraceRetained || frame.header == nil ||
		frame.borrowedStorage() && frame.allocationSize != 0 ||
		!frame.borrowedStorage() && frame.allocationSize == 0 {
		return PanicTraceFrameSnapshot{}, nil, false
	}
	if frame == g.panicTraceTail {
		if frame.next != nil {
			return PanicTraceFrameSnapshot{}, nil, false
		}
	} else if frame.next == nil || frame.parent != frame.next {
		return PanicTraceFrameSnapshot{}, nil, false
	}
	snapshot, ok = descriptorTraceFrameSnapshot(unsafe.Pointer(frame.header), frame.panicLine)
	if !ok {
		return PanicTraceFrameSnapshot{}, nil, false
	}
	return snapshot, frame.next, true
}

// LoadPanicTraceFrame validates and snapshots one cursor retained by
// RetainPanicTraceFrame. next is nil only for the exact tail.
func LoadPanicTraceFrame(g *G, cursor unsafe.Pointer) (snapshot PanicTraceFrameSnapshot, next unsafe.Pointer, ok bool) {
	if !ValidG(g) || cursor == nil || !publishedPanicRecord(&g.panicRecord) ||
		!activePanicTrace(g) {
		return PanicTraceFrameSnapshot{}, nil, false
	}
	snapshot, frameNext, ok := retainedPanicTraceFrame(g, (*Frame)(cursor))
	return snapshot, unsafe.Pointer(frameNext), ok
}

// PrepareYieldCompiler validates the complete source-free ParkState once.
// A delivered wait retains its ticket history across later yields; that
// history does not retain a source or result lease. The adjacent physical
// return consumes this receipt without repeating the park/queue audit.
func PrepareYieldCompiler(g *G, handle unsafe.Pointer, header *HeaderV1) bool {
	if g != nil && g.runP != nil && g.runP.inlineAwaitDepth == 0 && g.runP.action.Handle == handle &&
		ValidG(g) && resumeGateTaken(g) && handle != nil && header != nil &&
		g.pending == (pendingTransition{}) && g.spawnChild == nil && releasableParkState(&g.park) {
		frame := g.active
		if frame != nil && frame == g.frames && frame.owner == g && frame.handle == handle && frame.header == header &&
			frame.state == FrameActive && header.G == unsafe.Pointer(g) &&
			header.SuspendReason == uint16(SuspendYield) && header.Lifecycle == uint16(FrameSuspended) {
			g.pending = pendingTransition{kind: pendingCompilerYield, from: frame}
			return true
		}
	}
	return PrepareYield(g, handle, header)
}
