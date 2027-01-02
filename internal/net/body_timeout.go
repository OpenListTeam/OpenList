package net

import (
	"context"
	"errors"
	"io"
	"time"
)

// ResponseBodyIdleTimeout bounds how long a single Read from an upstream HTTP
// response body may wait without receiving any bytes. A stalled connection is
// canceled instead of blocking a sync/copy task forever, allowing the caller
// (range downloader or resumable reader) to retry the request.
const ResponseBodyIdleTimeout = time.Minute

var ErrResponseBodyIdleTimeout = errors.New("upstream response body idle timeout")

// newCancelCauseContext is kept separate so request-body ownership can be
// transferred to the response body wrapper (which calls cancel on Close).
func newCancelCauseContext(ctx context.Context) (context.Context, context.CancelCauseFunc) {
	return context.WithCancelCause(ctx)
}

type idleTimeoutReadCloser struct {
	ctx     context.Context
	cancel  context.CancelCauseFunc
	rc      io.ReadCloser
	timeout time.Duration
}

func newIdleTimeoutReadCloser(ctx context.Context, cancel context.CancelCauseFunc, rc io.ReadCloser, timeout time.Duration) io.ReadCloser {
	return &idleTimeoutReadCloser{ctx: ctx, cancel: cancel, rc: rc, timeout: timeout}
}

func (r *idleTimeoutReadCloser) Read(p []byte) (int, error) {
	if cause := context.Cause(r.ctx); cause != nil {
		return 0, cause
	}
	timer := time.AfterFunc(r.timeout, func() {
		r.cancel(ErrResponseBodyIdleTimeout)
	})
	n, err := r.rc.Read(p)
	timer.Stop()
	if err != nil && context.Cause(r.ctx) == ErrResponseBodyIdleTimeout {
		return n, ErrResponseBodyIdleTimeout
	}
	return n, err
}

func (r *idleTimeoutReadCloser) Close() error {
	r.cancel(nil)
	return r.rc.Close()
}
