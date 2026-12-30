package udp

import (
	"fmt"
	"net"
	"sync"
	"time"
)

// UDPConn represents a UDP connection
type UDPConn struct {
	conn                *net.UDPConn
	localAddr           *net.UDPAddr
	remoteAddr          *net.UDPAddr
	broadcast           bool
	mu                  sync.Mutex
	closed              bool
	multicastInterfaces map[string]*net.Interface
}

// NewUDPConn creates a new UDP connection
func NewUDPConn(bindAddr string, port int, broadcast bool) (*UDPConn, error) {
	addr := &net.UDPAddr{
		Port: port,
		IP:   net.ParseIP(bindAddr),
	}

	if addr.IP == nil && bindAddr != "" {
		return nil, fmt.Errorf("invalid bind address: %s", bindAddr)
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on UDP: %w", err)
	}

	// Enable broadcast if requested
	if broadcast {
		if err := conn.SetReadBuffer(1024 * 1024); err != nil {
			conn.Close()
			return nil, fmt.Errorf("failed to set read buffer: %w", err)
		}
		if err := conn.SetWriteBuffer(1024 * 1024); err != nil {
			conn.Close()
			return nil, fmt.Errorf("failed to set write buffer: %w", err)
		}
	}

	return &UDPConn{
		conn:      conn,
		localAddr: conn.LocalAddr().(*net.UDPAddr),
		broadcast: broadcast,
	}, nil
}

func listenMulticastSocket(group *net.UDPAddr) (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp4", group)
	if err != nil {
		return nil, err
	}
	if err := configureMulticastSocket(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// NewMulticastSocket opens a reusable IPv4 UDP socket for a multicast group.
func NewMulticastSocket(group *net.UDPAddr) (*UDPConn, error) {
	conn, err := listenMulticastSocket(group)
	if err != nil {
		return nil, err
	}
	return &UDPConn{conn: conn, localAddr: conn.LocalAddr().(*net.UDPAddr)}, nil
}

// ListenMulticastUDP binds a multicast socket and joins the group on localIP.
func ListenMulticastUDP(group *net.UDPAddr, localIP net.IP) (*net.UDPConn, error) {
	conn, err := listenMulticastSocket(group)
	if err != nil {
		return nil, err
	}
	iface, err := multicastInterface(localIP)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if err := joinMulticast(conn, group.IP, localIP, iface); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// JoinMulticast joins group on the interface address, independent of routing.
func (u *UDPConn) JoinMulticast(group net.IP, localIP net.IP) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return fmt.Errorf("connection closed")
	}
	iface, err := multicastInterface(localIP)
	if err != nil {
		return err
	}
	if err := joinMulticast(u.conn, group, localIP, iface); err != nil {
		return err
	}
	if u.multicastInterfaces == nil {
		u.multicastInterfaces = make(map[string]*net.Interface)
	}
	u.multicastInterfaces[localIP.String()] = iface
	return nil
}

// LeaveMulticast leaves group on the interface address.
func (u *UDPConn) LeaveMulticast(group net.IP, localIP net.IP) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return fmt.Errorf("connection closed")
	}
	iface, ok := u.multicastInterfaces[localIP.String()]
	if !ok {
		var err error
		iface, err = multicastInterface(localIP)
		if err != nil {
			return err
		}
	}
	if err := leaveMulticast(u.conn, group, localIP, iface); err != nil {
		return err
	}
	delete(u.multicastInterfaces, localIP.String())
	return nil
}

// Write sends data to a remote address
func (u *UDPConn) Write(data []byte, remoteAddr *net.UDPAddr) (int, error) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return 0, fmt.Errorf("connection closed")
	}
	if remoteAddr == nil {
		remoteAddr = u.remoteAddr
	}
	conn := u.conn
	u.mu.Unlock()

	if remoteAddr == nil {
		return 0, fmt.Errorf("no remote address specified")
	}
	return conn.WriteToUDP(data, remoteAddr)
}

// Read reads data from the connection
func (u *UDPConn) Read(buf []byte) (int, *net.UDPAddr, error) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return 0, nil, fmt.Errorf("connection closed")
	}
	conn := u.conn
	u.mu.Unlock()

	n, addr, err := conn.ReadFromUDP(buf)
	if err != nil {
		return 0, nil, err
	}
	return n, addr, nil
}

// SetReadTimeout sets the read timeout
func (u *UDPConn) SetReadTimeout(timeout time.Duration) error {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return fmt.Errorf("connection closed")
	}
	conn := u.conn
	u.mu.Unlock()
	return conn.SetReadDeadline(time.Now().Add(timeout))
}

// Close closes the UDP connection
func (u *UDPConn) Close() error {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return nil
	}
	u.closed = true
	conn := u.conn
	u.multicastInterfaces = nil
	u.mu.Unlock()
	return conn.Close()
}

// IsClosed returns true if the connection is closed
func (u *UDPConn) IsClosed() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.closed
}
