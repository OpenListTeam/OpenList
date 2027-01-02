package op

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

	short := 100 * time.Millisecond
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

	time.Sleep(120 * time.Millisecond)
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
