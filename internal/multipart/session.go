package multipart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/google/uuid"
)

type State string

const (
	StateReceiving       State = "receiving"
	StateCompleted       State = "completed"
	StateFailedRetriable State = "failed_retriable"
	StateFailedPermanent State = "failed_permanent"
	StateAborted         State = "aborted"
)

// WindowSlots bounds the per-session disk footprint to WindowSlots*ChunkSize.
var WindowSlots = 8

// AttemptIdleTimeout releases a pipeline attempt whose driver has been starved
// of data that long: the client stopped sending, so the attempt stops holding
// the destination, while the session stays failed_retriable and resumable for
// the rest of its TTL. Tests shrink it.
var AttemptIdleTimeout = 10 * time.Minute

const (
	// defaultSessionTTL is the sliding inactivity timeout; it also serves as the
	// grace period during which finished sessions remain queryable.
	defaultSessionTTL = 30 * time.Minute
	gcInterval        = time.Minute
)

// supersedeJoinTimeout bounds the wait for a superseded attempt to return.
// Teardown is prompt (the context is canceled and the window closed); the
// bound only keeps a driver stuck on network I/O from blocking init. Tests
// shrink it.
var supersedeJoinTimeout = 10 * time.Second

var (
	ErrSessionNotFound = errors.New("multipart upload session not found")
	ErrNotOwner        = errors.New("multipart upload session belongs to another user")
	// errAborted wraps context.Canceled so a driver blocked on the stream sees
	// the abort as a canceled request and runs its cancellation cleanup.
	errAborted = fmt.Errorf("multipart upload aborted: %w", context.Canceled)
	// ErrPreviousUploadRunning refuses an init while an earlier attempt still
	// runs and may write the same destination; retry shortly.
	ErrPreviousUploadRunning = errors.New("a previous upload to this path is still stopping, retry shortly")
	// ErrDestinationBusy refuses an init while another user's upload writes the
	// same destination. It lets go when it ends, or once its client sent nothing
	// for AttemptIdleTimeout.
	ErrDestinationBusy = errors.New("another user is uploading to this path, retry later")
	errSuperseded      = errors.New("superseded by a new upload of the same path")
	// errAttemptIdle marks an attempt released by AttemptIdleTimeout.
	errAttemptIdle = errors.New("no data from the client, upload attempt released")
)

// putFile is the pipeline tail: resolve the storage and run the regular upload
// path. It mirrors the checks of fs.putDirectly (internal/fs/put.go) but calls
// op.Put directly so the driver's progress callback can be observed.
// It is a variable so session tests can stub the storage layer out.
var putFile = func(ctx context.Context, dstDirPath string, fs *stream.FileStream, up driver.UpdateProgress) error {
	storage, dstDirActualPath, err := op.GetStorageAndActualPath(dstDirPath)
	if err != nil {
		return err
	}
	if storage.Config().NoUpload {
		return errs.UploadNotSupported
	}
	return op.Put(ctx, storage, dstDirActualPath, fs, up)
}

// Session is one multipart upload: metadata survives pipeline attempts, the
// window (chunk data) does not.
type Session struct {
	ID        string
	Path      string // full destination path (dir + name), already user-joined
	DstDir    string
	Name      string
	Size      int64
	ChunkSize int64
	Total     int
	Mimetype  string
	Modified  time.Time
	Hashes    map[*utils.HashType]string
	Identity  string // opaque client fingerprint, see qualifiesResume
	Creator   *model.User

	mu       sync.Mutex
	state    State
	err      error
	attempt  int
	win      *Window
	done     chan struct{}
	end      *attemptEnd // how the attempt behind done ended, once it did
	cancel   context.CancelFunc
	prevCRCs []uint32
	prevSet  []bool
	// released is set when the attempt is let go for idleness; the attempt
	// turns it into failed_retriable once it has actually returned
	released error

	storagePct atomic.Uint64 // math.Float64bits of the driver progress (0-100)
	lastActive atomic.Int64  // unix nano
}

// attemptEnd records how one pipeline attempt ended. finishAttempt fills it
// in before the attempt's done channel closes; a chunk sent to that attempt
// reports it even when a later attempt has started meanwhile.
type attemptEnd struct {
	state State
	err   error
}

func (s *Session) touch() { s.lastActive.Store(time.Now().UnixNano()) }

// awaitAttempt blocks until the running pipeline attempt has fully returned
// and reports whether it did before ctx ended. Callers must not hold
// Manager.mu. It is only a handover barrier: the attempt is already being torn
// down by terminate.
func (s *Session) awaitAttempt(ctx context.Context) bool {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// setStoragePct records the driver's progress, which keeps the session alive
// while storage works on bytes the client already sent.
func (s *Session) setStoragePct(p float64) {
	s.storagePct.Store(math.Float64bits(p))
	s.touch()
}

// touchingReader keeps a session alive while the bytes of a chunk arrive, so a
// slow client is not mistaken for a gone one halfway through a chunk.
type touchingReader struct {
	r io.Reader
	s *Session
}

func (t touchingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.s.touch()
	}
	return n, err
}

// Snapshot is the wire representation of a session used by all endpoints.
type SessionSnapshot struct {
	ID              string   `json:"upload_id"`
	State           State    `json:"state"`
	Attempt         int      `json:"attempt"`
	Path            string   `json:"path"`
	Size            int64    `json:"size"`
	ChunkSize       int64    `json:"chunk_size"`
	TotalChunks     int      `json:"total_chunks"`
	Received        [][2]int `json:"received"`
	ReceivedBytes   int64    `json:"received_bytes"`
	Frontier        int      `json:"frontier"`
	StorageProgress float64  `json:"storage_progress"`
	Error           string   `json:"error,omitempty"`
}

func (s *Session) snapshotLocked() SessionSnapshot {
	snap := SessionSnapshot{
		ID:              s.ID,
		State:           s.state,
		Attempt:         s.attempt,
		Path:            s.Path,
		Size:            s.Size,
		ChunkSize:       s.ChunkSize,
		TotalChunks:     s.Total,
		Received:        [][2]int{},
		StorageProgress: math.Float64frombits(s.storagePct.Load()),
	}
	if s.err != nil {
		snap.Error = s.err.Error()
	}
	switch {
	case s.state == StateCompleted:
		snap.Received = [][2]int{{0, s.Total - 1}}
		snap.ReceivedBytes = s.Size
		snap.Frontier = s.Total
		snap.StorageProgress = 100
	case s.win != nil:
		ws := s.win.Snapshot()
		snap.Received = ws.Received
		snap.ReceivedBytes = ws.ReceivedBytes
		snap.Frontier = ws.Frontier
	}
	return snap
}

func (s *Session) Snapshot() SessionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// InitReq carries everything the handler parsed from the init request.
type InitReq struct {
	User      *model.User
	Path      string // full destination path, already user-joined
	Size      int64
	ChunkSize int64 // final chunk size in bytes, already clamped by the handler
	Mimetype  string
	Modified  time.Time
	Hashes    map[*utils.HashType]string
	Identity  string
}

// Manager owns all live sessions. Sessions are in-memory only (aligned with
// upload tasks not being persisted); a restart drops them and the ring files
// are swept on the next start.
type Manager struct {
	mu    sync.Mutex
	byID  map[string]*Session
	byKey map[string]string
	// dropped sessions whose attempt has not returned yet, by destination
	// path: such an attempt may still write the destination, so no new upload
	// of that path starts until it returns
	retiring map[string]map[*Session]struct{}
	// destination paths an Init is working on, see lockPath
	inits  map[string]chan struct{}
	gcOnce sync.Once
	ttl    time.Duration // 0 means defaultSessionTTL; tests shrink it per instance
}

func (m *Manager) sessionTTL() time.Duration {
	if m.ttl > 0 {
		return m.ttl
	}
	return defaultSessionTTL
}

var DefaultManager = &Manager{
	byID:  make(map[string]*Session),
	byKey: make(map[string]string),
}

func (m *Manager) dir() string {
	return filepath.Join(conf.Conf.TempDir, "multipart")
}

func sessionKey(userID uint, path string, size int64) string {
	return fmt.Sprintf("%d|%s|%d", userID, path, size)
}

// qualifiesResume reports whether the client proved it is re-uploading the
// file a live session already holds data for. Path+size alone is NOT enough —
// buffered chunks of a different same-sized file would be silently mixed into
// the result. Note this guards against accidents, not against an adversary:
// sessions are per-user (see sessionKey and Manager.get), so the worst a
// client can do is splice its own upload, which it could equally do by
// uploading the spliced file directly.
func qualifiesResume(s *Session, req InitReq) bool {
	// whole-file hashes both sides sent prove the content on their own, also
	// where the identity differs, as for the same file with a new timestamp
	if hashesQualifyResume(s.Hashes, req.Hashes) {
		return true
	}
	// otherwise the identity fingerprint decides. Unlike the file hashes it is
	// sent regardless of whether rapid upload was requested. It is opaque and
	// may cover only part of the content (the web client hashes the first and
	// last MiB), so a hash both sides sent must still agree
	return s.Identity != "" && s.Identity == req.Identity && !hashesConflict(s.Hashes, req.Hashes)
}

// resumes reports whether an init for req picks up s, in state st, instead of
// superseding it. A failed session holds no data any more, but keeps its
// identity and hashes for the next attempt: a later init proving that identity
// resumes whatever that attempt received, and storage may finish from the
// hashes alone (rapid upload). So the init must describe the file with the same
// ones, or it starts a new session instead; the same whole-file hashes are
// enough on their own.
func resumes(s *Session, st State, req InitReq) bool {
	return (st == StateFailedRetriable && sameHashes(s.Hashes, req.Hashes) && (len(s.Hashes) > 0 || s.Identity == req.Identity)) ||
		(st == StateReceiving && qualifiesResume(s, req))
}

// ResumeSameFile resumes the session for req's user, path and size if its
// upload attempt is still running, req proves it is the same file by identity
// or hashes, and the destination, written in place, holds exactly the
// destSize bytes the attempt has written so far, and reports whether it did.
// Anything else there is another file. Resuming continues that
// upload, whose destination was checked when it started, and an upload that is
// never interrupted is not checked again before it finishes either: a client
// that refuses to overwrite may skip "file exists" for this resume, and only
// for it. That matters for in-place drivers, which write the destination from
// the first chunk on, so the check would refuse the resume over the upload's
// own partial output. Deciding and resuming in one step keeps a session that
// completes or goes away in between from turning the skipped check into a
// fresh upload. A session whose attempt is over does not qualify: resuming it
// starts a new attempt that writes the destination afresh, and whatever is
// there by then may be another file.
func (m *Manager) ResumeSameFile(req InitReq, destSize int64) (SessionSnapshot, bool) {
	m.mu.Lock()
	s, ok := m.byID[m.byKey[sessionKey(req.User.ID, req.Path, req.Size)]]
	if !ok {
		m.mu.Unlock()
		return SessionSnapshot{}, false
	}
	s.mu.Lock()
	live := s.state == StateReceiving && s.win != nil && !s.win.Closed() && s.win.Snapshot().ReadPos == destSize
	s.mu.Unlock()
	if !live || !qualifiesResume(s, req) {
		m.mu.Unlock()
		return SessionSnapshot{}, false
	}
	s.addHashes(req.Hashes)
	m.mu.Unlock()
	s.touch()
	return s.Snapshot(), true
}

// addHashes makes a session that resumes remember the hashes the init sent, so
// that the next init is checked against them as well. The map is replaced, not
// changed: the running driver may be reading it. The caller must hold
// Manager.mu.
func (s *Session) addHashes(hashes map[*utils.HashType]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make(map[*utils.HashType]string, len(s.Hashes)+len(hashes))
	maps.Copy(all, s.Hashes)
	maps.Copy(all, hashes)
	s.Hashes = all
}

// hashesConflict reports whether a hash type sent on both inits differs.
func hashesConflict(old, new map[*utils.HashType]string) bool {
	for t, ov := range old {
		if nv, ok := new[t]; ok && nv != ov {
			return true
		}
	}
	return false
}

// hashesQualifyResume reports whether two hash sets prove the client is
// re-uploading the same file: they must share at least one hash type and
// agree on every shared one.
func hashesQualifyResume(old, new map[*utils.HashType]string) bool {
	shared := false
	for t, ov := range old {
		if nv, ok := new[t]; ok {
			if ov != nv {
				return false
			}
			shared = true
		}
	}
	return shared
}

// sameHashes reports whether both inits sent exactly the same hashes.
func sameHashes(a, b map[*utils.HashType]string) bool {
	if len(a) != len(b) {
		return false
	}
	for t, av := range a {
		if bv, ok := b[t]; !ok || bv != av {
			return false
		}
	}
	return true
}

// StartGC sweeps ring files orphaned by a previous run and starts the expiry
// loop. It is called at server startup so orphans are reclaimed even if no
// multipart upload ever happens again; Init also calls it, so embedders that
// skip the server wiring still get GC lazily.
func (m *Manager) StartGC() {
	m.ensureGC()
}

func (m *Manager) ensureGC() {
	m.gcOnce.Do(func() {
		// sweep ring files orphaned by a previous run; bootstrap's CleanTempDir
		// only runs when no transfer tasks are pending, so do not rely on it
		_ = os.RemoveAll(m.dir())
		go func() {
			ticker := time.NewTicker(gcInterval)
			for range ticker.C {
				m.gc()
			}
		}()
	})
}

func (m *Manager) gc() {
	now := time.Now()
	deadline := now.Add(-m.sessionTTL()).UnixNano()
	m.mu.Lock()
	var expired, live []*Session
	for _, s := range m.byID {
		if s.lastActive.Load() < deadline {
			expired = append(expired, s)
		} else {
			live = append(live, s)
		}
	}
	m.mu.Unlock()
	for _, s := range expired {
		m.terminate(s, errors.New("multipart upload session expired"))
	}
	for _, s := range live {
		s.mu.Lock()
		if s.state == StateReceiving && s.released == nil && s.win != nil && s.win.StarvedFor(now) > AttemptIdleTimeout {
			s.releaseIdleAttemptLocked()
		}
		s.mu.Unlock()
	}
}

// terminate aborts a session (unless it already finished) and drops it from
// the maps. An attempt that has not returned yet keeps the destination taken
// until it does: up to then it may still write it.
func (m *Manager) terminate(s *Session, cause error) {
	s.mu.Lock()
	if s.state == StateReceiving || s.state == StateFailedRetriable {
		// a dropped session must not start another attempt either
		s.state = StateAborted
		s.err = cause
	}
	s.killAttemptLocked()
	done := s.done
	s.mu.Unlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeLocked(s)
	if done == nil || isClosed(done) {
		return
	}
	if m.retiring == nil {
		m.retiring = make(map[string]map[*Session]struct{})
	}
	if m.retiring[s.Path] == nil {
		m.retiring[s.Path] = make(map[*Session]struct{})
	}
	m.retiring[s.Path][s] = struct{}{}
	go func() {
		<-done
		m.mu.Lock()
		delete(m.retiring[s.Path], s)
		if len(m.retiring[s.Path]) == 0 {
			delete(m.retiring, s.Path)
		}
		m.mu.Unlock()
	}()
}

// yield makes an unfinished session give way to a new upload of its destination
// by user, and reports whether it was unfinished. It is aborted right here, so
// that no refill starts another attempt next to the new upload. Another user's
// running upload does not give way.
func (s *Session) yield(user *model.User) (unfinished bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.state {
	case StateReceiving:
		if s.Creator.ID != user.ID {
			return true, ErrDestinationBusy
		}
	case StateFailedRetriable:
	default:
		return false, nil
	}
	s.state, s.err = StateAborted, errSuperseded
	return true, nil
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// killAttemptLocked stops the running pipeline attempt: the context cancel
// interrupts drivers blocked on network I/O, and closing the window wakes a
// driver blocked in Read (context cancellation cannot interrupt cond.Wait).
// The caller must hold s.mu and must have set the final state first.
func (s *Session) killAttemptLocked() {
	if s.cancel != nil {
		s.cancel()
	}
	if s.win != nil {
		_ = s.win.CloseWithError(errAborted)
	}
}

// releaseIdleAttemptLocked stops an attempt whose client went silent. The
// session only becomes failed_retriable (and refillable) once the attempt
// has returned, so a refill never overlaps the released attempt. The window
// error wraps context.Canceled, so the driver cleans up as it does for a
// canceled request. The caller must hold s.mu.
func (s *Session) releaseIdleAttemptLocked() {
	s.released = fmt.Errorf("%w after %s: %w", errAttemptIdle, AttemptIdleTimeout, context.Canceled)
	if s.cancel != nil {
		s.cancel()
	}
	if s.win != nil {
		_ = s.win.CloseWithError(s.released)
	}
}

func (m *Manager) remove(s *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeLocked(s)
}

func (m *Manager) removeLocked(s *Session) {
	delete(m.byID, s.ID)
	key := sessionKey(s.Creator.ID, s.Path, s.Size)
	if m.byKey[key] == s.ID {
		delete(m.byKey, key)
	}
}

func (m *Manager) get(user *model.User, id string) (*Session, error) {
	m.mu.Lock()
	s, ok := m.byID[id]
	m.mu.Unlock()
	if !ok {
		return nil, ErrSessionNotFound
	}
	if s.Creator.ID != user.ID {
		return nil, ErrNotOwner
	}
	return s, nil
}

// Init creates a session and starts its pipeline, or returns the live session
// for the same (user, path, size) so an interrupted client resumes implicitly.
// It refuses with ErrDestinationBusy while another user uploads to the path.
func (m *Manager) Init(req InitReq) (SessionSnapshot, bool, error) {
	m.ensureGC()
	if req.Size <= 0 {
		return SessionSnapshot{}, false, fmt.Errorf("multipart upload requires a positive X-File-Size, got %d", req.Size)
	}
	if req.ChunkSize <= 0 {
		return SessionSnapshot{}, false, fmt.Errorf("invalid chunk size %d", req.ChunkSize)
	}
	// refused before any upload of the path makes way for it
	if _, err := chunkCount(req.Size, req.ChunkSize); err != nil {
		return SessionSnapshot{}, false, err
	}
	key := sessionKey(req.User.ID, req.Path, req.Size)

	// waiting for another init of the same destination and for old attempts to
	// let go of it share one bound
	ctx, cancel := context.WithTimeout(context.Background(), supersedeJoinTimeout)
	defer cancel()
	unlock, err := m.lockPath(ctx, req.Path)
	if err != nil {
		return SessionSnapshot{}, false, err
	}
	defer unlock()

	m.mu.Lock()
	if id, ok := m.byKey[key]; ok {
		if s, ok := m.byID[id]; ok {
			s.mu.Lock()
			st, released := s.state, s.released != nil
			s.mu.Unlock()
			// both a failed and a receiving session only resume for the file
			// they were started with (see resumes), and one that is being
			// released for idleness holds no data any more
			if !(st == StateReceiving && released) && resumes(s, st, req) {
				s.addHashes(req.Hashes)
				m.mu.Unlock()
				s.touch()
				return s.Snapshot(), true, nil
			}
		}
	}
	// a new upload: whatever could still write this destination gives way to it,
	// whatever its size, except another user's running upload
	var others, old []*Session
	for _, s := range m.byID {
		if s.Path != req.Path {
			continue
		}
		unfinished, err := s.yield(req.User)
		if err != nil {
			m.mu.Unlock()
			return SessionSnapshot{}, false, err
		}
		// a finished session stays for its client to collect the outcome,
		// unless the new one takes its key
		if unfinished || m.byKey[key] == s.ID {
			others = append(others, s)
		}
		// finished or not, its attempt may not have returned yet
		old = append(old, s)
	}
	m.mu.Unlock()
	for _, s := range others {
		m.terminate(s, errSuperseded)
	}
	m.mu.Lock()
	for s := range m.retiring[req.Path] {
		old = append(old, s)
	}
	m.mu.Unlock()
	// wait for old attempts to let go of the destination before a new one
	// starts writing it: two drivers writing the same path interleave their
	// output, and an old one may clean up after the new one
	for _, s := range old {
		if !s.awaitAttempt(ctx) {
			return SessionSnapshot{}, false, ErrPreviousUploadRunning
		}
	}

	dstDir, name := stdpath.Split(req.Path)
	s := &Session{
		ID:        uuid.NewString(),
		Path:      req.Path,
		DstDir:    dstDir,
		Name:      name,
		Size:      req.Size,
		ChunkSize: req.ChunkSize,
		Mimetype:  req.Mimetype,
		Modified:  req.Modified,
		Hashes:    req.Hashes,
		Identity:  req.Identity,
		Creator:   req.User,
		state:     StateReceiving,
	}
	s.touch()

	s.mu.Lock()
	if err := m.startAttemptLocked(s); err != nil {
		s.mu.Unlock()
		return SessionSnapshot{}, false, err
	}
	s.Total = s.win.TotalChunks()
	snap := s.snapshotLocked()
	s.mu.Unlock()

	m.mu.Lock()
	m.byID[s.ID] = s
	m.byKey[key] = s.ID
	m.mu.Unlock()
	return snap, false, nil
}

// lockPath makes the calling Init the only one working on a destination path
// until unlock is called, so deciding to start an upload and starting it
// cannot interleave with another init of the same destination. It gives up
// with ErrPreviousUploadRunning once ctx ends.
func (m *Manager) lockPath(ctx context.Context, key string) (unlock func(), err error) {
	for {
		m.mu.Lock()
		busy, ok := m.inits[key]
		if !ok {
			if m.inits == nil {
				m.inits = make(map[string]chan struct{})
			}
			mine := make(chan struct{})
			m.inits[key] = mine
			m.mu.Unlock()
			return func() {
				m.mu.Lock()
				delete(m.inits, key)
				m.mu.Unlock()
				close(mine)
			}, nil
		}
		m.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ErrPreviousUploadRunning
		}
	}
}

// startAttemptLocked builds a fresh window and spawns the pipeline goroutine.
// The caller must hold s.mu.
func (m *Manager) startAttemptLocked(s *Session) error {
	win, err := NewWindow(m.dir(), fmt.Sprintf("%s.%d", s.ID, s.attempt), s.ChunkSize, s.Size, WindowSlots)
	if err != nil {
		return err
	}
	// a refill must resend what the failed attempt received, unchanged
	win.ExpectCRCs(s.prevCRCs, s.prevSet)
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), conf.UserKey, s.Creator))
	done := make(chan struct{})
	s.win = win
	s.cancel = cancel
	s.done = done
	s.end = &attemptEnd{}
	s.state = StateReceiving
	s.err = nil
	s.released = nil
	s.setStoragePct(0)

	fileStream := &stream.FileStream{
		Obj: &model.Object{
			Name:     s.Name,
			Size:     s.Size,
			Modified: s.Modified,
			HashInfo: utils.NewHashInfoByMap(s.Hashes),
		},
		Reader:   win,
		Mimetype: s.Mimetype,
	}
	fileStream.Add(win)

	dstDir := s.DstDir
	put := putFile // capture: the seam must not be read after spawn
	go func() {
		var err error
		defer func() {
			// the driver runs on this goroutine, outside gin's Recovery and the
			// task workers' recover: a panicking driver must fail the upload,
			// not take the whole server down
			if r := recover(); r != nil {
				utils.Log.Errorf("multipart upload pipeline panicked: %v\n%s", r, debug.Stack())
				err = fmt.Errorf("upload pipeline panicked: %v", r)
			}
			s.finishAttempt(win, err)
			close(done)
		}()
		err = put(ctx, dstDir, fileStream, s.setStoragePct)
	}()
	return nil
}

// finishAttempt records the pipeline outcome and harvests the CRC table for
// re-fill verification. The window's data is gone at this point (op.Put closed
// it); only metadata survives.
func (s *Session) finishAttempt(win *Window, err error) {
	crcs, set := win.CRCs()
	_ = win.Close() // op.Put already closed it; make sure the ring file is gone anyway

	s.mu.Lock()
	defer s.mu.Unlock()
	s.touch()
	if s.win == win {
		s.win = nil
	}
	s.prevCRCs, s.prevSet = mergeCRCs(s.prevCRCs, s.prevSet, crcs, set)
	switch {
	case s.state == StateFailedPermanent:
		// a chunk failed validation: whatever the driver made of the stream,
		// it is not the client's file
		if s.err == nil {
			s.err = err
		}
	case err == nil:
		s.state = StateCompleted
		s.err = nil
		s.setStoragePct(100)
	case s.state != StateReceiving:
		// Abort/expiry already labeled this attempt; keep that state.
		if s.err == nil {
			s.err = err
		}
	case s.released != nil:
		// released for idleness: retriable whatever the driver made of the
		// closed stream, and with a reason the client can act on
		s.state = StateFailedRetriable
		s.err = s.released
		s.attempt++
	case isPermanentPutError(err):
		s.state = StateFailedPermanent
		s.err = err
	default:
		s.state = StateFailedRetriable
		s.err = err
		s.attempt++
	}
	// no other attempt starts before this one is recorded as ended
	if s.end != nil {
		s.end.state, s.end.err = s.state, s.err
	}
}

// mergeCRCs adds the checksums an attempt recorded to those of earlier
// attempts: every chunk any of them received keeps guarding a refill, also
// when a later attempt failed before getting that far.
func mergeCRCs(crcs []uint32, set []bool, add []uint32, addSet []bool) ([]uint32, []bool) {
	if len(set) < len(addSet) {
		grownSet := make([]bool, len(addSet))
		copy(grownSet, set)
		grown := make([]uint32, len(addSet))
		copy(grown, crcs)
		crcs, set = grown, grownSet
	}
	for i, ok := range addSet {
		if ok {
			crcs[i], set[i] = add[i], true
		}
	}
	return crcs, set
}

func isPermanentPutError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	for _, target := range []error{
		errs.UploadNotSupported,
		errs.PermissionDenied,
		errs.StorageNotFound,
		errs.ObjectAlreadyExists,
		errs.RelativePath,
		errs.IgnoredSystemFile,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// Chunk feeds one chunk into the session. Re-sending chunk 0 to a
// failed_retriable session re-fills it: a fresh window and pipeline attempt.
func (m *Manager) Chunk(user *model.User, id string, idx int, body io.Reader) (SessionSnapshot, error) {
	s, err := m.get(user, id)
	if err != nil {
		return SessionSnapshot{}, err
	}
	if idx < 0 {
		// refused before anything is looked up by it under the session lock
		return s.Snapshot(), fmt.Errorf("chunk index %d out of range", idx)
	}
	s.touch()

	s.mu.Lock()
	switch s.state {
	case StateReceiving:
	case StateFailedRetriable:
		if idx != 0 {
			snap, cause := s.snapshotLocked(), s.err
			s.mu.Unlock()
			return snap, fmt.Errorf("upload attempt failed, resend from chunk 0 to retry: %w", cause)
		}
		if err := m.startAttemptLocked(s); err != nil {
			snap := s.snapshotLocked()
			s.mu.Unlock()
			return snap, err
		}
	case StateCompleted:
		snap := s.snapshotLocked()
		s.mu.Unlock()
		return snap, nil // idempotent: stragglers after rapid-upload/finish succeed
	default:
		snap, st, cause := s.snapshotLocked(), s.state, s.err
		s.mu.Unlock()
		return snap, fmt.Errorf("session is %s: %w", st, cause)
	}
	win, done, end := s.win, s.done, s.end
	s.mu.Unlock()

	_, err = win.WriteChunk(idx, touchingReader{body, s})
	if errors.Is(err, ErrChunkChanged) {
		err := fmt.Errorf("chunk %d content changed between attempts, aborting", idx)
		s.mu.Lock()
		s.state = StateFailedPermanent
		s.err = err
		s.killAttemptLocked()
		s.mu.Unlock()
		return s.Snapshot(), err
	}
	if err != nil {
		// A closed window means the pipeline ended while this chunk was in
		// flight — rapid upload makes this the NORMAL case: the driver
		// succeeds off the hash alone with chunks still arriving. The window
		// closes (op.Put's defer) moments before the verdict is recorded, so
		// wait for the verdict instead of racing it, then absorb the chunk
		// idempotently if the upload in fact succeeded.
		if errors.Is(err, ErrClosed) || errors.Is(err, context.Canceled) {
			select {
			case <-done:
			case <-time.After(10 * time.Second): // pipeline teardown is µs-scale; never expected
			}
		}
		s.mu.Lock()
		// the verdict of the attempt this chunk was sent to: a later attempt
		// may have started and ended meanwhile. If that stored the file, the
		// chunk is merely late
		st, cause := s.state, s.err
		if st != StateCompleted && end != nil && end.state != "" {
			st, cause = end.state, end.err
		}
		snap := s.snapshotLocked()
		s.mu.Unlock()
		if st == StateCompleted {
			return snap, nil
		}
		if st != StateReceiving && cause != nil {
			// the window only closed because the attempt ended; say why
			return snap, fmt.Errorf("upload failed (%s): %w", st, cause)
		}
		return snap, err
	}
	return s.Snapshot(), nil
}

// Complete waits for the pipeline outcome. It refuses to block while chunks
// are still missing, so a buggy client cannot park a connection for the TTL.
func (m *Manager) Complete(ctx context.Context, user *model.User, id string) (SessionSnapshot, error) {
	s, err := m.get(user, id)
	if err != nil {
		return SessionSnapshot{}, err
	}
	s.touch()
	for {
		s.mu.Lock()
		st := s.state
		done := s.done
		// a closed window holds no chunks any more: its attempt is ending,
		// so wait for the verdict instead of counting. Count first: a window
		// still open after the count was open during it
		if st == StateReceiving && s.win != nil {
			if ws := s.win.Snapshot(); ws.ReceivedBytes < s.Size && !s.win.Closed() {
				snap := s.snapshotLocked()
				s.mu.Unlock()
				return snap, fmt.Errorf("cannot complete: %d of %d bytes received", ws.ReceivedBytes, s.Size)
			}
		}
		s.mu.Unlock()
		if st != StateReceiving {
			break
		}
		if err := m.awaitVerdict(ctx, s, done); err != nil {
			return s.Snapshot(), err
		}
	}
	s.touch()
	s.mu.Lock()
	st, serr := s.state, s.err
	snap := s.snapshotLocked()
	s.mu.Unlock()
	if st == StateCompleted {
		m.remove(s) // served its purpose; frees the key for future uploads
		return snap, nil
	}
	return snap, fmt.Errorf("upload failed (%s): %w", st, serr)
}

// awaitVerdict waits for the attempt to end. The client waiting meanwhile
// keeps the session alive, however long storage takes.
func (m *Manager) awaitVerdict(ctx context.Context, s *Session, done <-chan struct{}) error {
	tick := time.NewTicker(max(m.sessionTTL()/3, time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			s.touch()
		}
	}
}

// Status looks a session up by id.
func (m *Manager) Status(user *model.User, id string) (SessionSnapshot, error) {
	s, err := m.get(user, id)
	if err != nil {
		return SessionSnapshot{}, err
	}
	s.touch()
	return s.Snapshot(), nil
}

// Find looks a live session up by destination path and size, for resume discovery.
func (m *Manager) Find(user *model.User, path string, size int64) (SessionSnapshot, error) {
	m.mu.Lock()
	id, ok := m.byKey[sessionKey(user.ID, path, size)]
	m.mu.Unlock()
	if !ok {
		return SessionSnapshot{}, ErrSessionNotFound
	}
	return m.Status(user, id)
}

// Abort cancels the pipeline and forgets the session immediately.
func (m *Manager) Abort(user *model.User, id string) error {
	s, err := m.get(user, id)
	if err != nil {
		return err
	}
	m.terminate(s, errors.New("multipart upload aborted by client"))
	return nil
}
