package net

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type ctxReader struct {
	ctx context.Context
}

func (r *ctxReader) Read(p []byte) (int, error) {
	<-r.ctx.Done()
	return 0, context.Cause(r.ctx)
}

func (r *ctxReader) Close() error { return nil }

type immediateReader struct{}

func (r *immediateReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestIdleTimeoutReadCloserCancelsStalledRead(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	rc := newIdleTimeoutReadCloser(ctx, cancel, &ctxReader{ctx: ctx}, 20*time.Millisecond)
	_, err := rc.Read(make([]byte, 8))
	if !errors.Is(err, ErrResponseBodyIdleTimeout) {
		t.Fatalf("expected idle timeout error, got %v", err)
	}
}

func TestIdleTimeoutReadCloserNormalRead(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	rc := newIdleTimeoutReadCloser(ctx, cancel, io.NopCloser(&immediateReader{}), time.Second)
	buf := make([]byte, 4)
	n, err := rc.Read(buf)
	if err != nil || n != 4 {
		t.Fatalf("expected 4 bytes without error, got n=%d err=%v", n, err)
	}
	if context.Cause(ctx) != nil {
		t.Fatalf("context should not be canceled, got %v", context.Cause(ctx))
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
}

func TestIdleTimeoutReadCloserCancelsRealHTTPBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "16")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	reqCtx, cancel := newCancelCauseContext(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext failed: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{}}
	resp, err := client.Do(req)
	if err != nil {
		cancel(err)
		t.Fatalf("Do failed: %v", err)
	}
	rc := newIdleTimeoutReadCloser(reqCtx, cancel, resp.Body, 50*time.Millisecond)
	defer rc.Close()
	_, err = rc.Read(make([]byte, 8))
	if !errors.Is(err, ErrResponseBodyIdleTimeout) {
		t.Fatalf("expected idle timeout error, got %v", err)
	}
}
