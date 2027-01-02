package op

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	netpkg "github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

// StreamLink returns a link suitable for long-running streaming (copy/sync,
// archive reading, torrent hashing, ...). Unlike Link, it does not hand back a
// fixed URL forever: the returned Link wraps its RangeReader in a generic
// refresher that obtains a new driver link when the current one is about to
// expire (based on Link.Expiration) or when the upstream rejects it with
// 401/403/410.
//
// This lives at the core link/stream layer so every storage driver gets the
// behavior without having to implement link refresh itself.
func StreamLink(ctx context.Context, storage driver.Driver, path string, args model.LinkArgs) (*model.Link, model.Obj, error) {
	link, file, err := Link(ctx, storage, path, args)
	if err != nil {
		return nil, nil, err
	}
	if link == nil {
		return nil, nil, errors.New("storage returned an empty link")
	}
	if link.URL == "" && link.RangeReader == nil {
		_ = link.Close()
		return nil, nil, errors.New("storage returned an empty link with neither URL nor RangeReader")
	}
	// File-backed range readers already support direct ReadAt/Seek and do not
	// expire. Keep them untouched so NewSeekableStream can expose a model.File.
	if _, ok := link.RangeReader.(*model.FileRangeReader); ok {
		return link, file, nil
	}

	out := link.Clone()
	out.Expiration = link.Expiration
	normalizeStreamLinkURL(ctx, out)
	origRangeReader := out.RangeReader

	loader := func(ctx context.Context) (*model.Link, error) {
		refreshCtx := context.WithValue(ctx, forceLinkRefreshKey, true)
		fresh, err := storage.Link(refreshCtx, file, args)
		if err != nil {
			return nil, fmt.Errorf("failed refresh link: %w", err)
		}
		if fresh == nil {
			return nil, errors.New("storage returned an empty link while refreshing")
		}
		if fresh.URL == "" && fresh.RangeReader == nil {
			_ = fresh.Close()
			return nil, errors.New("storage returned an empty link while refreshing")
		}
		fol, err := admitLink(fresh, file)
		if err != nil {
			return nil, err
		}
		normalizeStreamLinkURL(refreshCtx, fol.link)
		// Drop any stale cached entry for this storage path so later Link
		// calls do not pick up the expired URL again.
		Cache.linkCache.DeleteKey(Key(storage, path))
		return fol.link, nil
	}

	size := file.GetSize()
	if out.ContentLength > 0 {
		size = out.ContentLength
	}
	wrapper := newRefreshingRangeReader(out, origRangeReader, size, loader)
	out.RangeReader = wrapper
	out.Add(wrapper)
	return out, file, nil
}

type forceLinkRefreshKeyType struct{}

var forceLinkRefreshKey = forceLinkRefreshKeyType{}

func normalizeStreamLinkURL(ctx context.Context, link *model.Link) {
	if link.URL != "" && !strings.HasPrefix(link.URL, "http://") && !strings.HasPrefix(link.URL, "https://") {
		link.URL = conf.GetApiUrl(ctx) + link.URL
	}
}

// refreshingRangeReader keeps one driver link alive and transparently swaps it
// for a fresh one when it expires or the upstream reports an auth/signature
// error. It is safe for concurrent RangeRead calls (e.g. multi-part downloader).
type refreshingRangeReader struct {
	mu        sync.Mutex
	loader    func(context.Context) (*model.Link, error)
	size      int64
	current   *model.Link
	baseRR    model.RangeReaderIF
	rr        model.RangeReaderIF
	gen       uint64
	refreshAt time.Time
	hasExpiry bool
	closed    bool
	active    int
	refreshed []*model.Link
}

func newRefreshingRangeReader(initial *model.Link, initialRangeReader model.RangeReaderIF, size int64, loader func(context.Context) (*model.Link, error)) *refreshingRangeReader {
	r := &refreshingRangeReader{
		loader:  loader,
		size:    size,
		current: initial,
		baseRR:  initialRangeReader,
	}
	r.refreshAt, r.hasExpiry = linkRefreshDeadline(initial)
	return r
}

func (r *refreshingRangeReader) RangeRead(ctx context.Context, req http_range.Range) (io.ReadCloser, error) {
	if !r.beginRead() {
		return nil, errors.New("stream link is closed")
	}
	handedOff := false
	defer func() {
		if !handedOff {
			r.endRead()
		}
	}()
	for attempt := 0; attempt < 2; attempt++ {
		rr, gen, err := r.acquire(ctx)
		if err != nil {
			return nil, err
		}
		rc, err := rr.RangeRead(ctx, req)
		if err == nil {
			handedOff = true
			return &refreshOnErrorReadCloser{
				ReadCloser: rc,
				onError: func(err error) {
					if ctx.Err() != nil || errors.Is(err, netpkg.ErrResponseBodyIdleTimeout) {
						return
					}
					r.invalidate(gen)
				},
				release: r.endRead,
			}, nil
		}
		if rc != nil {
			_ = rc.Close()
		}
		if isRefreshableLinkError(err) {
			r.invalidate(gen)
			if attempt == 0 {
				continue
			}
		}
		return nil, err
	}
	return nil, errors.New("failed to refresh expired download link")
}

func (r *refreshingRangeReader) beginRead() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.active++
	return true
}

func (r *refreshingRangeReader) endRead() {
	r.mu.Lock()
	if r.active > 0 {
		r.active--
	}
	var links []*model.Link
	if r.closed && r.active == 0 {
		links = r.refreshed
		r.refreshed = nil
		r.rr = nil
	}
	r.mu.Unlock()
	closeLinks(links)
}

func (r *refreshingRangeReader) acquire(ctx context.Context) (model.RangeReaderIF, uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, 0, errors.New("stream link is closed")
	}

	if r.current != nil && (!r.hasExpiry || time.Now().Before(r.refreshAt)) {
		if r.rr != nil {
			return r.rr, r.gen, nil
		}
		rr, err := r.buildRangeReader(r.current, r.baseRR)
		if err == nil {
			r.gen++
			r.rr = rr
			return rr, r.gen, nil
		}
		if !r.hasExpiry {
			return nil, 0, err
		}
		// fall through to refresh when the current link is unusable
	}

	if r.loader == nil {
		if r.rr != nil {
			return r.rr, r.gen, nil
		}
		return nil, 0, errors.New("no link refresher configured")
	}
	fresh, err := r.loader(ctx)
	if err != nil {
		if r.rr != nil {
			return r.rr, r.gen, nil
		}
		return nil, 0, err
	}
	// Keep refreshed links alive until the stream is closed; driver links may
	// own resources (e.g. callbacks or response bodies) referenced by readers.
	if fresh != r.current {
		r.refreshed = append(r.refreshed, fresh)
	}
	r.current = fresh
	r.baseRR = fresh.RangeReader
	r.refreshAt, r.hasExpiry = linkRefreshDeadline(fresh)
	rr, err := r.buildRangeReader(fresh, r.baseRR)
	if err != nil {
		r.rr = nil
		return nil, 0, err
	}
	r.gen++
	r.rr = rr
	return rr, r.gen, nil
}

func (r *refreshingRangeReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	var links []*model.Link
	if r.active == 0 {
		links = r.refreshed
		r.refreshed = nil
		r.rr = nil
	}
	r.mu.Unlock()
	return closeLinks(links)
}

func closeLinks(links []*model.Link) error {
	var errs []error
	for _, link := range links {
		if link != nil {
			if err := link.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
func (r *refreshingRangeReader) buildRangeReader(link *model.Link, baseRangeReader model.RangeReaderIF) (model.RangeReaderIF, error) {
	// The caller of this range reader (stream.GetRangeReaderFromLink) already
	// applies link.Concurrency/PartSize around us. Strip them here so we issue
	// exactly one request per RangeRead.
	base := &model.Link{
		URL:           link.URL,
		Header:        link.Header,
		RangeReader:   baseRangeReader,
		ContentLength: link.ContentLength,
	}
	return stream.GetRangeReaderFromLink(r.size, base)
}

func (r *refreshingRangeReader) invalidate(gen uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen == gen {
		r.rr = nil
		r.gen++
		r.hasExpiry = true
		r.refreshAt = time.Time{}
	}
}

type refreshOnErrorReadCloser struct {
	io.ReadCloser
	onError func(error)
	release func()
	once    sync.Once
}

func (r *refreshOnErrorReadCloser) releaseOnce() {
	if r.release != nil {
		r.once.Do(r.release)
	}
}

func (r *refreshOnErrorReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil {
		if !errors.Is(err, io.EOF) {
			r.onError(err)
		}
		r.releaseOnce()
	}
	return n, err
}

func (r *refreshOnErrorReadCloser) Close() error {
	r.releaseOnce()
	return r.ReadCloser.Close()
}

func linkRefreshDeadline(link *model.Link) (time.Time, bool) {
	if link == nil || link.Expiration == nil {
		return time.Time{}, false
	}
	ttl := *link.Expiration
	if ttl <= 0 {
		// Non-positive Expiration means "do not cache" in op.Link, not that
		// the freshly issued URL is already invalid. Fall back to passive
		// refresh on 401/403/410 or read errors.
		return time.Time{}, false
	}
	margin := time.Minute
	if ttl/5 < margin {
		margin = ttl / 5
	}
	return time.Now().Add(ttl - margin), true
}

func isRefreshableLinkError(err error) bool {
	var status netpkg.HttpStatusCodeError
	if errors.As(err, &status) {
		switch int(status) {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
			return true
		}
	}
	return false
}
