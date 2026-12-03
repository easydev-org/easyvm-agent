package main

// NETWORK INTERFACES: the one query kept as a dedicated op, because Go's net package normalises it
// across all six platforms (netlink / GetAdaptersAddresses / route sockets) into the SAME types - so
// this is one code path with zero shell and zero per-OS text parsing.

import (
	"net"
	"strconv"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
)

func (s *server) opNetIfaces(id uint64) *agentpb.Frame {
	ifaces, err := net.Interfaces()
	if err != nil {
		return errFrame(id, "bad_body", err.Error())
	}
	out := make([]*agentpb.NetIface, 0, len(ifaces))
	for _, ifi := range ifaces {
		ni := &agentpb.NetIface{Name: ifi.Name, Mtu: uint32(ifi.MTU)}
		if len(ifi.HardwareAddr) > 0 {
			ni.HardwareAddress = ifi.HardwareAddr.String()
		}
		for _, f := range ifi.Flags.String() {
			_ = f
		}
		ni.Flags = flagNames(ifi.Flags)
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok {
				typ := "ipv4"
				if ipnet.IP.To4() == nil {
					typ = "ipv6"
				}
				prefix, _ := ipnet.Mask.Size()
				scope := ""
				// A v6 link-local address needs the interface as its zone; Go's net.IPNet has no
				// zone field, so it is filled here from the interface we are iterating.
				if typ == "ipv6" && ipnet.IP.IsLinkLocalUnicast() {
					scope = ifi.Name
				}
				ni.IpAddresses = append(ni.IpAddresses, &agentpb.IpAddr{
					Ip: ipnet.IP.String(), IpType: typ, Prefix: uint32(prefix), Scope: scope,
				})
			}
		}
		out = append(out, ni)
	}
	return okFrame(id, &agentpb.Reply_NetIfaces{NetIfaces: &agentpb.NetIfacesReply{Ifaces: out}})
}

func flagNames(f net.Flags) []string {
	var out []string
	add := func(flag net.Flags, name string) {
		if f&flag != 0 {
			out = append(out, name)
		}
	}
	add(net.FlagUp, "up")
	add(net.FlagLoopback, "loopback")
	add(net.FlagBroadcast, "broadcast")
	add(net.FlagPointToPoint, "pointtopoint")
	add(net.FlagMulticast, "multicast")
	add(net.FlagRunning, "running")
	return out
}

func itoa64(n uint64) string { return strconv.FormatUint(n, 10) }
