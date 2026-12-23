package base

import (
	"sync"

	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
)

type TokenRefresh struct {
	mu    sync.RWMutex
	group singleflight.Group[struct{}]
}

func (r *TokenRefresh) Read(token *string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return *token
}

func (r *TokenRefresh) Do(token *string, rejected string, refresh func() error) error {
	_, err, _ := r.group.Do(rejected, func() (struct{}, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if *token != rejected {
			return struct{}{}, nil
		}
		return struct{}{}, refresh()
	})
	return err
}
