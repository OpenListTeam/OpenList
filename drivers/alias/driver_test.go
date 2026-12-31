package alias

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	_ "github.com/OpenListTeam/OpenList/v4/drivers/local"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

var aliasTestStorageSeq atomic.Uint32

func TestMain(m *testing.M) {
	conf.Conf = conf.DefaultConfig("data")
	database, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{})
	if err != nil {
		panic(fmt.Sprintf("failed open test database: %+v", err))
	}
	db.Init(database)
	os.Exit(m.Run())
}

func registerAliasTestStorage(t *testing.T, root string) string {
	t.Helper()
	mountPath := fmt.Sprintf("/alias-test-%d-%d", os.Getpid(), aliasTestStorageSeq.Add(1))
	addition, err := json.Marshal(map[string]string{"root_folder_path": root})
	if err != nil {
		t.Fatalf("failed marshal local storage addition: %+v", err)
	}
	id, err := op.CreateStorage(context.Background(), model.Storage{
		Driver:    "Local",
		MountPath: mountPath,
		Addition:  string(addition),
	})
	if err != nil {
		t.Fatalf("failed create local storage: %+v", err)
	}
	t.Cleanup(func() {
		_ = op.DeleteStorageById(context.Background(), id)
	})
	return mountPath
}

// TestListSkipsMissingPlaceholderPath 覆盖 alias 多后端聚合时，占位路径在某个后端不存在的情况。
// 只有真实存在的后端应返回目录内容，缺失的占位路径不能导致整个列表失败。
func TestListSkipsMissingPlaceholderPath(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootA, "Season"), 0o755); err != nil {
		t.Fatalf("failed create source directory: %+v", err)
	}
	if err := os.WriteFile(filepath.Join(rootA, "Season", "episode.mkv"), []byte("episode"), 0o644); err != nil {
		t.Fatalf("failed write test file: %+v", err)
	}
	mountA := registerAliasTestStorage(t, rootA)
	mountB := registerAliasTestStorage(t, rootB)

	d := &Alias{Addition: Addition{Paths: "media:" + mountA + "\nmedia:" + mountB}}
	if err := d.Init(context.Background()); err != nil {
		t.Fatalf("failed init alias: %+v", err)
	}
	dirs, err := d.Get(context.Background(), "/Season")
	if err != nil {
		t.Fatalf("failed get alias directory: %+v", err)
	}
	objs, err := d.List(context.Background(), dirs, model.ListArgs{})
	if err != nil {
		t.Fatalf("missing placeholder path should be skipped, got error: %+v", err)
	}
	if len(objs) != 1 || objs[0].GetName() != "episode.mkv" {
		t.Fatalf("unexpected listed objects: %+v", objs)
	}
}

// TestListPropagatesRealPlaceholderFailure 覆盖占位路径的真实后端错误不能被忽略。
func TestListPropagatesRealPlaceholderFailure(t *testing.T) {
	rootB := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootB, "not-a-dir"), []byte("file"), 0o644); err != nil {
		t.Fatalf("failed write test file: %+v", err)
	}
	mountB := registerAliasTestStorage(t, rootB)

	dirs := BalancedObjs{
		&model.Object{Name: "placeholder-parent", Path: "/missing", IsFolder: true},
		&tempObj{model.Object{Path: mountB + "/not-a-dir"}},
	}
	d := &Alias{}
	if _, err := d.List(context.Background(), dirs, model.ListArgs{}); err == nil {
		t.Fatal("real backend listing failure on placeholder path must be propagated")
	}
}

// TestListPropagatesMissingRealDirectory 覆盖非占位目录缺失仍应作为错误返回。
func TestListPropagatesMissingRealDirectory(t *testing.T) {
	root := t.TempDir()
	mountPath := registerAliasTestStorage(t, root)

	dirs := BalancedObjs{
		&model.Object{Name: "missing", Path: mountPath + "/missing", IsFolder: true},
	}
	d := &Alias{}
	if _, err := d.List(context.Background(), dirs, model.ListArgs{}); err == nil {
		t.Fatal("missing real directory should not be treated as a missing placeholder")
	}
}
