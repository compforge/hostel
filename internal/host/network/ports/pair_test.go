package ports

import (
	"errors"
	"net"
	"syscall"
	"testing"
)

// +case:id=dns_port_pair,desc=`First TCP candidate is occupied on UDP`,expect=`Dynamic DNS moves both listeners; fixed and exhausted requests release TCP and return the bind error`
func TestDNSPortPairConflict(t *testing.T) {
	// Pick a candidate outside the ephemeral range and hold only its UDP socket.
	var blocker *net.UDPConn
	for port := 24020; port < 24120; port++ {
		addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
		probe, err := net.ListenTCP("tcp4", addr)
		if err != nil {
			continue
		}
		blocker, err = net.ListenUDP("udp4", &net.UDPAddr{IP: addr.IP, Port: port})
		probe.Close()
		if err == nil {
			break
		}
	}
	if blocker == nil {
		t.Fatal("no test port available for both TCP and UDP")
	}
	defer blocker.Close()
	first := blocker.LocalAddr().(*net.UDPAddr).Port
	for _, tc := range []struct {
		name    string
		address string
		last    int
		wantOK  bool
	}{
		{"fixed", blocker.LocalAddr().String(), first + 16, false},
		{"exhausted", "127.0.0.1:0", first, false},
		{"retry", "127.0.0.1:0", first + 16, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ports, err := NewManager(first, tc.last)
			if err != nil {
				t.Fatal(err)
			}
			defer ports.Close()
			pair, err := ListenPair(ports, "test/dns", tc.address)
			if err == nil {
				defer pair.Allocation.Release()
				defer pair.UDP.Close()
			}
			if tc.wantOK {
				if err != nil {
					t.Fatal(err)
				}
				if pair.Allocation.Port() <= first || pair.Allocation.Port() > tc.last ||
					pair.TCP.Addr().String() != pair.UDP.LocalAddr().String() || pair.TCP.Addr().String() != pair.Allocation.Address() || len(ports.Status()) != 1 {
					t.Fatalf("inconsistent DNS listeners: udp=%v tcp=%v allocations=%v", pair.UDP.LocalAddr().String(), pair.Allocation.Address(), ports.Status())
				}
			} else if !errors.Is(err, syscall.EADDRINUSE) || len(ports.Status()) != 0 {
				t.Fatalf("expected UDP conflict without allocation: err=%v allocations=%v", err, ports.Status())
			}
			probe, err := net.Listen("tcp4", blocker.LocalAddr().String())
			if err != nil {
				t.Fatalf("first TCP candidate was not released: %v", err)
			}
			probe.Close()
		})
	}
}
