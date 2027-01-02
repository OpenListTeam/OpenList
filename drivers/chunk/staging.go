package chunk

import (
	"context"
	"errors"
	"fmt"
	stdpath "path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils/random"
)

// The parts of an upload are written to a staging folder next to the chunk
// folder (see driver.StagingName) and moved into place once complete. A failed
// or canceled upload then only ever removes its own staging folder: never a
// chunk folder another upload may own by then, and never the previous version
// of a file being overwritten.

// backupInfix names the previous version of a file while its replacement
// moves into place. The backup lists as a file of its own, so should it have
// to stay, the user finds it next to the original.
const backupInfix = ".openlist-backup-"

// renameOnRemote is op.Rename; tests make it fail
var renameOnRemote = op.Rename

func canRename(storage driver.Driver) bool {
	switch storage.(type) {
	case driver.Rename, driver.RenameResult:
		return true
	}
	return false
}

// Chunk.folderRename
const (
	folderRenameUnknown int32 = iota
	folderRenameWorks
	folderRenameRefused
)

// stage returns a staging folder for an upload into parent, kept out of
// listings until release is called, or "" when the remote cannot move a folder
// into place, so the upload has to be written in place. A remote may implement
// Rename and still refuse folders (Lanzou): the first staged upload finds out
// with a folder of its own, creating its staging folder and moving it to a
// second staging name, which it then uses.
func (d *Chunk) stage(ctx context.Context, remoteStorage driver.Driver, parent string) (staging string, release func(), err error) {
	if !canRename(remoteStorage) || d.folderRename.Load() == folderRenameRefused {
		return "", nil, nil
	}
	staging = stdpath.Join(parent, driver.StagingName(d.GetStorage()))
	release = d.staging.Hold(staging)
	if d.folderRename.Load() == folderRenameWorks {
		return staging, release, nil
	}
	if err := op.MakeDir(ctx, remoteStorage, staging); err != nil {
		release()
		return "", nil, err
	}
	movedName := driver.StagingName(d.GetStorage())
	moved := stdpath.Join(parent, movedName)
	releaseMoved := d.staging.Hold(moved)
	err = renameOnRemote(ctx, remoteStorage, staging, movedName)
	if err == nil {
		d.folderRename.Store(folderRenameWorks)
		release()
		return moved, releaseMoved, nil
	}
	if errors.Is(err, errs.NotSupport) || errors.Is(err, errs.NotImplement) {
		d.folderRename.Store(folderRenameRefused)
		err = nil
	}
	rctx := context.WithoutCancel(ctx)
	_ = op.Remove(rctx, remoteStorage, staging)
	_ = op.Remove(rctx, remoteStorage, moved)
	release()
	releaseMoved()
	return "", nil, err
}

// putInPlace writes the parts of file straight into its chunk folder, on a
// remote that cannot move a staging folder into place. Uploads of the file
// take turns, so nothing else writes the folder meanwhile. A failed upload
// leaves the previous version if it has not touched it yet, and removes the
// file otherwise: what is left must list neither as a mix of both versions nor
// as the start of the new one. A successful one removes what is left of the
// previous version.
func (d *Chunk) putInPlace(ctx context.Context, remoteStorage driver.Driver, parent, name string, file model.FileStreamer, up driver.UpdateProgress) error {
	dir := stdpath.Join(parent, name)
	unlock, err := d.publishing.Lock(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	previous, err := d.previousChunked(ctx, remoteStorage, parent, name)
	if err != nil {
		return err
	}
	if written, err := d.putParts(ctx, remoteStorage, dir, file, up); err != nil {
		rctx := context.WithoutCancel(ctx)
		if previous != nil && written == 0 {
			// the first part failed: that may still have cut its file short, or
			// stored it and lost the answer. Remove nothing without knowing
			now, lerr := op.ListFresh(rctx, remoteStorage, dir)
			if lerr != nil { // once more: the same fault may have hit both
				now, lerr = op.ListFresh(rctx, remoteStorage, dir)
			}
			if lerr != nil || d.untouched(previous, now) {
				return err
			}
		}
		_ = d.discard(rctx, remoteStorage, dir)
		return err
	}
	return d.dropStale(ctx, remoteStorage, dir, file)
}

// untouched reports whether the first part a chunk folder holds now is the one
// it held before an upload into it failed. Written again it may keep its ID, but
// not its time, which then is later than before: later than its own, not than
// our clock's, which the remote's may be behind. An earlier one is fine, as some
// remotes tell a time such as "2 minutes ago" (Lanzou). Without an ID only an
// exact time will do: one told by the second may stay the same.
func (d *Chunk) untouched(before, now []model.Obj) bool {
	first := func(objs []model.Obj) []model.Obj {
		return slices.DeleteFunc(slices.Clone(objs), func(o model.Obj) bool { return o.GetName() != d.getPartName(0) })
	}
	return slices.EqualFunc(first(before), first(now), func(p, o model.Obj) bool {
		if o.GetSize() != p.GetSize() || o.GetID() != p.GetID() {
			return false
		}
		if o.GetID() == "" {
			return o.ModTime().Equal(p.ModTime()) && o.ModTime().Nanosecond() != 0
		}
		return !o.ModTime().After(p.ModTime())
	})
}

// dropStale removes what a previous version left in the chunk folder dir that
// file, just written into it in place, did not replace: parts past its last
// one, and hash markers of other content.
func (d *Chunk) dropStale(ctx context.Context, remoteStorage driver.Driver, dir string, file model.FileStreamer) error {
	rctx := context.WithoutCancel(ctx)
	objs, err := op.ListFresh(rctx, remoteStorage, dir)
	if err != nil {
		return err
	}
	parts := d.partCount(file.GetSize())
	markers := make(map[string]bool)
	if d.StoreHash {
		for ht, value := range file.GetHash().All() {
			markers[d.hashMarkerName(ht, value)] = true
		}
	}
	for _, o := range objs {
		idx, isPart := d.partIndex(o)
		if !(isPart && idx >= parts) && !(d.isMarker(o) && !markers[o.GetName()]) {
			continue
		}
		if err := op.Remove(rctx, remoteStorage, stdpath.Join(dir, o.GetName())); err != nil {
			return fmt.Errorf("uploaded, but %s of the previous version could not be removed: %w", o.GetName(), err)
		}
	}
	return nil
}

// discard removes the chunked file stored in the folder dir. The folder goes
// with it, unless it also holds something of the user's: then only the parts
// and hash markers go. System files such as .DS_Store do not count.
func (d *Chunk) discard(ctx context.Context, remoteStorage driver.Driver, dir string) error {
	objs, err := op.ListFresh(ctx, remoteStorage, dir)
	if err != nil {
		return err
	}
	var own []string
	shared := false
	for _, o := range objs {
		if _, isPart := d.partIndex(o); isPart || d.isMarker(o) {
			own = append(own, o.GetName())
		} else if !utils.IsSystemFile(o.GetName()) {
			shared = true
		}
	}
	if !shared {
		return op.Remove(ctx, remoteStorage, dir)
	}
	utils.Log.Infof("[chunk] removed only the parts in %s, as it holds other files too", dir)
	for _, name := range own {
		if err := op.Remove(ctx, remoteStorage, stdpath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// partIndex tells which part o, found in a chunk folder, is, if it is one.
func (d *Chunk) partIndex(o model.Obj) (int, bool) {
	idx, err := strconv.Atoi(strings.TrimSuffix(o.GetName(), d.CustomExt))
	return idx, err == nil && idx >= 0 && !o.IsDir()
}

// isMarker reports whether List takes o for a hash marker.
func (d *Chunk) isMarker(o model.Obj) bool {
	after, ok := strings.CutPrefix(o.GetName(), "hash_")
	typ, _, valued := strings.Cut(strings.TrimSuffix(after, d.CustomExt), "_")
	_, known := utils.GetHashByName(typ)
	return ok && valued && known && !o.IsDir()
}

// backupName names the previous version of name while its replacement moves
// in. It lists as a file next to the original, and stays within the 255 bytes
// most filesystems allow for a name.
func backupName(name string) string {
	suffix := backupInfix + random.String(8)
	if limit := 255 - len(suffix); len(name) > limit {
		for limit > 0 && !utf8.RuneStart(name[limit]) {
			limit--
		}
		name = name[:limit]
	}
	return name + suffix
}

// lookup returns what dir on the remote holds as name now, or nil, with an
// error if dir is not found. A remote that finds objects by path itself is
// asked as well: it may take another name for this one, such as one differing
// only in case.
func lookup(ctx context.Context, remoteStorage driver.Driver, dir, name string) (model.Obj, error) {
	objs, err := op.ListFresh(ctx, remoteStorage, dir)
	if err != nil && !errs.IsObjectNotFound(err) {
		return nil, err
	}
	for _, obj := range objs {
		if obj.GetName() == name {
			return obj, nil
		}
	}
	if g, ok := remoteStorage.(driver.Getter); ok {
		if obj, err := g.Get(ctx, stdpath.Join(dir, name)); err == nil {
			return obj, nil
		}
	}
	return nil, err
}

func present(ctx context.Context, remoteStorage driver.Driver, dir, name string) (bool, error) {
	obj, err := lookup(ctx, remoteStorage, dir, name)
	return obj != nil, err
}

// isChunkedFile reports whether a folder holding objs is one that List shows as
// a chunked file: part 0 and every part before the last one present.
func (d *Chunk) isChunkedFile(objs []model.Obj) bool {
	sizes := make(map[int]int64)
	last := -1
	for _, o := range objs {
		if idx, ok := d.partIndex(o); ok {
			sizes[idx] = o.GetSize()
			last = max(last, idx)
		}
	}
	if _, ok := sizes[0]; !ok {
		return false
	}
	for i := 1; i < last; i++ {
		if sizes[i] == 0 {
			return false
		}
	}
	return true
}

// previousChunked returns what the chunk folder name holds if it is the
// previous version of the file, and nil if there is nothing of that name.
// Anything else there is the user's own and refuses the upload, untouched.
func (d *Chunk) previousChunked(ctx context.Context, remoteStorage driver.Driver, parent, name string) ([]model.Obj, error) {
	obj, err := lookup(ctx, remoteStorage, parent, name)
	if errs.IsObjectNotFound(err) {
		return nil, nil // parent comes with the first part
	}
	if err != nil || obj == nil {
		return nil, err
	}
	if obj.IsDir() {
		objs, err := op.ListFresh(ctx, remoteStorage, stdpath.Join(parent, name))
		if err != nil || d.isChunkedFile(objs) {
			return objs, err
		}
	}
	return nil, fmt.Errorf("the remote holds %s, which is not a chunked file, so it was left as it was", name)
}

// publish moves a fully uploaded staging folder into place as name, keeping the
// previous version apart until the new one is in. A remote may rename by
// copying part by part, so a failed move can leave either side half done:
// the previous version is never moved back over anything at the destination,
// and whenever it may still sit under its backup name, the error says so.
// Publishes of one destination run one at a time.
func (d *Chunk) publish(ctx context.Context, remoteStorage driver.Driver, parent, staging, name string) error {
	dst := stdpath.Join(parent, name)
	// cleanup must not depend on the upload's context, which may be canceled
	rctx := context.WithoutCancel(ctx)
	// an upload canceled while it waits publishes nothing
	unlock, err := d.publishing.Lock(ctx, dst)
	if err != nil {
		_ = op.Remove(rctx, remoteStorage, staging)
		return err
	}
	defer unlock()
	previous, err := d.previousChunked(ctx, remoteStorage, parent, name)
	if err == nil {
		// some remotes look and rename regardless of the context: an upload
		// canceled meanwhile must not replace a later one
		err = ctx.Err()
	}
	if err != nil {
		_ = op.Remove(rctx, remoteStorage, staging)
		return err
	}
	backup := ""
	if previous != nil {
		backup = backupName(name)
		// out of listings until it is either gone or all that is left
		release := d.staging.Hold(stdpath.Join(parent, backup))
		defer release()
		if err := renameOnRemote(ctx, remoteStorage, dst, backup); err != nil {
			_ = op.Remove(rctx, remoteStorage, staging)
			if kept, _ := present(rctx, remoteStorage, parent, backup); kept {
				return fmt.Errorf("%w; the previous version may also be kept as %s", err, strings.TrimPrefix(backup, d.ChunkPrefix))
			}
			return err
		}
	}
	err = ctx.Err()
	if err == nil {
		err = renameOnRemote(ctx, remoteStorage, staging, name)
	}
	if err != nil {
		_ = op.Remove(rctx, remoteStorage, staging)
		if backup == "" {
			return err
		}
		kept := strings.TrimPrefix(backup, d.ChunkPrefix)
		// only an empty destination gets the previous version back: the new
		// one may have got halfway in
		if taken, perr := present(rctx, remoteStorage, parent, name); perr != nil || taken {
			return fmt.Errorf("%w; the previous version was kept as %s", err, kept)
		}
		if rerr := renameOnRemote(rctx, remoteStorage, stdpath.Join(parent, backup), name); rerr != nil {
			return fmt.Errorf("%w; the previous version could not be moved back (%v) and was kept as %s", err, rerr, kept)
		}
		return err
	}
	if backup != "" {
		if err := d.discard(rctx, remoteStorage, stdpath.Join(parent, backup)); err != nil {
			utils.Log.Warnf("[chunk] uploaded %s, but the previous version is left as %s: %v", dst, backup, err)
		}
	}
	return nil
}
