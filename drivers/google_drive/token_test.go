package google_drive

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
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
		first := &GoogleDrive{Addition: Addition{ClientID: "first", ClientSecret: "secret"}, AccessToken: "old"}
		second := &GoogleDrive{Addition: Addition{ClientID: "second", ClientSecret: "secret"}, AccessToken: "old"}
		results := make(chan error, 10)
		for range cap(results) {
			go func() { results <- first.refreshToken(first.getAccessToken()) }()
		}
		synctest.Wait()
		err := second.refreshToken("old")
		close(release)
		if err != nil || second.getAccessToken() != "new" {
			t.Fatalf("second storage did not refresh independently: %v", err)
		}
		for range cap(results) {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		if err := first.refreshToken("old"); err != nil {
			t.Fatal(err)
		}
		if first.getAccessToken() != "new" || calls.Load() != 2 {
			t.Fatalf("expected one successful refresh per storage, got %d calls", calls.Load())
		}
	})
}
