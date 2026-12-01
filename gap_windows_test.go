package bluetooth

import (
	"errors"
	"testing"
)

func TestWaitConnected(t *testing.T) {
	polls := 0
	tests := []struct {
		name      string
		connected func() (bool, error)
		wantErr   error
	}{
		{"already connected", func() (bool, error) { return true, nil }, nil},
		{"connected on a later poll", func() (bool, error) { polls++; return polls >= 3, nil }, nil},
		{"status errors are polled through", func() (bool, error) {
			polls++
			if polls < 3 {
				return false, errors.New("status unavailable")
			}
			return true, nil
		}, nil},
		{"never connected", func() (bool, error) { return false, nil }, errConnectionTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			polls = 0
			err := waitConnected(tt.connected, 4*connectionPollInterval)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("waitConnected() = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
