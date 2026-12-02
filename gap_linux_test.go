//go:build !baremetal

package bluetooth

import (
	"errors"
	"fmt"
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestIsDiscoveryBusy(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"in progress", dbus.Error{Name: "org.bluez.Error.InProgress"}, true},
		{"wrapped in progress", fmt.Errorf("scan: %w", dbus.Error{Name: "org.bluez.Error.InProgress"}), true},
		{"no discovery started", dbus.Error{Name: "org.bluez.Error.Failed"}, false},
		{"not a D-Bus error", errors.New("Operation already in progress"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDiscoveryBusy(tt.err); got != tt.want {
				t.Errorf("isDiscoveryBusy(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
