package bluetooth

import (
	"testing"
	"time"
)

func TestCompletedWithin(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	tests := []struct {
		name string
		done chan struct{}
		want bool
	}{
		{"already completed", closed, true},
		{"never completes", make(chan struct{}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := completedWithin(tt.done, 20*time.Millisecond); got != tt.want {
				t.Errorf("completedWithin() = %v, want %v", got, tt.want)
			}
		})
	}
}
