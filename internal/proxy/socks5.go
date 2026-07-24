package proxy

import (
	"context"
	"fmt"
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

// TestTCP checks that the SOCKS5 server accepts connections (does not require target).
func (c Config) TestTCP(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.Dial("tcp", c.Addr())
	if err != nil {
		return fmt.Errorf("proxy tcp: %w", err)
	}
	_ = conn.Close()
	return nil
}
