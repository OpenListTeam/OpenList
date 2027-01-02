package chunk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/OpenListTeam/OpenList/v4/drivers/local"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "openlist-chunk-test")
	if err != nil {
		panic(err)
	}
	dB, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{})
	if err != nil {
		panic("failed to connect database")
	}
	conf.Conf = conf.DefaultConfig(dir)
	db.Init(dB)
	registerTestRemotes()
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

const testPartSize = 1024

var storageSeq atomic.Int64

// newChunkStorage mounts a Local storage on a fresh directory and a Chunk
// storage on top of it, and returns the chunk driver and the local root.
func newChunkStorage(t *testing.T) (driver.Driver, string) {
	t.Helper()
	return newChunkStorageWith(t, "")
}

// newChunkStorageWith is newChunkStorage with extra chunk settings, given as
// JSON object members such as `"chunk_large_file_only":true`.
func newChunkStorageWith(t *testing.T, extra string) (driver.Driver, string) {
	t.Helper()
	return newChunkStorageOver(t, "Local", extra)
}

// newChunkStorageOver is newChunkStorageWith on a remote of the given driver.
func newChunkStorageOver(t *testing.T, remoteDriver, extra string) (driver.Driver, string) {
	t.Helper()
	if extra != "" {
		extra = "," + extra
	}
	n := storageSeq.Add(1)
	root := t.TempDir()
	localMount, chunkMount := fmt.Sprintf("/chunk-remote-%d", n), fmt.Sprintf("/chunk-%d", n)
	ctx := context.Background()
	localID, err := op.CreateStorage(ctx, model.Storage{
		Driver:    remoteDriver,
		MountPath: localMount,
		Addition:  fmt.Sprintf(`{"root_folder_path":%q,"show_hidden":true}`, root),
	})
	if err != nil {
		t.Fatalf("create local storage: %v", err)
	}
	chunkID, err := op.CreateStorage(ctx, model.Storage{
		Driver:    "Chunk",
		MountPath: chunkMount,
		Addition:  fmt.Sprintf(`{"remote_path":%q,"part_size":%d,"show_hidden":true,"num_list_workers":2%s}`, localMount, testPartSize, extra),
	})
	if err != nil {
		t.Fatalf("create chunk storage: %v", err)
	}
	t.Cleanup(func() {
		_ = op.DeleteStorageById(ctx, chunkID)
		_ = op.DeleteStorageById(ctx, localID)
	})
	d, err := op.GetStorageByMountPath(chunkMount)
	if err != nil {
		t.Fatal(err)
	}
	return d, root
}

func putFile(ctx context.Context, d driver.Driver, name string, r io.Reader, size int64) error {
	return op.Put(ctx, d, "/", &stream.FileStream{
		Obj:    &model.Object{Name: name, Size: size, Modified: time.Now()},
		Reader: r,
	}, nil)
}

// readChunked concatenates the part files of a chunked file on the remote.
func readChunked(t *testing.T, root, name string) []byte {
	t.Helper()
	dir := filepath.Join(root, "[openlist_chunk]"+name)
	var out []byte
	for i := 0; ; i++ {
		b, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(i)))
		if errors.Is(err, fs.ErrNotExist) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
}

func stagingLeftovers(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".openlist-upload-") {
			names = append(names, e.Name())
		}
	}
	return names
}

// backupLeftovers lists the previous versions an overwrite left on the remote.
func backupLeftovers(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.Contains(e.Name(), backupInfix) {
			names = append(names, e.Name())
		}
	}
	return names
}

func content(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

// testReader serves data, optionally pausing once at pauseAt until released,
// and fails once at failAt when failErr is set. Once ctxDone is closed it
// yields no more data, like a multipart window closed by an abort.
type testReader struct {
	data     []byte
	pos      int
	pauseAt  int
	paused   chan struct{}
	release  chan struct{}
	didPause bool
	ctxDone  <-chan struct{}
	failAt   int
	failErr  error
}

func (r *testReader) Read(p []byte) (int, error) {
	if r.paused != nil && !r.didPause && r.pos >= r.pauseAt {
		r.didPause = true
		close(r.paused)
		<-r.release
	}
	if r.ctxDone != nil {
		select {
		case <-r.ctxDone:
			return 0, context.Canceled
		default:
		}
	}
	if r.failErr != nil && r.pos >= r.failAt {
		return 0, r.failErr
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	end := len(r.data)
	if r.paused != nil && !r.didPause && r.pauseAt > r.pos && r.pauseAt < end {
		end = r.pauseAt
	}
	if r.failErr != nil && r.failAt > r.pos && r.failAt < end {
		end = r.failAt
	}
	n := copy(p, r.data[r.pos:end])
	r.pos += n
	return n, nil
}

// A failed overwrite leaves the previous version intact: the failure cleanup
// used to remove the whole chunk folder, old parts included.
func TestChunkFailedOverwriteKeepsPrevious(t *testing.T) {
	d, root := newChunkStorage(t)
	ctx := context.Background()
	old := content(3000, 'a')
	if err := putFile(ctx, d, "f.bin", bytes.NewReader(old), int64(len(old))); err != nil {
		t.Fatalf("seed: %v", err)
	}
	boom := errors.New("client went away")
	r := &testReader{data: content(3000, 'b'), failAt: 1500, failErr: boom}
	if err := putFile(ctx, d, "f.bin", r, 3000); !errors.Is(err, boom) {
		t.Fatalf("overwrite returned %v, want %v", err, boom)
	}
	if got := readChunked(t, root, "f.bin"); !bytes.Equal(got, old) {
		t.Fatalf("previous version destroyed by a failed overwrite (len %d)", len(got))
	}
	if left := stagingLeftovers(t, root); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
}

// #3178 on chunk: a canceled upload must not remove the chunk folder that a
// later upload of the same name completed meanwhile.
func TestChunkCanceledUploadKeepsLaterUpload(t *testing.T) {
	d, root := newChunkStorage(t)
	stale := &testReader{data: content(3000, 's'), pauseAt: 1500, paused: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	stale.ctxDone = ctx.Done()
	errc := make(chan error, 1)
	go func() { errc <- putFile(ctx, d, "f.bin", stale, 3000) }()
	<-stale.paused
	later := content(2500, 'w')
	if err := putFile(context.Background(), d, "f.bin", bytes.NewReader(later), int64(len(later))); err != nil {
		t.Fatalf("later upload: %v", err)
	}
	cancel()
	close(stale.release)
	if err := <-errc; err == nil {
		t.Fatal("the canceled upload reported success")
	}
	if got := readChunked(t, root, "f.bin"); !bytes.Equal(got, later) {
		t.Fatalf("the later, completed upload was lost or damaged (len %d, want %d)", len(got), len(later))
	}
	if left := stagingLeftovers(t, root); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
}

// Overwriting with a smaller file must not leave the old file's extra parts
// behind: the size is the sum of all parts, so they corrupt the new file.
func TestChunkOverwriteWithFewerPartsLeavesNoStaleParts(t *testing.T) {
	d, root := newChunkStorage(t)
	ctx := context.Background()
	if err := putFile(ctx, d, "f.bin", bytes.NewReader(content(5000, 'a')), 5000); err != nil {
		t.Fatalf("seed: %v", err)
	}
	smaller := content(1500, 'b')
	if err := putFile(ctx, d, "f.bin", bytes.NewReader(smaller), int64(len(smaller))); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if got := readChunked(t, root, "f.bin"); !bytes.Equal(got, smaller) {
		t.Fatalf("overwritten file reads %d bytes, want %d", len(got), len(smaller))
	}
	obj, err := op.Get(ctx, d, "/f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if obj.GetSize() != int64(len(smaller)) {
		t.Fatalf("size = %d, want %d", obj.GetSize(), len(smaller))
	}
	if left := backupLeftovers(t, root); len(left) != 0 {
		t.Fatalf("previous version left behind: %v", left)
	}
}

func listNames(t *testing.T, d driver.Driver) []string {
	t.Helper()
	objs, err := op.List(context.Background(), d, "/", model.ListArgs{Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range objs {
		names = append(names, o.GetName())
	}
	sort.Strings(names)
	return names
}

// Staging folders never show up in listings, and the ones an upload left
// behind long ago are reclaimed. One that started long ago but is still being
// written stays, and so does a new one on a remote whose folder times never
// change. What this storage did not stage stays listed: another storage's
// staging folder, and a file, which this storage never stages.
func TestChunkListHidesStaging(t *testing.T) {
	d, root := newChunkStorage(t)
	st := d.GetStorage()
	past := time.Now().Add(-driver.StaleStagingAge - time.Hour)
	fresh := filepath.Join(root, driver.StagingName(st))
	stale := filepath.Join(root, driver.StagingNameAt(st, past))
	busy := filepath.Join(root, driver.StagingNameAt(st, past))
	other := filepath.Join(root, driver.StagingNameAt(&model.Storage{ID: st.ID + 1}, past))
	file := filepath.Join(root, driver.StagingNameAt(st, past))
	for _, dir := range []string{fresh, stale, busy, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fresh, stale, other, file} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "visible.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Base(other), filepath.Base(file), "visible.txt"}
	sort.Strings(want)
	if names := listNames(t, d); !slices.Equal(names, want) {
		t.Fatalf("listing = %v, want %v", names, want)
	}
	for _, p := range []string{fresh, busy, other, file} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s was reclaimed: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a stale staging folder was not reclaimed: %v", err)
	}
}

// A user's own entries stay listed and untouched whatever their names look
// like: staging folders are recognized by a tag only this server computes for
// this storage, never by name and age alone.
func TestChunkListKeepsUserEntriesNamedLikeStaging(t *testing.T) {
	d, root := newChunkStorage(t)
	folder := filepath.Join(root, ".openlist-upload-0123456789abcdef")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "notes.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, ".openlist-upload-ABCDEFGHabcdefgh")
	if err := os.WriteFile(file, []byte("mine too"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-25 * time.Hour)
	for _, p := range []string{folder, file} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{filepath.Base(file), filepath.Base(folder)}
	sort.Strings(want)
	if names := listNames(t, d); !slices.Equal(names, want) {
		t.Fatalf("listing = %v, want %v", names, want)
	}
	for _, p := range []string{filepath.Join(folder, "notes.txt"), file} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("a listing removed %s: %v", p, err)
		}
	}
}

// When the new version cannot be moved into place and the previous one cannot
// be put back either, the previous version is kept where the user can see it,
// the error says where, and no listing reclaims it however old it is.
func TestChunkKeepsUnrestorableBackup(t *testing.T) {
	d, root := newChunkStorage(t)
	ctx := context.Background()
	old := content(3*testPartSize, 'a')
	if err := putFile(ctx, d, "doc.bin", bytes.NewReader(old), int64(len(old))); err != nil {
		t.Fatalf("seed: %v", err)
	}
	orig := renameOnRemote
	t.Cleanup(func() { renameOnRemote = orig })
	boom := errors.New("remote went away")
	renameOnRemote = func(ctx context.Context, storage driver.Driver, srcPath, dstName string) error {
		// moving the new version in, and putting the previous one back
		if dstName == "[openlist_chunk]doc.bin" {
			return boom
		}
		return orig(ctx, storage, srcPath, dstName)
	}
	err := putFile(ctx, d, "doc.bin", bytes.NewReader(content(2*testPartSize, 'b')), 2*testPartSize)
	if !errors.Is(err, boom) {
		t.Fatalf("overwrite returned %v, want %v", err, boom)
	}
	renameOnRemote = orig

	entries, err2 := os.ReadDir(root)
	if err2 != nil {
		t.Fatal(err2)
	}
	var backup string
	var all []string
	for _, e := range entries {
		all = append(all, e.Name())
		if name, ok := strings.CutPrefix(e.Name(), "[openlist_chunk]doc.bin"); ok && name != "" {
			backup = e.Name()
		}
	}
	if backup == "" {
		t.Fatalf("the previous version is gone; remote holds %v", all)
	}
	shown := strings.TrimPrefix(backup, "[openlist_chunk]")
	if !strings.Contains(err.Error(), shown) {
		t.Fatalf("error %q does not say the previous version was kept as %s", err, shown)
	}
	past := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(filepath.Join(root, backup), past, past); err != nil {
		t.Fatal(err)
	}
	if names := listNames(t, d); !slices.Contains(names, shown) {
		t.Fatalf("listing = %v, want it to show the kept previous version %s", names, shown)
	}
	if got := readChunked(t, root, shown); !bytes.Equal(got, old) {
		t.Fatalf("kept previous version is damaged or gone (len %d)", len(got))
	}
	if left := stagingLeftovers(t, root); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
}

// An overwrite only ever touches the file: whatever else the user keeps in its
// chunk folder stays, and so does the previous version until a part of it is
// replaced. What an upload written in place leaves half done is removed.
func TestChunkOverwriteTouchesOnlyTheFile(t *testing.T) {
	old := content(1500, 'o')
	for _, tc := range []struct {
		name, remote string
		size         int
		failAt       int
		want         byte // the version the chunk folder holds afterwards, 0 for none
	}{
		{name: "moved into place", remote: "Local", size: 2500, want: 'n'},
		{name: "small file stored whole", remote: "Local", size: 100, want: 'o'},
		{name: "in place", remote: noFolderRenameDriver, size: 2500, want: 'n'},
		{name: "in place, failed halfway", remote: noFolderRenameDriver, size: 2500, failAt: 1500},
		{name: "in place, first part cut short", remote: noFolderRenameDriver, size: 2500, failAt: 500},
		{name: "in place, no part went in", remote: noRenameDriver, size: 2500, failAt: 500, want: 'o'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, root := newChunkStorageOver(t, tc.remote, `"chunk_large_file_only":true,"store_hash":true`)
			putHashed(t, d, "foo", old)
			mine := []string{"notes.txt", "hash_notes.txt", "7/notes.txt"}
			for _, name := range mine {
				p := filepath.Join(root, "[openlist_chunk]foo", name)
				if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, nil, 0o644)); err != nil {
					t.Fatal(err)
				}
			}
			r := &testReader{data: content(tc.size, 'n'), failAt: tc.failAt}
			if tc.failAt > 0 {
				r.failErr = errors.New("client went away")
			}
			hash := utils.NewHashInfo(utils.MD5, utils.HashData(utils.MD5, r.data))
			if err := op.Put(context.Background(), d, "/", &stream.FileStream{
				Obj:    &model.Object{Name: "foo", Size: int64(tc.size), Modified: time.Now(), HashInfo: hash},
				Reader: r,
			}, nil); !errors.Is(err, r.failErr) {
				t.Fatalf("upload = %v, want %v", err, r.failErr)
			}
			want := map[byte][]byte{'n': content(tc.size, 'n'), 'o': old}[tc.want]
			if got := readChunked(t, root, "foo"); !bytes.Equal(got, want) {
				t.Errorf("the chunk folder holds %d bytes, want %d of version %q", len(got), len(want), tc.want)
			}
			for _, name := range mine {
				if kept, _ := filepath.Glob(filepath.Join(root, "*", name)); len(kept) != 1 {
					t.Errorf("the user's %s is gone", name)
				}
			}
			if left := stagingLeftovers(t, root); len(left) != 0 {
				t.Errorf("staging left behind: %v", left)
			}
		})
	}
}

// Once an overwrite succeeded the new version is served, although somebody
// still reads the previous one: neither the cached listing of its parts nor, on
// a remote without one, their cached links outlive it.
func TestChunkServesTheNewVersionAfterAnOverwrite(t *testing.T) {
	for _, name := range []string{cachedDriver, "Local"} {
		t.Run(name, func(t *testing.T) {
			d, _ := newChunkStorageOver(t, name, "")
			remote, err := op.GetStorageByMountPath(d.(*Chunk).RemotePath)
			if err != nil {
				t.Fatal(err)
			}
			remote.GetStorage().CacheExpiration = 30
			ctx := context.Background()
			for _, version := range [][]byte{content(1500, 'a'), content(3500, 'b')} {
				if err := putFile(ctx, d, "f.bin", bytes.NewReader(version), int64(len(version))); err != nil {
					t.Fatal(err)
				}
				link, obj, err := op.Link(ctx, d, "/f.bin", model.LinkArgs{})
				if err != nil {
					t.Fatal(err)
				}
				defer link.Close()
				body, err := link.RangeReader.RangeRead(ctx, http_range.Range{Length: obj.GetSize()})
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				if got, err := io.ReadAll(body); err != nil || !bytes.Equal(got, version) {
					t.Fatalf("read %d bytes (%v), want the %d of the version just uploaded", len(got), err, len(version))
				}
			}
		})
	}
}

// Entries of a chunk folder that are not part indexes, a negative number among
// them, are no parts: listing or getting the file must not crash on them.
func TestChunkIgnoresEntriesThatAreNoPartIndex(t *testing.T) {
	d, root := newChunkStorage(t)
	dir := filepath.Join(root, "[openlist_chunk]x.bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"0": "ab", "-1": "zz", "notes": "n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if names := listNames(t, d); len(names) != 1 || names[0] != "x.bin" {
		t.Fatalf("listing = %v, want [x.bin]", names)
	}
	obj, err := op.Get(context.Background(), d, "/x.bin")
	if err != nil || obj.GetSize() != 2 {
		t.Fatalf("Get = %v, %v; want the 2-byte file", obj, err)
	}
}

// A part number is the remote's word. One beyond the number of entries leaves
// a gap, so the folder holds no file, and nothing is allocated up to it: the
// largest number crashed the server, and a large one took gigabytes.
func TestChunkAllocatesNothingForHugePartNumbers(t *testing.T) {
	for _, idx := range []string{"9223372036854775807", "1000000000"} {
		d, root := newChunkStorage(t)
		dir := filepath.Join(root, "[openlist_chunk]huge")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string][]byte{"0": content(testPartSize, 'a'), idx: []byte("x")} {
			if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		names := listNames(t, d)
		_, getErr := op.Get(context.Background(), d, "/huge")
		runtime.ReadMemStats(&after)
		if grown := after.TotalAlloc - before.TotalAlloc; grown > 64<<20 {
			t.Errorf("part %s: reading the folder allocated %d bytes", idx, grown)
		}
		if len(names) != 1 || names[0] != "[openlist_chunk]huge" {
			t.Errorf("part %s: listing = %v, want the folder under its own name", idx, names)
		}
		if !errs.IsObjectNotFound(getErr) {
			t.Errorf("part %s: Get = %v, want not found", idx, getErr)
		}
	}
}

// On a remote that takes names differing only in case for one, as the default
// macOS and Windows file systems do, an overwrite under another case replaces
// the file instead of failing to move the new version in.
func TestChunkOverwriteUnderAnotherCase(t *testing.T) {
	d, root := newChunkStorage(t)
	probe := filepath.Join(root, "CaseProbe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(root, "caseprobe"))
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Skip("needs a file system that ignores case")
	}
	ctx := context.Background()
	if err := putFile(ctx, d, "report.bin", bytes.NewReader(content(2*testPartSize, 'a')), 2*testPartSize); err != nil {
		t.Fatalf("seed: %v", err)
	}
	body := content(3*testPartSize, 'b')
	if err := putFile(ctx, d, "REPORT.BIN", bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatalf("overwrite under another case: %v", err)
	}
	if got := readChunked(t, root, "REPORT.BIN"); !bytes.Equal(got, body) {
		t.Fatalf("the file holds %d bytes, want the %d just written", len(got), len(body))
	}
	if left := append(backupLeftovers(t, root), stagingLeftovers(t, root)...); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}
