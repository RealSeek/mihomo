package platform

import (
	"context"
	"net"
	"net/netip"
)

type ConnectorEnvironment interface {
	LocalAddrForRemote(context.Context, *net.UDPAddr, SocketContext) (net.Addr, error)
}

// EnvironmentSnapshot describes host network state at startup or after an
// underlay change. Host.UpdateEnvironment preserves instance listener mappings
// and protected ports. Instance.UpdateEnvironment replaces the full snapshot.
type EnvironmentSnapshot struct {
	PublicIPv4           *netip.Addr
	InterfaceIPv4s       []netip.Addr
	PublicIPv6           *netip.Addr
	InterfaceIPv6s       []netip.Addr
	MappedListeners      []string
	LocalIPs             []netip.Addr
	ProtectedTCPPorts    []uint16
	PreferredIPv6Sources []PreferredIPv6Source
}

type PreferredIPv6Source struct {
	IP      netip.Addr
	IfIndex uint32
}

type Services struct {
	Sockets     SocketFactory
	DNS         DNSResolver
	Environment ConnectorEnvironment
	Snapshot    EnvironmentSnapshot
}
