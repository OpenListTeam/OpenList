package ftp

import (
	"context"
	stdpath "path"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/pkg/errors"
)

func Mkdir(ctx context.Context, path string) error {
	user := ctx.Value(conf.UserKey).(*model.User)
	if !user.CanFTPManage() {
		return errs.PermissionDenied
	}
	reqPath, err := user.JoinPath(path)
	if err != nil {
		return err
	}
	parentPath := stdpath.Dir(reqPath)
	parentMeta, err := op.GetNearestMeta(parentPath)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		return err
	}
	if !user.CanWriteContent() && !common.CanWriteContentBypassUserPerms(parentMeta, parentPath) {
		return errs.PermissionDenied
	}
	if !common.CanWrite(user, parentMeta, parentPath) {
		return errs.PermissionDenied
	}
	// MKD of a path that already exists fails (550), as on other FTP servers;
	// fs.MakeDir would report success for an existing directory.
	if _, err := fs.Get(ctx, reqPath, &fs.GetArgs{}); err == nil {
		return errors.New("file or directory already exists")
	} else if !errs.IsObjectNotFound(err) {
		return err
	}
	return fs.MakeDir(ctx, reqPath)
}

// Remove deletes a file or an empty directory, like os.Remove: a missing path
// or a directory that still has entries is an error. With recursive set, a
// directory is removed with its contents (SITE RMDIR).
func Remove(ctx context.Context, path string, recursive bool) error {
	user := ctx.Value(conf.UserKey).(*model.User)
	if !user.CanRemove() || !user.CanFTPManage() {
		return errs.PermissionDenied
	}
	reqPath, err := user.JoinPath(path)
	if err != nil {
		return err
	}
	meta, err := op.GetNearestMeta(reqPath)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		return err
	}
	if !common.CanWrite(user, meta, reqPath) {
		return errs.PermissionDenied
	}
	if err = RemoveStage(reqPath); !errors.Is(err, errs.ObjectNotFound) {
		return err
	}
	obj, err := fs.Get(ctx, reqPath, &fs.GetArgs{})
	if err != nil {
		return err
	}
	if obj.IsDir() && !recursive {
		// fs.List leaves out entries the user cannot read or that are hidden,
		// so ask the storage itself whether the directory is empty.
		storage, actualPath, err := op.GetStorageAndActualPath(reqPath)
		if err != nil {
			return err
		}
		entries, err := op.List(ctx, storage, actualPath, model.ListArgs{ReqPath: reqPath, Refresh: true})
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return errors.New("directory not empty")
		}
	}
	return fs.Remove(ctx, reqPath)
}

func Rename(ctx context.Context, oldPath, newPath string) error {
	user := ctx.Value(conf.UserKey).(*model.User)
	srcPath, err := user.JoinPath(oldPath)
	if err != nil {
		return err
	}
	dstPath, err := user.JoinPath(newPath)
	if err != nil {
		return err
	}
	srcDir, srcBase := stdpath.Split(srcPath)
	dstDir, dstBase := stdpath.Split(dstPath)
	dstMeta, err := op.GetNearestMeta(dstDir)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		return err
	}
	if srcDir == dstDir {
		if !user.CanRename() || !user.CanFTPManage() || !common.CanWrite(user, dstMeta, dstDir) {
			return errs.PermissionDenied
		}
		if err = MoveStage(srcPath, dstPath); !errors.Is(err, errs.ObjectNotFound) {
			return err
		}
		return fs.Rename(ctx, srcPath, dstBase)
	} else {
		srcMeta, err := op.GetNearestMeta(srcDir)
		if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
			return err
		}
		if !user.CanMove() || !user.CanFTPManage() || (srcBase != dstBase && !user.CanRename()) || !common.CanWrite(user, srcMeta, srcDir) || !common.CanWrite(user, dstMeta, dstDir) {
			return errs.PermissionDenied
		}
		if err = MoveStage(srcPath, dstPath); !errors.Is(err, errs.ObjectNotFound) {
			return err
		}
		if srcBase != dstBase {
			err = fs.Rename(ctx, srcPath, dstBase, true)
			if err != nil {
				return err
			}
		}
		_, err = fs.Move(ctx, stdpath.Join(srcDir, dstBase), dstDir)
		return err
	}
}
