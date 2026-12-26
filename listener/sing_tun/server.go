package sing_tun

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/mihomo/adapter/inbound"
	N "github.com/metacubex/mihomo/common/net"
	"github.com/metacubex/mihomo/component/dialer"
	et "github.com/metacubex/mihomo/component/easytier"
	"github.com/metacubex/mihomo/component/netchange"
	"github.com/metacubex/mihomo/component/power"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
	P "github.com/metacubex/mihomo/constant/provider"
	LC "github.com/metacubex/mihomo/listener/config"
	"github.com/metacubex/mihomo/listener/sing"
	"github.com/metacubex/mihomo/log"
	"golang.org/x/exp/constraints"

	tun "github.com/metacubex/sing-tun"
	"github.com/metacubex/sing/common"
	"github.com/metacubex/sing/common/control"
	E "github.com/metacubex/sing/common/exceptions"
	F "github.com/metacubex/sing/common/format"
	"github.com/metacubex/sing/common/ranges"

	"go4.org/netipx"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
)

var InterfaceName = "Meta"
var EnforceBindInterface = false

type Listener struct {
	closed           bool
	options          LC.Tun
	handler          *ListenerHandler
	tunName          string
	addrStr          string
	easyTierAdapters map[string]C.ProxyAdapter
	easyTierRoutes   *easyTierRoutes
	easyTierOverlay  *et.OverlayAddressLease
	easyTierCancel   context.CancelFunc
	easyTierDone     chan struct{}
	easyTierMTU      uint32

	tunIf    tun.Tun
	tunStack tun.Stack

	networkUpdateMonitor    tun.NetworkUpdateMonitor
	defaultInterfaceMonitor tun.DefaultInterfaceMonitor
	backgroundNetwork       *power.NetworkSource
	packageManager          tun.PackageManager
	autoRedirect            tun.AutoRedirect
	autoRedirectOutputMark  int32

	cDialerInterfaceFinder dialer.InterfaceFinder

	ruleUpdateCallbackCloser io.Closer
	ruleUpdateMutex          sync.Mutex
	routeAddressMap          map[string]*netipx.IPSet
	routeExcludeAddressMap   map[string]*netipx.IPSet
	routeAddressSet          []*netipx.IPSet
	routeExcludeAddressSet   []*netipx.IPSet
	routeExcluder            io.Closer

	dnsServerIp []string
}

type ListenerHandler struct {
	*sing.ListenerHandler
	DnsAddrPorts          []netip.AddrPort
	Inet4Address          []netip.Prefix
	Inet6Address          []netip.Prefix
	DisableICMPForwarding bool
}

var emptyAddressSet = []*netipx.IPSet{{}}

func CalculateInterfaceName(name string) (tunName string) {
	if runtime.GOOS == "darwin" {
		tunName = "utun"
	} else if name != "" {
		tunName = name
		return
	} else {
		tunName = "tun"
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return
	}
	tunIndex := 0
	indexArr := make([]int, 0, len(interfaces))
	for _, netInterface := range interfaces {
		if strings.HasPrefix(netInterface.Name, tunName) {
			index, parseErr := strconv.ParseInt(netInterface.Name[len(tunName):], 10, 16)
			if parseErr == nil {
				indexArr = append(indexArr, int(index))
			}
		}
	}
	slices.Sort(indexArr)
	indexArr = slices.Compact(indexArr)
	for _, index := range indexArr {
		if index == tunIndex {
			tunIndex += 1
		} else { // indexArr already sorted and distinct, so this tunIndex nobody used
			break
		}
	}
	tunName = F.ToString(tunName, tunIndex)
	return
}

func checkTunName(tunName string) (ok bool) {
	defer func() {
		if !ok {
			log.Warnln("[TUN] Unsupported tunName(%s) in %s, force regenerate by ourselves.", tunName, runtime.GOOS)
		}
	}()
	if runtime.GOOS == "darwin" {
		if len(tunName) <= 4 {
			return false
		}
		if tunName[:4] != "utun" {
			return false
		}
		if _, parseErr := strconv.ParseInt(tunName[4:], 10, 16); parseErr != nil {
			return false
		}
	}
	return true
}

func New(options LC.Tun, tunnel C.Tunnel, additions ...inbound.Addition) (l *Listener, err error) {
	if len(additions) == 0 {
		additions = []inbound.Addition{
			inbound.WithInName("DEFAULT-TUN"),
			inbound.WithSpecialRules(""),
		}
	}
	ctx := context.TODO()
	rpTunnel := tunnel.(P.Tunnel)
	if len(options.EasyTier) > 0 {
		if options.Stack != C.TunMips {
			return nil, fmt.Errorf("easytier: shared TUN requires stack: mips")
		}
		if options.GSO || options.AutoRedirect {
			return nil, fmt.Errorf("easytier: shared TUN currently requires gso and auto-redirect disabled")
		}
	}
	if options.GSOMaxSize == 0 {
		options.GSOMaxSize = 65536
	}
	if !supportRedirect {
		options.AutoRedirect = false
	}
	tunName := options.Device
	if options.FileDescriptor == 0 && (tunName == "" || !checkTunName(tunName)) {
		tunName = CalculateInterfaceName(InterfaceName)
		options.Device = tunName
	}
	forwarderBindInterface := false
	if options.FileDescriptor > 0 {
		if tunnelName, err := getTunnelName(int32(options.FileDescriptor)); err == nil {
			tunName = tunnelName // sing-tun must have the truth tun interface name even it from a fd
			//forwarderBindInterface = true
			log.Debugln("[TUN] use tun name %s for fd %d", tunnelName, options.FileDescriptor)
		} else {
			log.Warnln("[TUN] get tun name failed for fd %d, fallback to use tun interface name %s", options.FileDescriptor, tunName)
		}
	}
	routeAddress := options.RouteAddress
	if len(options.Inet4RouteAddress) > 0 {
		routeAddress = append(routeAddress, options.Inet4RouteAddress...)
	}
	if len(options.Inet6RouteAddress) > 0 {
		routeAddress = append(routeAddress, options.Inet6RouteAddress...)
	}
	inet4RouteAddress := common.Filter(routeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is4()
	})
	inet6RouteAddress := common.Filter(routeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is6()
	})
	routeExcludeAddress := options.RouteExcludeAddress
	if len(options.Inet4RouteExcludeAddress) > 0 {
		routeExcludeAddress = append(routeExcludeAddress, options.Inet4RouteExcludeAddress...)
	}
	if len(options.Inet6RouteExcludeAddress) > 0 {
		routeExcludeAddress = append(routeExcludeAddress, options.Inet6RouteExcludeAddress...)
	}
	if ebpfExclude := ebpfRouteExcludeAddress(options.Inet4Address, options.Inet6Address); len(ebpfExclude) > 0 {
		routeExcludeAddress = append(routeExcludeAddress, ebpfExclude...)
		log.Infoln("[TUN] keeping %d prefix(es) off auto-route so the eBPF inbound bypass stays direct: %s",
			len(ebpfExclude), prefixesText(ebpfExclude))
	}
	inet4RouteExcludeAddress := common.Filter(routeExcludeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is4()
	})
	inet6RouteExcludeAddress := common.Filter(routeExcludeAddress, func(it netip.Prefix) bool {
		return it.Addr().Is6()
	})
	tunMTU := options.MTU
	if tunMTU == 0 {
		if len(options.EasyTier) > 0 {
			tunMTU = 1380
		} else {
			tunMTU = 9000
		}
	}
	var udpTimeout time.Duration
	if options.UDPTimeout != 0 {
		udpTimeout = time.Second * time.Duration(options.UDPTimeout)
	} else {
		udpTimeout = sing.UDPTimeout
	}
	var icmpTimeout time.Duration
	if options.ICMPTimeout != 0 {
		icmpTimeout = time.Second * time.Duration(options.ICMPTimeout)
	} else {
		icmpTimeout = sing.ICMPTimeout
	}
	tableIndex := options.IPRoute2TableIndex
	if tableIndex == 0 {
		tableIndex = tun.DefaultIPRoute2TableIndex
	}
	ruleIndex := options.IPRoute2RuleIndex
	if ruleIndex == 0 {
		ruleIndex = tun.DefaultIPRoute2RuleIndex
	}
	autoRedirectFallbackRuleIndex := options.AutoRedirectIPRoute2FallbackRuleIndex
	if autoRedirectFallbackRuleIndex == 0 {
		autoRedirectFallbackRuleIndex = tun.DefaultIPRoute2AutoRedirectFallbackRuleIndex
	}
	inputMark := options.AutoRedirectInputMark
	if inputMark == 0 {
		inputMark = tun.DefaultAutoRedirectInputMark
	}
	outputMark := options.AutoRedirectOutputMark
	if outputMark == 0 {
		outputMark = tun.DefaultAutoRedirectOutputMark
	}
	includeUID := uidToRange(options.IncludeUID)
	if len(options.IncludeUIDRange) > 0 {
		var err error
		includeUID, err = parseRange(includeUID, options.IncludeUIDRange)
		if err != nil {
			return nil, E.Cause(err, "parse include_uid_range")
		}
	}
	excludeUID := uidToRange(options.ExcludeUID)
	if len(options.ExcludeUIDRange) > 0 {
		var err error
		excludeUID, err = parseRange(excludeUID, options.ExcludeUIDRange)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_uid_range")
		}
	}
	excludeSrcPort := uidToRange(options.ExcludeSrcPort)
	if len(options.ExcludeSrcPortRange) > 0 {
		var err error
		excludeSrcPort, err = parseRange(excludeSrcPort, options.ExcludeSrcPortRange)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_src_port_range")
		}
	}
	excludeDstPort := uidToRange(options.ExcludeDstPort)
	if len(options.ExcludeDstPortRange) > 0 {
		var err error
		excludeDstPort, err = parseRange(excludeDstPort, options.ExcludeDstPortRange)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_dst_port_range")
		}
	}
	var includeMACAddress []net.HardwareAddr
	for _, mac := range options.IncludeMACAddress {
		addr, err := net.ParseMAC(mac)
		if err != nil {
			return nil, E.Cause(err, "parse include_mac_address")
		}
		includeMACAddress = append(includeMACAddress, addr)
	}
	var excludeMACAddress []net.HardwareAddr
	for _, mac := range options.ExcludeMACAddress {
		addr, err := net.ParseMAC(mac)
		if err != nil {
			return nil, E.Cause(err, "parse exclude_mac_address")
		}
		excludeMACAddress = append(excludeMACAddress, addr)
	}

	switch options.DNSMode {
	case "", tun.DNSModeDisabled, tun.DNSModeNative, tun.DNSModeHijack:
	default:
		log.Warnln("[TUN] ignored invalid dns-mode: %s", options.DNSMode)
		options.DNSMode = ""
	}

	var dnsAdds []netip.AddrPort

	for _, d := range options.DNSHijack {
		if _, after, ok := strings.Cut(d, "://"); ok {
			d = after
		}
		d = strings.Replace(d, "any", "0.0.0.0", 1)
		addrPort, err := netip.ParseAddrPort(d)
		if err != nil {
			return nil, fmt.Errorf("parse dns-hijack url error: %w", err)
		}

		dnsAdds = append(dnsAdds, addrPort)
	}

	var dnsServerIp []string
	for _, a := range options.Inet4Address {
		addrPort := netip.AddrPortFrom(a.Addr().Next(), 53)
		dnsServerIp = append(dnsServerIp, a.Addr().Next().String())
		dnsAdds = append(dnsAdds, addrPort)
	}
	for _, a := range options.Inet6Address {
		addrPort := netip.AddrPortFrom(a.Addr().Next(), 53)
		dnsServerIp = append(dnsServerIp, a.Addr().Next().String())
		dnsAdds = append(dnsAdds, addrPort)
	}

	h, err := sing.NewListenerHandler(sing.ListenerConfig{
		Tunnel:    tunnel,
		Type:      C.TUN,
		Additions: additions,
	})
	if err != nil {
		return nil, err
	}

	handler := &ListenerHandler{
		ListenerHandler:       h,
		DnsAddrPorts:          dnsAdds,
		Inet4Address:          options.Inet4Address,
		Inet6Address:          options.Inet6Address,
		DisableICMPForwarding: options.DisableICMPForwarding,
	}
	l = &Listener{
		closed:  false,
		options: options,
		handler: handler,
		tunName: tunName,
	}
	defer func(created *Listener) {
		if err != nil {
			created.Close()
			l = nil
		}
	}(l)

	interfaceFinder := DefaultInterfaceFinder

	var networkUpdateMonitor tun.NetworkUpdateMonitor
	var defaultInterfaceMonitor tun.DefaultInterfaceMonitor
	if options.AutoRoute || options.AutoDetectInterface { // don't start NetworkUpdateMonitor because netlink banned by google on Android14+
		networkUpdateMonitor, err = tun.NewNetworkUpdateMonitor(log.SingLogger)
		if err != nil {
			err = E.Cause(err, "create NetworkUpdateMonitor")
			return
		}
		l.networkUpdateMonitor = networkUpdateMonitor
		err = networkUpdateMonitor.Start()
		if err != nil {
			err = E.Cause(err, "start NetworkUpdateMonitor")
			return
		}

		overrideAndroidVPN := true
		if disable, _ := strconv.ParseBool(os.Getenv("DISABLE_OVERRIDE_ANDROID_VPN")); disable {
			overrideAndroidVPN = false
		}
		defaultInterfaceMonitor, err = tun.NewDefaultInterfaceMonitor(networkUpdateMonitor, log.SingLogger, tun.DefaultInterfaceMonitorOptions{InterfaceFinder: interfaceFinder, OverrideAndroidVPN: overrideAndroidVPN})
		if err != nil {
			err = E.Cause(err, "create DefaultInterfaceMonitor")
			return
		}
		l.defaultInterfaceMonitor = defaultInterfaceMonitor
		backgroundNetwork := power.NewNetworkSource()
		l.backgroundNetwork = backgroundNetwork
		defaultInterfaceMonitor.RegisterCallback(func(defaultInterface *control.Interface, event int) {
			backgroundNetwork.SetAvailable(defaultInterface != nil)
			if defaultInterface != nil {
				log.Warnln("[TUN] default interface changed by monitor, => %s", defaultInterface.Name)
				netchange.Notify()
			} else {
				log.Errorln("[TUN] default interface lost by monitor")
				netchange.NotifyUnavailable()
			}
		})
		err = defaultInterfaceMonitor.Start()
		if err != nil {
			err = E.Cause(err, "start DefaultInterfaceMonitor")
			return
		}
		l.backgroundNetwork.SetAvailable(defaultInterfaceMonitor.DefaultInterface() != nil)

		if options.AutoDetectInterface {
			l.cDialerInterfaceFinder = &cDialerInterfaceFinder{
				tunName:                 tunName,
				defaultInterfaceMonitor: defaultInterfaceMonitor,
			}
			if !dialer.DefaultInterfaceFinder.CompareAndSwap(nil, l.cDialerInterfaceFinder) {
				err = E.New("not allowed two tun listener using auto-detect-interface")
				return
			}
		}
	}

	// Bind the first underlay sockets before installing any shared TUN routes.
	startCtx, stopStart := context.WithTimeout(ctx, 30*time.Second)
	packetSessions, adapters, err := openEasyTierSessions(startCtx, options.EasyTier, tunnel)
	stopStart()
	if err != nil {
		return nil, err
	}
	l.easyTierAdapters = adapters
	if err := validateEasyTierSessions(packetSessions, append(slices.Clone(options.Inet4Address), options.Inet6Address...)); err != nil {
		return nil, err
	}
	for _, session := range packetSessions {
		if options.MTU != 0 && options.MTU > session.MTU {
			return nil, fmt.Errorf("easytier: TUN MTU %d exceeds overlay MTU %d", options.MTU, session.MTU)
		}
	}

	tunOptions := tun.Options{
		Name:                                  tunName,
		MTU:                                   tunMTU,
		GSO:                                   options.GSO,
		Inet4Address:                          options.Inet4Address,
		Inet6Address:                          options.Inet6Address,
		DNSMode:                               options.DNSMode,
		AutoRoute:                             options.AutoRoute,
		IPRoute2TableIndex:                    tableIndex,
		IPRoute2RuleIndex:                     ruleIndex,
		IPRoute2AutoRedirectFallbackRuleIndex: autoRedirectFallbackRuleIndex,
		AutoRedirectInputMark:                 inputMark,
		AutoRedirectOutputMark:                outputMark,
		Inet4LoopbackAddress:                  common.Filter(options.LoopbackAddress, netip.Addr.Is4),
		Inet6LoopbackAddress:                  common.Filter(options.LoopbackAddress, netip.Addr.Is6),
		StrictRoute:                           options.StrictRoute,
		Inet4RouteAddress:                     inet4RouteAddress,
		Inet6RouteAddress:                     inet6RouteAddress,
		Inet4RouteExcludeAddress:              inet4RouteExcludeAddress,
		Inet6RouteExcludeAddress:              inet6RouteExcludeAddress,
		IncludeInterface:                      options.IncludeInterface,
		ExcludeInterface:                      options.ExcludeInterface,
		IncludeUID:                            includeUID,
		ExcludeUID:                            excludeUID,
		ExcludeSrcPort:                        excludeSrcPort,
		ExcludeDstPort:                        excludeDstPort,
		IncludeAndroidUser:                    options.IncludeAndroidUser,
		IncludePackage:                        options.IncludePackage,
		ExcludePackage:                        options.ExcludePackage,
		IncludeMACAddress:                     includeMACAddress,
		ExcludeMACAddress:                     excludeMACAddress,
		FileDescriptor:                        options.FileDescriptor,
		InterfaceMonitor:                      defaultInterfaceMonitor,
		EXP_RecvMsgX:                          options.RecvMsgX,
		EXP_SendMsgX:                          options.SendMsgX,
		EXP_ProcessorsPerChannel:              options.ProcessorsPerChannel,
	}
	if len(packetSessions) > 0 {
		if options.MTU == 0 {
			tunMTU = packetSessions[0].MTU
			for _, session := range packetSessions[1:] {
				if session.MTU < tunMTU {
					tunMTU = session.MTU
				}
			}
			tunOptions.MTU = tunMTU
		}
		// Keep mihomo's own DNS/gateway addresses separate from overlay addresses.
		tunOptions.Inet4Address = slices.Clone(tunOptions.Inet4Address)
		tunOptions.Inet6Address = slices.Clone(tunOptions.Inet6Address)
		for _, session := range packetSessions {
			for _, address := range session.Addresses {
				if address.Addr().Is4() {
					tunOptions.Inet4Address = append(tunOptions.Inet4Address, address)
				} else {
					tunOptions.Inet6Address = append(tunOptions.Inet6Address, address)
				}
			}
		}
	}

	l.easyTierMTU = tunMTU
	l.setEasyTierPacketPolicies()
	if options.AutoRedirect {
		l.routeAddressMap = make(map[string]*netipx.IPSet)
		l.routeExcludeAddressMap = make(map[string]*netipx.IPSet)

		if !options.AutoRoute {
			return nil, E.New("`auto-route` is required by `auto-redirect`")
		}
		disableNFTables, dErr := strconv.ParseBool(os.Getenv("DISABLE_NFTABLES"))
		l.autoRedirect, err = tun.NewAutoRedirect(tun.AutoRedirectOptions{
			TunOptions:             &tunOptions,
			Context:                ctx,
			Handler:                handler.TypeMutation(C.REDIR),
			Logger:                 log.SingLogger,
			NetworkMonitor:         l.networkUpdateMonitor,
			InterfaceFinder:        interfaceFinder,
			TableName:              "mihomo",
			DisableNFTables:        dErr == nil && disableNFTables,
			RouteAddressSet:        &l.routeAddressSet,
			RouteExcludeAddressSet: &l.routeExcludeAddressSet,
		})
		if err != nil {
			err = E.Cause(err, "initialize auto redirect")
			return
		}

		var markMode bool
		for _, routeAddressSet := range options.RouteAddressSet {
			rp, loaded := rpTunnel.RuleProviders()[routeAddressSet]
			if !loaded {
				err = E.New("parse route-address-set: rule-set not found: ", routeAddressSet)
				return
			}
			l.updateRule(rp, false, false)
			markMode = true
		}
		for _, routeExcludeAddressSet := range options.RouteExcludeAddressSet {
			rp, loaded := rpTunnel.RuleProviders()[routeExcludeAddressSet]
			if !loaded {
				err = E.New("parse route-exclude_address-set: rule-set not found: ", routeExcludeAddressSet)
				return
			}
			l.updateRule(rp, true, false)
			markMode = true
		}
		if markMode {
			tunOptions.AutoRedirectMarkMode = true
		}

	}

	err = l.buildAndroidRules(&tunOptions)
	if err != nil {
		err = E.Cause(err, "build android rules")
		return
	}
	if len(options.EasyTier) > 0 {
		// Register the overlay addresses before creating the device. Creating a
		// native Android TUN changes the interface/address view and can emit a
		// network-change callback while the kernel setup is still in progress;
		// the callback must not advertise an EasyTier address as an underlay
		// source during that window.
		l.easyTierOverlay = et.NewOverlayAddressLease()
		l.easyTierOverlay.Update(easyTierSessionAddresses(packetSessions))
	}
	tunIf, err := tunNew(tunOptions)
	if err != nil {
		err = E.Cause(err, "configure tun interface")
		return
	}
	tunIf = guardTunClose(tunIf)
	l.tunIf = tunIf
	if len(options.EasyTier) > 0 {
		l.easyTierRoutes, err = newEasyTierRoutes(tunOptions, packetSessions)
		if err != nil {
			return
		}
	}

	l.dnsServerIp = dnsServerIp
	// after tun.New sing-tun has set DNS to TUN interface
	resolver.AddSystemDnsBlacklist(dnsServerIp...)

	stackOptions := tun.StackOptions{
		Context:                ctx,
		Tun:                    tunIf,
		TunOptions:             tunOptions,
		EndpointIndependentNat: options.EndpointIndependentNat,
		UDPTimeout:             udpTimeout,
		ICMPTimeout:            icmpTimeout,
		Handler:                handler,
		Logger:                 log.SingLogger,
		ForwarderBindInterface: forwarderBindInterface,
		InterfaceFinder:        interfaceFinder,
		TCPCongestionControl:   options.CongestionController,
		EnforceBindInterface:   EnforceBindInterface,
	}
	if len(options.EasyTier) > 0 {
		tunIf, err = newEasyTierDevice(tunIf, packetSessions, tunMTU, runtime.GOOS == "darwin", handler.keepEasyTierPacketLocal, func(err error) {
			log.Warnln("[EasyTier] shared TUN packet: %v", err)
		})
		if err != nil {
			return
		}
		stackOptions.Tun = tunIf
	}
	l.tunIf = tunIf

	tunStack, err := tun.NewStack(strings.ToLower(options.Stack.String()), stackOptions)
	if err != nil {
		return
	}

	err = tunStack.Start()
	if err != nil {
		return
	}
	l.tunStack = tunStack
	if len(options.EasyTier) > 0 {
		l.startEasyTierSync(tunIf.(interface {
			UpdateSessions([]et.PacketSession) error
		}))
	}

	if l.autoRedirect != nil {
		if len(l.options.RouteAddressSet) > 0 && len(l.routeAddressSet) == 0 {
			l.routeAddressSet = emptyAddressSet // without this we can't call UpdateRouteAddressSet after Start
		}
		if len(l.options.RouteExcludeAddressSet) > 0 && len(l.routeExcludeAddressSet) == 0 {
			l.routeExcludeAddressSet = emptyAddressSet // without this we can't call UpdateRouteAddressSet after Start
		}
		err = l.autoRedirect.Start()
		if err != nil {
			err = E.Cause(err, "auto redirect")
			return
		}
		if tunOptions.AutoRedirectMarkMode {
			l.autoRedirectOutputMark = int32(outputMark)
			if !dialer.DefaultRoutingMark.CompareAndSwap(0, l.autoRedirectOutputMark) {
				err = E.New("not allowed setting global routing-mark when working with autoRedirectMarkMode")
				return
			}
			l.autoRedirect.UpdateRouteAddressSet()
			l.ruleUpdateCallbackCloser = rpTunnel.RuleUpdateCallback().Register(l.ruleUpdateCallback)
		}
	}

	if supportRouteExcluder && options.AutoRoute && len(options.RouteExcludeAddressSet) > 0 {
		err = l.startRouteExcluder(tunOptions, rpTunnel)
		if err != nil {
			err = E.Cause(err, "parse route-exclude-address-set")
			return
		}
	}

	if !l.options.AutoDetectInterface {
		resolver.ResetConnection()
	}

	publishTunRouteClaim(&tunOptions)

	if options.FileDescriptor != 0 {
		tunName = fmt.Sprintf("%s(fd=%d)", tunName, options.FileDescriptor)
	}
	l.addrStr = fmt.Sprintf("%s(%s,%s), mtu: %d, auto route: %v, auto redir: %v, ip stack: %s, dns mode: %s",
		tunName, tunOptions.Inet4Address, tunOptions.Inet6Address, tunMTU, options.AutoRoute, options.AutoRedirect, options.Stack, options.DNSMode)
	return
}

func openEasyTierSessions(ctx context.Context, names []string, tunnel C.Tunnel) ([]et.PacketSession, map[string]C.ProxyAdapter, error) {
	if len(names) == 0 {
		return nil, nil, nil
	}
	proxies := tunnel.(interface{ Proxies() map[string]C.Proxy }).Proxies()
	adapters := make(map[string]C.ProxyAdapter, len(names))
	sessions := make([]et.PacketSession, 0, len(names))
	for _, name := range names {
		proxy, ok := proxies[name]
		if !ok {
			return nil, nil, fmt.Errorf("easytier shared TUN proxy %q not found", name)
		}
		provider, ok := N.FindUpstream[et.PacketSessionsProvider](proxy.Adapter(), nil)
		if !ok {
			return nil, nil, fmt.Errorf("proxy %q is not an EasyTier packet provider", name)
		}
		networks, err := provider.OpenPacketSessions(ctx)
		if err != nil {
			return nil, nil, err
		}
		sessions = append(sessions, networks...)
		adapters[name] = proxy.Adapter()
	}
	return sessions, adapters, nil
}

func (l *Listener) EasyTierChanged(tunnel C.Tunnel) bool {
	if len(l.easyTierAdapters) == 0 {
		return false
	}
	proxies := tunnel.(interface{ Proxies() map[string]C.Proxy }).Proxies()
	for name, adapter := range l.easyTierAdapters {
		proxy, ok := proxies[name]
		if !ok || proxy.Adapter() != adapter {
			return true
		}
	}
	return false
}

func (l *Listener) CloseReplacedEasyTier(tunnel C.Tunnel) {
	if len(l.easyTierAdapters) == 0 {
		return
	}
	proxies := tunnel.(interface{ Proxies() map[string]C.Proxy }).Proxies()
	for name, adapter := range l.easyTierAdapters {
		proxy, ok := proxies[name]
		if !ok || proxy.Adapter() != adapter {
			if err := adapter.Close(); err != nil {
				log.Warnln("[EasyTier](%s) close replaced instance: %v", name, err)
			}
		}
	}
}

func (l *Listener) ruleUpdateCallback(ruleProvider P.RuleProvider) {
	name := ruleProvider.Name()
	if slices.Contains(l.options.RouteAddressSet, name) {
		l.updateRule(ruleProvider, false, true)
		return
	}
	if slices.Contains(l.options.RouteExcludeAddressSet, name) {
		l.updateRule(ruleProvider, true, true)
		return
	}
}

func (l *Listener) startRouteExcluder(tunOptions tun.Options, rpTunnel P.Tunnel) error {
	routes, err := newRouteTable(tunOptions)
	if err != nil {
		return err
	}
	excluder, err := newRouteExcluder(tunOptions, routes)
	if err != nil {
		return err
	}
	l.routeExcluder = excluder
	// Register first, so that a rule set that finishes loading in between is
	// seen twice rather than not at all.
	l.ruleUpdateCallbackCloser = rpTunnel.RuleUpdateCallback().Register(func(ruleProvider P.RuleProvider) {
		if slices.Contains(l.options.RouteExcludeAddressSet, ruleProvider.Name()) {
			excluder.Set(ruleProvider)
			excluder.applyAndLog()
		}
	})
	for _, name := range l.options.RouteExcludeAddressSet {
		rp, loaded := rpTunnel.RuleProviders()[name]
		if !loaded {
			return E.New("rule-set not found: ", name)
		}
		excluder.Set(rp)
	}
	// Thousands of routes take a while; do not hold up the start for them.
	go excluder.applyAndLog()
	return nil
}

type toIpCidr interface {
	ToIpCidr() *netipx.IPSet
}

func (l *Listener) updateRule(ruleProvider P.RuleProvider, exclude bool, update bool) {
	l.ruleUpdateMutex.Lock()
	defer l.ruleUpdateMutex.Unlock()
	name := ruleProvider.Name()
	switch rp := ruleProvider.Strategy().(type) {
	case toIpCidr:
		if !exclude {
			ipCidr := rp.ToIpCidr()
			if ipCidr != nil {
				l.routeAddressMap[name] = ipCidr
			} else {
				delete(l.routeAddressMap, name)
			}
			l.routeAddressSet = maps.Values(l.routeAddressMap)
		} else {
			ipCidr := rp.ToIpCidr()
			if ipCidr != nil {
				l.routeExcludeAddressMap[name] = ipCidr
			} else {
				delete(l.routeExcludeAddressMap, name)
			}
			l.routeExcludeAddressSet = maps.Values(l.routeExcludeAddressMap)
		}
	default:
		return
	}
	if update && l.autoRedirect != nil {
		l.autoRedirect.UpdateRouteAddressSet()
	}
}

func (l *Listener) OnReload() {
	if l.autoRedirectOutputMark != 0 {
		dialer.DefaultRoutingMark.CompareAndSwap(0, l.autoRedirectOutputMark)
	}
	if l.cDialerInterfaceFinder != nil {
		dialer.DefaultInterfaceFinder.CompareAndSwap(nil, l.cDialerInterfaceFinder)
	}
}

type cDialerInterfaceFinder struct {
	tunName                 string
	defaultInterfaceMonitor tun.DefaultInterfaceMonitor
}

func (d *cDialerInterfaceFinder) DefaultInterfaceName(destination netip.Addr) string {
	if netInterface, _ := DefaultInterfaceFinder.ByAddr(destination); netInterface != nil {
		return netInterface.Name
	}
	if netInterface := d.defaultInterfaceMonitor.DefaultInterface(); netInterface != nil {
		return netInterface.Name
	}
	return ""
}

func (d *cDialerInterfaceFinder) FindInterfaceName(destination netip.Addr) string {
	for _, dest := range []netip.Addr{destination, netip.IPv4Unspecified(), netip.IPv6Unspecified()} {
		autoDetectInterfaceName := d.DefaultInterfaceName(dest)
		if autoDetectInterfaceName == d.tunName {
			log.Warnln("[TUN] Auto detect interface for %s get same name with tun", destination.String())
		} else if autoDetectInterfaceName == "" || autoDetectInterfaceName == "<nil>" {
			log.Warnln("[TUN] Auto detect interface for %s get empty name.", destination.String())
		} else {
			log.Debugln("[TUN] Auto detect interface for %s --> %s", destination, autoDetectInterfaceName)
			return autoDetectInterfaceName
		}
	}
	log.Warnln("[TUN] Auto detect interface for %s failed, return '<invalid>' to avoid lookback", destination)
	return "<invalid>"
}

func uidToRange[T constraints.Integer](uidList []T) []ranges.Range[T] {
	return common.Map(uidList, func(uid T) ranges.Range[T] {
		return ranges.NewSingle(uid)
	})
}

func parseRange[T constraints.Integer](uidRanges []ranges.Range[T], rangeList []string) ([]ranges.Range[T], error) {
	for _, uidRange := range rangeList {
		if !strings.Contains(uidRange, ":") {
			return nil, E.New("missing ':' in range: ", uidRange)
		}
		subIndex := strings.Index(uidRange, ":")
		if subIndex == 0 {
			return nil, E.New("missing range start: ", uidRange)
		} else if subIndex == len(uidRange)-1 {
			return nil, E.New("missing range end: ", uidRange)
		}
		var start, end uint64
		var err error
		start, err = strconv.ParseUint(uidRange[:subIndex], 0, 32)
		if err != nil {
			return nil, E.Cause(err, "parse range start")
		}
		end, err = strconv.ParseUint(uidRange[subIndex+1:], 0, 32)
		if err != nil {
			return nil, E.Cause(err, "parse range end")
		}
		uidRanges = append(uidRanges, ranges.New(T(start), T(end)))
	}
	return uidRanges, nil
}

func (l *Listener) Close() error {
	l.closed = true
	for _, adapter := range l.easyTierAdapters {
		provider, ok := N.FindUpstream[et.PacketSessionsProvider](adapter, nil)
		if ok {
			provider.SetPacketConfigPolicy(nil)
		}
	}
	if l.easyTierCancel != nil {
		l.easyTierCancel()
		<-l.easyTierDone
	}
	_ = l.backgroundNetwork.Close()
	clearTunRouteClaim()
	resolver.RemoveSystemDnsBlacklist(l.dnsServerIp...)
	if l.autoRedirectOutputMark != 0 {
		dialer.DefaultRoutingMark.CompareAndSwap(l.autoRedirectOutputMark, 0)
	}
	if l.cDialerInterfaceFinder != nil {
		dialer.DefaultInterfaceFinder.CompareAndSwap(l.cDialerInterfaceFinder, nil)
	}
	return common.Close(
		l.ruleUpdateCallbackCloser,
		l.routeExcluder,
		common.PtrOrNil(l.easyTierRoutes),
		common.PtrOrNil(l.easyTierOverlay),
		l.tunStack,
		l.tunIf,
		l.autoRedirect,
		l.defaultInterfaceMonitor,
		l.networkUpdateMonitor,
		l.packageManager,
	)
}

func (l *Listener) Config() LC.Tun {
	return l.options
}

func (l *Listener) Address() string {
	return l.addrStr
}
