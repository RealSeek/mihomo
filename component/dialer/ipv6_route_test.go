package dialer

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"

	"github.com/metacubex/mihomo/component/iface"
)

func TestIPv4OnlyUnderlayRecoversOnNetworkChange(t *testing.T) {
	ResetIPv6Route()
	t.Cleanup(ResetIPv6Route)
	var v6err, v4err error
	dial := NetDialerFunc(func(_ context.Context, network, address string) (net.Conn, error) {
		err := v6err
		if network == "udp4" {
			err = v4err
		}
		if err != nil {
			return nil, &net.OpError{Op: "dial", Net: network, Err: err}
		}
		c, peer := net.Pipe()
		peer.Close()
		return c, nil
	})
	check := func(want bool) {
		t.Helper()
		got, _, _ := ipv6Route.Do(func() (bool, error) {
			return probeIPv4Only(option{netDialer: dial})
		})
		if got != want {
			t.Fatalf("IPv6=%v IPv4=%v: IPv4-only = %v, want %v", v6err, v4err, got, want)
		}
	}
	v6err = syscall.ENETUNREACH
	check(true)
	v6err = nil
	ResetIPv6Route()
	check(false)
	v6err = errors.New("socket protection failed")
	ResetIPv6Route()
	check(false)
	v6err = iface.ErrAddrNotFound
	ResetIPv6Route()
	check(true)
	v6err, v4err = syscall.EADDRNOTAVAIL, syscall.ENETUNREACH
	ResetIPv6Route()
	check(false)
}
