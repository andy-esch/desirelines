package apigateway_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	appauth "github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
)

// controllableAllowlist simulates a shared Firestore allowlist backend that
// supports live admission toggles and transient backend outages.
type controllableAllowlist struct {
	mu      sync.RWMutex
	allowed map[string]bool
	failErr error
}

func (c *controllableAllowlist) IsAllowed(_ context.Context, session appauth.Session) (bool, error) {
	uid := session.UID
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.failErr != nil {
		return false, c.failErr
	}
	return c.allowed[uid], nil
}

func (c *controllableAllowlist) setAllowed(uid string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.allowed[uid] = true
		return
	}
	delete(c.allowed, uid)
}

func (c *controllableAllowlist) setErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failErr = err
}

// TestIdentityLifecycle_MultiInstanceAllowlistCacheAndFailClosed simulates two
// independent Cloud Run instances (each with its own positive-only allowlist
// TTL cache) sharing one Firestore allowlist backend, proving:
//  1. After allowlist removal, both warm instances converge to 403 within TTL.
//  2. Negatives are never cached: re-admission restores 200 immediately on both.
//  3. Explicit Invalidate drops a single instance's positive cache immediately.
//  4. Backend errors fail closed with 503 and are never cached.
func TestIdentityLifecycle_MultiInstanceAllowlistCacheAndFailClosed(t *testing.T) {
	const cacheTTL = 40 * time.Millisecond
	backend := &controllableAllowlist{
		allowed: map[string]bool{
			bolaUserA: true,
			bolaUserB: true,
		},
	}
	verifier := &twoIdentityTokenVerifier{
		tokens: map[string]string{
			"token-a": bolaUserA,
			"token-b": bolaUserB,
		},
	}
	logger := slog.New(slog.DiscardHandler)

	newInstance := func() (http.Handler, *allowlist.CachingChecker[appauth.Session]) {
		cc := allowlist.NewCachingChecker(backend, cacheTTL, 0)
		mw, err := middleware.NewAuthMiddleware(verifier, cc, logger, nil, nil, nil)
		if err != nil {
			t.Fatalf("NewAuthMiddleware: %v", err)
		}
		return newTestRouterWithSynthetic(newScopedMockRepo(), mw, []string{"https://app.example.com"}, false, logger), cc
	}

	inst1, cache1 := newInstance()
	inst2, _ := newInstance()

	// Warm both instances for numeric UID A and nonnumeric UID B.
	for _, tok := range []string{"token-a", "token-b"} {
		if w := serveAuthed(inst1, "/v1/activities/2024/metadata", tok); w.Code != http.StatusOK {
			t.Fatalf("inst1 warm %s: status=%d, want 200", tok, w.Code)
		}
		if w := serveAuthed(inst2, "/v1/activities/2024/metadata", tok); w.Code != http.StatusOK {
			t.Fatalf("inst2 warm %s: status=%d, want 200", tok, w.Code)
		}
	}

	// Remove user A: instance 1 explicit Invalidate flips to 403 immediately,
	// while instance 2 converges to 403 after the bounded positive TTL.
	backend.setAllowed(bolaUserA, false)
	cache1.Invalidate(appauth.Session{UID: bolaUserA, Provider: "custom"})
	if w := serveAuthed(inst1, "/v1/activities/2024/metadata", "token-a"); w.Code != http.StatusForbidden {
		t.Errorf("inst1 after Invalidate: status=%d, want 403", w.Code)
	}

	deadline := time.Now().Add(25 * cacheTTL)
	for time.Now().Before(deadline) {
		if serveAuthed(inst2, "/v1/activities/2024/metadata", "token-a").Code == http.StatusForbidden {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w := serveAuthed(inst2, "/v1/activities/2024/metadata", "token-a"); w.Code != http.StatusForbidden {
		t.Fatalf("inst2 did not converge to 403 after TTL: status=%d", w.Code)
	}
	// User B remains unaffected on both instances.
	if w := serveAuthed(inst2, "/v1/activities/2024/metadata", "token-b"); w.Code != http.StatusOK {
		t.Errorf("inst2 unaffected user B: status=%d, want 200", w.Code)
	}

	// Negatives are never cached: re-adding user A restores 200 immediately on both instances.
	backend.setAllowed(bolaUserA, true)
	if w := serveAuthed(inst1, "/v1/activities/2024/metadata", "token-a"); w.Code != http.StatusOK {
		t.Errorf("inst1 immediate re-admission: status=%d, want 200", w.Code)
	}
	if w := serveAuthed(inst2, "/v1/activities/2024/metadata", "token-a"); w.Code != http.StatusOK {
		t.Errorf("inst2 immediate re-admission: status=%d, want 200", w.Code)
	}

	// Backend failure on cache miss must fail closed (503) and must not cache the error.
	cache1.Invalidate(appauth.Session{UID: bolaUserA, Provider: "custom"})
	backend.setErr(errors.New("firestore unavailable"))
	wFail := serveAuthed(inst1, "/v1/activities/2024/metadata", "token-a")
	if wFail.Code != http.StatusServiceUnavailable || !strings.Contains(wFail.Body.String(), "AUTHORIZATION_UNAVAILABLE") {
		t.Errorf("backend outage: status=%d body=%s, want 503 AUTHORIZATION_UNAVAILABLE", wFail.Code, wFail.Body.String())
	}
	backend.setErr(nil)
	if wRecover := serveAuthed(inst1, "/v1/activities/2024/metadata", "token-a"); wRecover.Code != http.StatusOK {
		t.Errorf("post-outage recovery: status=%d, want 200 (errors must not be cached)", wRecover.Code)
	}
}

// TestIdentityLifecycle_ConcurrentReadsDuringRevocationAndOutage races
// protected reads against rapid allowlist removal and backend failures under
// -race, verifying race freedom, valid status codes ({200, 403, 503}), and
// tenant isolation. Deterministic 503 fail-closed behavior is pinned above in
// TestIdentityLifecycle_MultiInstanceAllowlistCacheAndFailClosed.
func TestIdentityLifecycle_ConcurrentReadsDuringRevocationAndOutage(t *testing.T) {
	backend := &controllableAllowlist{allowed: map[string]bool{bolaUserB: true}}
	verifier := &twoIdentityTokenVerifier{tokens: map[string]string{"token-b": bolaUserB}}
	logger := slog.New(slog.DiscardHandler)

	// Zero-TTL cache exercises every transition synchronously against the backend.
	cc := allowlist.NewCachingChecker(backend, 0, 0)
	mw, err := middleware.NewAuthMiddleware(verifier, cc, logger, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewAuthMiddleware: %v", err)
	}
	router := newTestRouterWithSynthetic(newScopedMockRepo(), mw, []string{"https://app.example.com"}, false, logger)

	var mutatorWG, readerWG sync.WaitGroup
	stop := make(chan struct{})
	mutatorWG.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				backend.setAllowed(bolaUserB, false)
				backend.setErr(errors.New("transient firestore err"))
				backend.setErr(nil)
				backend.setAllowed(bolaUserB, true)
			}
		}
	})

	for range 8 {
		readerWG.Go(func() {
			for range 25 {
				w := serveAuthed(router, "/v1/activities/2024/metadata", "token-b")
				if w.Code != http.StatusOK && w.Code != http.StatusForbidden && w.Code != http.StatusServiceUnavailable {
					t.Errorf("unexpected status during lifecycle race: %d", w.Code)
				}
				if w.Code == http.StatusOK && (!strings.Contains(w.Body.String(), "7777") || strings.Contains(w.Body.String(), "1111")) {
					t.Errorf("tenant mismatch during lifecycle race: %s", w.Body.String())
				}
			}
		})
	}
	readerWG.Wait()
	close(stop)
	mutatorWG.Wait()
}
