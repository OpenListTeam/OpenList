package _123_open

import (
	"testing"
	"time"
)

func TestGetAccessTokenAfterConcurrentRefresh(t *testing.T) {
	d := &Open123{
		Addition: Addition{AccessToken: "new"},
		tm:       &tokenManager{expiredAt: time.Now().Add(time.Hour)},
	}
	for range 10 {
		t.Run("late rejection", func(t *testing.T) {
			t.Parallel()
			token, err := d.getAccessToken("old")
			if err != nil || token != "new" {
				t.Fatalf("getAccessToken = %q, %v, want new token", token, err)
			}
		})
	}
}
