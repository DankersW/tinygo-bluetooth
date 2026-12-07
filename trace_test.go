//go:build !baremetal

package bluetooth

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type debugLines struct {
	mu    sync.Mutex
	lines []string
}

func (d *debugLines) logf(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lines = append(d.lines, fmt.Sprintf(format, args...))
}

func (d *debugLines) count(substr string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, line := range d.lines {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

func captureDebug(t *testing.T) *debugLines {
	t.Helper()
	lines := &debugLines{}
	SetDebugLogger(lines.logf)
	t.Cleanup(func() { SetDebugLogger(nil) })
	return lines
}

func TestTimeCall(t *testing.T) {
	tests := []struct {
		name         string
		call         func(name string) func()
		wantCalled   int
		wantReturned int
	}{
		{"a traced call logs its start and return", traceCall, 1, 1},
		{"a watched call that returns in time logs nothing", watchCall, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := captureDebug(t)
			tt.call("closing the session")()
			if got := lines.count(": closing the session"); got != tt.wantCalled+tt.wantReturned {
				t.Errorf("lines = %v, want %d", lines.lines, tt.wantCalled+tt.wantReturned)
			}
			if got := lines.count("returned after"); got != tt.wantReturned {
				t.Errorf("return lines = %d, want %d", got, tt.wantReturned)
			}
			if got := lines.count("STUCK"); got != 0 {
				t.Errorf("stuck lines = %d, want 0", got)
			}
		})
	}
}

func TestTimeCallReportsAStuckCall(t *testing.T) {
	lines := captureDebug(t)
	lastStackDump.Store(0)
	done := timeCall("closing the session", false, 10*time.Millisecond, 20*time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for lines.count("goroutine stacks") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	done()
	if got := lines.count("STUCK"); got != 1 {
		t.Errorf("stuck lines = %d, want 1", got)
	}
	if got := lines.count("HUNG"); got != 1 {
		t.Errorf("hung lines = %d, want 1", got)
	}
	if got := lines.count("goroutine stacks (call"); got != 1 {
		t.Errorf("a hung call must log the stacks once, got %d", got)
	}
	if got := lines.count("returned after"); got != 1 {
		t.Errorf("a stuck call that returns must say so, got %v", lines.lines)
	}
}

func TestDebugIsOffByDefault(t *testing.T) {
	SetDebugLogger(nil)
	traceCall("anything")() // must not panic without a logger
	debugf("nothing %d", 1)
	debugStacks("nothing")
}

func TestDebugStacksIsRateLimited(t *testing.T) {
	lines := captureDebug(t)
	lastStackDump.Store(0)
	debugStacks("first")
	debugStacks("second, right after")
	if got := lines.count("goroutine stacks"); got != 1 {
		t.Errorf("stack dumps = %d, want 1", got)
	}
	if got := lines.count("TestDebugStacksIsRateLimited"); got != 1 {
		t.Errorf("the dump does not show this test's goroutine: %v", lines.lines)
	}
	lastStackDump.Store(time.Now().Add(-2 * stackDumpInterval).UnixNano())
	debugStacks("later")
	if got := lines.count("goroutine stacks"); got != 2 {
		t.Errorf("stack dumps after the interval = %d, want 2", got)
	}
}
