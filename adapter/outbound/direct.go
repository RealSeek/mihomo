package outbound

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strconv"

	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/easytier"
	"github.com/metacubex/mihomo/component/iface"
	"github.com/metacubex/mihomo/component/loopback"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"

	"github.com/metacubex/randv2"
)

type Direct struct {
	*Base
	loopBack *loopback.Detector
}

type DirectOption struct {
	BasicOption
	Name string `proxy:"name"`
}

// DialContext implements C.ProxyAdapter
func (d *Direct) DialContext(ctx context.Context, metadata *C.Metadata) (C.Conn, error) {
	if err := d.loopBack.CheckConn(metadata); err != nil {
		return nil, err
	}
	opts := d.DialOptions()
	opts = append(opts, dialer.WithResolver(resolver.DirectHostResolver))
	var c net.Conn
	var err error
	if runtime.GOOS == "android" && d.autoUnderlay(metadata) {
		c, err = dialMobileTCP(ctx, metadata, dialer.NewDialer(opts...), dialer.IPv4OnlyUnderlay)
	} else {
		c, err = dialer.DialContext(ctx, "tcp", metadata.RemoteAddress(), opts...)
	}
	if err != nil {
		return nil, err
	}
	return d.loopBack.NewConn(NewConn(c, d)), nil
}

func dialMobileTCP(ctx context.Context, m *C.Metadata, dial dialer.Dialer, ipv4Only func() bool) (net.Conn, error) {
	down := ipv4Only()
	if down {
		if ips := directIPv4Targets(ctx, m, resolver.DirectHostResolver); len(ips) > 0 {
			return dial.DialResolved(ctx, "tcp4", ips, strconv.Itoa(int(m.DstPort)))
		}
	}
	// A more specific route (for instance a local IPv6 prefix) can still work.
	conn, err := dial.DialContext(ctx, "tcp", m.RemoteAddress())
	if err == nil || !dialer.IsRouteUnavailable(err) {
		return conn, err
	}
	if !down {
		// The link may have changed ahead of the monitor notification.
		dialer.ResetIPv6Route()
		if m.Host != "" || !ipv4Only() {
			return nil, err
		}
		if ips := directIPv4Targets(ctx, m, resolver.DirectHostResolver); len(ips) > 0 {
			return dial.DialResolved(ctx, "tcp4", ips, strconv.Itoa(int(m.DstPort)))
		}
	}
	return nil, fmt.Errorf("%w: %w", dialer.ErrNoIPv6Route, err)
}

// ListenPacketContext implements C.ProxyAdapter
func (d *Direct) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (C.PacketConn, error) {
	if err := d.loopBack.CheckPacketConn(metadata); err != nil {
		return nil, err
	}
	if err := d.ResolveUDP(ctx, metadata); err != nil {
		return nil, err
	}
	packetDialer := dialer.NewDialer(d.DialOptions()...)
	pc, err := packetDialer.ListenPacket(ctx, "udp", "", metadata.AddrPort())
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "ios" {
		// The outbound socket listens on a wildcard address, so it also receives datagrams sent to
		// local addresses such as the TUN address. If it gets the session's source port (macOS picks
		// IPv6 ephemeral ports without checking IPv4 sockets), then once the client closes, packets
		// written back to it reach this socket and get relayed back forever (#3302, #3349).
		// Keep the colliding socket open while listening again, so the kernel cannot reuse the same port.
		if addr, ok := pc.LocalAddr().(interface{ AddrPort() netip.AddrPort }); ok && addr.AddrPort().Port() == metadata.SrcPort {
			conflict := pc
			defer conflict.Close()
			if pc, err = packetDialer.ListenPacket(ctx, "udp", "", metadata.AddrPort()); err != nil {
				return nil, err
			}
		}
	}
	return d.loopBack.NewPacketConn(NewPacketConn(pc, d)), nil
}

func (d *Direct) ResolveUDP(ctx context.Context, metadata *C.Metadata) error {
	if runtime.GOOS == "android" && d.autoUnderlay(metadata) && dialer.IPv4OnlyUnderlay() {
		if ips := directIPv4Targets(ctx, metadata, resolver.DirectHostResolver); len(ips) > 0 {
			metadata.DstIP = ips[randv2.IntN(len(ips))]
			return nil
		}
	}
	if (!metadata.Resolved() || resolver.DirectHostResolver != resolver.DefaultResolver) && metadata.Host != "" {
		ip, err := resolveIPWithResolver(ctx, metadata.Host, d.prefer, resolver.DirectHostResolver)
		if err != nil {
			return fmt.Errorf("can't resolve ip: %w", err)
		}
		metadata.DstIP = ip
	}
	return nil
}

// Limit the default-route decision to transparent Android traffic. Explicit
// interfaces, marks, single-stack policies and other outbounds own their routes.
func (d *Direct) autoUnderlay(m *C.Metadata) bool {
	if (m.Type != C.TUN && m.Type != C.EBPF) ||
		d.iface != "" || d.rmark != 0 || d.prefer == C.IPv6Only || d.prefer == C.IPv4Only ||
		resolver.DisableIPv6 || m.DNSMode == C.DNSHosts {
		return false
	}
	if m.DstIP.Is6() {
		if !publicV6.Contains(m.DstIP) {
			return false
		}
		// On-link IPv6 and an overlay's delegated public prefix can remain
		// reachable even when the physical network has no default IPv6 route.
		local, _ := iface.ResolveInterfaceByAddr(m.DstIP)
		return local == nil
	}
	return m.Host != ""
}

var (
	publicV6 = netip.MustParsePrefix("2000::/3")
	sharedV4 = netip.MustParsePrefix("100.64.0.0/10")
)

func directIPv4Targets(ctx context.Context, m *C.Metadata, r resolver.Resolver) []netip.Addr {
	host := m.Host
	if host == "" {
		// Pure clears the host for real DNS mappings. A sniffed name alone
		// must not redirect an arbitrary IP to a different destination.
		host = m.SniffHost
		if host == "" {
			host, _ = resolver.FindHostByIP(m.DstIP)
		}
	}
	if host == "" || easytier.IsMagicDNS(host, easytier.DefaultTLDDNSZone) {
		return nil
	}
	if m.Host != "" {
		ips, err := resolver.LookupIPv4WithResolver(ctx, host, r)
		if err != nil {
			return nil
		}
		return ips
	}
	// Confirm the original address and use only public A records from the
	// same lookup. Never synthesize an IPv4 address for a bare IPv6 literal.
	ips, err := resolver.LookupIPWithResolver(ctx, host, r)
	if err != nil || !slices.Contains(ips, m.DstIP) {
		return nil
	}
	var targets []netip.Addr
	for _, ip := range ips {
		ip = ip.Unmap()
		if ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedV4.Contains(ip) && !resolver.IsFakeIP(ip) {
			targets = append(targets, ip)
		}
	}
	return targets
}

func (d *Direct) IsL3Protocol(metadata *C.Metadata) bool {
	return true // tell DNSDialer don't send domain to DialContext, avoid lookback to DefaultResolver
}

func NewDirectWithOption(option DirectOption) *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:         option.Name,
			Type:         C.Direct,
			ProviderName: option.ProviderName,
			UDP:          true,
			TFO:          option.TFO,
			MPTCP:        option.MPTCP,
			Interface:    option.Interface,
			RoutingMark:  option.RoutingMark,
			Prefer:       option.IPVersion,
		}),
		loopBack: loopback.NewDetector(),
	}
}

func NewDirect() *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:   "DIRECT",
			Type:   C.Direct,
			UDP:    true,
			Prefer: C.DualStack,
		}),
		loopBack: loopback.NewDetector(),
	}
}

func NewCompatible() *Direct {
	return &Direct{
		Base: NewBase(BaseOption{
			Name:   "COMPATIBLE",
			Type:   C.Compatible,
			UDP:    true,
			Prefer: C.DualStack,
		}),
		loopBack: loopback.NewDetector(),
	}
}
