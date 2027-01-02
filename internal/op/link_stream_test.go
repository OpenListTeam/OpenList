package op

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	netpkg "github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func TestRefreshingRangeReaderRefreshesOnForbidden(t *testing.T) {
	var staleHits atomic.Int32
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		staleHits.Add(1)
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-4" {
			t.Errorf("unexpected range header: %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 0-4/5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("hello"))
	}))
	defer fresh.Close()

	exp := time.Hour
	initial := &model.Link{URL: stale.URL + "/file", Expiration: &exp}
	fetched := 0
	loader := func(context.Context) (*model.Link, error) {
		fetched++
		return &model.Link{URL: fresh.URL + "/file", Expiration: &exp}, nil
	}
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, loader)
	rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("RangeRead failed: %v", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil || string(data) != "hello" {
		t.Fatalf("unexpected body %q err=%v", data, err)
	}
	if fetched != 1 {
		t.Fatalf("expected one refresh, got %d", fetched)
	}
	if staleHits.Load() == 0 {
		t.Fatalf("expected stale URL to be tried first")
	}
}

func TestRefreshingRangeReaderRefreshesOnExpiry(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Range", "bytes 0-4/5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("hello"))
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Range", "bytes 0-4/5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("world"))
	}))
	defer srvB.Close()

	short := 500 * time.Millisecond
	initial := &model.Link{URL: srvA.URL + "/file", Expiration: &short}
	fetched := 0
	loader := func(context.Context) (*model.Link, error) {
		fetched++
		exp := time.Hour
		return &model.Link{URL: srvB.URL + "/file", Expiration: &exp}, nil
	}
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, loader)
	rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("first RangeRead failed: %v", err)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()

	time.Sleep(650 * time.Millisecond)
	rc, err = rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("second RangeRead failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "world" || fetched != 1 {
		t.Fatalf("expected refreshed body world, got %q refreshed=%d", data, fetched)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("unexpected hits a=%d b=%d", hitsA.Load(), hitsB.Load())
	}
}

func TestRefreshingRangeReaderKeepsWorkingWithoutExpiry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-4/5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("hello"))
	}))
	defer server.Close()

	initial := &model.Link{URL: server.URL + "/file"}
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, func(context.Context) (*model.Link, error) {
		return nil, errors.New("should not refresh")
	})
	rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("RangeRead failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !strings.HasPrefix(string(data), "hello") {
		t.Fatalf("unexpected body %q", data)
	}
}

type streamLinkDriver struct {
	driver.Driver
	storage model.Storage
	urls    []string
	calls   int
}

func (d *streamLinkDriver) Config() driver.Config      { return driver.Config{} }
func (d *streamLinkDriver) GetStorage() *model.Storage { return &d.storage }
func (d *streamLinkDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{Name: "file", Size: 5}, nil
}
func (d *streamLinkDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	u := d.urls[len(d.urls)-1]
	if d.calls < len(d.urls) {
		u = d.urls[d.calls]
	}
	d.calls++
	exp := time.Hour
	return &model.Link{URL: u, Expiration: &exp}, nil
}

func TestStreamLinkRefreshesViaDriver(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-4/5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("hello"))
	}))
	defer fresh.Close()

	d := &streamLinkDriver{
		storage: model.Storage{MountPath: "/stream-link-close-test"},
		urls:    []string{stale.URL + "/file", fresh.URL + "/file"},
	}
	link, _, err := StreamLink(context.Background(), d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("StreamLink failed: %v", err)
	}
	defer link.Close()
	rc, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("RangeRead failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" {
		t.Fatalf("unexpected data %q", data)
	}
	if d.calls != 2 {
		t.Fatalf("expected driver Link to be called twice (initial + refresh), got %d", d.calls)
	}
}

type closeTrackingDriver struct {
	driver.Driver
	storage model.Storage
	urls    []string
	calls   int
	closers []*trackingCloser
}

type trackingCloser struct {
	closed atomic.Int32
}

func (c *trackingCloser) Close() error {
	c.closed.Add(1)
	return nil
}

func (d *closeTrackingDriver) Config() driver.Config      { return driver.Config{} }
func (d *closeTrackingDriver) GetStorage() *model.Storage { return &d.storage }
func (d *closeTrackingDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{Name: "file", Size: 5}, nil
}
func (d *closeTrackingDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	u := d.urls[len(d.urls)-1]
	if d.calls < len(d.urls) {
		u = d.urls[d.calls]
	}
	d.calls++
	closer := &trackingCloser{}
	d.closers = append(d.closers, closer)
	return &model.Link{URL: u, SyncClosers: utils.NewSyncClosers(closer)}, nil
}

func TestStreamLinkClosesRefreshedLinks(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer fresh.Close()

	d := &closeTrackingDriver{
		storage: model.Storage{MountPath: "/stream-link-refresh-test"},
		urls:    []string{stale.URL + "/file", fresh.URL + "/file"},
	}
	link, _, err := StreamLink(context.Background(), d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("StreamLink failed: %v", err)
	}
	rc, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("RangeRead failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" {
		t.Fatalf("unexpected data %q", data)
	}
	if err := link.Close(); err != nil {
		t.Fatalf("link.Close failed: %v", err)
	}
	if len(d.closers) != 2 {
		t.Fatalf("expected 2 driver links, got %d", len(d.closers))
	}
	for i, closer := range d.closers {
		if closer.closed.Load() != 1 {
			t.Fatalf("driver link %d closer called %d times, want 1", i, closer.closed.Load())
		}
	}
}

type rangeReaderRefreshDriver struct {
	driver.Driver
	storage model.Storage
	calls   int
}

func (d *rangeReaderRefreshDriver) Config() driver.Config      { return driver.Config{} }
func (d *rangeReaderRefreshDriver) GetStorage() *model.Storage { return &d.storage }
func (d *rangeReaderRefreshDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{Name: "file", Size: 5}, nil
}
func (d *rangeReaderRefreshDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	d.calls++
	if d.calls == 1 {
		return &model.Link{RangeReader: stream.RangeReaderFunc(func(context.Context, http_range.Range) (io.ReadCloser, error) {
			return nil, netpkg.HttpStatusCodeError(http.StatusForbidden)
		})}, nil
	}
	return &model.Link{RangeReader: stream.RangeReaderFunc(func(context.Context, http_range.Range) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("hello")), nil
	})}, nil
}

func TestStreamLinkRefreshesDriverRangeReader(t *testing.T) {
	d := &rangeReaderRefreshDriver{storage: model.Storage{MountPath: "/range-reader-test"}}
	link, _, err := StreamLink(context.Background(), d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("StreamLink failed: %v", err)
	}
	defer link.Close()
	rc, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("RangeRead failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" || d.calls != 2 {
		t.Fatalf("unexpected data=%q calls=%d", data, d.calls)
	}
}

type concurrentLinkDriver struct {
	driver.Driver
	storage model.Storage
	urls    []string
	calls   int
}

func (d *concurrentLinkDriver) Config() driver.Config      { return driver.Config{} }
func (d *concurrentLinkDriver) GetStorage() *model.Storage { return &d.storage }
func (d *concurrentLinkDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{Name: "file", Size: 5}, nil
}
func (d *concurrentLinkDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	u := d.urls[len(d.urls)-1]
	if d.calls < len(d.urls) {
		u = d.urls[d.calls]
	}
	d.calls++
	return &model.Link{URL: u, Concurrency: 2, PartSize: 2, ContentLength: 5}, nil
}

func TestStreamLinkRefreshesWithConcurrencyConfig(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer fresh.Close()

	d := &concurrentLinkDriver{
		storage: model.Storage{MountPath: "/stream-link-concurrent-test"},
		urls:    []string{stale.URL + "/file", fresh.URL + "/file"},
	}
	link, _, err := StreamLink(context.Background(), d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("StreamLink failed: %v", err)
	}
	defer link.Close()
	rr, err := stream.GetRangeReaderFromLink(5, link)
	if err != nil {
		t.Fatalf("GetRangeReaderFromLink failed: %v", err)
	}
	rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("RangeRead failed: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "hello" {
		t.Fatalf("unexpected data=%q err=%v", data, err)
	}
	if d.calls != 2 {
		t.Fatalf("expected 2 driver.Link calls, got %d", d.calls)
	}
}

func TestLinkForceRefreshBypassesCache(t *testing.T) {
	d := &streamLinkDriver{
		storage: model.Storage{MountPath: "/force-refresh-test"},
		urls:    []string{"https://example.com/old", "https://example.com/new"},
	}
	ctx := context.Background()
	first, _, err := Link(ctx, d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("first Link failed: %v", err)
	}
	if first.URL != d.urls[0] || d.calls != 1 {
		t.Fatalf("unexpected first link %q calls=%d", first.URL, d.calls)
	}
	cached, _, err := Link(ctx, d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("cached Link failed: %v", err)
	}
	if cached.URL != d.urls[0] || d.calls != 1 {
		t.Fatalf("expected cached link, got %q calls=%d", cached.URL, d.calls)
	}
	refreshCtx := context.WithValue(ctx, forceLinkRefreshKey, true)
	refreshed, _, err := Link(refreshCtx, d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("force Link failed: %v", err)
	}
	if refreshed.URL != d.urls[1] || d.calls != 2 {
		t.Fatalf("expected force refresh to bypass cache, got %q calls=%d", refreshed.URL, d.calls)
	}
	after, _, err := Link(ctx, d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("after Link failed: %v", err)
	}
	if after.URL != d.urls[1] || d.calls != 2 {
		t.Fatalf("expected updated cache, got %q calls=%d", after.URL, d.calls)
	}
}

type bodyErrorRangeDriver struct {
	driver.Driver
	storage model.Storage
	calls   int
}

func (d *bodyErrorRangeDriver) Config() driver.Config      { return driver.Config{} }
func (d *bodyErrorRangeDriver) GetStorage() *model.Storage { return &d.storage }
func (d *bodyErrorRangeDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{Name: "file", Size: 5}, nil
}
func (d *bodyErrorRangeDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	d.calls++
	if d.calls == 1 {
		return &model.Link{RangeReader: stream.RangeReaderFunc(func(context.Context, http_range.Range) (io.ReadCloser, error) {
			return io.NopCloser(errorReader{}), nil
		})}, nil
	}
	return &model.Link{RangeReader: stream.RangeReaderFunc(func(context.Context, http_range.Range) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("hello")), nil
	})}, nil
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("upstream body failed") }

func TestStreamLinkRefreshesAfterBodyReadError(t *testing.T) {
	d := &bodyErrorRangeDriver{storage: model.Storage{MountPath: "/body-error-refresh-test"}}
	link, _, err := StreamLink(context.Background(), d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("StreamLink failed: %v", err)
	}
	defer link.Close()
	rc, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("first RangeRead failed: %v", err)
	}
	buf := make([]byte, 8)
	if _, err := rc.Read(buf); err == nil {
		t.Fatalf("expected body read error")
	}
	_ = rc.Close()

	rc, err = link.RangeReader.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("second RangeRead failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" || d.calls != 2 {
		t.Fatalf("unexpected data=%q calls=%d", data, d.calls)
	}
}

func TestStreamLinkRejectsEmptyLink(t *testing.T) {
	d := &emptyLinkDriver{storage: model.Storage{MountPath: "/empty-link-test"}}
	if _, _, err := StreamLink(context.Background(), d, "/file", model.LinkArgs{}); err == nil {
		t.Fatalf("expected error for empty link")
	}
}

type emptyLinkDriver struct {
	driver.Driver
	storage model.Storage
}

func (d *emptyLinkDriver) Config() driver.Config      { return driver.Config{} }
func (d *emptyLinkDriver) GetStorage() *model.Storage { return &d.storage }
func (d *emptyLinkDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{Name: "file", Size: 5}, nil
}
func (d *emptyLinkDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return &model.Link{}, nil
}

func TestRefreshingRangeReaderNonPositiveExpirationDoesNotRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer srv.Close()

	zero := time.Duration(0)
	negative := -time.Minute
	for _, tc := range []struct {
		name string
		exp  *time.Duration
	}{
		{name: "nil", exp: nil},
		{name: "zero", exp: &zero},
		{name: "negative", exp: &negative},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := &model.Link{URL: srv.URL + "/file", Expiration: tc.exp}
			loaderCalls := 0
			rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, func(context.Context) (*model.Link, error) {
				loaderCalls++
				return initial, nil
			})
			defer rr.Close()
			for i := 0; i < 3; i++ {
				rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
				if err != nil {
					t.Fatalf("RangeRead %d failed: %v", i, err)
				}
				data, _ := io.ReadAll(rc)
				_ = rc.Close()
				if string(data) != "hello" {
					t.Fatalf("unexpected data %q", data)
				}
			}
			if loaderCalls != 0 {
				t.Fatalf("non-positive expiration should not trigger proactive refresh, got %d calls", loaderCalls)
			}
			if len(rr.refreshed) != 0 {
				t.Fatalf("unexpected refreshed links: %d", len(rr.refreshed))
			}
		})
	}
}

func TestRefreshingRangeReaderDoesNotAccumulateWhenFreshExpirationNonPositive(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer fresh.Close()

	hour := time.Hour
	zero := time.Duration(0)
	initial := &model.Link{URL: stale.URL + "/file", Expiration: &hour}
	loaderCalls := 0
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, func(context.Context) (*model.Link, error) {
		loaderCalls++
		return &model.Link{URL: fresh.URL + "/file", Expiration: &zero}, nil
	})
	defer rr.Close()
	for i := 0; i < 5; i++ {
		rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
		if err != nil {
			t.Fatalf("RangeRead %d failed: %v", i, err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(data) != "hello" {
			t.Fatalf("unexpected data %q", data)
		}
	}
	if loaderCalls != 1 {
		t.Fatalf("expected exactly one refresh, got %d", loaderCalls)
	}
	if len(rr.refreshed) != 1 {
		t.Fatalf("expected one refreshed link, got %d", len(rr.refreshed))
	}
}

func TestRefreshingRangeReaderConcurrentForbiddenRefreshesOnce(t *testing.T) {
	var staleHits atomic.Int32
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		staleHits.Add(1)
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer fresh.Close()

	d := &concurrentRefreshDriver{
		storage: model.Storage{MountPath: "/concurrent-refresh-test"},
		urls:    []string{stale.URL + "/file", fresh.URL + "/file"},
	}
	link, _, err := StreamLink(context.Background(), d, "/file", model.LinkArgs{})
	if err != nil {
		t.Fatalf("StreamLink failed: %v", err)
	}
	defer link.Close()
	const workers = 16
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rc, err := link.RangeReader.RangeRead(context.Background(), http_range.Range{Length: -1})
			if err != nil {
				errs <- err
				return
			}
			data, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				errs <- err
				return
			}
			if string(data) != "hello" {
				errs <- errors.New("unexpected body: " + string(data))
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("worker failed: %v", err)
	}
	if d.calls != 2 {
		t.Fatalf("expected initial link + one refresh, got %d driver.Link calls", d.calls)
	}
	if staleHits.Load() == 0 {
		t.Fatalf("expected stale URL to be hit")
	}
}

type concurrentRefreshDriver struct {
	driver.Driver
	storage model.Storage
	urls    []string
	calls   int
	mutex   sync.Mutex
}

func (d *concurrentRefreshDriver) Config() driver.Config      { return driver.Config{} }
func (d *concurrentRefreshDriver) GetStorage() *model.Storage { return &d.storage }
func (d *concurrentRefreshDriver) Get(context.Context, string) (model.Obj, error) {
	return &model.Object{Name: "file", Size: 5}, nil
}
func (d *concurrentRefreshDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	u := d.urls[len(d.urls)-1]
	if d.calls < len(d.urls) {
		u = d.urls[d.calls]
	}
	d.calls++
	exp := time.Hour
	return &model.Link{URL: u, Expiration: &exp}, nil
}

func TestRefreshingRangeReaderLoaderFailureFallsBackToOldReader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer srv.Close()

	short := 300 * time.Millisecond
	initial := &model.Link{URL: srv.URL + "/file", Expiration: &short}
	loaderCalls := 0
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, func(context.Context) (*model.Link, error) {
		loaderCalls++
		return nil, errors.New("refresh failed")
	})
	defer rr.Close()
	rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("initial RangeRead failed: %v", err)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()
	time.Sleep(350 * time.Millisecond)
	rc, err = rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("expected fallback to old reader, got %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" {
		t.Fatalf("unexpected data %q", data)
	}
	if loaderCalls != 1 {
		t.Fatalf("expected one loader attempt, got %d", loaderCalls)
	}
}

func TestRefreshingRangeReaderLoaderFailureAfterForbiddenReturnsError(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()

	hour := time.Hour
	initial := &model.Link{URL: stale.URL + "/file", Expiration: &hour}
	loaderCalls := 0
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, func(context.Context) (*model.Link, error) {
		loaderCalls++
		return nil, errors.New("refresh failed")
	})
	defer rr.Close()
	if _, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1}); err == nil {
		t.Fatalf("expected RangeRead to fail when refresh fails")
	}
	if loaderCalls < 1 || loaderCalls > 2 {
		t.Fatalf("expected 1-2 loader attempts, got %d", loaderCalls)
	}
}

func TestRefreshingRangeReaderCloseIdempotentAndConcurrent(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer fresh.Close()

	hour := time.Hour
	initial := &model.Link{URL: stale.URL + "/file", Expiration: &hour}
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, func(context.Context) (*model.Link, error) {
		return &model.Link{URL: fresh.URL + "/file", Expiration: &hour}, nil
	})
	rc, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	if err != nil {
		t.Fatalf("RangeRead failed: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = io.ReadAll(rc)
		_ = rc.Close()
	}()
	if err := rr.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	wg.Wait()
	if err := rr.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := rr.RangeRead(context.Background(), http_range.Range{Length: -1}); err == nil {
		t.Fatalf("expected RangeRead after Close to fail")
	}
}

func TestRefreshingRangeReaderCloseConcurrentWithLoader(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer stale.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader([]byte("hello")))
	}))
	defer fresh.Close()

	hour := time.Hour
	initial := &model.Link{URL: stale.URL + "/file", Expiration: &hour}
	loaderStarted := make(chan struct{})
	releaseLoader := make(chan struct{})
	rr := newRefreshingRangeReader(initial, initial.RangeReader, 5, func(context.Context) (*model.Link, error) {
		close(loaderStarted)
		<-releaseLoader
		return &model.Link{URL: fresh.URL + "/file", Expiration: &hour}, nil
	})

	var rc io.ReadCloser
	var readErr error
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		rc, readErr = rr.RangeRead(context.Background(), http_range.Range{Length: -1})
	}()
	<-loaderStarted
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- rr.Close()
	}()
	close(releaseLoader)
	<-readDone
	if readErr != nil {
		t.Fatalf("RangeRead failed: %v", readErr)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" {
		t.Fatalf("unexpected data %q", data)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}
