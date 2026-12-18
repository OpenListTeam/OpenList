package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/KarpelesLab/reflink"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/disintegration/imaging"
	log "github.com/sirupsen/logrus"
	ffmpeg "github.com/u2takey/ffmpeg-go"
)

const thumbPrefix = "openlist_thumb_"

// resolveSymlinkFile follows symlinks like os.Create does, including dangling ones.
func resolveSymlinkFile(path string) (string, error) {
	for range 255 {
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return path, err
		}
		path = filepath.Join(dir, filepath.Base(path))

		info, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return path, nil
			}
			return path, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		dst, err := os.Readlink(path)
		if err != nil {
			return path, err
		}
		if !filepath.IsAbs(dst) {
			if runtime.GOOS == "windows" && len(dst) > 0 && os.IsPathSeparator(dst[0]) {
				dst = filepath.VolumeName(path) + dst
			} else {
				dst = filepath.Dir(path) + string(filepath.Separator) + dst
			}
		}
		path, err = resolveSymlinkTarget(dst)
		if err != nil {
			return path, err
		}
	}
	return path, fmt.Errorf("too many symbolic links")
}

func resolveSymlinkTarget(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return path, err
	}
	volume := filepath.VolumeName(path)
	current := volume + string(filepath.Separator)
	parts := strings.FieldsFunc(path[len(volume):], func(r rune) bool {
		return os.IsPathSeparator(uint8(r))
	})
	for i, part := range parts {
		switch part {
		case ".":
			continue
		case "..":
			current = filepath.Dir(current)
		default:
			candidate := filepath.Join(current, part)
			resolved, err := filepath.EvalSymlinks(candidate)
			if err != nil {
				if os.IsNotExist(err) && i == len(parts)-1 {
					return candidate, nil
				}
				return candidate, err
			}
			current = resolved
		}
	}
	return current, nil
}

func isSymlinkDir(f fs.FileInfo, path string) bool {
	if f.Mode()&os.ModeSymlink == os.ModeSymlink ||
		(runtime.GOOS == "windows" && f.Mode()&os.ModeIrregular == os.ModeIrregular) { // os.ModeIrregular is Junction bit in Windows
		dst, err := os.Readlink(filepath.Join(path, f.Name()))
		if err != nil {
			return false
		}
		if !filepath.IsAbs(dst) {
			dst = filepath.Join(path, dst)
		}
		stat, err := os.Stat(dst)
		if err != nil {
			return false
		}
		return stat.IsDir()
	}
	return false
}

// Get the snapshot of the video
func (d *Local) GetSnapshot(videoPath string) (imgData *bytes.Buffer, err error) {
	// Run ffprobe to get the video duration
	jsonOutput, err := ffmpeg.Probe(videoPath)
	if err != nil {
		return nil, err
	}
	// get format.duration from the json string
	type probeFormat struct {
		Duration string `json:"duration"`
	}
	type probeData struct {
		Format probeFormat `json:"format"`
	}
	var probe probeData
	err = json.Unmarshal([]byte(jsonOutput), &probe)
	if err != nil {
		return nil, err
	}
	totalDuration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil {
		return nil, err
	}

	var ss string
	if d.videoThumbPosIsPercentage {
		ss = fmt.Sprintf("%f", totalDuration*d.videoThumbPos)
	} else {
		// If the value is greater than the total duration, use the total duration
		if d.videoThumbPos > totalDuration {
			ss = fmt.Sprintf("%f", totalDuration)
		} else {
			ss = fmt.Sprintf("%f", d.videoThumbPos)
		}
	}

	// Run ffmpeg to get the snapshot
	srcBuf := bytes.NewBuffer(nil)
	// If the remaining time from the seek point to the end of the video is less
	// than the duration of a single frame, ffmpeg cannot extract any frames
	// within the specified range and will exit with an error.
	// The "noaccurate_seek" option prevents this error and would also speed up
	// the seek process.
	stream := ffmpeg.Input(videoPath, ffmpeg.KwArgs{"ss": ss, "noaccurate_seek": ""}).
		Output("pipe:", ffmpeg.KwArgs{"vframes": 1, "format": "image2", "vcodec": "mjpeg"}).
		GlobalArgs("-loglevel", "error").Silent(true).
		WithOutput(srcBuf, os.Stdout)
	if err = stream.Run(); err != nil {
		return nil, err
	}
	return srcBuf, nil
}

func readDir(dirname string) ([]fs.FileInfo, error) {
	f, err := os.Open(dirname)
	if err != nil {
		return nil, err
	}
	list, err := f.Readdir(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name() < list[j].Name() })
	return list, nil
}

func (d *Local) thumbCachePath(fullPath string) string {
	if d.ThumbCacheFolder == "" {
		return ""
	}
	return filepath.Join(d.ThumbCacheFolder, thumbPrefix+utils.GetMD5EncodeStr(fullPath)+".png")
}

func (d *Local) removeThumbCache(fullPath string) {
	thumbPath := d.thumbCachePath(fullPath)
	if thumbPath == "" {
		return
	}
	_ = os.Remove(thumbPath)
}

func (d *Local) supportsThumbnail(name string) bool {
	typeName := utils.GetFileType(name)
	if typeName == conf.IMAGE || typeName == conf.VIDEO {
		return true
	}
	return d.supportsPDFThumbnail(name)
}

func (d *Local) supportsPDFThumbnail(name string) bool {
	return d.PDFThumbnail && pdfThumbnailSupported() && strings.EqualFold(filepath.Ext(name), ".pdf")
}

func (d *Local) getThumb(ctx context.Context, file model.Obj) (*bytes.Buffer, *string, error) {
	fullPath := file.GetPath()
	if d.ThumbCacheFolder != "" {
		// skip if the file is a thumbnail
		if strings.HasPrefix(file.GetName(), thumbPrefix) {
			return nil, &fullPath, nil
		}
		thumbPath := d.thumbCachePath(fullPath)
		if utils.Exists(thumbPath) {
			return nil, &thumbPath, nil
		}
	}
	var srcBuf *bytes.Buffer
	typeName := utils.GetFileType(file.GetName())
	if typeName == conf.VIDEO {
		videoBuf, err := d.GetSnapshot(fullPath)
		if err != nil {
			return nil, nil, err
		}
		srcBuf = videoBuf
	} else if d.supportsPDFThumbnail(file.GetName()) {
		pdfBuf, err := renderPDFThumbnail(ctx, fullPath)
		if err != nil {
			return nil, nil, err
		}
		srcBuf = pdfBuf
	} else {
		imgData, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, nil, err
		}
		imgBuf := bytes.NewBuffer(imgData)
		srcBuf = imgBuf
	}

	image, err := imaging.Decode(srcBuf, imaging.AutoOrientation(true))
	if err != nil {
		return nil, nil, err
	}
	thumbImg := imaging.Resize(image, 144, 0, imaging.Lanczos)
	var buf bytes.Buffer
	err = imaging.Encode(&buf, thumbImg, imaging.PNG)
	if err != nil {
		return nil, nil, err
	}
	if d.ThumbCacheFolder != "" {
		err = os.WriteFile(d.thumbCachePath(fullPath), buf.Bytes(), 0o666)
		if err != nil {
			return nil, nil, err
		}
	}
	return &buf, nil, nil
}

type DirectoryMap struct {
	root string
	data sync.Map
}

type DirectoryNode struct {
	fileSum      int64
	directorySum int64
	children     []string
}

type DirectoryTask struct {
	path  string
	cache *DirectoryTaskCache
}

type DirectoryTaskCache struct {
	fileSum  int64
	children []string
}

func (m *DirectoryMap) Has(path string) bool {
	_, ok := m.data.Load(path)

	return ok
}

func (m *DirectoryMap) Get(path string) (*DirectoryNode, bool) {
	value, ok := m.data.Load(path)
	if !ok {
		return &DirectoryNode{}, false
	}

	node, ok := value.(*DirectoryNode)
	if !ok {
		return &DirectoryNode{}, false
	}

	return node, true
}

func (m *DirectoryMap) Set(path string, node *DirectoryNode) {
	m.data.Store(path, node)
}

func (m *DirectoryMap) Delete(path string) {
	m.data.Delete(path)
}

func (m *DirectoryMap) Clear() {
	m.data.Clear()
}

func (m *DirectoryMap) RecalculateDirSize() error {
	m.Clear()
	if m.root == "" {
		return fmt.Errorf("root path is not set")
	}

	size, err := m.CalculateDirSize(m.root)
	if err != nil {
		return err
	}

	if node, ok := m.Get(m.root); ok {
		node.fileSum = size
		node.directorySum = size
	}

	return nil
}

func (m *DirectoryMap) CalculateDirSize(dirname string) (int64, error) {
	stack := []DirectoryTask{
		{path: dirname},
	}

	for len(stack) > 0 {
		task := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if task.cache != nil {
			directorySum := int64(0)

			for _, filename := range task.cache.children {
				child, ok := m.Get(filepath.Join(task.path, filename))
				if !ok {
					return 0, fmt.Errorf("child node not found")
				}
				directorySum += child.fileSum + child.directorySum
			}

			m.Set(task.path, &DirectoryNode{
				fileSum:      task.cache.fileSum,
				directorySum: directorySum,
				children:     task.cache.children,
			})

			continue
		}

		files, err := readDir(task.path)
		if err != nil {
			return 0, err
		}

		fileSum := int64(0)
		directorySum := int64(0)

		children := []string{}
		queue := []DirectoryTask{}

		for _, f := range files {
			fullpath := filepath.Join(task.path, f.Name())
			isFolder := f.IsDir() || isSymlinkDir(f, fullpath)

			if isFolder {
				if node, ok := m.Get(fullpath); ok {
					directorySum += node.fileSum + node.directorySum
				} else {
					queue = append(queue, DirectoryTask{
						path: fullpath,
					})
				}

				children = append(children, f.Name())
			} else {
				fileSum += f.Size()
			}
		}

		if len(queue) > 0 {
			stack = append(stack, DirectoryTask{
				path: task.path,
				cache: &DirectoryTaskCache{
					fileSum:  fileSum,
					children: children,
				},
			})

			stack = append(stack, queue...)

			continue
		}

		m.Set(task.path, &DirectoryNode{
			fileSum:      fileSum,
			directorySum: directorySum,
			children:     children,
		})
	}

	if node, ok := m.Get(dirname); ok {
		return node.fileSum + node.directorySum, nil
	}

	return 0, nil
}

func (m *DirectoryMap) UpdateDirSize(dirname string) (int64, error) {
	node, ok := m.Get(dirname)
	if !ok {
		return 0, fmt.Errorf("directory node not found")
	}

	files, err := readDir(dirname)
	if err != nil {
		return 0, err
	}
	fileSum := int64(0)
	directorySum := int64(0)

	children := []string{}

	for _, f := range files {
		fullpath := filepath.Join(dirname, f.Name())
		isFolder := f.IsDir() || isSymlinkDir(f, fullpath)

		if isFolder {
			if node, ok := m.Get(fullpath); ok {
				directorySum += node.fileSum + node.directorySum
			} else {
				value, err := m.CalculateDirSize(fullpath)
				if err != nil {
					return 0, err
				}
				directorySum += value
			}

			children = append(children, f.Name())
		} else {
			fileSum += f.Size()
		}
	}

	for _, c := range node.children {
		if !slices.Contains(children, c) {
			m.DeleteDirNode(filepath.Join(dirname, c))
		}
	}

	node.fileSum = fileSum
	node.directorySum = directorySum
	node.children = children

	return fileSum + directorySum, nil
}

func (m *DirectoryMap) UpdateDirParents(dirname string) error {
	parentPath := filepath.Dir(dirname)
	for parentPath != m.root && !strings.HasPrefix(m.root, parentPath) {
		if node, ok := m.Get(parentPath); ok {
			directorySum := int64(0)

			for _, c := range node.children {
				child, ok := m.Get(filepath.Join(parentPath, c))
				if !ok {
					return fmt.Errorf("child node not found")
				}
				directorySum += child.fileSum + child.directorySum
			}

			node.directorySum = directorySum
		}

		parentPath = filepath.Dir(parentPath)
	}

	return nil
}

func (m *DirectoryMap) DeleteDirNode(dirname string) error {
	stack := []string{dirname}

	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if node, ok := m.Get(current); ok {
			for _, filename := range node.children {
				stack = append(stack, filepath.Join(current, filename))
			}

			m.Delete(current)
		}
	}

	return nil
}

func (d *Local) copyForMove(srcPath, dstPath string) error {
	info, err := os.Lstat(srcPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeDevice != 0 {
		return errors.New("cannot copy a device")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return d.copySymlinkForMove(srcPath, dstPath)
	}
	if info.Mode()&os.ModeNamedPipe != 0 {
		if err = copyNamedPipe(dstPath, info.Mode(), os.FileMode(d.mkdirPerm)); err != nil {
			return err
		}
		// Some platforms skip named pipes, so keep the source when nothing was created.
		_, err = os.Lstat(dstPath)
		return err
	}
	if !info.IsDir() {
		if err = utils.CopyFile(srcPath, dstPath); err != nil {
			return err
		}
		preserveModTime(dstPath, info)
		return nil
	}

	if err = os.MkdirAll(dstPath, os.FileMode(d.mkdirPerm)); err != nil {
		return err
	}
	files, err := readDir(srcPath)
	if err != nil {
		return err
	}
	for _, file := range files {
		if err = d.copyForMove(filepath.Join(srcPath, file.Name()), filepath.Join(dstPath, file.Name())); err != nil {
			return err
		}
	}
	if err = os.Chmod(dstPath, info.Mode()); err != nil {
		return err
	}
	preserveModTime(dstPath, info)
	return nil
}

func preserveModTime(dstPath string, info os.FileInfo) {
	if err := os.Chtimes(dstPath, info.ModTime(), info.ModTime()); err != nil {
		log.Errorf("[local] failed to change time of %s: %s", dstPath, err)
	}
}

func (d *Local) copySymlinkForMove(srcPath, dstPath string) error {
	linkOrig, err := os.Readlink(srcPath)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(dstPath), os.FileMode(d.mkdirPerm)); err != nil {
		return err
	}
	return os.Symlink(linkOrig, dstPath)
}

func (d *Local) tryCopy(srcPath, dstPath string, info os.FileInfo) error {
	if info.Mode()&os.ModeDevice != 0 {
		return errors.New("cannot copy a device")
	} else if info.Mode()&os.ModeSymlink != 0 {
		return d.copySymlink(srcPath, dstPath)
	} else if info.Mode()&os.ModeNamedPipe != 0 {
		return copyNamedPipe(dstPath, info.Mode(), os.FileMode(d.mkdirPerm))
	} else if info.IsDir() {
		return d.recurAndTryCopy(srcPath, dstPath)
	} else {
		return tryReflinkCopy(srcPath, dstPath)
	}
}

func (d *Local) copySymlink(srcPath, dstPath string) error {
	linkOrig, err := os.Readlink(srcPath)
	if err != nil {
		return err
	}
	dstDir := filepath.Dir(dstPath)
	if !filepath.IsAbs(linkOrig) {
		srcDir := filepath.Dir(srcPath)
		rel, err := filepath.Rel(dstDir, srcDir)
		if err != nil {
			rel, err = filepath.Abs(srcDir)
		}
		if err != nil {
			return err
		}
		linkOrig = filepath.Clean(filepath.Join(rel, linkOrig))
	}
	err = os.MkdirAll(dstDir, os.FileMode(d.mkdirPerm))
	if err != nil {
		return err
	}
	return os.Symlink(linkOrig, dstPath)
}

func (d *Local) recurAndTryCopy(srcPath, dstPath string) error {
	err := os.MkdirAll(dstPath, os.FileMode(d.mkdirPerm))
	if err != nil {
		return err
	}
	files, err := readDir(srcPath)
	if err != nil {
		return err
	}
	for _, f := range files {
		if !f.IsDir() {
			sp := filepath.Join(srcPath, f.Name())
			dp := filepath.Join(dstPath, f.Name())
			if err = d.tryCopy(sp, dp, f); err != nil {
				return err
			}
		}
	}
	for _, f := range files {
		if f.IsDir() {
			sp := filepath.Join(srcPath, f.Name())
			dp := filepath.Join(dstPath, f.Name())
			if err = d.recurAndTryCopy(sp, dp); err != nil {
				return err
			}
		}
	}
	return nil
}

func tryReflinkCopy(srcPath, dstPath string) error {
	err := reflink.Always(srcPath, dstPath)
	if errors.Is(err, reflink.ErrReflinkUnsupported) || errors.Is(err, reflink.ErrReflinkFailed) || isCrossDeviceError(err) {
		return errs.NotImplement
	}
	return err
}
