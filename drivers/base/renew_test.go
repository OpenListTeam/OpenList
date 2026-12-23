package base

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestTokenRefreshSeparateStorages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var first, second TokenRefresh
		a, b := "old", "old"
		release := make(chan struct{})
		go func() {
			err := first.Do(&a, "old", func() error {
				<-release
				a = "first"
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		go func() {
			if first.Read(&a) != "first" {
				t.Error("read returned the old token during refresh")
			}
		}()
		err := second.Do(&b, "old", func() error {
			b = "second"
			return nil
		})
		close(release)
		if err != nil || second.Read(&b) != "second" {
			t.Fatal("another storage interfered with refresh")
		}
	})
}

func TestTokenRefreshConcurrent(t *testing.T) {
	for _, want := range []error{nil, errors.New("rate limited")} {
		synctest.Test(t, func(t *testing.T) {
			var renew TokenRefresh
			token := "old"
			var calls atomic.Int32
			release := make(chan struct{})
			refresh := func() error {
				calls.Add(1)
				<-release
				if want == nil {
					token = "new"
				}
				return want
			}
			for range 10 {
				go func() {
					if err := renew.Do(&token, "old", refresh); err != want {
						t.Errorf("refresh error = %v, want %v", err, want)
					}
				}()
			}
			synctest.Wait()
			close(release)
			synctest.Wait()
			if calls.Load() != 1 {
				t.Fatalf("got %d refresh calls, want 1", calls.Load())
			}
			if err := renew.Do(&token, "old", refresh); err != want {
				t.Fatal(err)
			}
			if want == nil {
				if calls.Load() != 1 || renew.Read(&token) != "new" {
					t.Fatal("late response did not reuse the refreshed token")
				}
			} else if calls.Load() != 2 {
				t.Fatal("a later request could not retry after failure")
			}
		})
	}
}
