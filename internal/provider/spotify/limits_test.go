package spotify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kyleraykbs/MusOak/internal/provider"
)

// Told to wait, the provider asks nothing until then; and background work has
// an allowance of its own, so what people ask for always has the rest.
func TestSpotifysLimitsAreKept(t *testing.T) {
	asked := 0
	refuse := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if refuse {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"tracks": {"items": []}}`))
	}))
	defer server.Close()
	p := New("id", "secret", nil)
	p.apiBase = server.URL
	p.token, p.expiresAt = "tok", time.Now().Add(time.Hour)

	if _, err := p.Search(context.Background(), "x", provider.SearchOpts{}); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("a 429 = %v, want rate limited", err)
	}
	if _, err := p.Search(context.Background(), "x", provider.SearchOpts{}); !errors.Is(err, provider.ErrRateLimited) || asked != 1 {
		t.Fatalf("asked again while told to wait (%d asks, %v)", asked, err)
	}
	if !p.Throttled(false) {
		t.Fatal("not throttled while told to wait")
	}

	// The wait is over; background work spends its own allowance only.
	refuse = false
	p.limitedUntil = time.Time{}
	bg := provider.Background(context.Background())
	for i := 0; i < backgroundBudget; i++ {
		if _, err := p.Search(bg, "x", provider.SearchOpts{Limit: 1}); err != nil {
			t.Fatalf("background ask %d: %v", i, err)
		}
	}
	if _, err := p.Search(bg, "x", provider.SearchOpts{Limit: 1}); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("background past its allowance = %v, want refused", err)
	}
	if !p.Throttled(true) || p.Throttled(false) {
		t.Fatal("the allowance should stop background work only")
	}
	if _, err := p.Search(context.Background(), "x", provider.SearchOpts{Limit: 1}); err != nil {
		t.Fatalf("a person's search after background spent its allowance: %v", err)
	}
}
