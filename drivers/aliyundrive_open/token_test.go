package aliyundrive_open

import (
	"errors"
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

		results := make(chan error, 10)
		for range 5 {
			go func() { results <- d.refreshToken(t.Context(), "old") }()
			go func() { results <- ref.refreshToken(t.Context(), "old") }()
		}
		synctest.Wait()
		close(release)
		first := <-results
		if first == nil {
			t.Fatal("expected renewal to fail")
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
