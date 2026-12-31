package op

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// rwDriver adds Mkdir/Copy/Move/Rename to lagDriver. Names containing "."
// are files, others are directories.
type rwDriver struct{ *lagDriver }

func (d rwDriver) MakeDir(_ context.Context, parentDir model.Obj, dirName string) error {
	p := parentDir.GetPath()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[p] = append(d.files[p], dirName)
	child := strings.TrimSuffix(p, "/") + "/" + dirName
	if _, ok := d.files[child]; !ok {
		d.files[child] = nil
	}
	return nil
}

func (d rwDriver) Copy(_ context.Context, srcObj, dstDir model.Obj) error {
	_, name := splitTestPath(srcObj.GetPath())
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[dstDir.GetPath()] = append(d.files[dstDir.GetPath()], name)
	return nil
}

func (d rwDriver) Move(_ context.Context, srcObj, dstDir model.Obj) error {
	srcDir, name := splitTestPath(srcObj.GetPath())
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[srcDir] = slices.DeleteFunc(d.files[srcDir], func(n string) bool { return n == name })
	d.files[dstDir.GetPath()] = append(d.files[dstDir.GetPath()], name)
	return nil
}

func (d rwDriver) Rename(_ context.Context, srcObj model.Obj, newName string) error {
	srcDir, name := splitTestPath(srcObj.GetPath())
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, n := range d.files[srcDir] {
		if n == name {
			d.files[srcDir][i] = newName
		}
	}
	return nil
}

// rwGetterDriver resolves objects directly (driver.Getter), so a Get miss
// does not list the parent directory.
type rwGetterDriver struct{ rwDriver }

func (d rwGetterDriver) Get(_ context.Context, p string) (model.Obj, error) {
	p = "/" + strings.Trim(p, "/")
	if p == "/" {
		return &model.Object{Name: "root", Path: "/", IsFolder: true}, nil
	}
	dir, name := splitTestPath(p)
	d.mu.Lock()
	defer d.mu.Unlock()
	if !slices.Contains(d.files[dir], name) || d.hidden[name] {
		return nil, errs.ObjectNotFound
	}
	return &model.Object{Name: name, Path: p, IsFolder: !strings.Contains(name, "."), Size: 1, Modified: time.Now()}, nil
}

var _ driver.Getter = rwGetterDriver{}

var (
	_ driver.Mkdir  = rwDriver{}
	_ driver.Copy   = rwDriver{}
	_ driver.Move   = rwDriver{}
	_ driver.Rename = rwDriver{}
)

// newRWDriver: /dir contains A (dir) and B (dir).
func newRWDriver(t *testing.T) rwDriver {
	t.Helper()
	d := newLagDriver(t)
	d.files["/dir"] = []string{"A", "B"}
	d.files["/dir/A"] = nil
	d.files["/dir/B"] = nil
	d.files["/"] = []string{"dir", "src"}
	d.files["/src"] = []string{"A", "C"}
	d.files["/src/A"] = nil
	return rwDriver{d}
}

func sortedCopy(s []string) []string {
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}

func cachedNames(d driver.Driver, dir string) ([]string, bool) {
	cache, ok := Cache.dirCache.Get(Key(d, dir))
	if !ok {
		return nil, false
	}
	var names []string
	for _, o := range cache.GetSortedObjects(d) {
		names = append(names, o.GetName())
	}
	return names, true
}

func mustRemove(t *testing.T, d driver.Driver, p string) {
	t.Helper()
	if err := Remove(context.Background(), d, p); err != nil {
		t.Fatalf("remove %s: %v", p, err)
	}
}

// Reviewer scenario: list [A, B], delete A without refresh, recreate A,
// force-refresh parent. Remote returns [A, B]; A must stay visible.
func TestRecreateDirAfterDeleteVisibleOnRefresh(t *testing.T) {
	d := newRWDriver(t)
	if names := listNames(t, d, false); !slices.Equal(sortedCopy(names), []string{"A", "B"}) {
		t.Fatalf("setup listing: %v", names)
	}
	mustRemove(t, d, "/dir/A")
	if err := MakeDir(context.Background(), d, "/dir/A"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	names := listNames(t, d, true)
	t.Logf("refresh listing: %v", names)
	if !slices.Contains(names, "A") {
		t.Fatalf("recreated A hidden after refresh, got %v", names)
	}
	if cached, ok := cachedNames(d, "/dir"); !ok || !slices.Contains(cached, "A") {
		t.Fatalf("cached listing after refresh misses A: %v (cached=%v)", cached, ok)
	}
	if names := listNames(t, d, false); !slices.Contains(names, "A") {
		t.Fatalf("cached listing misses A: %v", names)
	}
}

// Same, but the parent dir cache is gone when A is recreated. Without a
// Getter, MakeDir's existence check lists the parent, and that listing (which
// no longer returns A) clears the delete marker by itself.
func TestRecreateDirAfterDeleteWithoutDirCache(t *testing.T) {
	d := newRWDriver(t)
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A")
	Cache.DeleteDirectory(d, "/dir")
	if err := MakeDir(context.Background(), d, "/dir/A"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A") {
		t.Fatalf("recreated A hidden after refresh, got %v", names)
	}
}

// No dir cache at recreate time, on a storage with a Getter: nothing lists
// the parent between the delete and the final refresh.
func TestRecreateDirAfterDeleteWithoutDirCacheGetter(t *testing.T) {
	d := rwGetterDriver{newRWDriver(t)}
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A")
	Cache.DeleteDirectory(d, "/dir")
	if err := MakeDir(context.Background(), d, "/dir/A"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A") {
		t.Fatalf("recreated A hidden after refresh, got %v", names)
	}
}

// Reviewer's control: refresh to a listing without A after the delete, then recreate.
func TestRecreateDirAfterDeleteAndRefresh(t *testing.T) {
	d := newRWDriver(t)
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A")
	if names := listNames(t, d, true); slices.Contains(names, "A") {
		t.Fatalf("A still listed after delete: %v", names)
	}
	if err := MakeDir(context.Background(), d, "/dir/A"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A") {
		t.Fatalf("recreated A hidden, got %v", names)
	}
}

// Delete a file, then copy a same-named file from another dir into it.
func TestCopyOverDeletedNameVisibleOnRefresh(t *testing.T) {
	d := newRWDriver(t)
	d.files["/dir"] = []string{"A.txt", "B"}
	d.files["/src"] = []string{"A.txt"}
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A.txt")
	if err := Copy(context.Background(), d, "/src/A.txt", "/dir"); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A.txt") {
		t.Fatalf("copied A.txt hidden after refresh, got %v", names)
	}
}

func TestCopyOverDeletedNameWithoutDirCache(t *testing.T) {
	d := newRWDriver(t)
	d.files["/dir"] = []string{"A.txt", "B"}
	d.files["/src"] = []string{"A.txt"}
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A.txt")
	Cache.DeleteDirectory(d, "/dir")
	if err := Copy(context.Background(), d, "/src/A.txt", "/dir"); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A.txt") {
		t.Fatalf("copied A.txt hidden after refresh, got %v", names)
	}
}

// Delete A, then move /src/A into /dir.
func TestMoveOverDeletedNameVisibleOnRefresh(t *testing.T) {
	d := newRWDriver(t)
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A")
	if err := Move(context.Background(), d, "/src/A", "/dir"); err != nil {
		t.Fatalf("move: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A") {
		t.Fatalf("moved A hidden after refresh, got %v", names)
	}
}

// Delete A, then rename B to A.
func TestRenameOverDeletedNameVisibleOnRefresh(t *testing.T) {
	d := newRWDriver(t)
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A")
	if err := Rename(context.Background(), d, "/dir/B", "A"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A") {
		t.Fatalf("renamed A hidden after refresh, got %v", names)
	}
}

// Delete A.txt, then upload A.txt again.
func TestPutOverDeletedNameVisibleOnRefresh(t *testing.T) {
	d := newRWDriver(t)
	d.files["/dir"] = []string{"A.txt", "B"}
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A.txt")
	putFile(t, d, "A.txt")
	if names := listNames(t, d, true); !slices.Contains(names, "A.txt") {
		t.Fatalf("re-uploaded A.txt hidden after refresh, got %v", names)
	}
}

// MakeDir/Copy should also keep the new object visible when a later List lags.
func TestMakeDirVisibleWhenListLags(t *testing.T) {
	d := newRWDriver(t)
	listNames(t, d, false)
	if err := MakeDir(context.Background(), d, "/dir/N"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	d.setHidden("N", true)
	if names := listNames(t, d, true); !slices.Contains(names, "N") {
		t.Fatalf("new dir N hidden by lagging list, got %v", names)
	}
}

func TestCopyVisibleWhenListLags(t *testing.T) {
	d := newRWDriver(t)
	d.files["/src"] = []string{"C.txt"}
	listNames(t, d, false)
	if err := Copy(context.Background(), d, "/src/C.txt", "/dir"); err != nil {
		t.Fatalf("copy: %v", err)
	}
	d.setHidden("C.txt", true)
	if names := listNames(t, d, true); !slices.Contains(names, "C.txt") {
		t.Fatalf("copied C.txt hidden by lagging list, got %v", names)
	}
}

// Reverse: create then delete; the deleted object must not reappear from a stale listing.
func TestRemoveAfterMakeDirStaysHidden(t *testing.T) {
	d := newRWDriver(t)
	listNames(t, d, false)
	if err := MakeDir(context.Background(), d, "/dir/N"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mustRemove(t, d, "/dir/N")
	d.mu.Lock()
	d.files["/dir"] = append(d.files["/dir"], "N") // stale backend still lists N
	d.mu.Unlock()
	if names := listNames(t, d, true); slices.Contains(names, "N") {
		t.Fatalf("removed N reappeared: %v", names)
	}
}

var _ = time.Now

// rwArchiveDriver extracts "A" into the destination dir and reports it.
type rwArchiveDriver struct{ rwDriver }

func (d rwArchiveDriver) ArchiveDecompress(_ context.Context, _ model.Obj, dstDir model.Obj, _ model.ArchiveDecompressArgs) ([]model.Obj, error) {
	p := dstDir.GetPath()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !slices.Contains(d.files[p], "A") {
		d.files[p] = append(d.files[p], "A")
	}
	return []model.Obj{&model.Object{Name: "A", Path: strings.TrimSuffix(p, "/") + "/A", IsFolder: true, Modified: time.Now()}}, nil
}

var _ driver.ArchiveDecompressResult = rwArchiveDriver{}

// Delete A, then extract an archive that recreates A.
func TestArchiveDecompressOverDeletedNameVisibleOnRefresh(t *testing.T) {
	d := rwArchiveDriver{newRWDriver(t)}
	d.files["/dir"] = append(d.files["/dir"], "x.zip")
	listNames(t, d, false)
	mustRemove(t, d, "/dir/A")
	if err := ArchiveDecompress(context.Background(), d, "/dir/x.zip", "/dir", model.ArchiveDecompressArgs{}); err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if names := listNames(t, d, true); !slices.Contains(names, "A") {
		t.Fatalf("extracted A hidden after refresh, got %v", names)
	}
}
