package aliyundrive_open

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/go-resty/resty/v2"
)

func TestConcurrentRefreshWithReference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &AliyundriveOpen{
			Addition: Addition{UseOnlineAPI: true, APIAddress: "https://example.invalid/renewapi", AccessToken: "old"},
			limiter:  getLimiterForUser(t.Name()),
		}
		defer d.limiter.free()
		ref := &AliyundriveOpen{ref: d}

		var calls atomic.Int32
		release := make(chan struct{})
		old := base.RestyClient
		defer func() { base.RestyClient = old }()
		base.RestyClient = resty.New().OnBeforeRequest(func(*resty.Client, *resty.Request) error {
			calls.Add(1)
			<-release
			return errors.New("renewal failed")
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		leader := make(chan error, 1)
		go func() { leader <- d.refreshToken(ctx, "old") }()
		synctest.Wait()
		if got := ref.getAccessToken(); got != "old" {
			t.Fatalf("token during refresh = %q, want old", got)
		}
		results := make(chan error, 10)
		for range 5 {
			go func() { results <- d.refreshToken(t.Context(), "old") }()
			go func() { results <- ref.refreshToken(t.Context(), "old") }()
		}
		synctest.Wait()
		cancel()
		if err := <-leader; !errors.Is(err, context.Canceled) {
			t.Fatalf("first caller got %v, want cancellation", err)
		}
		close(release)
		first := <-results
		if first == nil || errors.Is(first, context.Canceled) {
			t.Fatalf("expected an independent renewal error, got %v", first)
		}
		for range cap(results) - 1 {
			if err := <-results; err != first {
				t.Fatalf("callers did not share the same failure: %v", err)
			}
		}
		if calls.Load() != 4 {
			t.Fatalf("got %d attempts, want one initial request and three retries", calls.Load())
		}
	})
}

func TestRefreshRateLimit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
	}))
	defer server.Close()
	old := base.RestyClient
	defer func() { base.RestyClient = old }()
	base.RestyClient = resty.New().SetRetryCount(3)
	d := &AliyundriveOpen{
		Addition: Addition{UseOnlineAPI: true, APIAddress: server.URL, AccessToken: "old", RefreshToken: "refresh"},
		limiter:  getLimiterForUser(t.Name()),
	}
	defer d.limiter.free()
	if err := d.refreshToken(t.Context(), "old"); err == nil {
		t.Fatal("expected HTTP 429 to fail renewal")
	}
	if calls.Load() != 4 || d.getAccessToken() != "old" || d.RefreshToken != "refresh" {
		t.Fatalf("expected unchanged tokens and four attempts, got %d attempts", calls.Load())
	}
}

func TestLateTokenRejection(t *testing.T) {
	d := &AliyundriveOpen{Addition: Addition{AccessToken: "new"}}
	ref := &AliyundriveOpen{ref: d}
	if err := ref.refreshToken(t.Context(), "old"); err != nil {
		t.Fatal(err)
	}
	if ref.getAccessToken() != "new" {
		t.Fatal("expected the reference to reuse the new token")
	}
}
