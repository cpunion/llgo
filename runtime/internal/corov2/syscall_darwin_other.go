//go:build !llgo || !llgo_coro_v2 || !darwin || baremetal

package corov2

// SetActiveDarwinScheduler is a no-op outside native Darwin CoroV2 builds.
func SetActiveDarwinScheduler(_ *Scheduler) {}
