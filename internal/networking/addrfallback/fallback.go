// Package addrfallback finds routed local addresses without enumerating interfaces.
package addrfallback

import (
	"errors"
	"net"
	"net/netip"
)

// NeedsFallback reports whether Android needs route-based discovery because
// interface enumeration failed or returned no interfaces.
func NeedsFallback(goos string, interfaces int, err error) bool {
	return goos == "android" && (err != nil || interfaces == 0)
}

// RoutedLocalAddr asks the kernel which local address it would use for dst.
// A UDP connect selects a route but sends no packet. This follows the app's
// default route, so a full-tunnel VPN can hide the Wi-Fi LAN.
func RoutedLocalAddr(dst string) (net.Addr, error) {
	conn, err := net.Dial("udp4", dst)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.LocalAddr(), nil
}

// SourceAddresses asks the kernel which IPv4 source address it would use for
// each destination. UDP connects select a route but send no packet.
func SourceAddresses(cause error, localAddr func(string) (net.Addr, error)) ([]netip.Addr, error) {
	var out []netip.Addr
	seen := make(map[netip.Addr]struct{}, 3)
	for _, dst := range []string{"224.0.0.251:5353", "239.255.255.250:3702", "192.0.2.1:9"} {
		la, err := localAddr(dst)
		if err != nil {
			continue
		}
		ua, ok := la.(*net.UDPAddr)
		if !ok {
			continue
		}
		addr, ok := netip.AddrFromSlice(ua.IP.To4())
		if !ok || addr.IsUnspecified() || addr.IsLoopback() {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	if len(out) == 0 {
		return nil, errors.Join(cause, errors.New("source-address fallback found no address"))
	}
	return out, nil
}
