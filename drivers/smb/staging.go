package smb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/cloudsoda/go-smb2"
)

// An upload is written to a staging file next to its destination and renamed
// over it once complete (see driver.StagingName). A canceled or failed upload
// then only ever removes its own staging file: never a destination another
// upload may own by then, and never the previous version of a file being
// overwritten.

// How uploads are published, learned on the first upload after Init.
const (
	publishUnknown int32 = iota
	// write a staging file and rename it over the destination
	publishStaged
	// the server cannot rename over a file: write the destination in place
	publishInPlace
	// nor overwrite one in place: only ever create new files
	publishNewOnly
)

// errCannotReplace refuses an overwrite the server would botch: Samba with
// vfs_streams_xattr on a filesystem without xattr support truncates a file
// before refusing to overwrite it.
var errCannotReplace = errors.New("the SMB server cannot replace existing files, so the existing file was left as it was")

// publishModeFor returns how uploads are published. The first upload after
// Init probes the server in its own directory. A server that cannot rename
// over an existing file gets in-place writes instead, one upload of a file at
// a time; one that cannot overwrite in place either only gets new files.
func (d *SMB) publishModeFor(dir string) int32 {
	if mode := d.publishMode.Load(); mode != publishUnknown {
		return mode
	}
	d.probeMu.Lock()
	defer d.probeMu.Unlock()
	if mode := d.publishMode.Load(); mode != publishUnknown {
		return mode
	}
	mode, err := d.probePublish(dir)
	switch mode {
	case publishUnknown:
		// could not even create the probe files here: decide on a later upload
		return publishInPlace
	case publishInPlace:
		utils.Log.Warnf("[smb] the server cannot replace a file by renaming over it, uploads write in place: %v", err)
	case publishNewOnly:
		utils.Log.Warnf("[smb] the server can neither rename over nor overwrite an existing file, uploads only create new files: %v", err)
	}
	d.publishMode.Store(mode)
	return mode
}

// probePublish finds out how the server can replace a file, with two staging
// files in dir: hidden, and left for List to reclaim if the server keeps them.
func (d *SMB) probePublish(dir string) (int32, error) {
	src, dst := path.Join(dir, driver.StagingName(d.GetStorage())), path.Join(dir, driver.StagingName(d.GetStorage()))
	defer func() {
		_ = d.fs.Remove(dst)
		_ = d.fs.Remove(src)
	}()
	for _, name := range []string{src, dst} {
		f, err := d.fs.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
		if err != nil {
			return publishUnknown, err
		}
		_ = f.Close()
	}
	renameErr := d.fs.Rename(src, dst)
	if renameErr == nil {
		return publishStaged, nil
	}
	f, err := d.fs.OpenFile(dst, os.O_RDWR|os.O_TRUNC, 0o666)
	if err != nil {
		return publishNewOnly, fmt.Errorf("%w; %w", renameErr, err)
	}
	_ = f.Close()
	return publishInPlace, renameErr
}

// turnTimeout bounds the wait for a turn, as in op.Put: nobody reads the
// waiting upload meanwhile, and the one before it may be abandoned.
var turnTimeout = 10 * time.Second

// turn waits until no other upload writes fullPath in place, looks at it or
// renames over it, and keeps the others waiting until done is called: servers
// refuse to rename over a file while it is open.
func (d *SMB) turn(ctx context.Context, fullPath string) (done func(), err error) {
	waiting, cancel := context.WithTimeout(ctx, turnTimeout)
	defer cancel()
	done, err = d.turns.Lock(waiting, fullPath)
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("another upload is still replacing %s, retry later", filepath.Base(fullPath))
	}
	return done, err
}

// errInPlace tells Put to write a file in place although the server can replace
// files.
var errInPlace = errors.New("the file has to be written in place")

// checkReplaceable returns nil if staged, a new staging file, may be renamed
// over fullPath: no such file is there, or one with the owner and permissions
// staged got. Any other would lose its own and is to be written in place. One
// this account may not write is refused, as the rename would not ask. listed
// tells whether the folder held the file when the upload began: servers have
// more than one way to answer that there is none.
func (d *SMB) checkReplaceable(ctx context.Context, fullPath string, listed bool, staged *smb2.File) error {
	done, err := d.turn(ctx, fullPath)
	if err != nil {
		return err
	}
	defer done()
	old, err := d.fs.OpenFile(fullPath, os.O_RDWR, 0o666)
	if errors.Is(err, os.ErrNotExist) || err != nil && !listed && !errors.Is(err, os.ErrPermission) {
		return nil
	}
	if err != nil {
		return err
	}
	defer old.Close()
	const access = smb2.OwnerSecurityInformation | smb2.GroupSecurityInformation | smb2.DACLSecurityInformation
	given, err := staged.SecurityInfoRaw(access)
	if err != nil {
		return nil // the server does not tell, so there is nothing to go by
	}
	if has, err := old.SecurityInfoRaw(access); err != nil || !bytes.Equal(has, given) {
		return errInPlace
	}
	return nil
}
