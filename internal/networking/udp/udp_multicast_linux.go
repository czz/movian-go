//go:build linux

package udp

import (
	"net"

	"golang.org/x/sys/unix"
)

func configureMulticastSocket(conn *net.UDPConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0)
	}); err != nil {
		return err
	}
	return sockErr
}

func multicastInterface(net.IP) (*net.Interface, error) {
	return nil, nil
}

func joinMulticast(conn *net.UDPConn, group, localIP net.IP, _ *net.Interface) error {
	return multicastMembership(conn, unix.IP_ADD_MEMBERSHIP, group, localIP)
}

func leaveMulticast(conn *net.UDPConn, group, localIP net.IP, _ *net.Interface) error {
	return multicastMembership(conn, unix.IP_DROP_MEMBERSHIP, group, localIP)
}

func multicastMembership(conn *net.UDPConn, option int, group, localIP net.IP) error {
	group4 := group.To4()
	local4 := localIP.To4()
	if group4 == nil || local4 == nil {
		return unix.EINVAL
	}
	req := &unix.IPMreq{Multiaddr: [4]byte(group4), Interface: [4]byte(local4)}
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptIPMreq(int(fd), unix.IPPROTO_IP, option, req)
	}); err != nil {
		return err
	}
	return sockErr
}
