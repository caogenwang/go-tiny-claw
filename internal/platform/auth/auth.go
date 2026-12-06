// Package auth is the platform identity boundary, not a kernel event concern.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const CookieName = "claw_web_session"

var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrCSRF            = errors.New("invalid origin or csrf")
	ErrCapacity        = errors.New("authentication capacity")
)

// Principal is supplied ONLY by a trusted login adapter. Request headers and
// request bodies never supply these claims.
type Principal struct {
	TenantID string `json:"tenant_id"`
	UserID   string `json:"user_id"`
}

func (p Principal) Valid() bool {
	return validClaim(p.TenantID) && validClaim(p.UserID)
}

func validClaim(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

type Identity struct {
	Principal Principal
	CSRFToken string
	ExpiresAt time.Time
}

type Verifier interface {
	Authenticate(*http.Request) (Identity, error)
	CheckMutation(*http.Request, Identity) error
}

// Manager issues bounded, process-local opaque browser sessions. A deployment
// adapter may implement Verifier instead. No unauthenticated issuance API exists.
type Manager struct {
	mu       sync.Mutex
	origin   string
	secure   bool
	capacity int
	ttl      time.Duration
	now      func() time.Time
	sessions map[[32]byte]Identity
}

func New(origin string, secure bool, capacity int, ttl time.Duration) (*Manager, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Scheme != "https" && u.Scheme != "http") || secure && u.Scheme != "https" || !secure && u.Scheme != "http" || capacity <= 0 || ttl < time.Second || ttl > 24*time.Hour {
		return nil, errors.New("invalid authentication configuration")
	}
	// Insecure cookies are exclusively for explicit loopback development. HTTPS
	// adapters behind a proxy must configure the public origin, never trust XFH.
	if !secure {
		host := u.Hostname()
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, errors.New("insecure authentication requires loopback")
		}
	}
	return &Manager{origin: origin, secure: secure, capacity: capacity, ttl: ttl, now: time.Now, sessions: make(map[[32]byte]Identity)}, nil
}

func RandomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (m *Manager) cookie(token string, expires time.Time) *http.Cookie {
	return &http.Cookie{Name: CookieName, Value: token, Path: "/", HttpOnly: true, Secure: m.secure, SameSite: http.SameSiteStrictMode, Expires: expires, MaxAge: int(m.ttl / time.Second)}
}

// Issue must be called only AFTER trusted authentication. The token is returned
// to the browser, stored only as a hash, and must never be logged.
func (m *Manager) Issue(p Principal) (*http.Cookie, string, error) {
	if m == nil || !p.Valid() {
		return nil, "", ErrUnauthenticated
	}
	token, err := RandomToken()
	if err != nil {
		return nil, "", err
	}
	csrf, err := RandomToken()
	if err != nil {
		return nil, "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for key, id := range m.sessions {
		if !now.Before(id.ExpiresAt) {
			delete(m.sessions, key)
		}
	}
	if len(m.sessions) >= m.capacity {
		return nil, "", ErrCapacity
	}
	id := Identity{Principal: p, CSRFToken: csrf, ExpiresAt: now.Add(m.ttl)}
	m.sessions[sha256.Sum256([]byte(token))] = id
	return m.cookie(token, id.ExpiresAt), csrf, nil
}

func cookieToken(r *http.Request) (string, error) {
	count, value := 0, ""
	for _, line := range r.Header.Values("Cookie") {
		for _, field := range strings.Split(line, ";") {
			name, _, _ := strings.Cut(strings.TrimSpace(field), "=")
			if name == CookieName {
				count++
			}
		}
	}
	for _, c := range r.Cookies() {
		if c.Name == CookieName {
			value = c.Value
		}
	}
	if count != 1 || len(value) != 43 {
		return "", ErrUnauthenticated
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) != 32 {
		return "", ErrUnauthenticated
	}
	return value, nil
}

func (m *Manager) Authenticate(r *http.Request) (Identity, error) {
	if m == nil || m.secure && r.TLS == nil {
		return Identity{}, ErrUnauthenticated
	}
	token, err := cookieToken(r)
	if err != nil {
		return Identity{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := sha256.Sum256([]byte(token))
	id, ok := m.sessions[key]
	if !ok || !m.now().Before(id.ExpiresAt) {
		delete(m.sessions, key)
		return Identity{}, ErrUnauthenticated
	}
	return id, nil
}

func (m *Manager) CheckOrigin(r *http.Request) error {
	if m == nil || len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != m.origin || r.Host != strings.TrimPrefix(strings.TrimPrefix(m.origin, "https://"), "http://") {
		return ErrCSRF
	}
	return nil
}

func (m *Manager) CheckMutation(r *http.Request, id Identity) error {
	if err := m.CheckOrigin(r); err != nil {
		return err
	}
	// Recheck validity so stale/fabricated Identity values cannot authorize a POST.
	current, err := m.Authenticate(r)
	if err != nil || current.Principal != id.Principal || current.CSRFToken != id.CSRFToken || len(r.Header.Values("X-CSRF-Token")) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(current.CSRFToken)) != 1 {
		return ErrCSRF
	}
	return nil
}

func (m *Manager) Revoke(r *http.Request) {
	if m == nil {
		return
	}
	token, err := cookieToken(r)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, sha256.Sum256([]byte(token)))
}

func (m *Manager) ExpiredCookie() *http.Cookie {
	c := m.cookie("", time.Unix(1, 0))
	c.MaxAge = -1
	return c
}

func ValidateLocalAddress(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		return errors.New("local authentication requires an explicit loopback listen address")
	}
	return nil
}
