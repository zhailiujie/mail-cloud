package web

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// loginLimiter is a simple in-memory rate limiter for admin login.
type loginLimiter struct {
	mu       sync.Mutex
	fails    map[string]*failState
	maxFails int
	window   time.Duration
	lockout  time.Duration
}

type failState struct {
	count       int
	first       time.Time
	lockedUntil time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		fails:    make(map[string]*failState),
		maxFails: 5,
		window:   15 * time.Minute,
		lockout:  15 * time.Minute,
	}
}

func (l *loginLimiter) clientKey(r *http.Request) string {
	// Do not trust forwarding headers without an explicit trusted-proxy model.
	// RemoteAddr cannot be selected by an internet client and is safe for the
	// default local/reverse-proxy deployments (the proxy itself becomes the key).
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Allow returns false if the client is currently locked out.
func (l *loginLimiter) Allow(r *http.Request) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := l.clientKey(r)
	st := l.fails[key]
	if st == nil {
		return true, 0
	}
	now := time.Now()
	if now.Before(st.lockedUntil) {
		return false, st.lockedUntil.Sub(now)
	}
	// expire window
	if now.Sub(st.first) > l.window {
		delete(l.fails, key)
		return true, 0
	}
	return true, 0
}

// Fail records a failed login attempt.
func (l *loginLimiter) Fail(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := l.clientKey(r)
	now := time.Now()
	// Opportunistic sweep: entries for one-shot scanner IPs are otherwise
	// never removed, so the map would grow without bound on a public IP.
	if len(l.fails) >= 1024 {
		for k, st := range l.fails {
			if now.Sub(st.first) > l.window && now.After(st.lockedUntil) {
				delete(l.fails, k)
			}
		}
	}
	st := l.fails[key]
	if st == nil || now.Sub(st.first) > l.window {
		l.fails[key] = &failState{count: 1, first: now}
		return
	}
	st.count++
	if st.count >= l.maxFails {
		st.lockedUntil = now.Add(l.lockout)
	}
}

// Success clears failures for client.
func (l *loginLimiter) Success(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, l.clientKey(r))
}
