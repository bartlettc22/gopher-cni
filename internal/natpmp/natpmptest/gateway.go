// Package natpmptest provides a fake NAT-PMP gateway for tests.
package natpmptest

import (
	"encoding/binary"
	"net"
	"sync"
	"testing"
)

// Request is a request received by the gateway.
type Request struct {
	Op                byte
	InternalPort      uint16
	SuggestedExternal uint16
	Lifetime          uint32
}

// Gateway is a fake NAT-PMP gateway listening on localhost.
type Gateway struct {
	conn *net.UDPConn

	mu         sync.Mutex
	externalIP net.IP
	assignPort uint16
	result     uint16
	silent     bool
	requests   []Request
	forwards   map[byte]uint16
}

// NewGateway starts a fake gateway that reports externalIP and assigns
// assignPort to every mapping. It is stopped when the test ends.
func NewGateway(t *testing.T, externalIP net.IP, assignPort uint16) *Gateway {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("failed to start fake NAT-PMP gateway: %v", err)
	}
	g := &Gateway{conn: conn, externalIP: externalIP.To4(), assignPort: assignPort, forwards: map[byte]uint16{}}
	go g.serve()
	t.Cleanup(func() { _ = conn.Close() })
	return g
}

// Addr returns the gateway's address.
func (g *Gateway) Addr() *net.UDPAddr {
	return g.conn.LocalAddr().(*net.UDPAddr)
}

// SetAssignPort changes the port assigned to subsequent mappings.
func (g *Gateway) SetAssignPort(port uint16) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.assignPort = port
}

// SetResult makes the gateway answer every request with the given result code.
func (g *Gateway) SetResult(code uint16) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.result = code
}

// SetSilent makes the gateway stop answering.
func (g *Gateway) SetSilent(silent bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.silent = silent
}

// ForwardsTo returns the client port that traffic for the last mapping made with
// the given opcode (1 for UDP, 2 for TCP) is sent to, or 0 if there is none. Like
// ProtonVPN's gateways, it is the requested internal port, or the assigned public
// port if the internal port was 0.
func (g *Gateway) ForwardsTo(op byte) uint16 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.forwards[op]
}

// Requests returns the requests received so far.
func (g *Gateway) Requests() []Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]Request(nil), g.requests...)
}

func (g *Gateway) serve() {
	buf := make([]byte, 64)
	for {
		n, addr, err := g.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < 2 || buf[0] != 0 {
			continue
		}
		req := Request{Op: buf[1]}
		if n >= 12 {
			req.InternalPort = binary.BigEndian.Uint16(buf[4:6])
			req.SuggestedExternal = binary.BigEndian.Uint16(buf[6:8])
			req.Lifetime = binary.BigEndian.Uint32(buf[8:12])
		}

		g.mu.Lock()
		g.requests = append(g.requests, req)
		silent, result, port, ip := g.silent, g.result, g.assignPort, g.externalIP
		if (req.Op == 1 || req.Op == 2) && !silent && result == 0 {
			switch {
			case req.Lifetime == 0:
				delete(g.forwards, req.Op)
			case req.InternalPort == 0:
				g.forwards[req.Op] = port
			default:
				g.forwards[req.Op] = req.InternalPort
			}
		}
		g.mu.Unlock()
		if silent {
			continue
		}

		var resp []byte
		switch req.Op {
		case 0:
			resp = make([]byte, 12)
			copy(resp[8:12], ip)
		case 1, 2:
			resp = make([]byte, 16)
			binary.BigEndian.PutUint16(resp[8:10], req.InternalPort)
			if req.Lifetime > 0 {
				binary.BigEndian.PutUint16(resp[10:12], port)
			}
			binary.BigEndian.PutUint32(resp[12:16], req.Lifetime)
		default:
			resp = make([]byte, 8)
			result = 5
		}
		resp[1] = req.Op + 128
		binary.BigEndian.PutUint16(resp[2:4], result)
		binary.BigEndian.PutUint32(resp[4:8], 1000)
		_, _ = g.conn.WriteToUDP(resp, addr)
	}
}
