package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	xproxy "golang.org/x/net/proxy"
)

// Config is a SOCKS5 endpoint (password optional).
type Config struct {
	Host     string
	Port     int
	Username string
	Password string
}

// Addr returns host:port.
func (c Config) Addr() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
}

// Valid reports whether host/port are set.
func (c Config) Valid() bool {
	return c.Host != "" && c.Port > 0
}

// DialContext dials network address through SOCKS5. Target hostname is sent to
// the proxy for remote DNS resolution (not resolved locally first).
func (c Config) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if !c.Valid() {
		return nil, fmt.Errorf("proxy config invalid")
	}
	var auth *xproxy.Auth
	if c.Username != "" || c.Password != "" {
		auth = &xproxy.Auth{User: c.Username, Password: c.Password}
	}

	// Base dialer for reaching the proxy server itself.
	base := &net.Dialer{Timeout: 30 * time.Second}
	if deadline, ok := ctx.Deadline(); ok {
		base.Timeout = time.Until(deadline)
		if base.Timeout <= 0 {
			return nil, context.DeadlineExceeded
		}
	}

	d, err := xproxy.SOCKS5("tcp", c.Addr(), auth, base)
	if err != nil {
		return nil, fmt.Errorf("socks5 setup: %w", err)
	}

	// Prefer ContextDialer when available.
	type contextDialer interface {
		DialContext(ctx context.Context, network, address string) (net.Conn, error)
	}
	if cd, ok := d.(contextDialer); ok {
		conn, err := cd.DialContext(ctx, network, address)
		if err != nil {
			return nil, fmt.Errorf("socks5 dial %s: %w", address, err)
		}
		return conn, nil
	}

	type result struct {
		c   net.Conn
		err error
	}
	ch := make(chan result)
	go func() {
		c2, err := d.Dial(network, address)
		select {
		case ch <- result{c2, err}:
		case <-ctx.Done():
			if c2 != nil {
				_ = c2.Close()
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return nil, fmt.Errorf("socks5 dial %s: %w", address, r.err)
		}
		return r.c, nil
	}
}

// Dial is a convenience wrapper without context.
func (c Config) Dial(network, address string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.DialContext(ctx, network, address)
}

// TestTCP verifies the endpoint by completing the SOCKS5 method-selection
// handshake (and username/password auth when configured). A bare TCP accept
// cannot distinguish a SOCKS proxy from any other listener, and would report
// wrong credentials as healthy.
func (c Config) TestTCP(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.Dial("tcp", c.Addr())
	if err != nil {
		return fmt.Errorf("proxy tcp: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	method := byte(0x00) // no auth
	if c.Username != "" || c.Password != "" {
		method = 0x02 // username/password (RFC 1929)
	}
	if _, err := conn.Write([]byte{0x05, 0x01, method}); err != nil {
		return fmt.Errorf("socks5 greeting: %w", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return fmt.Errorf("socks5 greeting response: %w", err)
	}
	if resp[0] != 0x05 {
		return fmt.Errorf("not a SOCKS5 server (version byte %d)", resp[0])
	}
	if resp[1] != method {
		if resp[1] == 0xFF {
			return errors.New("socks5: server rejected auth method (check username/password settings)")
		}
		return fmt.Errorf("socks5: unexpected auth method %d", resp[1])
	}
	if method == 0x02 {
		if len(c.Username) > 255 || len(c.Password) > 255 {
			return errors.New("socks5: username/password exceeds 255 bytes")
		}
		req := make([]byte, 0, 3+len(c.Username)+len(c.Password))
		req = append(req, 0x01, byte(len(c.Username)))
		req = append(req, c.Username...)
		req = append(req, byte(len(c.Password)))
		req = append(req, c.Password...)
		if _, err := conn.Write(req); err != nil {
			return fmt.Errorf("socks5 auth: %w", err)
		}
		if _, err := io.ReadFull(conn, resp); err != nil {
			return fmt.Errorf("socks5 auth response: %w", err)
		}
		if resp[1] != 0x00 {
			return errors.New("socks5: authentication failed")
		}
	}
	return nil
}
