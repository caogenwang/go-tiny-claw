package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var testPrincipal = Principal{TenantID: "tenant_one", UserID: "user_one"}

func TestOpaqueSessionAndMutation(t *testing.T) {
	m, err := New("https://claw.example", true, 4, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cookie, csrf, err := m.Issue(testPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Domain != "" {
		t.Fatal("unsafe cookie flags")
	}
	r := httptest.NewRequest("POST", "https://claw.example/api/v1/sessions", nil)
	r.AddCookie(cookie)
	r.Header.Set("Origin", "https://claw.example")
	r.Header.Set("X-CSRF-Token", csrf)
	r.Header.Set("X-Tenant-ID", "forged")
	r.Header.Set("X-User-ID", "administrator")
	id, err := m.Authenticate(r)
	if err != nil || id.Principal != testPrincipal {
		t.Fatal("trusted identity changed by request headers")
	}
	if err := m.CheckMutation(r, id); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "null") },
		func(r *http.Request) { r.Header.Set("Origin", "https://claw.example.evil") },
		func(r *http.Request) { r.Header.Set("Origin", "http://claw.example") },
		func(r *http.Request) { r.Header.Add("Origin", "https://claw.example") },
		func(r *http.Request) { r.Host = "evil.example" },
		func(r *http.Request) { r.Header.Set("X-CSRF-Token", "wrong") },
		func(r *http.Request) { r.Header.Add("X-CSRF-Token", csrf) },
	} {
		copy := r.Clone(r.Context())
		mutate(copy)
		if !errors.Is(m.CheckMutation(copy, id), ErrCSRF) {
			t.Fatal("invalid POST accepted")
		}
	}
	_, otherCSRF, err := m.Issue(Principal{TenantID: "tenant_two", UserID: "user_two"})
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-CSRF-Token", otherCSRF)
	if !errors.Is(m.CheckMutation(r, id), ErrCSRF) {
		t.Fatal("another session's CSRF accepted")
	}
	m.Revoke(r)
	if _, err := m.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("revoked session accepted")
	}
}

func TestNoImplicitIdentityAndDuplicateCookies(t *testing.T) {
	m, _ := New("http://127.0.0.1:8787", false, 4, time.Hour)
	r := httptest.NewRequest("GET", "http://127.0.0.1:8787/api/v1/corpora", nil)
	r.Header.Set("X-User-ID", "administrator")
	r.Header.Set("X-Tenant-ID", "default")
	if _, err := m.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("client identity accepted")
	}
	cookie, _, err := m.Issue(testPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	r.AddCookie(cookie)
	r.AddCookie(cookie)
	if _, err := m.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("duplicate cookies accepted")
	}
	var nilManager *Manager
	if _, err := nilManager.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("missing adapter allowed access")
	}
}

func TestSessionExpiryAndBoundedConcurrency(t *testing.T) {
	m, _ := New("http://127.0.0.1:8787", false, 1, time.Second)
	now := time.Now()
	m.now = func() time.Time { return now }
	cookie, _, err := m.Issue(testPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Issue(testPrincipal); !errors.Is(err, ErrCapacity) {
		t.Fatal("unbounded sessions")
	}
	now = now.Add(time.Second)
	r := httptest.NewRequest("GET", "http://127.0.0.1:8787/auth/session", nil)
	r.AddCookie(cookie)
	if _, err := m.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("expired cookie accepted")
	}
	if _, _, err := m.Issue(testPrincipal); err != nil {
		t.Fatal("expiry did not release slot")
	}
	bounded, _ := New("http://127.0.0.1:8787", false, 16, time.Hour)
	var issued atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := bounded.Issue(testPrincipal); err == nil {
				issued.Add(1)
			} else if !errors.Is(err, ErrCapacity) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if issued.Load() != 16 {
		t.Fatal("concurrent authentication cap failed")
	}
}

func TestLocalAndProductionConfiguration(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8787", "[::1]:8787"} {
		if err := ValidateLocalAddress(addr); err != nil {
			t.Fatal(err)
		}
	}
	for _, addr := range []string{":8787", "0.0.0.0:8787", "[::]:8787", "localhost:8787", "10.0.0.1:8787"} {
		if ValidateLocalAddress(addr) == nil {
			t.Fatal("remote local-dev listener accepted")
		}
	}
	for _, tc := range []struct {
		origin string
		secure bool
	}{
		{"http://claw.example", false}, {"http://127.0.0.1:8787", true}, {"https://claw.example/path", true}, {"https://claw.example?token=x", true}, {"https://user@claw.example", true}, {"https://claw.example", false},
	} {
		if _, err := New(tc.origin, tc.secure, 1, time.Hour); err == nil {
			t.Fatal("unsafe auth configuration accepted")
		}
	}
}
