package webdav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/local"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// moveDriver stands in for a cloud driver. With flagged set it declares
// NoOverwriteRename and keeps that promise by refusing a rename onto an
// existing name. It counts Copy calls, which a rename needs no data transfer for.
type moveDriver struct {
	local.Local
	name             string
	flagged          bool
	suffixOnConflict bool
	copies           atomic.Int32
	claimDestination atomic.Bool
	claimed          atomic.Bool
	loseReplyFor     string
	silentNoop       atomic.Bool
	silentNoopFor    string
	failListAfter    string
	failList         atomic.Bool

	mu     sync.Mutex
	ids    map[string]string
	nextID atomic.Int64
}

func (d *moveDriver) relPath(fullPath string) string {
	rel, err := filepath.Rel(d.GetRootPath(), fullPath)
	if err != nil {
		return fullPath
	}
	return filepath.ToSlash(rel)
}

func (d *moveDriver) assignNewID(rel string) {
	rel = filepath.ToSlash(rel)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ids == nil {
		d.ids = make(map[string]string)
	}
	d.ids[rel] = fmt.Sprintf("obj-%d", d.nextID.Add(1))
}

func (d *moveDriver) idFor(rel string) string {
	rel = filepath.ToSlash(rel)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ids == nil {
		d.ids = make(map[string]string)
	}
	if id, ok := d.ids[rel]; ok {
		return id
	}
	id := fmt.Sprintf("obj-%d", d.nextID.Add(1))
	d.ids[rel] = id
	return id
}

func (d *moveDriver) moveID(oldRel, newRel string) {
	oldRel = filepath.ToSlash(oldRel)
	newRel = filepath.ToSlash(newRel)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ids == nil {
		d.ids = make(map[string]string)
	}
	id, ok := d.ids[oldRel]
	if !ok {
		id = fmt.Sprintf("obj-%d", d.nextID.Add(1))
	}
	delete(d.ids, oldRel)
	d.ids[newRel] = id
}

func (d *moveDriver) Get(context.Context, string) (model.Obj, error) {
	return nil, errs.NotImplement
}

func (d *moveDriver) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	if d.failList.Load() {
		return nil, errors.New("transient directory listing failure")
	}
	d.ShowHidden = true
	files, err := d.Local.List(ctx, dir, args)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if ot, ok := f.(*model.ObjThumb); ok {
			ot.ID = d.idFor(d.relPath(ot.Path))
		}
	}
	return files, nil
}

func (d *moveDriver) Config() driver.Config {
	c := d.Local.Config()
	c.Name = "WebDAVMoveRegression"
	if d.name != "" {
		c.Name = d.name
	}
	c.NoOverwriteRename = d.flagged
	return c
}

func (d *moveDriver) Copy(ctx context.Context, src, dst model.Obj) error {
	d.copies.Add(1)
	return d.Local.Copy(ctx, src, dst)
}

// With claimDestination set, the first rename simulates another writer taking
// the destination after the handler's existence check, then refuses it.
func (d *moveDriver) Rename(ctx context.Context, obj model.Obj, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(obj.GetPath())
	target := filepath.Join(dir, name)
	if d.claimDestination.Load() && d.claimed.CompareAndSwap(false, true) {
		if err := os.WriteFile(target, []byte("other writer"), 0o600); err != nil {
			return err
		}
		d.assignNewID(d.relPath(target))
	}
	actualName := name
	if _, err := os.Lstat(target); err == nil && d.flagged {
		if !d.suffixOnConflict {
			return errors.New("destination already exists")
		}
		ext := filepath.Ext(name)
		actualName = strings.TrimSuffix(name, ext) + "_20270101" + ext
	}
	// Like a cloud call that reports success without moving the object.
	if d.silentNoop.CompareAndSwap(true, false) || (d.silentNoopFor != "" && d.silentNoopFor == obj.GetName()) {
		return nil
	}
	oldRel := d.relPath(obj.GetPath())
	newRel := d.relPath(filepath.Join(dir, actualName))
	if err := d.Local.Rename(ctx, obj, actualName); err != nil {
		return err
	}
	d.moveID(oldRel, newRel)
	if d.failListAfter != "" && d.failListAfter == obj.GetName() {
		d.failList.Store(true)
	}
	// Like a cloud call whose reply is lost after the server applied it.
	if d.loseReplyFor == obj.GetName() {
		return errors.New("connection lost after the rename was applied")
	}
	return nil
}

type moveFixture struct {
	root  string
	mount string
	src   string
	dst   string
	d     *moveDriver
	ctx   context.Context
	h     *Handler
}

func setupMoveFixture(t *testing.T, d *moveDriver) *moveFixture {
	t.Helper()
	root := t.TempDir()
	database, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conf.Conf = conf.DefaultConfig(t.TempDir())
	db.Init(database)
	op.RegisterDriver(func() driver.Driver { return d })
	addition, err := utils.Json.MarshalToString(map[string]string{"root_folder_path": root})
	if err != nil {
		t.Fatal(err)
	}
	mount := "/" + t.Name()
	id, err := op.CreateStorage(context.Background(), model.Storage{
		Driver: "WebDAVMoveRegression", MountPath: mount, Addition: addition,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), id); err != nil {
			t.Error(err)
		}
		sqlDB, _ := database.DB()
		_ = sqlDB.Close()
	})
	user := &model.User{Username: "mover", BasePath: "/", Role: model.GENERAL, Permission: 1<<4 | 1<<5}
	return &moveFixture{
		root: root, mount: mount,
		src: path.Join(mount, "original.mp4"),
		dst: path.Join(mount, "renamed.mp4"),
		d:   d,
		ctx: context.WithValue(context.Background(), conf.UserKey, user),
		h:   &Handler{Prefix: "/dav", LockSystem: NewMemLS()},
	}
}

func (f *moveFixture) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(f.root, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f.d.assignNewID(name)
}

func (f *moveFixture) assertContent(t *testing.T, name, want string) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(f.root, name)); err != nil || string(b) != want {
		t.Fatalf("%s = %q, %v; want %q", name, b, err, want)
	}
}

func (f *moveFixture) move(src, dst string) *httptest.ResponseRecorder {
	return f.moveWithOverwrite(src, dst, false)
}

func (f *moveFixture) moveWithOverwrite(src, dst string, overwrite bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("MOVE", "http://example.test/dav"+src, nil).WithContext(f.ctx)
	r.Header.Set("Destination", "http://example.test/dav"+dst)
	if overwrite {
		r.Header.Set("Overwrite", "T")
	} else {
		r.Header.Set("Overwrite", "F")
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

// Only drivers that declare NoOverwriteRename may skip the source backup, and
// only for a same-directory rename of a file.
func TestMoveSourceBackupDependsOnDriverGuarantee(t *testing.T) {
	cases := []struct {
		name        string
		flagged     bool
		cross       bool
		wantBackups bool
	}{
		{"flagged driver renames in place", true, false, false},
		{"unflagged driver keeps the backup", false, false, true},
		{"flagged driver keeps the backup across directories", true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupMoveFixture(t, &moveDriver{flagged: tc.flagged})
			f.write(t, "original.mp4", "source")
			f.write(t, "sub/keep", "")
			src, dst, want := f.src, f.dst, "renamed.mp4"
			if tc.cross {
				dst, want = path.Join(f.mount, "sub", "renamed.mp4"), "sub/renamed.mp4"
			}
			if w := f.move(src, dst); w.Code != http.StatusCreated {
				t.Fatalf("MOVE status=%d body=%s", w.Code, w.Body.String())
			}
			f.assertContent(t, want, "source")
			if _, err := os.Stat(filepath.Join(f.root, "original.mp4")); !os.IsNotExist(err) {
				t.Fatalf("source still exists: %v", err)
			}
			if got := f.d.copies.Load() > 0; got != tc.wantBackups {
				t.Fatalf("copies=%d, want backups=%v", f.d.copies.Load(), tc.wantBackups)
			}
		})
	}
}

// A balanced mount hands each operation to the next storage, so the check and
// the rename can land on different ones. The backup may only be skipped when
// every storage behind the path declares the guarantee.
func TestRenameInPlaceNeedsEveryBalancedStorageToDeclare(t *testing.T) {
	f := setupMoveFixture(t, &moveDriver{flagged: true})
	plain := &moveDriver{name: "WebDAVMoveRegressionPlain"}
	op.RegisterDriver(func() driver.Driver { return plain })
	addition, err := utils.Json.MarshalToString(map[string]string{"root_folder_path": f.root})
	if err != nil {
		t.Fatal(err)
	}
	id, err := op.CreateStorage(context.Background(), model.Storage{
		Driver: "WebDAVMoveRegressionPlain", MountPath: f.mount + ".balance", Addition: addition,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
	for i := 0; i < 4; i++ {
		if canRenameInPlace(f.src) {
			t.Fatalf("call %d: skipping the backup is unsafe while a storage behind the path does not declare the guarantee", i)
		}
	}
}

// A destination created by another writer after the existence check must
// survive a MOVE that then fails.
func TestSameDirectoryMoveKeepsRecreatedDestination(t *testing.T) {
	d := &moveDriver{flagged: true}
	d.claimDestination.Store(true)
	f := setupMoveFixture(t, d)
	f.write(t, "original.mp4", "source")
	if w := f.move(f.src, f.dst); w.Code != http.StatusInternalServerError {
		t.Fatalf("MOVE status=%d want=%d body=%s", w.Code, http.StatusInternalServerError, w.Body.String())
	}
	f.assertContent(t, "renamed.mp4", "other writer")
	f.assertContent(t, "original.mp4", "source")
}

// A failing dead-property transaction must undo the rename.
func TestSameDirectoryMoveRollsBackOnTransactionFailure(t *testing.T) {
	f := setupMoveFixture(t, &moveDriver{flagged: true})
	f.write(t, "original.mp4", "source")
	if err := db.GetDb().Create(&model.WebDAVProperty{Path: f.src, Namespace: "urn:test", Name: "label"}).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	injected := errors.New("simulated transaction failure")
	err := runDeadPropsFileMutation(ctx,
		func(tx *gorm.DB) error { return moveDeadProps(tx, f.src, f.dst) },
		func() (*fileMutation, error) {
			m, err := moveWithRollback(ctx, f.src, f.dst, f.mount, f.mount, "original.mp4", "renamed.mp4", false, true)
			if err != nil {
				return m, err
			}
			cancel() // compensation must not inherit the failed request's cancellation
			return m, injected
		},
	)
	if !errors.Is(err, injected) {
		t.Fatalf("unexpected error: %v", err)
	}
	f.assertContent(t, "original.mp4", "source")
	if _, err := os.Stat(filepath.Join(f.root, "renamed.mp4")); !os.IsNotExist(err) {
		t.Fatalf("rollback left destination: %v", err)
	}
	var props []model.WebDAVProperty
	if err := db.GetDb().Find(&props).Error; err != nil || len(props) != 1 || props[0].Path != f.src {
		t.Fatalf("dead properties did not roll back: %+v, %v", props, err)
	}
	if f.d.copies.Load() != 0 {
		t.Fatalf("rollback copied file data: copies=%d", f.d.copies.Load())
	}
}

// A rename that reports an error may still have been applied. The replaced
// destination must not be restored over the only copy of the source.
func TestSameDirectoryMoveRollbackKeepsMovedFileWhenRenameOutcomeIsUnknown(t *testing.T) {
	f := setupMoveFixture(t, &moveDriver{flagged: true, loseReplyFor: "original.mp4"})
	f.write(t, "original.mp4", "source")
	f.write(t, "renamed.mp4", "old destination")
	m, err := moveWithRollback(f.ctx, f.src, f.dst, f.mount, f.mount, "original.mp4", "renamed.mp4", true, true)
	if err == nil {
		t.Fatal("the lost reply should surface as an error")
	}
	// Another writer takes the source name meanwhile; a name check could not
	// tell that file from the original source.
	f.write(t, "original.mp4", "other writer")
	if err := m.rollback(); err == nil {
		t.Fatal("rollback should report that the rename outcome is unknown")
	}
	f.assertContent(t, "renamed.mp4", "source")
	f.assertContent(t, "original.mp4", "other writer")
	backups, _ := filepath.Glob(filepath.Join(f.root, ".openlist-backup-*"))
	if len(backups) != 1 {
		t.Fatalf("the replaced destination should stay in its backup, found %v", backups)
	}
}

// When the reverse rename fails, the destination holds the only copy of the
// source, so the replaced destination must not be restored over it.
func TestSameDirectoryMoveRollbackKeepsMovedFileWhenReverseRenameFails(t *testing.T) {
	f := setupMoveFixture(t, &moveDriver{flagged: true})
	f.write(t, "original.mp4", "source")
	f.write(t, "renamed.mp4", "old destination")
	m, err := moveWithRollback(f.ctx, f.src, f.dst, f.mount, f.mount, "original.mp4", "renamed.mp4", true, true)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "original.mp4", "new content")
	if err := m.rollback(); err == nil {
		t.Fatal("rollback should report the failed reverse rename")
	}
	f.assertContent(t, "renamed.mp4", "source")
	f.assertContent(t, "original.mp4", "new content")
	backups, _ := filepath.Glob(filepath.Join(f.root, ".openlist-backup-*"))
	if len(backups) != 1 {
		t.Fatalf("the replaced destination should stay in its backup, found %v", backups)
	}
}

// When the reverse rename reports success without applying, the destination
// still holds the only copy of the source, so rollback must not delete it
// before restoring the old destination.
func TestSameDirectoryMoveRollbackKeepsMovedFileWhenReverseRenameIsSilentNoop(t *testing.T) {
	f := setupMoveFixture(t, &moveDriver{flagged: true})
	f.write(t, "original.mp4", "source")
	f.write(t, "renamed.mp4", "old destination")
	m, err := moveWithRollback(f.ctx, f.src, f.dst, f.mount, f.mount, "original.mp4", "renamed.mp4", true, true)
	if err != nil {
		t.Fatal(err)
	}
	f.d.silentNoop.Store(true)
	if err := m.rollback(); err == nil {
		t.Fatal("rollback should report that restoring the old destination conflicted with the file at destination")
	}
	f.assertContent(t, "renamed.mp4", "source")
	backups, _ := filepath.Glob(filepath.Join(f.root, ".openlist-backup-*"))
	if len(backups) != 1 {
		t.Fatalf("the replaced destination should stay in its backup, found %v", backups)
	}
	f.assertContent(t, filepath.Base(backups[0]), "old destination")
}

// On 139 personal_new, renaming onto a name claimed concurrently keeps both
// files and gives the renamed source a timestamp suffix. MOVE must not commit
// that mismatch, and rollback must rename only the suffixed source back rather
// than renaming the other writer's file at dst.
func TestSameDirectoryMoveRollbackDoesNotRenameConcurrentDestinationOnSuffixingDriver(t *testing.T) {
	d := &moveDriver{flagged: true, suffixOnConflict: true}
	d.claimDestination.Store(true)
	f := setupMoveFixture(t, d)
	f.write(t, "original.mp4", "source")
	if err := db.GetDb().Create(&model.WebDAVProperty{Path: f.src, Namespace: "urn:test", Name: "label"}).Error; err != nil {
		t.Fatal(err)
	}
	if w := f.move(f.src, f.dst); w.Code != http.StatusInternalServerError {
		t.Fatalf("MOVE status=%d want=%d body=%s", w.Code, http.StatusInternalServerError, w.Body.String())
	}
	f.assertContent(t, "renamed.mp4", "other writer")
	f.assertContent(t, "original.mp4", "source")
	if _, err := os.Stat(filepath.Join(f.root, "renamed_20270101.mp4")); !os.IsNotExist(err) {
		t.Fatalf("suffixed source was not rolled back: %v", err)
	}
	var props []model.WebDAVProperty
	if err := db.GetDb().Find(&props).Error; err != nil || len(props) != 1 || props[0].Path != f.src {
		t.Fatalf("dead properties should stay on src: %+v, %v", props, err)
	}
}

// With Overwrite: T, if the forward rename silently succeeds without taking
// effect after the old destination was moved into its backup, MOVE must not
// discard the backup and return 204 with no file at dst.
func TestSameDirectoryOverwriteMovePreservesDestinationWhenForwardRenameIsSilentNoop(t *testing.T) {
	d := &moveDriver{flagged: true, suffixOnConflict: true, silentNoopFor: "original.mp4"}
	f := setupMoveFixture(t, d)
	f.write(t, "original.mp4", "source")
	f.write(t, "renamed.mp4", "old destination")
	if w := f.moveWithOverwrite(f.src, f.dst, true); w.Code != http.StatusInternalServerError {
		t.Fatalf("MOVE status=%d want=%d body=%s", w.Code, http.StatusInternalServerError, w.Body.String())
	}
	f.assertContent(t, "original.mp4", "source")
	f.assertContent(t, "renamed.mp4", "old destination")
}

// When post-rename verification cannot confirm what landed at dst, MOVE must
// return an error and keep the destination backup intact.
func TestSameDirectoryOverwriteMovePreservesBackupWhenVerificationIsUncertain(t *testing.T) {
	d := &moveDriver{flagged: true, suffixOnConflict: true, failListAfter: "original.mp4"}
	f := setupMoveFixture(t, d)
	f.write(t, "original.mp4", "source")
	f.write(t, "renamed.mp4", "old destination")
	if w := f.moveWithOverwrite(f.src, f.dst, true); w.Code != http.StatusInternalServerError {
		t.Fatalf("MOVE status=%d want=%d body=%s", w.Code, http.StatusInternalServerError, w.Body.String())
	}
	f.assertContent(t, "renamed.mp4", "source")
	backups, _ := filepath.Glob(filepath.Join(f.root, ".openlist-backup-*"))
	if len(backups) != 1 {
		t.Fatalf("the replaced destination should stay in its backup, found %v", backups)
	}
	f.assertContent(t, filepath.Base(backups[0]), "old destination")
}
