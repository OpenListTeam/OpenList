package baidu_netdisk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/go-resty/resty/v2"
)

// apiFake answers the pan.baidu.com REST calls used by uploads and file ops and
// records every call by API method (and filemanager opera).
type apiFake struct {
	mu    sync.Mutex
	calls []string
	// tripOn, if set, opens the breaker (as if another request got 31034)
	// right after the first call of that API method was answered.
	tripOn string
	d      *BaiduNetdisk
}

func (f *apiFake) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (f *apiFake) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *apiFake) RoundTrip(r *http.Request) (*http.Response, error) {
	// behave like net/http: a request whose context is done is not sent
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	_ = r.ParseForm()
	m := r.URL.Query().Get("method")
	if op := r.URL.Query().Get("opera"); op != "" {
		m += ":" + op
	}
	body := `{"errno":0}`
	if strings.Contains(r.URL.Path, "/api/quota") {
		m = "quota"
	}
	switch m {
	case "precreate":
		body = `{"errno":0,"uploadid":"u1","return_type":1,"block_list":[0]}`
	case "create":
		body = `{"errno":0,"fs_id":42,"path":"/dst/a.bin","server_filename":"a.bin","size":5,"isdir":0}`
	case "list":
		body = `{"errno":0,"list":[]}`
	}
	f.mu.Lock()
	f.calls = append(f.calls, m)
	shouldTrip := f.tripOn == m
	f.tripOn = ""
	f.mu.Unlock()
	if shouldTrip {
		trip(f.d.cooldown)
	}
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(body))),
		Request:    r,
	}, nil
}

func useAPIFake(t *testing.T, f *apiFake) {
	t.Helper()
	old := base.RestyClient
	base.RestyClient = resty.New().SetTransport(f)
	t.Cleanup(func() { base.RestyClient = old })
}

// uploadDriver returns a driver whose slice uploads go to a local server.
// onSlice runs after each slice was received.
func uploadDriver(t *testing.T, pause time.Duration, onSlice func()) *BaiduNetdisk {
	t.Helper()
	d := testDriver(pause, pause, 10*time.Second)
	d.UploadThread = "1"
	d.uploadThread = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"md5":"x"}`)
		if onSlice != nil {
			onSlice()
		}
	}))
	t.Cleanup(srv.Close)
	d.UploadAPI = srv.URL
	return d
}

// fileStream is a minimal seekable model.FileStreamer without hashes, so Put
// skips rapid upload and goes through precreate, slices and create.
type fileStream struct {
	utils.Closers
	model.Obj
	*bytes.Reader
}

func uploadStream(name string) model.FileStreamer {
	data := []byte("hello")
	return &fileStream{
		Obj:    &model.Object{Name: name, Size: int64(len(data)), Modified: time.Now(), Ctime: time.Now()},
		Reader: bytes.NewReader(data),
	}
}

func (f *fileStream) GetMimetype() string       { return "application/octet-stream" }
func (f *fileStream) NeedStore() bool           { return false }
func (f *fileStream) IsForceStreamUpload() bool { return false }
func (f *fileStream) GetExist() model.Obj       { return nil }
func (f *fileStream) SetExist(model.Obj)        {}
func (f *fileStream) GetFile() model.File       { return f.Reader }
func (f *fileStream) RangeRead(http_range.Range) (io.Reader, error) {
	return nil, errors.New("unused")
}
func (f *fileStream) CacheFullAndWriter(*model.UpdateProgress, io.Writer) (model.File, error) {
	return f.Reader, nil
}

type opResult struct {
	err error
	at  time.Time
}

// TestUploadCancelledDuringCooldownDoesNotCreate reproduces the review finding:
// slices are done, another request has opened the breaker, the final create
// waits, and the upload is cancelled while waiting. After the pause ends no
// create may reach Baidu, and Put must return promptly after the cancel.
func TestUploadCancelledDuringCooldownDoesNotCreate(t *testing.T) {
	const pause = 1500 * time.Millisecond
	var d *BaiduNetdisk
	d = uploadDriver(t, pause, func() { trip(d.cooldown) })
	f := &apiFake{d: d}
	useAPIFake(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan opResult, 1)
	go func() {
		_, err := d.Put(ctx, &model.Object{Path: "/dst", IsFolder: true}, uploadStream("a.bin"), func(float64) {})
		done <- opResult{err, time.Now()}
	}()

	// wait until slices are uploaded and the breaker is open, then cancel
	deadline := time.Now().Add(3 * time.Second)
	for f.count("precreate") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond) // let the slice upload finish and create start waiting
	d.cooldown.mu.Lock()
	open := d.cooldown.tripped
	d.cooldown.mu.Unlock()
	if !open {
		t.Fatal("breaker should be open before create")
	}
	cancelledAt := time.Now()
	cancel()

	var res opResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Put did not return")
	}
	ret := res.at.Sub(cancelledAt)
	// give the pause time to end and any late create to arrive
	time.Sleep(time.Until(cancelledAt.Add(pause + 700*time.Millisecond)))
	creates := f.count("create")
	t.Logf("Put returned %s after cancel, err=%v, create calls=%d, calls=%v", ret.Round(time.Millisecond), res.err, creates, f.all())
	if creates != 0 {
		t.Errorf("create was sent %d time(s) after the upload was cancelled", creates)
	}
	if ret > 500*time.Millisecond {
		t.Errorf("Put returned %s after cancel, want promptly", ret.Round(time.Millisecond))
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Errorf("Put err = %v, want context.Canceled", res.err)
	}
}

type cancelCase struct {
	name   string
	method string // API call that must not be sent after cancel
	rapid  bool   // give the stream an MD5 so PutRapid issues a create
	trip   bool   // open the breaker before the operation starts
	run    func(ctx context.Context, d *BaiduNetdisk) error
}

func runCancelCase(t *testing.T, c cancelCase) {
	const pause = 1500 * time.Millisecond
	d := uploadDriver(t, pause, nil)
	f := &apiFake{d: d}
	useAPIFake(t, f)
	if c.trip {
		trip(d.cooldown)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan opResult, 1)
	go func() {
		err := c.run(ctx, d)
		done <- opResult{err, time.Now()}
	}()
	time.Sleep(200 * time.Millisecond)
	cancelledAt := time.Now()
	cancel()
	var res opResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not return")
	}
	ret := res.at.Sub(cancelledAt)
	time.Sleep(time.Until(cancelledAt.Add(pause + 700*time.Millisecond)))
	n := f.count(c.method)
	t.Logf("%s: returned %s after cancel, err=%v, %s calls=%d, calls=%v", c.name, ret.Round(time.Millisecond), res.err, c.method, n, f.all())
	if n != 0 {
		t.Errorf("%s: %s was sent %d time(s) after cancel", c.name, c.method, n)
	}
	if ret > 500*time.Millisecond {
		t.Errorf("%s: returned %s after cancel, want promptly", c.name, ret.Round(time.Millisecond))
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Errorf("%s: err = %v, want context.Canceled", c.name, res.err)
	}
}

func rapidStream(name string) model.FileStreamer {
	s := uploadStream(name).(*fileStream)
	s.Obj = &model.Object{Name: name, Size: 5, Modified: time.Now(), Ctime: time.Now(),
		HashInfo: utils.NewHashInfo(utils.MD5, "5d41402abc4b2a76b9719d911017c592")}
	return s
}

func TestSiblingsCancelledDuringCooldown(t *testing.T) {
	dst := &model.Object{Path: "/dst", IsFolder: true}
	cases := []cancelCase{
		{name: "precreate", method: "precreate", trip: true, run: func(ctx context.Context, d *BaiduNetdisk) error {
			_, err := d.Put(ctx, dst, uploadStream("a.bin"), func(float64) {})
			return err
		}},
		{name: "rapid create", method: "create", trip: true, run: func(ctx context.Context, d *BaiduNetdisk) error {
			_, err := d.PutRapid(ctx, dst, rapidStream("a.bin"))
			return err
		}},
		{name: "mkdir", method: "create", trip: true, run: func(ctx context.Context, d *BaiduNetdisk) error {
			_, err := d.MakeDir(ctx, dst, "newdir")
			return err
		}},
		{name: "remove (control)", method: "filemanager:delete", trip: true, run: func(ctx context.Context, d *BaiduNetdisk) error {
			return d.Remove(ctx, &model.Object{Path: "/dst/a.bin"})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { runCancelCase(t, c) })
	}
}

// TestCancelledWaiterDoesNotHoldProbe: an upload cancelled while waiting in the
// cooldown queue must leave the probe slot free for the next request.
func TestCancelledWaiterDoesNotHoldProbe(t *testing.T) {
	const pause = 800 * time.Millisecond
	var d *BaiduNetdisk
	d = uploadDriver(t, pause, func() { trip(d.cooldown) })
	f := &apiFake{d: d}
	useAPIFake(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan opResult, 1)
	go func() {
		_, err := d.Put(ctx, &model.Object{Path: "/dst", IsFolder: true}, uploadStream("a.bin"), func(float64) {})
		done <- opResult{err, time.Now()}
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Put did not return")
	}
	start := time.Now()
	if err := d.Remove(context.Background(), &model.Object{Path: "/dst/other"}); err != nil {
		t.Fatalf("later delete failed: %v", err)
	}
	d.cooldown.mu.Lock()
	open, probing := d.cooldown.tripped, d.cooldown.probing
	d.cooldown.mu.Unlock()
	t.Logf("later delete took %s, breaker open=%v probing=%v calls=%v", time.Since(start).Round(time.Millisecond), open, probing, f.all())
	if open || probing {
		t.Fatalf("breaker not released: open=%v probing=%v", open, probing)
	}
	if f.count("create") != 0 {
		t.Fatalf("cancelled upload still created the file")
	}
}

// TestUploadNotCancelledStillCreatesAfterCooldown: without cancellation the
// final create still waits out the pause and is sent, so the fix does not
// change the normal rate-limit behaviour.
func TestUploadNotCancelledStillCreatesAfterCooldown(t *testing.T) {
	const pause = 600 * time.Millisecond
	var d *BaiduNetdisk
	d = uploadDriver(t, pause, func() { trip(d.cooldown) })
	f := &apiFake{d: d}
	useAPIFake(t, f)
	start := time.Now()
	obj, err := d.Put(context.Background(), &model.Object{Path: "/dst", IsFolder: true}, uploadStream("a.bin"), func(float64) {})
	if err != nil || obj == nil {
		t.Fatalf("Put: obj=%v err=%v", obj, err)
	}
	if f.count("create") != 1 || time.Since(start) < pause {
		t.Fatalf("create calls=%d after %s, calls=%v", f.count("create"), time.Since(start), f.all())
	}
}
