package tunnel

import (
	"net"
	"net/netip"
	"syscall"
	"testing"

	C "github.com/metacubex/mihomo/constant"
)

type handoverPacket struct{ C.UDPPacket }

func (handoverPacket) Data() []byte        { return []byte("data") }
func (handoverPacket) Drop()               {}
func (handoverPacket) LocalAddr() net.Addr { return &net.UDPAddr{IP: net.IPv6loopback, Port: 12345} }

type handoverSocket struct {
	C.PacketConn
	target netip.AddrPort
	closed bool
}

func (c *handoverSocket) WriteTo(_ []byte, addr net.Addr) (int, error) {
	c.target = addr.(*net.UDPAddr).AddrPort()
	return 0, &net.OpError{Op: "write", Net: "udp", Err: syscall.ENETUNREACH}
}

func (c *handoverSocket) Close() error {
	c.closed = true
	return nil
}

func TestDirectUDPMappingAndRouteLoss(t *testing.T) {
	s := newPacketSender().(*packetSender)
	defer s.Close()
	origin := &C.Metadata{Type: C.EBPF, NetWork: C.UDP, DstIP: netip.MustParseAddr("2001:db8::7"), DstPort: 443}
	target := origin.Clone()
	target.DstIP = netip.MustParseAddr("192.0.2.7")
	s.AddMapping(origin, target)
	for _, direct := range []bool{true, false} {
		pc := &handoverSocket{}
		s.processPacket(pc, C.NewPacketAdapter(handoverPacket{}, origin), direct)
		if pc.target != target.AddrPort() || s.RestoreReadFrom(pc.target.Addr()) != origin.DstIP || pc.closed != direct {
			t.Fatalf("direct=%v target=%v closed=%v", direct, pc.target, pc.closed)
		}
	}
}
