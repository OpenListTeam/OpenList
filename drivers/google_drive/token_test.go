package google_drive

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/go-resty/resty/v2"
)

type tokenTransport func(*http.Request) (*http.Response, error)

func (f tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestRefreshTokenPerStorage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		old := base.RestyClient
		defer func() { base.RestyClient = old }()
		base.RestyClient = resty.New().SetTransport(tokenTransport(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			if r.FormValue("client_id") == "first" {
				<-release
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"new"}`)),
				Request:    r,
			}, nil
		}))
		first := &GoogleDrive{Addition: Addition{ClientID: "first", ClientSecret: "secret"}, AccessToken: "old", refreshGroup: new(singleflight.Group[struct{}])}
		second := &GoogleDrive{Addition: Addition{ClientID: "second", ClientSecret: "secret"}, AccessToken: "old", refreshGroup: new(singleflight.Group[struct{}])}
		results := make(chan error, 10)
		for range cap(results) {
			go func() { results <- first.refreshToken(first.tokenSnapshot()) }()
		}
		synctest.Wait()
		err := second.refreshToken(second.tokenSnapshot())
		close(release)
		if token, _ := second.tokenSnapshot(); err != nil || token != "new" {
			t.Fatalf("second storage did not refresh independently: %v", err)
		}
		for range cap(results) {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		token, group := first.tokenSnapshot()
		if err := first.refreshToken("old", group); err != nil {
			t.Fatal(err)
		}
		if token != "new" || calls.Load() != 2 {
			t.Fatalf("expected one successful refresh per storage, got %d calls", calls.Load())
		}
		if err := first.Drop(t.Context()); err != nil {
			t.Fatal(err)
		}
		first.ClientID = "second"
		if err := first.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := first.refreshToken(token, group); !errors.Is(err, context.Canceled) {
			t.Fatalf("old refresh returned %v, want cancellation", err)
		}
		if calls.Load() != 3 {
			t.Fatalf("expected only the new initialization to refresh, got %d calls", calls.Load())
		}
	})
}
