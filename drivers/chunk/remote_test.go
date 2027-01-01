package chunk

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/local"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

// Remotes that cannot move a staging folder into place.
const (
	noFolderRenameDriver = "LocalNoFolderRename"
	noRenameDriver       = "LocalNoRename"
	cachedDriver         = "LocalCached"
)

func registerTestRemotes() {
	op.RegisterDriver(func() driver.Driver { return &localNoFolderRename{} })
	op.RegisterDriver(func() driver.Driver { return newLocalNoRename() })
	op.RegisterDriver(func() driver.Driver { return &localCached{} })
}

// localNoFolderRename is Local refusing to rename folders, as Lanzou does, and
// writing a file in place, as FTP does: a failed upload leaves it cut short.
type localNoFolderRename struct{ local.Local }

func (d *localNoFolderRename) Config() driver.Config {
	c := d.Local.Config()
	c.Name = noFolderRenameDriver
	return c
}

func (d *localNoFolderRename) Rename(ctx context.Context, srcObj model.Obj, newName string) error {
	if srcObj.IsDir() {
		return errs.NotSupport
	}
	return d.Local.Rename(ctx, srcObj, newName)
}

func (d *localNoFolderRename) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	f, err := os.Create(filepath.Join(dstDir.GetPath(), file.GetName()))
	if err != nil {
		return err
	}
	defer f.Close()
	return utils.CopyWithCtx(ctx, f, file, file.GetSize(), up)
}

// localCached is Local with its listings cached and, as S3 or WebDAV, able to
// find a folder without listing the one above.
type localCached struct{ local.Local }

func (d *localCached) Config() driver.Config {
	c := d.Local.Config()
	c.Name, c.NoCache = cachedDriver, false
	return c
}

// localNoRename is Local without Rename that, as a cloud drive, stores a part
// only once it has all of it.
type localNoRename struct {
	driver.Driver
	l    *local.Local
	lost error // told after storing a part, when set
}

func newLocalNoRename() *localNoRename {
	l := &local.Local{}
	return &localNoRename{Driver: l, l: l}
}

func (d *localNoRename) Config() driver.Config {
	c := d.l.Config()
	c.Name = noRenameDriver
	return c
}

func (d *localNoRename) GetRootPath() string { return d.l.GetRootPath() }
func (d *localNoRename) Get(ctx context.Context, path string) (model.Obj, error) {
	return d.l.Get(ctx, path)
}
func (d *localNoRename) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) error {
	return d.l.MakeDir(ctx, parentDir, dirName)
}
func (d *localNoRename) Remove(ctx context.Context, obj model.Obj) error { return d.l.Remove(ctx, obj) }
func (d *localNoRename) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	if _, err := file.CacheFullAndWriter(nil, nil); err != nil {
		return err
	}
	if err := d.l.Put(ctx, dstDir, file, up); err != nil {
		return err
	}
	return d.lost
}

// putHashed uploads data as name with its md5, which the chunk storage keeps
// next to the parts.
func putHashed(t *testing.T, d driver.Driver, name string, data []byte) {
	t.Helper()
	err := op.Put(context.Background(), d, "/", &stream.FileStream{
		Obj: &model.Object{
			Name:     name,
			Size:     int64(len(data)),
			Modified: time.Now(),
			HashInfo: utils.NewHashInfo(utils.MD5, utils.HashData(utils.MD5, data)),
		},
		Reader: bytes.NewReader(data),
	}, nil)
	if err != nil {
		t.Fatalf("upload %s: %v", name, err)
	}
}

// Written in place, a shorter version leaves nothing of the longer one it
// replaces: neither parts past its own nor the old content's hash markers.
func TestChunkInPlaceOverwriteLeavesNothingOfThePreviousVersion(t *testing.T) {
	for _, remote := range []string{noRenameDriver, noFolderRenameDriver} {
		t.Run(remote, func(t *testing.T) {
			d, root := newChunkStorageOver(t, remote, `"store_hash":true`)
			body := content(1500, 'b')
			putHashed(t, d, "f.bin", content(5000, 'a'))
			putHashed(t, d, "f.bin", body)
			if got := readChunked(t, root, "f.bin"); !bytes.Equal(got, body) {
				t.Fatalf("the file holds %d bytes, want the 1500 just written", len(got))
			}
			obj, err := op.Get(context.Background(), d, "/f.bin")
			if err != nil {
				t.Fatal(err)
			}
			if md5 := obj.GetHash().GetHash(utils.MD5); obj.GetSize() != 1500 || md5 != utils.HashData(utils.MD5, body) {
				t.Fatalf("Get = %d bytes with md5 %s, want 1500 with the new md5", obj.GetSize(), md5)
			}
			markers, err := filepath.Glob(filepath.Join(root, "[[]openlist_chunk]f.bin", "hash_*"))
			if want := "hash_md5_" + utils.HashData(utils.MD5, body); err != nil || len(markers) != 1 || filepath.Base(markers[0]) != want {
				t.Fatalf("hash markers = %v (%v), want only %s", markers, err, want)
			}
		})
	}
}

// The remote stored the new first part, but its answer got lost. With a time
// told by the second the part looks like the old one, and the old parts after it
// would make the file a mix of both versions.
func TestChunkInPlaceLostAnswerLeavesNoMix(t *testing.T) {
	d, _ := newChunkStorageOver(t, noRenameDriver, "")
	ctx := context.Background()
	remote, err := op.GetStorageByMountPath(d.(*Chunk).RemotePath)
	if err != nil {
		t.Fatal(err)
	}
	modified := time.Now().Truncate(time.Second)
	upload := func(b byte) error {
		return op.Put(ctx, d, "/", &stream.FileStream{
			Obj:    &model.Object{Name: "f.bin", Size: 2500, Modified: modified},
			Reader: bytes.NewReader(content(2500, b)),
		}, nil)
	}
	if err := upload('o'); err != nil {
		t.Fatal(err)
	}
	lost := errors.New("connection reset")
	remote.(*localNoRename).lost = lost
	if err := upload('n'); !errors.Is(err, lost) {
		t.Fatalf("upload = %v, want %v", err, lost)
	}
	if obj, err := op.Get(ctx, d, "/f.bin"); !errs.IsObjectNotFound(err) {
		t.Fatalf("a mix of both versions is left: %v, %v", obj, err)
	}
}
