package bluetooth

import (
	"errors"
	"testing"
	"time"
)

func TestScanSlotStop(t *testing.T) {
	stopErr := errors.New("stop failed")
	never := make(chan struct{}) // a stop that Windows never returns from

	tests := []struct {
		name          string
		stop          func() error // nil: the watcher does not exist yet
		wantErr       error
		wantAbandoned bool
		wantScanErr   error
	}{
		{"stops in time", func() error { return nil }, nil, false, nil},
		{"stop error is returned", func() error { return stopErr }, stopErr, false, nil},
		{"stuck stop abandons the scan", func() error { <-never; return nil }, errScanStuck, true, errScanStuck},
		{"stopped while starting", nil, nil, true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var slot scanSlot
			session, err := slot.begin()
			if err != nil {
				t.Fatalf("begin() = %v", err)
			}
			if tt.stop != nil {
				session.setStop(tt.stop)
			}

			if err := slot.stop(20 * time.Millisecond); !errors.Is(err, tt.wantErr) {
				t.Errorf("stop() = %v, want %v", err, tt.wantErr)
			}
			if got := session.isAbandoned(); got != tt.wantAbandoned {
				t.Fatalf("abandoned = %v, want %v", got, tt.wantAbandoned)
			}
			if !tt.wantAbandoned {
				return
			}
			if !errors.Is(session.abandonErr, tt.wantScanErr) {
				t.Errorf("abandonErr = %v, want %v", session.abandonErr, tt.wantScanErr)
			}
			if _, err := slot.begin(); err != nil {
				t.Errorf("begin() after an abandoned scan = %v, want a free slot", err)
			}
		})
	}
}

func TestScanSlotHoldsOneScan(t *testing.T) {
	var slot scanSlot
	if err := slot.stop(time.Millisecond); !errors.Is(err, errNotScanning) {
		t.Errorf("stop() without a scan = %v, want %v", err, errNotScanning)
	}

	first, err := slot.begin()
	if err != nil {
		t.Fatalf("begin() = %v", err)
	}
	if _, err := slot.begin(); !errors.Is(err, errScanning) {
		t.Errorf("second begin() = %v, want %v", err, errScanning)
	}

	slot.abandon(first, errScanStuck)
	second, err := slot.begin()
	if err != nil {
		t.Fatalf("begin() after abandon = %v", err)
	}

	// The abandoned scan returning late must not free its successor's slot.
	slot.end(first)
	slot.abandon(first, errScanStuck)
	if slot.active() != second {
		t.Error("a finished, abandoned scan freed the next scan's slot")
	}

	slot.end(second)
	if slot.active() != nil {
		t.Error("end() left the slot taken")
	}
}
