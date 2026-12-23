package aliyundrive_open

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/go-resty/resty/v2"
)

func TestLateRejectionAfterReinit(t *testing.T) {
	for _, mode := range []string{"direct", "same reference", "different reference"} {
		t.Run(mode, func(t *testing.T) {
			testLateRejectionAfterReinit(t, mode)
		})
	}
}

func testLateRejectionAfterReinit(t *testing.T, mode string) {
	started := make(chan struct{})
	release := make(chan struct{})
	var renewals, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case getDriveInfoURI:
			_, _ = io.WriteString(w, `{"user_id":"reinit","default_drive_id":"drive"}`)
		case "/delayed":
			if requests.Add(1) != 1 {
				w.WriteHeader(http.StatusOK)
				return
			}
			close(started)
			<-release
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"AccessTokenExpired"}`)
		case "/renewapi":
			renewals.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer server.Close()
	oldClient, oldURL := base.RestyClient, API_URL
	defer func() { base.RestyClient, API_URL = oldClient, oldURL }()
	base.RestyClient, API_URL = resty.New(), server.URL
	d := &AliyundriveOpen{Addition: Addition{
		UseOnlineAPI: true, APIAddress: server.URL + "/renewapi", AccessToken: "same",
	}}
	var owner *AliyundriveOpen
	if mode != "direct" {
		owner = &AliyundriveOpen{Addition: d.Addition}
		if err := owner.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer owner.Drop(t.Context())
		if err := d.InitReference(owner); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.request(t.Context(), limiterOther, "/delayed", http.MethodPost, nil)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("request finished early: %v", err)
	}
	if err := d.Drop(t.Context()); err != nil {
		close(release)
		t.Fatal(err)
	}
	if mode == "different reference" {
		owner = &AliyundriveOpen{Addition: d.Addition}
		owner.AccessToken = "other"
		if err := owner.Init(t.Context()); err != nil {
			close(release)
			t.Fatal(err)
		}
		defer owner.Drop(t.Context())
	}
	if owner != nil {
		if err := d.InitReference(owner); err != nil {
			close(release)
			t.Fatal(err)
		}
	}
	err := d.Init(t.Context())
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Drop(t.Context())
	if err := <-done; !errors.Is(err, context.Canceled) || renewals.Load() != 0 || requests.Load() != 1 {
		t.Fatalf("old request returned %v with %d renewals and %d requests", err, renewals.Load(), requests.Load())
	}
}

func TestConcurrentRefreshWithReference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &AliyundriveOpen{
			Addition:     Addition{UseOnlineAPI: true, APIAddress: "https://example.invalid/renewapi", AccessToken: "old"},
			limiter:      getLimiterForUser(t.Name()),
			refreshGroup: new(singleflight.Group[struct{}]),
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
		go func() { leader <- d.refreshToken(ctx, "old", d.refreshGroup) }()
		synctest.Wait()
		owner, token, binding := ref.tokenSnapshot()
		if owner != d || token != "old" || binding.owner != d.refreshGroup {
			t.Fatal("reference did not share the active token and refresh group")
		}
		results := make(chan error, 10)
		for range 5 {
			go func() { results <- d.refreshToken(t.Context(), "old", d.refreshGroup) }()
			go func() { results <- owner.refreshToken(t.Context(), token, binding.owner) }()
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

func TestReferenceReadersDuringDrop(t *testing.T) {
	owner := &AliyundriveOpen{limiter: getLimiterForUser(t.Name()), callback: &callbackRegistration{}}
	defer owner.limiter.free()
	ref := &AliyundriveOpen{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			_ = ref.wait(ctx, limiterOther)
			_ = ref.callbackRegistration()
		}
	}()
	for range 100 {
		if err := ref.InitReference(owner); err != nil {
			t.Fatal(err)
		}
		if err := ref.Drop(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	<-done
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
		Addition:     Addition{UseOnlineAPI: true, APIAddress: server.URL, AccessToken: "old", RefreshToken: "refresh"},
		limiter:      getLimiterForUser(t.Name()),
		refreshGroup: new(singleflight.Group[struct{}]),
	}
	defer d.limiter.free()
	if err := d.refreshToken(t.Context(), "old", d.refreshGroup); err == nil {
		t.Fatal("expected HTTP 429 to fail renewal")
	}
	if calls.Load() != 4 || d.getAccessToken() != "old" || d.RefreshToken != "refresh" {
		t.Fatalf("expected unchanged tokens and four attempts, got %d attempts", calls.Load())
	}
}

func TestLateTokenRejection(t *testing.T) {
	d := &AliyundriveOpen{Addition: Addition{AccessToken: "new"}, refreshGroup: new(singleflight.Group[struct{}])}
	ref := &AliyundriveOpen{ref: d}
	owner, _, binding := ref.tokenSnapshot()
	if err := owner.refreshToken(t.Context(), "old", binding.owner); err != nil {
		t.Fatal(err)
	}
	if ref.getAccessToken() != "new" {
		t.Fatal("expected the reference to reuse the new token")
	}
}
