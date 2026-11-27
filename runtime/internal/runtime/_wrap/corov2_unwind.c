#include <stdint.h>
#include <string.h>
#include <unwind.h>

static _Thread_local struct _Unwind_Exception llgo_coro_exc;

static void llgo_coro_exc_cleanup(_Unwind_Reason_Code reason, struct _Unwind_Exception *exc) {
    (void)reason;
    (void)exc;
}

static _Unwind_Reason_Code llgo_coro_unwind_stop(
    int version,
    _Unwind_Action actions,
    uint64_t exception_class,
    struct _Unwind_Exception *exc,
    struct _Unwind_Context *ctx,
    void *param
) {
    (void)version;
    (void)actions;
    (void)exception_class;
    (void)exc;
    (void)ctx;
    (void)param;
    return _URC_NO_REASON;
}

void llgo_coro_forced_unwind(void) {
    memset(&llgo_coro_exc, 0, sizeof(llgo_coro_exc));
    llgo_coro_exc.exception_class = 0x4c4c474f434f524fULL; /* "LLGOCORO" */
    llgo_coro_exc.exception_cleanup = llgo_coro_exc_cleanup;
    _Unwind_ForcedUnwind(&llgo_coro_exc, llgo_coro_unwind_stop, NULL);
}
