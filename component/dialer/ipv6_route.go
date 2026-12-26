package dialer

import (
	"context"
	"errors"
	"net/netip"
	"syscall"
	"time"

	"github.com/metacubex/mihomo/common/singledo"
	"github.com/metacubex/mihomo/component/iface"
	"github.com/metacubex/mihomo/log"
)

// A network may acquire IPv6 after the default interface is announced, or
// lose its router without changing device name. Recheck on demand in both cases.
var ipv6Route = singledo.NewSingle[bool](5 * time.Second)

var ErrNoIPv6Route = errors.New("no IPv6 route on the current uplink")

func ResetIPv6Route() {
	ipv6Route.Reset()
}

// IPv4OnlyUnderlay checks the kernel's route and source selection. UDP connect
// sends no packets. Use the same bind, mark and socket protection as DIRECT.
func IPv4OnlyUnderlay() bool {
	if DefaultSocketHook != nil {
		return false
	}
	only4, err, shared := ipv6Route.Do(func() (bool, error) {
		return probeIPv4Only(option{})
	})
	if !shared && err != nil {
		log.Debugln("[DIRECT] cannot determine IPv6 route: %v", err)
	}
	return only4
}

func probeIPv4Only(opt option) (bool, error) {
	conn, err := dialContext(context.Background(), "udp6", netip.MustParseAddr("2001:4860:4860::8888"), "53", opt)
	if err == nil {
		conn.Close()
		return false, nil
	}
	if !IsRouteUnavailable(err) {
		return false, err
	}
	v4, err4 := dialContext(context.Background(), "udp4", netip.MustParseAddr("8.8.8.8"), "53", opt)
	if err4 != nil {
		return false, err4
	}
	v4.Close()
	log.Debugln("[DIRECT] no IPv6 route on current network, using IPv4: %v", err)
	return true, nil
}

var routeErrors = []error{
	syscall.ENETUNREACH, syscall.EADDRNOTAVAIL, syscall.EAFNOSUPPORT, syscall.ENODEV,
	iface.ErrAddrNotFound, // Source-address binding on FreeBSD.
}

func IsRouteUnavailable(err error) bool {
	for _, routeErr := range routeErrors {
		if errors.Is(err, routeErr) {
			return true
		}
	}
	return false
}
