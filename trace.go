//go:build !baremetal

package bluetooth

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"time"
)

// stuckCallAfter is when a call into the OS Bluetooth stack is reported as
// stuck. A healthy one returns in milliseconds.
const stuckCallAfter = 2 * time.Second

// hungCallAfter is when a stuck call gets every goroutine's stack logged. It is
// past every bounded wait, so only a call Windows never returns from gets there.
const hungCallAfter = 15 * time.Second

// stackDumpInterval keeps a stack that stays stuck from flooding the log.
const stackDumpInterval = 30 * time.Second

var (
	debugLogger   atomic.Pointer[func(format string, args ...any)]
	callSequence  atomic.Uint64
	lastStackDump atomic.Int64 // unix nanoseconds
)

// SetDebugLogger routes the package's debug output to logf; nil switches it
// off, which is the default.
func SetDebugLogger(logf func(format string, args ...any)) {
	if logf == nil {
		debugLogger.Store(nil)
		return
	}
	debugLogger.Store(&logf)
}

func debugf(format string, args ...any) {
	if logf := debugLogger.Load(); logf != nil {
		(*logf)(format, args...)
	}
}

// traceCall logs a call into the OS stack and its return, and reports it when
// it has not returned after stuckCallAfter:
//
//	defer traceCall("closing the session")()
func traceCall(name string) (done func()) {
	return timeCall(name, true, stuckCallAfter, hungCallAfter)
}

// watchCall is traceCall for calls made every second: it only logs one that
// gets stuck.
func watchCall(name string) (done func()) {
	return timeCall(name, false, stuckCallAfter, hungCallAfter)
}

func timeCall(name string, verbose bool, stuckAfter, hungAfter time.Duration) (done func()) {
	if debugLogger.Load() == nil {
		return func() {}
	}
	id := callSequence.Add(1)
	start := time.Now()
	if verbose {
		debugf("call %d: %s", id, name)
	}
	var stuck atomic.Bool
	timer := time.AfterFunc(stuckAfter, func() {
		stuck.Store(true)
		debugf("call %d: %s STUCK, no return after %s", id, name, stuckAfter)
	})
	hung := time.AfterFunc(hungAfter, func() {
		debugf("call %d: %s HUNG, no return after %s", id, name, hungAfter)
		debugStacks(fmt.Sprintf("call %d: %s hung", id, name))
	})
	return func() {
		timer.Stop()
		hung.Stop()
		if verbose || stuck.Load() {
			debugf("call %d: %s returned after %s", id, name, time.Since(start).Round(time.Millisecond))
		}
	}
}

// debugStacks logs every goroutine's stack: where each call into the OS stack
// is blocked, and what its callbacks are doing.
func debugStacks(reason string) {
	if debugLogger.Load() == nil {
		return
	}
	now := time.Now().UnixNano()
	last := lastStackDump.Load()
	if now-last < int64(stackDumpInterval) || !lastStackDump.CompareAndSwap(last, now) {
		return
	}
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	debugf("%s", fmt.Sprintf("goroutine stacks (%s), %d goroutines:\n%s", reason, runtime.NumGoroutine(), buf))
}
