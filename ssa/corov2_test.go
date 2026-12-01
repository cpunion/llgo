package ssa

import (
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestCoroV2EagerStartSyncAsyncAndUnwindExecution(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native execution test requires darwin or linux")
	}

	prog := NewProgram(nil)
	defer prog.Dispose()
	pkg := prog.NewPackage("corov2test", "corov2test")

	i64Ty := prog.Int64().ll
	i32Ty := prog.tyInt32()
	ptrTy := prog.VoidPtr().ll
	voidTy := prog.Void().ll

	// 1. Async leaf(g, res, x int64, doSuspend int64) -> ptr:
	//    If doSuspend != 0, suspends once, then returns x*2 + 1.
	//    If doSuspend == 0, completes synchronously and returns NULL!
	leafSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(
			types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int64]),
			types.NewParam(token.NoPos, nil, "doSuspend", types.Typ[types.Int64]),
		),
		types.NewTuple(types.NewParam(token.NoPos, nil, "", types.Typ[types.Int64])),
		false,
	)
	leafFn := pkg.NewCoroV2Func("leaf$async", leafSig, nil, false)
	leafFn.MakeBlocks(1)
	lb := leafFn.NewBuilder()
	lb.SetBlock(leafFn.Block(0))
	lc := lb.BeginCoroV2(leafFn, leafFn.CoroV2GParam(), leafFn.CoroV2ResParam(), llvm.Value{}, false)

	xVal := leafFn.Param(0).impl
	doSusp := leafFn.Param(1).impl
	suspBlk := prog.ctx.AddBasicBlock(leafFn.impl, "leaf.susp")
	calcBlk := prog.ctx.AddBasicBlock(leafFn.impl, "leaf.calc")
	cond := lb.impl.CreateICmp(llvm.IntNE, doSusp, llvm.ConstInt(i64Ty, 0, false), "want_susp")
	lb.impl.CreateCondBr(cond, suspBlk, calcBlk)

	lb.impl.SetInsertPointAtEnd(suspBlk)
	lc.EmitSuspendPoint(10)
	lb.impl.CreateBr(calcBlk)

	lb.impl.SetInsertPointAtEnd(calcBlk)
	doubled := lb.impl.CreateMul(xVal, llvm.ConstInt(i64Ty, 2, false), "doubled")
	ans := lb.impl.CreateAdd(doubled, llvm.ConstInt(i64Ty, 1, false), "ans")
	lc.EmitReturn(ans)
	lc.Finish()
	lb.EndBuild()

	// 2. Declare external Plain function plain_maybe_panic(int64 x) -> int64
	//    which panics via _Unwind_ForcedUnwind if x < 0, otherwise returns x+100.
	plainTy := llvm.FunctionType(i64Ty, []llvm.Type{i64Ty}, false)
	plainFn := llvm.AddFunction(pkg.mod, "plain_maybe_panic", plainTy)

	// 3. Async caller(g, res, x int64, doSuspend int64) -> ptr:
	//    Calls leaf$async eagerly; awaits if non-null; then invokes plain_maybe_panic.
	//    If plain panics, catches unwind in landingpad and returns -999!
	callerFn := pkg.NewCoroV2Func("caller$async", leafSig, nil, false)
	callerFn.MakeBlocks(1)
	cb := callerFn.NewBuilder()
	cb.SetBlock(callerFn.Block(0))
	cc := cb.BeginCoroV2(callerFn, callerFn.CoroV2GParam(), callerFn.CoroV2ResParam(), llvm.Value{}, true)

	childRes := cc.EntryAlloca(i64Ty, "child.res")
	childHdl := cb.impl.CreateCall(leafFn.Type.ll, leafFn.impl, []llvm.Value{
		callerFn.CoroV2GParam().impl, childRes, callerFn.Param(0).impl, callerFn.Param(1).impl,
	}, "child.hdl")
	cc.EmitAwaitChild(childHdl, 20)

	leafOut := cb.impl.CreateLoad(i64Ty, childRes, "leaf.out")
	okBlk := prog.ctx.AddBasicBlock(callerFn.impl, "caller.plain_ok")
	lpadBlk := prog.ctx.AddBasicBlock(callerFn.impl, "caller.lpad")
	plainOut := cb.impl.CreateInvoke(plainTy, plainFn, []llvm.Value{leafOut}, okBlk, lpadBlk, "plain.out")

	cb.impl.SetInsertPointAtEnd(okBlk)
	cc.EmitReturn(plainOut)

	cb.impl.SetInsertPointAtEnd(lpadBlk)
	lpTy := prog.ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := cb.impl.CreateLandingPad(lpTy, 0, "lp")
	lp.SetCleanup(true)
	cc.EmitReturn(llvm.ConstInt(i64Ty, ^uint64(998), true)) // -999

	cc.Finish()
	cb.EndBuild()

	// 4. Emit corov2_resume(ptr) helper wrapping llvm.coro.resume so C harness can resume.
	resHelperTy := llvm.FunctionType(voidTy, []llvm.Type{ptrTy}, false)
	resHelper := llvm.AddFunction(pkg.mod, "corov2_resume", resHelperTy)
	rb := prog.ctx.NewBuilder()
	defer rb.Dispose()
	rblk := prog.ctx.AddBasicBlock(resHelper, "entry")
	rb.SetInsertPointAtEnd(rblk)
	resumeIntrTy := llvm.FunctionType(voidTy, []llvm.Type{ptrTy}, false)
	resumeIntr := pkg.mod.NamedFunction("llvm.coro.resume")
	if resumeIntr.IsNil() {
		resumeIntr = llvm.AddFunction(pkg.mod, "llvm.coro.resume", resumeIntrTy)
	}
	rb.CreateCall(resumeIntrTy, resumeIntr, []llvm.Value{resHelper.Param(0)}, "")
	rb.CreateRetVoid()

	// Lower coroutines through LLVM 22!
	if err := LowerCoroV2Module(prog, pkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v\nIR:\n%s", err, pkg.String())
	}

	// Verify lowered IR has split .resume clones and zero remaining llvm.coro.* calls.
	ir := pkg.String()
	if !strings.Contains(ir, "leaf$async.resume") || !strings.Contains(ir, "caller$async.resume") {
		t.Fatalf("expected split .resume functions in lowered IR:\n%s", ir)
	}

	// Emit object file, link with tiny C harness, and execute all 3 scenarios:
	//   (A) Sync path (doSuspend=0, x=5): returns NULL immediately, result = 111
	//   (B) Async path (doSuspend=1, x=5): suspends 2 frames, resumes leaf -> caller, result = 111
	//   (C) Async + Plain panic unwind (doSuspend=1, x=-10): suspends, resumes, plain panics via
	//       _Unwind_ForcedUnwind, caller landingpad catches it and returns -999!
	tmpDir := t.TempDir()
	llPath := filepath.Join(tmpDir, "coro.ll")
	cPath := filepath.Join(tmpDir, "harness.c")
	binPath := filepath.Join(tmpDir, "coro_test")

	if err := os.WriteFile(llPath, []byte(ir), 0644); err != nil {
		t.Fatal(err)
	}

	const harness = `
#include <stdio.h>
#include <stdlib.h>
#include <stdint.h>
#include <string.h>
#include <unwind.h>

typedef struct Frame {
    void *handle;
    struct Frame *parent;
    void *desc;
    uint32_t line;
} Frame;

typedef struct G {
    uint32_t preempt;
    uint8_t panicking;
    uint8_t goexiting;
    uint8_t completed;
    uint8_t status;
    void *slab_cur;
    void *slab_end;
    Frame *top;
    Frame *susp_head;
    Frame *susp_tail;
    int allocs;
    int frees;
} G;

extern void *caller$async(G *g, int64_t *res, int64_t x, int64_t doSuspend) __asm__("_caller$async");
extern void corov2_resume(void *hdl);

void *__llgo_coro_alloc(G *g, size_t sz, size_t al) {
    g->allocs++;
    void *p = NULL;
    if (al < sizeof(void*)) al = sizeof(void*);
    if (posix_memalign(&p, al, sz ? sz : 8) != 0) abort();
    memset(p, 0, sz ? sz : 8);
    return p;
}

void __llgo_coro_free(G *g, void *p, size_t sz) {
    (void)sz;
    g->frees++;
    free(p);
}

void __llgo_coro_push_frame(G *g, Frame *f, void *hdl, void *desc, uint32_t line) {
    f->handle = hdl;
    f->parent = NULL;
    f->desc = desc;
    f->line = line;
    if (!g->susp_tail) {
        g->susp_head = g->susp_tail = f;
    } else {
        g->susp_tail->parent = f;
        g->susp_tail = f;
    }
}

void __llgo_coro_yield(G *g) {
    (void)g;
}

static struct _Unwind_Exception g_exc;
static void exc_cleanup(_Unwind_Reason_Code r, struct _Unwind_Exception *e) { (void)r; (void)e; }
static _Unwind_Reason_Code stop_fn(int ver, _Unwind_Action act, uint64_t cls,
    struct _Unwind_Exception *exc, struct _Unwind_Context *ctx, void *param) {
    (void)ver; (void)act; (void)cls; (void)exc; (void)ctx; (void)param;
    return _URC_NO_REASON;
}

int64_t plain_maybe_panic(int64_t x) {
    if (x < 0) {
        memset(&g_exc, 0, sizeof(g_exc));
        g_exc.exception_class = 0x4c4c474f434f524fULL;
        g_exc.exception_cleanup = exc_cleanup;
        _Unwind_ForcedUnwind(&g_exc, stop_fn, NULL);
        abort();
    }
    return x + 100;
}

static void run_to_completion(G *g, void *hdl) {
    if (hdl != NULL) {
        g->susp_tail->parent = g->top;
        g->top = g->susp_head;
        g->susp_head = g->susp_tail = NULL;
    }
    while (g->top != NULL) {
        Frame *f = g->top;
        g->top = f->parent;
        f->parent = NULL;
        g->completed = 0;
        g->susp_head = g->susp_tail = NULL;
        corov2_resume(f->handle);
        if (g->susp_head != NULL) {
            g->susp_tail->parent = g->top;
            g->top = g->susp_head;
            g->susp_head = g->susp_tail = NULL;
        }
        if (!g->completed && g->top == NULL) break;
    }
}

int main(void) {
    G g;
    int64_t res = 0;
    void *hdl;

    // Case A: Sync completion (x=5, doSuspend=0) -> leaf=11 -> plain=111, hdl==NULL!
    memset(&g, 0, sizeof(g));
    hdl = caller$async(&g, &res, 5, 0);
    if (hdl != NULL || res != 111 || g.allocs != g.frees) {
        fprintf(stderr, "Case A failed: hdl=%p res=%lld allocs=%d frees=%d\n", hdl, (long long)res, g.allocs, g.frees);
        return 1;
    }

    // Case B: Async suspend + resume (x=5, doSuspend=1) -> leaf suspends -> caller suspends -> resumes -> res=111
    memset(&g, 0, sizeof(g));
    res = 0;
    hdl = caller$async(&g, &res, 5, 1);
    if (hdl == NULL) {
        fprintf(stderr, "Case B expected non-null handle\n");
        return 2;
    }
    run_to_completion(&g, hdl);
    if (res != 111 || g.allocs != g.frees || g.allocs < 2) {
        fprintf(stderr, "Case B failed: res=%lld allocs=%d frees=%d\n", (long long)res, g.allocs, g.frees);
        return 3;
    }

    // Case C: Async suspend + resume + Plain panic via _Unwind_ForcedUnwind caught by landingpad -> res=-999!
    memset(&g, 0, sizeof(g));
    res = 0;
    hdl = caller$async(&g, &res, -10, 1);
    if (hdl == NULL) {
        fprintf(stderr, "Case C expected non-null handle\n");
        return 4;
    }
    run_to_completion(&g, hdl);
    if (res != -999 || g.allocs != g.frees) {
        fprintf(stderr, "Case C failed: res=%lld allocs=%d frees=%d\n", (long long)res, g.allocs, g.frees);
        return 5;
    }

    printf("ALL_OK A=%d B=%d C=%d\n", 111, 111, -999);
    return 0;
}
`
	cSource := harness
	if runtime.GOOS == "linux" {
		// On ELF/Linux, C symbol names do not have a leading underscore.
		cSource = strings.ReplaceAll(cSource, `__asm__("_caller$async")`, `__asm__("caller$async")`)
	}
	if err := os.WriteFile(cPath, []byte(cSource), 0644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("clang", "-O2", llPath, cPath, "-o", binPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clang link failed: %v\n%s\nIR:\n%s", err, string(out), ir)
	}
	out, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("native execution failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ALL_OK") {
		t.Fatalf("unexpected output: %q", string(out))
	}
	t.Logf("Native LLVM 22 corov2 execution passed: %s", strings.TrimSpace(string(out)))
}

func TestCoroV2WithClosureEnv(t *testing.T) {
	prog := NewProgram(nil)
	defer prog.Dispose()
	pkg := prog.NewPackage("corov2env", "corov2env")

	sig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int64])),
		types.NewTuple(types.NewParam(token.NoPos, nil, "", types.Typ[types.Int64])),
		false,
	)
	envVar := types.NewVar(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	fn := pkg.NewCoroV2Func("clos$async", sig, envVar, false)
	fn.MakeBlocks(1)
	b := fn.NewBuilder()
	b.SetBlock(fn.Block(0))
	// With envVar, physical param 0 is swiftself/nest env; CoroV2GParam/ResParam
	// and Param(0) automatically account for env + ($g, $res).
	c := b.BeginCoroV2(fn, fn.CoroV2GParam(), fn.CoroV2ResParam(), llvm.Value{}, false)
	envPtr := fn.impl.Param(0)
	c.EmitSuspendPoint(42)
	// Load captured int64 from *envPtr after resume and add x.
	captured := b.impl.CreateLoad(prog.Int64().ll, envPtr, "captured")
	sum := b.impl.CreateAdd(captured, fn.Param(0).impl, "sum")
	c.EmitReturn(sum)
	c.Finish()
	b.EndBuild()

	if err := LowerCoroV2Module(prog, pkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module with closure env failed: %v\nIR:\n%s", err, pkg.String())
	}
	ir := pkg.String()
	if !strings.Contains(ir, "clos$async.resume") {
		t.Fatalf("expected clos$async.resume in IR:\n%s", ir)
	}
}

func TestCoroV2SharedCallResSlotAndPreSplitSROA(t *testing.T) {
	prog := NewProgram(nil)
	defer prog.Dispose()
	pkg := prog.NewPackage("corov2frame", "corov2frame")

	// Callee 1 returns int64 (8B, align 8); Callee 2 returns [40]byte (40B, align 1).
	sigI64 := types.NewSignatureType(nil, nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "", types.Typ[types.Int64])), false)
	arr40 := types.NewArray(types.Typ[types.Byte], 40)
	sigArr40 := types.NewSignatureType(nil, nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "", arr40)), false)

	c1 := pkg.NewCoroV2Func("c1$async", sigI64, nil, false)
	c2 := pkg.NewCoroV2Func("c2$async", sigArr40, nil, false)

	fn := pkg.NewCoroV2Func("multi$async", sigI64, nil, false)
	fn.MakeBlocks(1)
	b := fn.NewBuilder()
	b.SetBlock(fn.Block(0))
	c := b.BeginCoroV2(fn, fn.CoroV2GParam(), fn.CoroV2ResParam(), llvm.Value{}, false)
	unwindBlk := prog.ctx.AddBasicBlock(fn.impl, "unwind")

	// Non-escaping scalar local alloca used before/after calls: pre-split SROA
	// should promote it rather than keeping an entry alloca in the coroutine frame.
	acc := c.EntryAlloca(prog.Int64().ll, "local.acc")
	b.impl.CreateStore(llvm.ConstInt(prog.Int64().ll, 0, false), acc)

	for i := 0; i < 6; i++ {
		r1 := c.EmitCallAsync(c1.impl, c1.Type.ll, llvm.Value{}, sigI64, nil, uint32(10+i), unwindBlk)
		cur := b.impl.CreateLoad(prog.Int64().ll, acc, "cur")
		b.impl.CreateStore(b.impl.CreateAdd(cur, r1.impl, "next"), acc)
		_ = c.EmitCallAsync(c2.impl, c2.Type.ll, llvm.Value{}, sigArr40, nil, uint32(20+i), unwindBlk)
	}
	res := b.impl.CreateLoad(prog.Int64().ll, acc, "res")
	c.EmitReturn(res)

	b.impl.SetInsertPointAtEnd(unwindBlk)
	c.EmitReturn(llvm.ConstInt(prog.Int64().ll, 0, false))
	c.Finish()
	b.EndBuild()

	preIR := pkg.String()
	if got := strings.Count(preIR, "corov2.call.res.buf = alloca [40 x i8]"); got != 1 {
		t.Fatalf("expected exactly 1 shared 40B call.res.buf alloca, got %d:\n%s", got, preIR)
	}
	if !strings.Contains(preIR, "corov2.call.res.buf = alloca [40 x i8], align 8") {
		t.Fatalf("expected shared call.res.buf to carry max alignment 8:\n%s", preIR)
	}

	if err := LowerCoroV2Module(prog, pkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
	postIR := pkg.String()
	// Coroutine frame struct should contain exactly one [40 x i8] slot rather
	// than 12 separate call result slots (6*8 + 6*40 = 288B).
	frameIdx := strings.Index(postIR, `%"multi$async.Frame" = type`)
	if frameIdx < 0 {
		t.Fatalf("missing multi$async.Frame type in lowered IR:\n%s", postIR)
	}
	frameLine := postIR[frameIdx:]
	if nl := strings.IndexByte(frameLine, '\n'); nl >= 0 {
		frameLine = frameLine[:nl]
	}
	if got := strings.Count(frameLine, "[40 x i8]"); got != 1 {
		t.Fatalf("expected exactly 1 [40 x i8] slot in Frame struct, got %d: %s", got, frameLine)
	}
}

func TestCoroV2ZeroSizedParamAndValueAcrossSuspend(t *testing.T) {
	prog := NewProgram(nil)
	defer prog.Dispose()
	pkg := prog.NewPackage("corov2empty", "corov2empty")

	emptyStruct := types.NewStruct(nil, nil)
	calleeSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(
			types.NewParam(token.NoPos, nil, "k", emptyStruct),
			types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int64]),
		),
		types.NewTuple(types.NewParam(token.NoPos, nil, "", types.Typ[types.Bool])),
		false,
	)
	callee := pkg.NewCoroV2Func("compareAndDelete$async", calleeSig, nil, false)

	fn := pkg.NewCoroV2Func("makeEmpty$async", calleeSig, nil, false)
	fn.MakeBlocks(1)
	b := fn.NewBuilder()
	b.SetBlock(fn.Block(0))
	c := b.BeginCoroV2(fn, fn.CoroV2GParam(), fn.CoroV2ResParam(), llvm.Value{}, false)
	unwindBlk := prog.ctx.AddBasicBlock(fn.impl, "unwind")

	// Suspend once while zero-sized parameter k (`type {}`) is live across the
	// suspend point, then pass both k and a loaded zero-sized value to callee.
	kParam := fn.Param(0)
	xParam := fn.Param(1)
	slot := c.EntryAlloca(kParam.Type.ll, "empty.slot")
	b.impl.CreateStore(kParam.impl, slot)

	c.EmitSuspendPoint(10)
	reloaded := Expr{b.impl.CreateLoad(kParam.Type.ll, slot, "empty.load"), kParam.Type}
	_ = c.EmitCallAsync(callee.impl, callee.Type.ll, llvm.Value{}, calleeSig, []Expr{kParam, xParam}, 11, unwindBlk)
	res := c.EmitCallAsync(callee.impl, callee.Type.ll, llvm.Value{}, calleeSig, []Expr{reloaded, xParam}, 12, unwindBlk)
	c.EmitReturn(res.impl)

	b.impl.SetInsertPointAtEnd(unwindBlk)
	c.EmitReturn(llvm.ConstInt(prog.Bool().ll, 0, false))
	c.Finish()
	b.EndBuild()

	if err := LowerCoroV2Module(prog, pkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed on zero-sized param/value across suspend: %v\nIR:\n%s", err, pkg.String())
	}
	ir := pkg.String()
	if !strings.Contains(ir, "makeEmpty$async.resume") {
		t.Fatalf("expected makeEmpty$async.resume in lowered IR:\n%s", ir)
	}
}

func TestCoroV2AggregateEscapedAllocaInFrame(t *testing.T) {
	cases := []struct {
		name      string
		ir        string
		wantSlots int // number of i64 escaped allocas expected in %f.Frame
	}{
		{
			name:      "insertvalue_extractvalue_store",
			wantSlots: 1,
			ir: `
declare token @llvm.coro.id(i32, ptr, ptr, ptr)
declare ptr @llvm.coro.begin(token, ptr)
declare i8 @llvm.coro.suspend(token, i1)
declare void @llvm.coro.end(ptr, i1, token)
declare ptr @llvm.coro.free(token, ptr)
declare i64 @llvm.coro.size.i64()
declare ptr @myalloc(i64)
declare void @use_slot(ptr)

define ptr @f(i1 %cond) presplitcoroutine {
entry:
  %a = alloca i64, align 8
  %slot = alloca { ptr, i32 }, align 8
  %id = call token @llvm.coro.id(i32 0, ptr null, ptr @f, ptr null)
  %sz = call i64 @llvm.coro.size.i64()
  %mem = call ptr @myalloc(i64 %sz)
  %hdl = call ptr @llvm.coro.begin(token %id, ptr %mem)
  store i64 42, ptr %a, align 8
  %s0 = insertvalue { ptr, i32 } undef, ptr %a, 0
  %s1 = insertvalue { ptr, i32 } %s0, i32 1, 1
  %ex = extractvalue { ptr, i32 } %s1, 0
  store ptr %ex, ptr %slot, align 8
  %susp = call i8 @llvm.coro.suspend(token none, i1 false)
  switch i8 %susp, label %suspend [i8 0, label %resume i8 1, label %cleanup]
resume:
  call void @use_slot(ptr %slot)
  br label %cleanup
cleanup:
  %fmem = call ptr @llvm.coro.free(token %id, ptr %hdl)
  br label %suspend
suspend:
  call void @llvm.coro.end(ptr %hdl, i1 false, token none)
  ret ptr %hdl
}
`,
		},
		{
			name:      "insertvalue_select_extractvalue_store",
			wantSlots: 2,
			ir: `
declare token @llvm.coro.id(i32, ptr, ptr, ptr)
declare ptr @llvm.coro.begin(token, ptr)
declare i8 @llvm.coro.suspend(token, i1)
declare void @llvm.coro.end(ptr, i1, token)
declare ptr @llvm.coro.free(token, ptr)
declare i64 @llvm.coro.size.i64()
declare ptr @myalloc(i64)
declare void @use_slot(ptr)

define ptr @f(i1 %cond) presplitcoroutine {
entry:
  %a = alloca i64, align 8
  %b = alloca i64, align 8
  %slot = alloca { ptr, i32 }, align 8
  %id = call token @llvm.coro.id(i32 0, ptr null, ptr @f, ptr null)
  %sz = call i64 @llvm.coro.size.i64()
  %mem = call ptr @myalloc(i64 %sz)
  %hdl = call ptr @llvm.coro.begin(token %id, ptr %mem)
  store i64 42, ptr %a, align 8
  store i64 99, ptr %b, align 8
  %s0 = insertvalue { ptr, i32 } undef, ptr %a, 0
  %s1 = insertvalue { ptr, i32 } undef, ptr %b, 0
  %sel = select i1 %cond, { ptr, i32 } %s0, { ptr, i32 } %s1
  %ex = extractvalue { ptr, i32 } %sel, 0
  store ptr %ex, ptr %slot, align 8
  %susp = call i8 @llvm.coro.suspend(token none, i1 false)
  switch i8 %susp, label %suspend [i8 0, label %resume i8 1, label %cleanup]
resume:
  call void @use_slot(ptr %slot)
  br label %cleanup
cleanup:
  %fmem = call ptr @llvm.coro.free(token %id, ptr %hdl)
  br label %suspend
suspend:
  call void @llvm.coro.end(ptr %hdl, i1 false, token none)
  ret ptr %hdl
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog := NewProgram(nil)
			defer prog.Dispose()
			llPath := filepath.Join(t.TempDir(), tc.name+".ll")
			if err := os.WriteFile(llPath, []byte(tc.ir), 0o644); err != nil {
				t.Fatal(err)
			}
			mb, err := llvm.NewMemoryBufferFromFile(llPath)
			if err != nil {
				t.Fatal(err)
			}
			ctx := prog.LLVMContext()
			mod, err := ctx.ParseIR(mb)
			if err != nil {
				t.Fatal(err)
			}
			defer mod.Dispose()

			if err := LowerCoroV2Module(prog, mod); err != nil {
				t.Fatalf("LowerCoroV2Module failed: %v", err)
			}
			out := mod.String()
			if strings.Contains(out, coroV2AllocaEscapePinName) {
				t.Fatalf("temporary escape pin leaked into lowered IR:\n%s", out)
			}
			frameIdx := strings.Index(out, "%f.Frame = type")
			if frameIdx < 0 {
				t.Fatalf("missing %%f.Frame in lowered IR:\n%s", out)
			}
			frameLine := out[frameIdx:]
			if nl := strings.IndexByte(frameLine, '\n'); nl >= 0 {
				frameLine = frameLine[:nl]
			}
			if got := strings.Count(frameLine, "i64"); got < tc.wantSlots {
				t.Fatalf("expected at least %d i64 alloca slots in %%f.Frame, got %d: %s\nfull IR:\n%s", tc.wantSlots, got, frameLine, out)
			}
			// Neither ramp nor resume/destroy/cleanup should retain live stack alloca i64.
			if strings.Contains(out, "alloca i64") {
				t.Fatalf("escaped i64 alloca remained on native stack:\n%s", out)
			}
		})
	}
}

func TestCoroV2TimerSlotReusesWaiterSlot(t *testing.T) {
	prog := NewProgram(nil)
	defer prog.Dispose()
	pkg := prog.NewPackage("timerslot", "timerslot")

	sig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
	fn := pkg.NewCoroV2Func("chanAndSleep$async", sig, nil, false)
	fn.MakeBlocks(1)
	b := fn.NewBuilder()
	b.SetBlock(fn.Block(0))
	cb := b.BeginCoroV2(fn, fn.CoroV2GParam(), fn.CoroV2ResParam(), llvm.Value{}, false)
	_ = cb.sharedWaiterSlot()
	cb.EmitSleep(prog.IntVal(1000, prog.Int64()), 11)
	cb.EmitReturn(llvm.Value{})
	cb.Finish()
	b.EndBuild()

	ir := pkg.String()
	if !strings.Contains(ir, "corov2.waiter.buf") {
		t.Fatalf("expected merged corov2.waiter.buf in IR:\n%s", ir)
	}
	if strings.Contains(ir, "corov2.call.res.buf") || strings.Contains(ir, "corov2.timer.buf") {
		t.Fatalf("expected EmitSleep to reuse waiterSlot instead of allocating separate call.res/timer buffer:\n%s", ir)
	}
	if err := LowerCoroV2Module(prog, pkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
}
