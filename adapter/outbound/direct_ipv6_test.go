package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"testing"

	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
)

func TestDirectTCPHandover(t *testing.T) {
	old, disabled := resolver.DirectHostResolver, resolver.DisableIPv6
	t.Cleanup(func() { resolver.DirectHostResolver, resolver.DisableIPv6 = old, disabled })
	resolver.DisableIPv6 = false
	v6, v4 := netip.MustParseAddr("2001:db8::9"), netip.MustParseAddr("192.0.2.9")
	resolver.DirectHostResolver = underlayResolver{ips: []netip.Addr{v6, v4}}
	m := &C.Metadata{Type: C.TUN, DstIP: v6, DstPort: 443, SniffHost: "video.test"}
	if !NewDirect().autoUnderlay(m) || NewDirectWithOption(DirectOption{BasicOption: BasicOption{IPVersion: C.IPv6Only}}).autoUnderlay(m) {
		t.Fatal("default and forced IPv6 policies must differ")
	}
	var down bool
	var attempts []string
	dial := dialer.NewDialer(dialer.WithNetDialer(dialer.NetDialerFunc(func(_ context.Context, _, address string) (net.Conn, error) {
		attempts = append(attempts, address)
		if address == "[2001:db8::9]:443" && down {
			return nil, syscall.ENETUNREACH
		}
		conn, peer := net.Pipe()
		peer.Close()
		return conn, nil
	})))
	check := func(route func() bool, want ...string) {
		t.Helper()
		attempts = nil
		conn, err := dialDirectTCP(context.Background(), m, dial, route)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if !slices.Equal(attempts, want) {
			t.Fatalf("dialed %v, want %v", attempts, want)
		}
	}
	current := func() bool { return down }
	down = true
	stale := true
	check(func() bool {
		if stale {
			stale = false
			return false
		}
		return down
	}, "[2001:db8::9]:443", "192.0.2.9:443")
	check(current, "192.0.2.9:443")
	down = false
	check(current, "[2001:db8::9]:443")
	m.SniffHost = ""
	down = true
	if _, err := dialDirectTCP(context.Background(), m, dial, current); !errors.Is(err, dialer.ErrNoIPv6Route) || !errors.Is(err, syscall.ENETUNREACH) {
		t.Fatalf("unmapped IPv6 failure: %v", err)
	}
}

type underlayResolver struct {
	resolver.Resolver
	ips []netip.Addr
}

func (r underlayResolver) Invalid() bool { return true }
func (r underlayResolver) LookupIP(context.Context, string) ([]netip.Addr, error) {
	return r.ips, nil
}
func (r underlayResolver) LookupIPv4(context.Context, string) ([]netip.Addr, error) {
	v4, _ := resolver.SortationAddr(r.ips)
	return v4, nil
}

func TestDirectIPv4Targets(t *testing.T) {
	old := resolver.DisableIPv6
	resolver.DisableIPv6 = false
	t.Cleanup(func() { resolver.DisableIPv6 = old })
	v6 := netip.MustParseAddr("2001:db8::9")
	v4 := netip.MustParseAddr("192.0.2.9")
	other := netip.MustParseAddr("192.0.2.10")
	internal := netip.MustParseAddr("10.0.0.9")
	for _, tt := range []struct {
		name      string
		meta      C.Metadata
		ips, want []netip.Addr
	}{
		{"dual stack", C.Metadata{Host: "video.test"}, []netip.Addr{v6, v4, other}, []netip.Addr{v4, other}},
		{"confirmed QUIC host", C.Metadata{DstIP: v6, SniffHost: "video.test"}, []netip.Addr{internal, v6, v4}, []netip.Addr{v4}},
		{"unrelated SNI", C.Metadata{DstIP: v6, SniffHost: "video.test"}, []netip.Addr{v4}, nil},
		{"literal only", C.Metadata{DstIP: v6}, []netip.Addr{v4, v6}, nil},
		{"IPv6 only", C.Metadata{Host: "v6.test"}, []netip.Addr{v6}, nil},
		{"overlay", C.Metadata{Host: "phone.et.net."}, []netip.Addr{internal, v6}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := directIPv4Targets(context.Background(), &tt.meta, underlayResolver{ips: tt.ips})
			if !slices.Equal(got, tt.want) {
				t.Fatalf("targets = %v, want %v", got, tt.want)
			}
		})
	}
}
