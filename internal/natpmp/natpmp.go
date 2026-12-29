// Package natpmp implements the client side of NAT-PMP (RFC 6886): asking a
// gateway for its public address and for port mappings.
package natpmp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"
)

// Port is the UDP port NAT-PMP gateways listen on.
const Port = 5351

// Opcodes from RFC 6886. Responses use the request opcode plus 128.
const (
	opExternalAddress = 0
	opMapUDP          = 1
	opMapTCP          = 2
	opResponse        = 128
)

// Protocol is the transport protocol of a port mapping.
type Protocol uint8

const (
	UDP Protocol = opMapUDP
	TCP Protocol = opMapTCP
)

func (p Protocol) String() string {
	switch p {
	case UDP:
		return "udp"
	case TCP:
		return "tcp"
	default:
		return fmt.Sprintf("protocol(%d)", uint8(p))
	}
}

// ResultError is a non-zero result code returned by the gateway.
type ResultError struct {
	Code uint16
}

func (e *ResultError) Error() string {
	var reason string
	switch e.Code {
	case 1:
		reason = "unsupported NAT-PMP version"
	case 2:
		reason = "not authorized or refused (the gateway may have port mapping disabled)"
	case 3:
		reason = "gateway network failure"
	case 4:
		reason = "gateway is out of resources"
	case 5:
		reason = "unsupported opcode"
	default:
		reason = "unknown error"
	}
	return fmt.Sprintf("NAT-PMP gateway returned result code %d: %s", e.Code, reason)
}

// ErrNoResponse is returned when the gateway does not answer, which usually
// means it does not support NAT-PMP.
var ErrNoResponse = errors.New("no response from NAT-PMP gateway; it may not support NAT-PMP")

// Mapping is a port mapping granted by the gateway.
type Mapping struct {
	Protocol     Protocol
	InternalPort uint16
	ExternalPort uint16
	Lifetime     time.Duration
	// Epoch is the gateway's seconds since its mappings were last reset. A
	// decrease means the gateway restarted and lost its mappings.
	Epoch uint32
}

// Client talks to a single NAT-PMP gateway.
type Client struct {
	// Addr is the gateway's address, normally port 5351.
	Addr *net.UDPAddr
	// InitialTimeout is how long to wait for the first response. Each retry
	// doubles it, as RFC 6886 specifies.
	InitialTimeout time.Duration
	// Attempts is how many times a request is sent before giving up.
	Attempts int
}

// NewClient returns a client for the gateway at the given IP, using port 5351.
// With the default timing, a request is given up on after about 4 seconds.
func NewClient(gateway net.IP) *Client {
	return &Client{
		Addr:           &net.UDPAddr{IP: gateway, Port: Port},
		InitialTimeout: 250 * time.Millisecond,
		Attempts:       4,
	}
}

// ExternalAddress returns the gateway's public IPv4 address.
func (c *Client) ExternalAddress(ctx context.Context) (net.IP, error) {
	resp, err := c.call(ctx, []byte{0, opExternalAddress}, opExternalAddress, 12)
	if err != nil {
		return nil, err
	}
	return net.IPv4(resp[8], resp[9], resp[10], resp[11]), nil
}

// AddMapping asks the gateway to forward a public port to internalPort.
// suggestedExternal is the public port to ask for, or 0 for any; the gateway
// may assign a different one. Renew a mapping by calling AddMapping again with
// the same internal port and the assigned external port, before Lifetime runs out.
func (c *Client) AddMapping(ctx context.Context, proto Protocol, internalPort, suggestedExternal uint16, lifetime time.Duration) (*Mapping, error) {
	if internalPort == 0 {
		return nil, errors.New("internal port must not be zero")
	}
	seconds := uint32(lifetime / time.Second)
	if seconds == 0 {
		return nil, errors.New("lifetime must be at least one second; use DeleteMapping to remove a mapping")
	}
	return c.mapping(ctx, proto, internalPort, suggestedExternal, seconds)
}

// DeleteMapping removes the mapping for internalPort.
func (c *Client) DeleteMapping(ctx context.Context, proto Protocol, internalPort uint16) error {
	_, err := c.mapping(ctx, proto, internalPort, 0, 0)
	return err
}

func (c *Client) mapping(ctx context.Context, proto Protocol, internalPort, suggestedExternal uint16, lifetime uint32) (*Mapping, error) {
	if proto != UDP && proto != TCP {
		return nil, fmt.Errorf("unsupported protocol %s", proto)
	}
	req := make([]byte, 12)
	req[1] = byte(proto)
	binary.BigEndian.PutUint16(req[4:6], internalPort)
	binary.BigEndian.PutUint16(req[6:8], suggestedExternal)
	binary.BigEndian.PutUint32(req[8:12], lifetime)

	resp, err := c.call(ctx, req, byte(proto), 16)
	if err != nil {
		return nil, err
	}
	return &Mapping{
		Protocol:     proto,
		Epoch:        binary.BigEndian.Uint32(resp[4:8]),
		InternalPort: binary.BigEndian.Uint16(resp[8:10]),
		ExternalPort: binary.BigEndian.Uint16(resp[10:12]),
		Lifetime:     time.Duration(binary.BigEndian.Uint32(resp[12:16])) * time.Second,
	}, nil
}

// call sends req and waits for the matching response, retrying with a
// doubling timeout. It returns the response once its result code is checked.
func (c *Client) call(ctx context.Context, req []byte, op byte, minLen int) ([]byte, error) {
	conn, err := net.DialUDP("udp", nil, c.Addr)
	if err != nil {
		return nil, fmt.Errorf("failed to open UDP socket to NAT-PMP gateway %s: %w", c.Addr, err)
	}
	defer conn.Close()

	buf := make([]byte, 64)
	timeout := c.InitialTimeout
	for attempt := 0; attempt < c.Attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := conn.Write(req); err != nil {
			return nil, fmt.Errorf("failed to send NAT-PMP request to %s: %w", c.Addr, err)
		}

		deadline := time.Now().Add(timeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			return nil, err
		}

		for {
			n, err := conn.Read(buf)
			if err != nil {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					break // retry
				}
				if errors.Is(err, syscall.ECONNREFUSED) {
					return nil, fmt.Errorf("NAT-PMP gateway %s refused the connection; it does not appear to support NAT-PMP: %w", c.Addr, err)
				}
				return nil, fmt.Errorf("failed to read NAT-PMP response from %s: %w", c.Addr, err)
			}
			// Ignore anything that isn't a response to this request.
			if n < 4 || buf[0] != 0 || buf[1] != op+opResponse {
				continue
			}
			if code := binary.BigEndian.Uint16(buf[2:4]); code != 0 {
				return nil, &ResultError{Code: code}
			}
			if n < minLen {
				return nil, fmt.Errorf("NAT-PMP response from %s is too short: %d bytes, expected %d", c.Addr, n, minLen)
			}
			return buf[:n], nil
		}
		timeout *= 2
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w (gateway %s, %d attempts)", ErrNoResponse, c.Addr, c.Attempts)
}
