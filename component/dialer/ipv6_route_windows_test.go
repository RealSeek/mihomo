package dialer

import (
	"net"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsRouteErrors(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{windows.WSAENETUNREACH, true},
		{windows.WSAEADDRNOTAVAIL, true},
		{windows.ERROR_NETWORK_UNREACHABLE, true},
		{windows.WSAECONNREFUSED, false},
		{windows.WSAETIMEDOUT, false},
	} {
		err := &net.OpError{Op: "dial", Net: "udp6", Err: os.NewSyscallError("connect", tt.err)}
		if IsRouteUnavailable(err) != tt.want {
			t.Errorf("route unavailable for %v, want %v", err, tt.want)
		}
	}
}
