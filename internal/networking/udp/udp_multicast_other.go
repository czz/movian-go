//go:build !linux

package udp

import (
	"fmt"
	"net"

	"golang.org/x/net/ipv4"
)

func configureMulticastSocket(*net.UDPConn) error {
	return nil
}

func multicastInterface(localIP net.IP) (*net.Interface, error) {
	return interfaceForAddress(localIP)
}

func joinMulticast(conn *net.UDPConn, group, _ net.IP, iface *net.Interface) error {
	return ipv4.NewPacketConn(conn).JoinGroup(iface, &net.UDPAddr{IP: group})
}

func leaveMulticast(conn *net.UDPConn, group, _ net.IP, iface *net.Interface) error {
	return ipv4.NewPacketConn(conn).LeaveGroup(iface, &net.UDPAddr{IP: group})
}

func interfaceForAddress(localIP net.IP) (*net.Interface, error) {
	if localIP == nil {
		return nil, fmt.Errorf("multicast local address is nil")
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for i := range interfaces {
		addrs, err := interfaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch addr := addr.(type) {
			case *net.IPNet:
				ip = addr.IP
			case *net.IPAddr:
				ip = addr.IP
			}
			if ip != nil && ip.Equal(localIP) {
				return &interfaces[i], nil
			}
		}
	}
	return nil, fmt.Errorf("no interface owns multicast address %s", localIP)
}
