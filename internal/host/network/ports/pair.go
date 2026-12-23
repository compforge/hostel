package ports

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

// Pair holds TCP and UDP listeners on the same IPv4 port. Close both sockets
// before releasing the optional TCP allocation once their users have stopped.
type Pair struct {
	TCP        net.Listener
	UDP        *net.UDPConn
	Allocation *Allocation
}

// ListenPair keeps TCP bound during the UDP bind. Only dynamic addresses can
// retry a conflict. Without a manager the kernel chooses the ephemeral port.
func ListenPair(m *Manager, owner, address string) (*Pair, error) {
	addr, err := net.ResolveUDPAddr("udp4", address)
	if err != nil {
		return nil, err
	}
	attempts := 1
	if addr.Port == 0 {
		const maxCandidates = 16
		attempts = maxCandidates
		if m != nil {
			attempts = min(attempts, m.last-m.first+1)
		}
	}

	for range attempts {
		var tcp net.Listener
		var allocation *Allocation
		if m != nil {
			allocation, tcp, err = m.Listen(owner, address)
		} else {
			tcp, err = net.Listen("tcp4", address)
		}
		if err != nil {
			return nil, fmt.Errorf("TCP: %w", err)
		}
		candidate := *addr
		candidate.Port = tcp.Addr().(*net.TCPAddr).Port
		var udp *net.UDPConn
		udp, err = net.ListenUDP("udp4", &candidate)
		if err == nil {
			return &Pair{TCP: tcp, UDP: udp, Allocation: allocation}, nil
		}
		if allocation != nil {
			if releaseErr := allocation.Release(); releaseErr != nil {
				return nil, fmt.Errorf("release TCP: %w", errors.Join(err, releaseErr))
			}
		} else {
			_ = tcp.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			break
		}
	}
	return nil, fmt.Errorf("UDP: %w", err)
}
