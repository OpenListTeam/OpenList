package handles

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	stdpath "path"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/offline_download/tool"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/torrent"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	hash_extend "github.com/OpenListTeam/OpenList/v4/pkg/utils/hash"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
)

// seedRapidUploaderFor probes a storage driver for the generic
// driver.SeedRapidUploader capability. It returns nil when the driver does not
// support hash-driven rapid upload (秒传/CAS).
func seedRapidUploaderFor(storage driver.Driver) driver.SeedRapidUploader {
	if storage == nil {
		return nil
	}
	if u, ok := storage.(driver.SeedRapidUploader); ok {
		return u
	}
	return nil
}

// buildSeedRapidUploadRequest converts a parsed torrent's CAS metadata into a
// driver.SeedRapidUploadRequest. open lazily provides the file content and may
// be nil when no content source is available.
func buildSeedRapidUploadRequest(t *torrent.Torrent, open func() (model.FileStreamer, error)) *driver.SeedRapidUploadRequest {
	if t == nil {
		return nil
	}

	wholeHashes := make(map[*utils.HashType]string)
	req := &driver.SeedRapidUploadRequest{
		Name: t.Info.Name,
		Size: t.GetTotalSize(),
		Open: open,
	}

	if t.CAS != nil {
		req.SliceSize = t.CAS.SliceSize
		req.SliceMD5s = t.CAS.SliceMD5s
		if t.CAS.FileMD5 != "" {
			wholeHashes[utils.MD5] = strings.ToUpper(t.CAS.FileMD5)
		}
	}

	// 从种子文件的哈希矩阵补充整文件与分片哈希。
	//
	// 秒传请求一次只描述一个文件：req.Size / 哈希都必须属于同一个对象。
	// 多文件 torrent 的哈希属于不同文件，若取 Files[0] 而 Size 取总大小，
	// 会向云端提交一个大小与哈希互相矛盾的对象。这里显式拒绝，由调用方
	// 拆成单文件种子后逐个处理（saveSeedFilesToPath 正是这样做的）。
	if t.OpenList != nil {
		if len(t.OpenList.Files) > 1 {
			return nil
		}
		if req.SliceSize == 0 {
			req.SliceSize = t.OpenList.PieceSize
		}
		if len(t.OpenList.Files) == 1 {
			sf := t.OpenList.Files[0]
			if sf.Size > 0 && sf.Size != t.GetTotalSize() {
				return nil
			}
			if sf.Hashes.MD5 != "" {
				wholeHashes[utils.MD5] = strings.ToUpper(sf.Hashes.MD5)
			}
			if sf.Hashes.SHA1 != "" {
				wholeHashes[utils.SHA1] = strings.ToUpper(sf.Hashes.SHA1)
			}
			if sf.Hashes.SHA256 != "" {
				wholeHashes[utils.SHA256] = strings.ToUpper(sf.Hashes.SHA256)
			}
			if sf.Hashes.GCID != "" {
				wholeHashes[hash_extend.GCID] = strings.ToUpper(sf.Hashes.GCID)
			}
			if sf.Hashes.Pieces != nil {
				if len(req.SliceMD5s) == 0 && len(sf.Hashes.Pieces.MD5) > 0 {
					req.SliceMD5s = sf.Hashes.Pieces.MD5
				}
				if len(sf.Hashes.Pieces.SHA1) > 0 {
					req.SliceSHA1s = sf.Hashes.Pieces.SHA1
				}
			}
		}
	}

	req.Whole = &utils.HashInfo{}
	*req.Whole = utils.NewHashInfoByMap(wholeHashes)
	return req
}

// buildSeedFileRapidUploadRequest builds a rapid-upload request for exactly one
// seed file, straight from the seed's hash matrix.
//
// It must not go through a torrent container: EncodeSeed(format="torrent")
// requires SHA-1 piece hashes, which CAS seeds (MD5 + slice MD5s) never carry,
// so the old round trip rejected every 189-style 秒传 before any request was
// sent. Reading the seed file directly also keeps the drive's own slice size
// and legacy slice digest intact.
//
// open lazily provides the file content and may be nil.
func buildSeedFileRapidUploadRequest(seed *torrent.Seed, file torrent.SeedFile, open func() (model.FileStreamer, error)) *driver.SeedRapidUploadRequest {
	if seed == nil || file.Size < 0 {
		return nil
	}
	name := stdpath.Base(file.Path)
	if name == "" || name == "." || name == ".." {
		return nil
	}
	wholeHashes := make(map[*utils.HashType]string)
	if file.Hashes.MD5 != "" {
		wholeHashes[utils.MD5] = strings.ToUpper(file.Hashes.MD5)
	}
	if file.Hashes.SHA1 != "" {
		wholeHashes[utils.SHA1] = strings.ToUpper(file.Hashes.SHA1)
	}
	if file.Hashes.SHA256 != "" {
		wholeHashes[utils.SHA256] = strings.ToUpper(file.Hashes.SHA256)
	}
	if file.Hashes.GCID != "" {
		wholeHashes[hash_extend.GCID] = strings.ToUpper(file.Hashes.GCID)
	}
	// 189 的分片大小由文件大小唯一决定，seed.PieceSize 只在其它云盘才有效
	sliceSize := seed.PieceSize
	if file.CASCloud == "" || file.CASCloud == torrent.Cloud189 {
		sliceSize = torrent.CASSliceSize(file.Size)
	}
	req := &driver.SeedRapidUploadRequest{
		Name:      name,
		Size:      file.Size,
		SliceSize: sliceSize,
		SliceMD5:  strings.ToUpper(file.CASSliceMD5),
		Open:      open,
	}
	if file.Hashes.Pieces != nil {
		req.SliceMD5s = file.Hashes.Pieces.MD5
		req.SliceSHA1s = file.Hashes.Pieces.SHA1
	}
	req.Whole = &utils.HashInfo{}
	*req.Whole = utils.NewHashInfoByMap(wholeHashes)
	return req
}

// seedRapidUploadBlocker returns why rapid upload must be skipped for this seed
// file ("" means it may be attempted).
//
// 种子可以描述任意文件，包括另一个种子容器：拿 .cas 再生成 .cas 时，载荷里的
// name 就是 .cas 自己。这类种子秒传上去只会在目标目录再造一个同名 .cas，
// 看起来像「秒传成功但只有一个 cas 文件」，所以先拦下来。
func seedRapidUploadBlocker(file torrent.SeedFile) string {
	name := stdpath.Base(file.Path)
	if !fs.IsSeedContainerName(name) {
		return ""
	}
	return fmt.Sprintf("this seed describes a seed file itself (%s), not the content inside it; use the seed that describes the target file", name)
}

// seedFileSupportsRapidUpload reports whether a seed file carries enough hash
// metadata for the given rapid-upload driver to attempt an instant upload.
func seedFileSupportsRapidUpload(uploader driver.SeedRapidUploader, file torrent.SeedFile) bool {
	if uploader == nil {
		return false
	}
	hasMD5 := file.Hashes.MD5 != ""
	hasSHA1 := file.Hashes.SHA1 != ""
	for _, ht := range uploader.RapidHashAlgos() {
		switch ht.Name {
		case utils.MD5.Name:
			if hasMD5 {
				return true
			}
		case utils.SHA1.Name:
			if hasSHA1 {
				return true
			}
		}
	}
	return false
}

// maxTorrentBase64Len is the max allowed Base64-encoded torrent size (~10MB decoded)
const maxTorrentBase64Len = 14 * 1024 * 1024

// maxTorrentGenFileSize is the max file size allowed for synchronous torrent generation (1GB)
const maxTorrentGenFileSize = 1 * 1024 * 1024 * 1024

// maxSeedSourceRedirects bounds how many redirects a seed source fetch may follow.
const maxSeedSourceRedirects = 3

// seedSourceHTTPClient fetches seed sources without any credentials.
//
// Seed sources are deliberately anonymous: a direct link (/d/) or share link
// (/sd/) embedded in a seed must stay usable from another instance that has no
// knowledge of this instance's session, so no Authorization header, cookie or
// signing query is ever attached here.
//
// The only guarantee we must hold is that the request cannot be used to reach
// an arbitrary internal endpoint. firstUsableSeedSource/validateSeedSource only
// pin the *initial* host, so every redirect hop is re-validated against the
// configured site with the exact same rule. Without this, a benign-looking
// source could 302 to a metadata/IPC endpoint and turn seed fetching into SSRF.
var seedSourceHTTPClient = &http.Client{
	Timeout: 5 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxSeedSourceRedirects {
			return fmt.Errorf("too many seed source redirects (max %d)", maxSeedSourceRedirects)
		}
		if err := validateSeedHost(req.URL); err != nil {
			return fmt.Errorf("seed source redirect rejected: %w", err)
		}
		// Redirects must not silently drop to a weaker scheme.
		if origin := via[0].URL.Scheme; !strings.EqualFold(req.URL.Scheme, origin) {
			return fmt.Errorf("seed source redirect must not switch scheme: %s -> %s", origin, req.URL.Scheme)
		}
		return nil
	},
}

// seedSiteURLProvider supplies the configured seed_site_url. It is a variable so
// tests can exercise the validation rules without a settings database; the
// production value reads the setting on every call so config changes apply
// without a restart.
var seedSiteURLProvider = func() string {
	return setting.GetStr(conf.SeedSiteURL)
}

// seedSiteConfig returns the parsed seed_site_url, or an error when it is unset
// or malformed. All seed source validation is relative to this origin.
func seedSiteConfig() (*url.URL, error) {
	configured := strings.TrimSpace(seedSiteURLProvider())
	if configured == "" {
		return nil, fmt.Errorf("seed_site_url is not configured")
	}
	site, err := url.Parse(configured)
	if err != nil {
		return nil, fmt.Errorf("failed to parse seed_site_url: %w", err)
	}
	if site.Scheme == "" || site.Hostname() == "" {
		return nil, fmt.Errorf("seed_site_url is missing scheme or host")
	}
	return site, nil
}

// sameSeedHost reports whether two URLs point at the same site.
//
// Comparison is on hostname plus the *effective* port (80/443 for http/https),
// not on url.URL.Host: a configured "https://pan.example.com" and an embedded
// "https://pan.example.com:443/..." are the same origin, and treating them as
// different silently drops otherwise valid sources.
func sameSeedHost(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// validateSeedHost checks that a seed source URL belongs to the configured site
// and carries no embedded credentials. It is shared by the pre-flight
// validation and by the redirect guard, so both enforce identical rules.
func validateSeedHost(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("empty URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("seed source must not carry user credentials")
	}
	site, err := seedSiteConfig()
	if err != nil {
		return err
	}
	if !sameSeedHost(u, site) {
		return fmt.Errorf("seed source host %q does not match the configured site %q", u.Host, site.Host)
	}
	return nil
}

// validateParsedTorrent checks that basic torrent invariants hold.
func validateParsedTorrent(t *torrent.Torrent) error {
	if len(t.Info.Pieces)%20 != 0 {
		return fmt.Errorf("invalid torrent pieces: length must be a multiple of 20")
	}
	return nil
}

// ParseTorrentReq 解析 torrent 文件请求
type ParseTorrentReq struct {
	// TorrentData Base64 编码的 torrent 文件内容
	TorrentData string `json:"torrent_data" binding:"required"`
}

// ParseTorrentResp 解析 torrent 文件响应
type ParseTorrentResp struct {
	// Name 种子名称
	Name string `json:"name"`
	// TotalSize 总大小
	TotalSize int64 `json:"total_size"`
	// PieceLength 分片大小
	PieceLength int64 `json:"piece_length"`
	// PieceCount 分片数量
	PieceCount int `json:"piece_count"`
	// InfoHash info_hash（十六进制）
	InfoHash string `json:"info_hash"`
	// Files 文件列表（多文件模式）
	Files []TorrentFileInfo `json:"files"`
	// HasCAS 是否包含 CAS 扩展信息
	HasCAS bool `json:"has_cas"`
	// CAS CAS 扩展信息
	CAS *CASInfoResp `json:"cas,omitempty"`
}

// TorrentFileInfo torrent 中的文件信息
type TorrentFileInfo struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// CASInfoResp CAS 信息响应
type CASInfoResp struct {
	FileMD5   string `json:"file_md5"`
	SliceMD5  string `json:"slice_md5"`
	SliceSize int64  `json:"slice_size"`
	Cloud     string `json:"cloud"`
}

// ParseTorrent 解析 torrent 文件，返回文件列表等信息
func ParseTorrent(c *gin.Context) {
	var req ParseTorrentReq
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}

	// 限制 Base64 输入大小（最大 ~10MB decoded）
	if len(req.TorrentData) > maxTorrentBase64Len {
		common.ErrorResp(c, fmt.Errorf("torrent data is too large (max 10MB)"), 400)
		return
	}

	// Base64 解码
	torrentData, err := base64.StdEncoding.DecodeString(req.TorrentData)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("invalid base64 data: %w", err), 400)
		return
	}

	// 解析 torrent
	t, err := torrent.Decode(torrentData)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to parse torrent: %w", err), 400)
		return
	}
	if err := validateParsedTorrent(t); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}

	resp := ParseTorrentResp{
		Name:        t.Info.Name,
		TotalSize:   t.GetTotalSize(),
		PieceLength: t.Info.PieceLength,
		PieceCount:  len(t.Info.Pieces) / 20,
		InfoHash:    t.GetInfoHashHex(),
		HasCAS:      t.HasCASInfo(),
	}

	// 文件列表
	if len(t.Info.Files) > 0 {
		resp.Files = make([]TorrentFileInfo, 0, len(t.Info.Files))
		for _, f := range t.Info.Files {
			resp.Files = append(resp.Files, TorrentFileInfo{
				Path: strings.Join(f.Path, "/"),
				Size: f.Length,
			})
		}
	} else {
		// 单文件模式
		resp.Files = []TorrentFileInfo{
			{Path: t.Info.Name, Size: t.Info.Length},
		}
	}

	// CAS 信息
	if t.HasCASInfo() {
		resp.CAS = &CASInfoResp{
			FileMD5:   t.CAS.FileMD5,
			SliceMD5:  t.CAS.SliceMD5,
			SliceSize: t.CAS.SliceSize,
			Cloud:     t.CAS.Cloud,
		}
	}

	common.SuccessResp(c, resp)
}

// TorrentRapidUploadReq 从 torrent 秒传请求
type TorrentRapidUploadReq struct {
	// TorrentData Base64 编码的 torrent 文件内容
	TorrentData string `json:"torrent_data" binding:"required"`
	// Path 目标路径
	Path string `json:"path" binding:"required"`
}

// TorrentRapidUpload 从 torrent 文件中提取 CAS 信息尝试秒传到天翼云
func TorrentRapidUpload(c *gin.Context) {
	user := c.Request.Context().Value(conf.UserKey).(*model.User)

	var req TorrentRapidUploadReq
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}

	reqPath, err := user.JoinPath(req.Path)
	if err != nil {
		common.ErrorResp(c, err, 403)
		return
	}

	// 检查权限
	meta, err := op.GetNearestMeta(reqPath)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		common.ErrorResp(c, err, 500, true)
		return
	}
	if (!user.CanWriteContent() && !common.CanWriteContentBypassUserPerms(meta, reqPath)) || !common.CanWrite(user, meta, reqPath) {
		common.ErrorResp(c, errs.PermissionDenied, 403)
		return
	}
	if len(req.TorrentData) > maxTorrentBase64Len {
		common.ErrorStrResp(c, "torrent data exceeds the maximum size", 413)
		return
	}

	// Base64 解码
	torrentData, err := base64.StdEncoding.DecodeString(req.TorrentData)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("invalid base64 data: %w", err), 400)
		return
	}

	// 解析 torrent
	t, err := torrent.Decode(torrentData)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to parse torrent: %w", err), 400)
		return
	}

	if !t.HasCASInfo() {
		common.ErrorResp(c, fmt.Errorf("torrent has no CAS metadata, rapid upload is not possible"), 400)
		return
	}

	// 获取目标存储
	storage, dstDirActualPath, err := op.GetStorageAndActualPath(reqPath)
	if err != nil {
		common.ErrorResp(c, err, 500)
		return
	}

	// 获取目标目录对象
	dstDir, err := op.Get(c.Request.Context(), storage, dstDirActualPath)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to get the destination folder: %w", err), 500)
		return
	}
	if !dstDir.IsDir() {
		common.ErrorResp(c, errs.NotFolder, 400)
		return
	}

	// 探测目标驱动是否支持通用 CAS 秒传
	rapid, ok := storage.(driver.SeedRapidUploader)
	if !ok {
		common.ErrorResp(c, fmt.Errorf("target driver %s does not support hash-based rapid upload (CAS)", storage.GetStorage().Driver), 400)
		return
	}

	// 尝试秒传
	// 注意：overwrite 刻意固定为 true。秒传本身就是「把已存在的云端数据
	// 挂载到目标目录」，语义上等价于覆盖，放开成用户可选没有实际意义。
	rapidReq := buildSeedRapidUploadRequest(t, nil)
	if rapidReq == nil {
		common.ErrorResp(c, fmt.Errorf("this seed cannot be used for rapid upload: only a single file whose size matches its hashes is supported"), 400)
		return
	}
	// 秒传是同步接口，同时挂一个展示用任务，任务列表里能看到进行中的状态
	progress := fs.NewSeedSaveTask(c.Request.Context(), user, "rapid upload "+rapidReq.Name)
	progress.Report(0, 1, rapidReq.Name, "rapid uploading")
	obj, err := rapid.RapidUploadByHashes(progress.Ctx(), dstDir, rapidReq, true)
	if cancelErr := progress.Ctx().Err(); cancelErr != nil {
		err = cancelErr
	}
	if err != nil {
		progress.Finish(err)
		common.ErrorResp(c, fmt.Errorf("rapid upload failed: %w", err), 400)
		return
	}
	progress.Report(1, 1, obj.GetName(), "rapid upload done")
	progress.Finish(nil)

	common.SuccessResp(c, gin.H{
		"message":   "rapid upload succeeded",
		"file_name": obj.GetName(),
		"file_size": obj.GetSize(),
	})
}

// UploadTorrentAndParse 通过文件上传方式解析 torrent
func UploadTorrentAndParse(c *gin.Context) {
	file, err := c.FormFile("torrent")
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to read the uploaded file: %w", err), 400)
		return
	}

	// 限制文件大小（最大 10MB）
	if file.Size > 10*1024*1024 {
		common.ErrorResp(c, fmt.Errorf("torrent file is too large (max 10MB)"), 400)
		return
	}

	f, err := file.Open()
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to open the file: %w", err), 500)
		return
	}
	defer f.Close()

	torrentData, err := io.ReadAll(f)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to read the file: %w", err), 500)
		return
	}

	// 解析 torrent
	t, err := torrent.Decode(torrentData)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to parse torrent: %w", err), 400)
		return
	}
	if err := validateParsedTorrent(t); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}

	resp := ParseTorrentResp{
		Name:        t.Info.Name,
		TotalSize:   t.GetTotalSize(),
		PieceLength: t.Info.PieceLength,
		PieceCount:  len(t.Info.Pieces) / 20,
		InfoHash:    t.GetInfoHashHex(),
		HasCAS:      t.HasCASInfo(),
	}

	// 文件列表
	if len(t.Info.Files) > 0 {
		resp.Files = make([]TorrentFileInfo, 0, len(t.Info.Files))
		for _, f := range t.Info.Files {
			resp.Files = append(resp.Files, TorrentFileInfo{
				Path: strings.Join(f.Path, "/"),
				Size: f.Length,
			})
		}
	} else {
		resp.Files = []TorrentFileInfo{
			{Path: t.Info.Name, Size: t.Info.Length},
		}
	}

	// CAS 信息
	if t.HasCASInfo() {
		resp.CAS = &CASInfoResp{
			FileMD5:   t.CAS.FileMD5,
			SliceMD5:  t.CAS.SliceMD5,
			SliceSize: t.CAS.SliceSize,
			Cloud:     t.CAS.Cloud,
		}
	}

	// 同时返回 Base64 编码的 torrent 数据，方便后续使用
	common.SuccessResp(c, gin.H{
		"info":         resp,
		"torrent_data": base64.StdEncoding.EncodeToString(torrentData),
	})
}

// GenerateTorrentReq 为指定路径的文件生成 torrent 请求
type GenerateTorrentReq struct {
	// Path 文件在 OpenList 中的路径
	Path string `json:"path" binding:"required"`
	// WithCAS 是否注入 CAS 扩展信息（仅天翼云需要）
	WithCAS bool `json:"with_cas"`
}

// GenerateTorrentForPath 为指定路径的文件生成 torrent
// 这是一个通用接口，适用于所有驱动
// 会获取文件内容计算哈希，然后生成 torrent
func GenerateTorrentForPath(c *gin.Context) {
	user := c.Request.Context().Value(conf.UserKey).(*model.User)

	var req GenerateTorrentReq
	if err := c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}

	reqPath, err := user.JoinPath(req.Path)
	if err != nil {
		common.ErrorResp(c, err, 403)
		return
	}

	// 检查读取权限
	meta, err := op.GetNearestMeta(reqPath)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		common.ErrorResp(c, err, 500, true)
		return
	}
	if !common.CanRead(user, meta, reqPath) {
		common.ErrorResp(c, errs.PermissionDenied, 403)
		return
	}

	// 获取存储和文件信息
	storage, actualPath, err := op.GetStorageAndActualPath(reqPath)
	if err != nil {
		common.ErrorResp(c, err, 500)
		return
	}

	// with_cas 需要目标驱动支持通用哈希秒传（CAS）
	if req.WithCAS {
		if _, ok := storage.(driver.SeedRapidUploader); !ok {
			common.ErrorResp(c, fmt.Errorf("driver %s does not support the CAS rapid-upload extension", storage.GetStorage().Driver), 400)
			return
		}
	}

	// 获取文件对象
	obj, err := op.Get(c.Request.Context(), storage, actualPath)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to get the file: %w", err), 500)
		return
	}
	if obj.IsDir() {
		common.ErrorResp(c, fmt.Errorf("generating a torrent for a folder is not supported"), 400)
		return
	}

	// 限制可生成 torrent 的文件大小
	if obj.GetSize() > maxTorrentGenFileSize {
		common.ErrorResp(c, fmt.Errorf("file is too large to generate a torrent (max 1GB)"), 400)
		return
	}

	// 获取文件下载链接
	link, _, err := op.StreamLink(c.Request.Context(), storage, actualPath, model.LinkArgs{})
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to get the file link: %w", err), 500)
		return
	}
	defer link.Close()

	// 通过 RangeReader 获取文件内容并计算哈希生成 torrent
	// 对于仅返回 URL（无 RangeReader）的驱动，GetRangeReaderFromLink 会退化为 HTTP Range 流式读取
	rangeReader, err := stream.GetRangeReaderFromLink(obj.GetSize(), link)
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("storage cannot stream, torrent generation failed: %w", err), 400)
		return
	}

	// 读取整个文件
	rc, err := stream.NewResumableReader(c.Request.Context(), rangeReader, obj.GetSize())
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to read the file: %w", err), 500)
		return
	}
	defer rc.Close()

	var torrentData []byte
	if req.WithCAS {
		torrentData, err = torrent.GenerateFromReaderWithCAS(rc, obj.GetName(), obj.GetSize(), torrent.DefaultPieceSize)
	} else {
		torrentData, err = torrent.GenerateFromReader(rc, obj.GetName(), obj.GetSize(), torrent.DefaultPieceSize)
	}
	if err != nil {
		common.ErrorResp(c, fmt.Errorf("failed to generate torrent: %w", err), 500)
		return
	}

	// 解析生成的 torrent 获取 info_hash
	t, _ := torrent.Decode(torrentData)
	var infoHash string
	if t != nil {
		infoHash = t.GetInfoHashHex()
	}

	common.SuccessResp(c, gin.H{
		"torrent_data": base64.StdEncoding.EncodeToString(torrentData),
		"info_hash":    infoHash,
		"file_name":    obj.GetName() + ".torrent",
		"size":         len(torrentData),
		"with_cas":     req.WithCAS,
	})
}

// SeedDataReq carries a bounded base64-encoded seed document.
// SeedData is intentionally NOT bound with `required` here: some requests that
// embed SeedDataReq (e.g. SeedCapabilityReq preflight) accept `paths` instead of
// `seed_data`. Required-ness is enforced inside decodeSeedData for the handlers
// that actually consume a seed document.
type SeedDataReq struct {
	SeedData string `json:"seed_data"`
	Format   string `json:"format"`
	FileName string `json:"file_name"`
}

// SeedConvertReq requests a container conversion without changing metadata.
type SeedConvertReq struct {
	SeedDataReq
	TargetFormat string `json:"target_format"`
	// Formats 支持一次转换到多个格式；为空时回落到 TargetFormat / Format。
	Formats []string `json:"formats"`
	Path    string   `json:"path"`
	// ComputeMissing 为 true 时，缺少的哈希会从 FileBasePath 下的实际文件重新计算，
	// 而不是直接返回「不可转换」。
	ComputeMissing bool `json:"compute_missing"`
	// FileBasePath 是种子内相对路径的根目录（VFS 路径）。
	FileBasePath string `json:"file_base_path"`
	// Comment 非 nil 时覆盖种子的整体注释（转换时一并保存）。
	Comment       *string         `json:"comment"`
	SelectedFiles []int           `json:"selected_files"`
	HashMatrix    *SeedHashMatrix `json:"hash_matrix"`
}

// SeedHashSelection controls whole-file and piece hash inclusion.
type SeedHashSelection struct {
	Whole  bool `json:"whole"`
	Pieces bool `json:"pieces"`
}

// SeedHashMatrix controls the optional hash metadata stored in a seed.
type SeedHashMatrix struct {
	MD5    SeedHashSelection `json:"md5"`
	SHA1   SeedHashSelection `json:"sha1"`
	SHA256 SeedHashSelection `json:"sha256"`
}

// SeedGenerateReq generates one or more seed containers for existing files.
type SeedGenerateReq struct {
	Paths        []string              `json:"paths" binding:"required"`
	Format       string                `json:"format"`
	Formats      []string              `json:"formats"`
	Name         string                `json:"name"`
	Comment      string                `json:"comment"`
	FileComments map[string]string     `json:"file_comments"`
	HashMatrix   SeedHashMatrix        `json:"hash_matrix"`
	PieceSize    int64                 `json:"piece_size"`
	Trackers     []string              `json:"trackers"`
	Channels     []torrent.SeedChannel `json:"channels"`
	OutputPath   string                `json:"output_path"`
	SavePath     string                `json:"save_path"`
	// PreserveStructure 目录展开后保留目录结构；默认 false（拍平成文件名）
	PreserveStructure bool `json:"preserve_structure"`
	// Split 每个文件生成一个种子；默认 false（全部合并成一个）
	Split               bool     `json:"split"`
	IncludeShare        bool     `json:"include_share"`
	IncludeDirectSource bool     `json:"include_direct_source"`
	ShareFiles          []string `json:"share_files"`
	DirectFiles         []string `json:"direct_files"`
}

// SeedCapabilityReq supports source preflight and destination import planning.
type SeedCapabilityReq struct {
	SeedDataReq
	Paths    []string `json:"paths"`
	Path     string   `json:"path"`
	Override string   `json:"policy"`
}

// SeedUpdateChannelsReq replaces only public channel metadata.
type SeedUpdateChannelsReq struct {
	SeedDataReq
	Channels []torrent.SeedChannel `json:"channels"`
}

// SeedRecalcFile maps one seed file to a server-side path for re-hashing.
type SeedRecalcFile struct {
	Path       string `json:"path"`        // seed file relative path
	SourcePath string `json:"source_path"` // server-side readable file path
}

// SeedUpdateReq edits metadata and optionally recalculates hashes.
type SeedUpdateReq struct {
	SeedDataReq
	Comment      *string                         `json:"comment"`
	Trackers     []string                        `json:"trackers"`
	Channels     []torrent.SeedChannel           `json:"channels"`
	FileComments map[string]string               `json:"file_comments"`
	FileSources  map[string][]torrent.SeedSource `json:"file_sources"`
	RemoveFiles  []string                        `json:"remove_files"`
	Recalculate  bool                            `json:"recalculate"`
	RecalcFiles  []SeedRecalcFile                `json:"recalc_files"`
	HashMatrix   SeedHashMatrix                  `json:"hash_matrix"`
	PieceSize    int64                           `json:"piece_size"`
	OutputPath   string                          `json:"output_path"`
	SavePath     string                          `json:"save_path"`
	Options      map[string]any                  `json:"options"`
}

// SeedQuickSaveReq imports selected seed files using rapid upload or an existing source URL.
type SeedQuickSaveReq struct {
	SeedDataReq
	Path          string         `json:"path" binding:"required"`
	Files         []string       `json:"files"`
	SelectedFiles []int          `json:"selected_files"`
	Tool          string         `json:"tool"`
	DeletePolicy  string         `json:"delete_policy"`
	Overwrite     bool           `json:"overwrite"`
	TransitPath   string         `json:"transit_path"`
	UpdateChannel bool           `json:"update_channel"`
	Options       map[string]any `json:"options"`
}

func decodeSeedData(req SeedDataReq) ([]byte, *torrent.Seed, string, error) {
	if strings.TrimSpace(req.SeedData) == "" {
		return nil, nil, "", fmt.Errorf("seed_data is required")
	}
	if len(req.SeedData) > maxTorrentBase64Len {
		return nil, nil, "", fmt.Errorf("seed data is too large")
	}
	data, err := base64.StdEncoding.DecodeString(req.SeedData)
	if err != nil {
		return nil, nil, "", fmt.Errorf("invalid base64 seed data: %w", err)
	}
	format := strings.ToLower(strings.TrimPrefix(req.Format, "."))
	if format == "" {
		format = torrent.DetectFormat(req.FileName, data)
	}
	seed, err := torrent.DecodeSeed(data, format, torrent.DefaultParseLimits())
	if err != nil {
		return nil, nil, "", err
	}
	return data, seed, format, nil
}

// ParseSeed parses OSS, torrent or CAS data into one preview contract.
func ParseSeed(c *gin.Context) {
	var req SeedDataReq
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	_, seed, format, err := decodeSeedData(req)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	hasSource := false
	hasRapidHashes := false
	for _, file := range seed.Files {
		hasSource = hasSource || firstUsableSeedSource(file) != ""
		hasRapidHashes = hasRapidHashes || file.Hashes.MD5 != "" || file.Hashes.SHA1 != "" || file.Hashes.SHA256 != ""
	}
	common.SuccessResp(c, gin.H{
		"format":      format,
		"seed":        seed,
		"files":       seed.Files,
		"total_size":  seedTotalSize(seed),
		"diagnostics": seedDiagnostics(seed),
		"conversions": seedConversionStates(seed, format),
		"capabilities": gin.H{
			"rapid_upload": hasRapidHashes, "offline_download": hasSource || format == "torrent",
			"transfer": hasSource, "convert": true, "edit": true, "recalculate": true,
		},
		"direct_preview": len(seed.Files) == 1 && setting.GetBool(conf.SeedSingleDirectPreview),
	})
}

// UploadSeedAndParse parses a multipart seed upload with the same limits as JSON parsing.
func UploadSeedAndParse(c *gin.Context) {
	file, err := c.FormFile("seed")
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if file.Size < 0 || file.Size > torrent.DefaultMaxSeedSize {
		common.ErrorStrResp(c, "seed file is too large", 400)
		return
	}
	r, err := file.Open()
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, torrent.DefaultMaxSeedSize+1))
	if err != nil || int64(len(data)) > torrent.DefaultMaxSeedSize {
		common.ErrorStrResp(c, "failed to read bounded seed file", 400)
		return
	}
	format := torrent.DetectFormat(file.Filename, data)
	seed, err := torrent.DecodeSeed(data, format, torrent.DefaultParseLimits())
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	common.SuccessResp(c, gin.H{
		"format":      format,
		"seed":        seed,
		"seed_data":   base64.StdEncoding.EncodeToString(data),
		"diagnostics": seedDiagnostics(seed),
	})
}

// ConvertSeed converts between OSS, standard torrent+x-openlist and CAS containers.
//
// 支持一次转换到多个格式：逐个编码并写入目标目录，返回 artifacts。
// 只有一个目标格式时，响应仍保留原来的 format / data / seed_data / name / size / path 字段。
func ConvertSeed(c *gin.Context) {
	var req SeedConvertReq
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	rawData, seed, sourceFormat, err := decodeSeedData(req.SeedDataReq)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	targets := seedConvertTargets(req)
	if len(targets) == 0 {
		common.ErrorStrResp(c, "target format is required", 400)
		return
	}
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	source := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(sourceFormat), "."))
	selectionChanged, err := selectSeedConvertFiles(seed, req.SelectedFiles)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}

	// 预检：不补算且确实缺哈希时，保持原来的「可转换=false + 原因」响应
	for _, target := range targets {
		// 目标与源格式相同：本身已经是这个容器，直接复制原始数据，
		// 不参与「能否重新编码」的诊断（否则合法的 torrent 会被误判）
		if target == source && !selectionChanged && req.HashMatrix == nil {
			continue
		}
		if diags := torrent.DiagnoseConversion(seed, target); len(diags) > 0 && !req.ComputeMissing {
			common.SuccessResp(c, gin.H{"convertible": false, "format": target, "diagnostics": diags})
			return
		}
	}

	// 目标目录的写权限只需要校验一次
	dstDir := ""
	if req.Path != "" {
		dstDir, err = user.JoinPath(req.Path)
		if err != nil {
			common.ErrorResp(c, err, 403)
			return
		}
		meta, metaErr := op.GetNearestMeta(dstDir)
		if metaErr != nil && !errors.Is(errors.Cause(metaErr), errs.MetaNotFound) {
			common.ErrorResp(c, metaErr, 500, true)
			return
		}
		if (!user.CanWriteContent() && !common.CanWriteContentBypassUserPerms(meta, dstDir)) || !common.CanWrite(user, meta, dstDir) {
			common.ErrorResp(c, errs.PermissionDenied, 403)
			return
		}
	}

	artifacts := make([]gin.H, 0, len(targets))
	for _, target := range targets {
		// 每个目标独立解码：CAS 补算会把 PieceSize 固定成 10MiB，
		// 复用同一个 seed 会污染 torrent 目标的 pieces
		targetSeed := seed
		if len(targets) > 1 {
			targetSeed, err = torrent.DecodeSeed(rawData, sourceFormat, torrent.DefaultParseLimits())
			if err != nil {
				common.ErrorResp(c, err, 400)
				return
			}
			if _, err = selectSeedConvertFiles(targetSeed, req.SelectedFiles); err != nil {
				common.ErrorResp(c, err, 400)
				return
			}
		}
		commentChanged := req.Comment != nil && *req.Comment != targetSeed.Comment
		if req.Comment != nil {
			targetSeed.Comment = *req.Comment
		}
		var data []byte
		var convertErr error
		if target == source && !selectionChanged && req.HashMatrix == nil {
			data = rawData
			if commentChanged {
				data, convertErr = torrent.UpdateSeedComment(rawData, sourceFormat, targetSeed.Comment)
			}
		} else {
			data, convertErr = convertSeedToFormat(c.Request.Context(), user, targetSeed, target, req)
		}
		if convertErr != nil {
			code := seedSaveErrorCode(convertErr)
			if code == 500 {
				code = 400
			}
			common.ErrorResp(c, convertErr, code)
			return
		}
		fileName := stdpath.Base(targetSeed.Name) + "." + target
		artifact := gin.H{
			"convertible": true, "format": target, "name": fileName, "file_name": fileName,
			"data":      base64.StdEncoding.EncodeToString(data),
			"seed_data": base64.StdEncoding.EncodeToString(data), "size": len(data),
		}
		if dstDir != "" {
			fileStream := &stream.FileStream{
				Ctx:    c.Request.Context(),
				Obj:    &model.Object{Name: fileName, Size: int64(len(data)), Modified: time.Now()},
				Reader: bytes.NewReader(data), Mimetype: "application/octet-stream",
			}
			if err := fs.PutDirectly(c.Request.Context(), dstDir, fileStream); err != nil {
				common.ErrorResp(c, err, 500)
				return
			}
			artifact["path"] = stdpath.Join(req.Path, fileName)
		}
		artifacts = append(artifacts, artifact)
	}

	first := artifacts[0]
	result := gin.H{
		"convertible": true,
		"artifacts":   artifacts,
		"format":      first["format"],
		"name":        first["name"],
		"data":        first["data"],
		"seed_data":   first["seed_data"],
		"size":        first["size"],
	}
	if path, ok := first["path"]; ok {
		result["path"] = path
	}
	common.SuccessResp(c, result)
}

func selectSeedConvertFiles(seed *torrent.Seed, indexes []int) (bool, error) {
	if indexes == nil {
		return false, nil
	}
	if len(indexes) == 0 {
		return false, fmt.Errorf("at least one seed file must be selected")
	}
	selected := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		if index < 0 || index >= len(seed.Files) {
			return false, fmt.Errorf("selected_files contains an invalid index")
		}
		selected[index] = true
	}
	if len(selected) == len(seed.Files) {
		return false, nil
	}
	files := make([]torrent.SeedFile, 0, len(selected))
	for index, file := range seed.Files {
		if selected[index] {
			files = append(files, file)
		}
	}
	seed.Files = files
	seed.GlobalPieces = nil
	seed.AvailableHashes = nil
	seed.AvailablePieceHashes = nil
	return true, nil
}

// seedConvertTargets 归一化请求里的目标格式列表（去重、bt -> torrent、最多三个）。
func seedConvertTargets(req SeedConvertReq) []string {
	raw := req.Formats
	if len(raw) == 0 {
		switch {
		case req.TargetFormat != "":
			raw = []string{req.TargetFormat}
		case req.Format != "":
			raw = []string{req.Format}
		}
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, value := range raw {
		format := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "."))
		if format == "bt" {
			format = "torrent"
		}
		if format != "torrent" && format != "cas" && format != "oss" {
			continue
		}
		if seen[format] {
			continue
		}
		seen[format] = true
		out = append(out, format)
		if len(out) == 3 {
			break
		}
	}
	return out
}

// convertSeedToFormat 把 seed 编码成目标格式，缺哈希时按需从文件补算。
func convertSeedToFormat(ctx context.Context, user *model.User, seed *torrent.Seed, target string, req SeedConvertReq) ([]byte, error) {
	matrix := seedConvertMatrix(req.HashMatrix, target)
	missing := matrix != nil && seedConvertMatrixMissing(seed, *matrix)
	if matrix != nil {
		for i := range seed.Files {
			applySeedMatrix(&seed.Files[i], *matrix)
		}
		if !matrix.SHA1.Pieces {
			seed.GlobalPieces = nil
		}
		seed.AvailableHashes = nil
		seed.AvailablePieceHashes = nil
	}
	if !missing && len(torrent.DiagnoseConversion(seed, target)) == 0 {
		return torrent.EncodeSeed(seed, target)
	}
	if !req.ComputeMissing {
		return nil, fmt.Errorf("seed cannot be converted to %s without reading source files", target)
	}
	var pieces []byte
	var err error
	if matrix == nil {
		pieces, err = fs.RehashSeedFromFiles(ctx, user, seed, req.FileBasePath, target)
	} else {
		pieces, err = fs.RehashSeedFromFilesWithMatrix(ctx, user, seed, req.FileBasePath, target, fs.SeedHashMatrix{
			MD5: fs.SeedHashSelection(matrix.MD5), SHA1: fs.SeedHashSelection(matrix.SHA1), SHA256: fs.SeedHashSelection(matrix.SHA256),
		})
	}
	if err != nil {
		return nil, err
	}
	if target == "torrent" {
		return fs.EncodeGeneratedSeed(seed, "torrent", pieces)
	}
	if remain := torrent.DiagnoseConversion(seed, target); len(remain) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(remain, "; "))
	}
	return torrent.EncodeSeed(seed, target)
}

func seedConvertMatrix(requested *SeedHashMatrix, target string) *SeedHashMatrix {
	if requested == nil {
		return nil
	}
	matrix := *requested
	if target == "torrent" {
		matrix.SHA1 = SeedHashSelection{Whole: true, Pieces: true}
	}
	if target == "cas" {
		matrix.MD5 = SeedHashSelection{Whole: true, Pieces: true}
	}
	return &matrix
}

func seedConvertMatrixMissing(seed *torrent.Seed, matrix SeedHashMatrix) bool {
	for _, file := range seed.Files {
		if (matrix.MD5.Whole && file.Hashes.MD5 == "") ||
			(matrix.SHA1.Whole && file.Hashes.SHA1 == "") ||
			(matrix.SHA256.Whole && file.Hashes.SHA256 == "") {
			return true
		}
		if file.Size == 0 {
			continue
		}
		pieces := file.Hashes.Pieces
		if (matrix.MD5.Pieces && (pieces == nil || len(pieces.MD5) == 0)) ||
			(matrix.SHA1.Pieces && len(seed.GlobalPieces) == 0 && (pieces == nil || len(pieces.SHA1) == 0)) ||
			(matrix.SHA256.Pieces && (pieces == nil || len(pieces.SHA256) == 0)) {
			return true
		}
	}
	return false
}

// DiagnoseSeed reports conversion requirements for every supported container.
func DiagnoseSeed(c *gin.Context) {
	var req SeedDataReq
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	_, seed, _, err := decodeSeedData(req)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	common.SuccessResp(c, seedDiagnostics(seed))
}

func seedMatrixEmpty(matrix SeedHashMatrix) bool {
	return !matrix.MD5.Whole && !matrix.MD5.Pieces && !matrix.SHA1.Whole && !matrix.SHA1.Pieces && !matrix.SHA256.Whole && !matrix.SHA256.Pieces
}

// loadSeedDefaultMatrix parses the configured default right-click hash matrix.
func loadSeedDefaultMatrix() SeedHashMatrix {
	var matrix SeedHashMatrix
	if raw := strings.TrimSpace(setting.GetStr(conf.SeedDefaultMatrix)); raw != "" {
		_ = json.Unmarshal([]byte(raw), &matrix)
	}
	return matrix
}

func normalizedSeedMatrix(matrix SeedHashMatrix, formats []string) SeedHashMatrix {
	if seedMatrixEmpty(matrix) {
		matrix = loadSeedDefaultMatrix()
	}
	if seedMatrixEmpty(matrix) {
		matrix = SeedHashMatrix{
			MD5: SeedHashSelection{Whole: true, Pieces: true}, SHA1: SeedHashSelection{Whole: true, Pieces: true},
			SHA256: SeedHashSelection{Whole: true, Pieces: true},
		}
	}
	for _, format := range formats {
		switch format {
		case "torrent":
			matrix.SHA1 = SeedHashSelection{Whole: true, Pieces: true}
		case "cas":
			matrix.MD5 = SeedHashSelection{Whole: true, Pieces: true}
		}
	}
	return matrix
}

func applySeedMatrix(file *torrent.SeedFile, matrix SeedHashMatrix) {
	if !matrix.MD5.Whole {
		file.Hashes.MD5 = ""
	}
	if !matrix.SHA1.Whole {
		file.Hashes.SHA1 = ""
	}
	if !matrix.SHA256.Whole {
		file.Hashes.SHA256 = ""
	}
	if file.Hashes.Pieces == nil {
		return
	}
	if !matrix.MD5.Pieces {
		file.Hashes.Pieces.MD5 = nil
	}
	if !matrix.SHA1.Pieces {
		file.Hashes.Pieces.SHA1 = nil
	}
	if !matrix.SHA256.Pieces {
		file.Hashes.Pieces.SHA256 = nil
	}
	if len(file.Hashes.Pieces.MD5) == 0 && len(file.Hashes.Pieces.SHA1) == 0 && len(file.Hashes.Pieces.SHA256) == 0 {
		file.Hashes.Pieces = nil
	}
}

// toSeedGenerateParams converts the HTTP request into the transport-agnostic
// params consumed by fs.GenerateSeedArtifacts.
func toSeedGenerateParams(req SeedGenerateReq) fs.SeedGenerateParams {
	return fs.SeedGenerateParams{
		Paths:        req.Paths,
		Formats:      req.Formats,
		Name:         req.Name,
		Comment:      req.Comment,
		FileComments: req.FileComments,
		HashMatrix: fs.SeedHashMatrix{
			MD5:    fs.SeedHashSelection(req.HashMatrix.MD5),
			SHA1:   fs.SeedHashSelection(req.HashMatrix.SHA1),
			SHA256: fs.SeedHashSelection(req.HashMatrix.SHA256),
		},
		PieceSize:           req.PieceSize,
		Trackers:            req.Trackers,
		Channels:            req.Channels,
		OutputPath:          req.OutputPath,
		IncludeShare:        req.IncludeShare,
		IncludeDirectSource: req.IncludeDirectSource,
		ShareFiles:          req.ShareFiles,
		DirectFiles:         req.DirectFiles,
		PreserveStructure:   req.PreserveStructure,
		Split:               req.Split,
	}
}

// GenerateSeedForPaths reads each file once while calculating complete hashes.
// Requests exceeding the synchronous size limit are queued as a background task.
func GenerateSeedForPaths(c *gin.Context) {
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	var req SeedGenerateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if len(req.Paths) == 0 || len(req.Paths) > torrent.DefaultMaxSeedFiles {
		common.ErrorStrResp(c, "invalid seed file count", 400)
		return
	}
	if len(req.Formats) == 0 {
		req.Formats = []string{req.Format}
	}
	params := toSeedGenerateParams(req)
	async, err := fs.SeedGenerateNeedsAsync(c.Request.Context(), user, req.Paths)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if async {
		outputPath := strings.TrimSpace(req.OutputPath)
		if outputPath == "" {
			outputPath = strings.TrimSpace(req.SavePath)
		}
		if outputPath == "" {
			common.ErrorStrResp(c, "asynchronous seed generation requires an output_path", 400)
			return
		}
		params.OutputPath = outputPath
		taskInfo, addErr := fs.AddSeedGenerateTask(c.Request.Context(), user, params)
		if addErr != nil {
			common.ErrorResp(c, addErr, 500)
			return
		}
		common.SuccessResp(c, gin.H{"task": getTaskInfo(taskInfo), "async": true})
		return
	}
	artifacts, seed, genErr := fs.GenerateSeedArtifacts(c.Request.Context(), user, params)
	if genErr != nil {
		status := 400
		if errors.Is(genErr, errs.PermissionDenied) {
			status = 403
		}
		common.ErrorResp(c, genErr, status)
		return
	}
	common.SuccessResp(c, gin.H{"artifacts": artifacts, "seed": seed})
}

// loadSeedDefaultTrackers returns the configured default tracker list, one per line.
func loadSeedDefaultTrackers() []string {
	raw := strings.TrimSpace(setting.GetStr(conf.SeedDefaultTrackers))
	if raw == "" {
		return nil
	}
	var trackers []string
	for _, line := range strings.Split(raw, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			trackers = append(trackers, trimmed)
		}
	}
	return trackers
}

// directSourceAvailable reports whether an unauthenticated /d/ direct source can be embedded.
// Direct sources are only safe when the file is not encrypted and guest access is allowed.
func directSourceAvailable(meta *model.Meta, path string) bool {
	if setting.GetBool(conf.SignAll) {
		return false
	}
	if isEncrypt(meta, path) {
		return false
	}
	guest, err := op.GetGuest()
	return err == nil && !guest.Disabled
}

// SeedCapabilities reports whether files can use hashes, source URLs or require downloading.
func SeedCapabilities(c *gin.Context) {
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	var req SeedCapabilityReq
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if len(req.Paths) > 0 {
		if len(req.Paths) > torrent.DefaultMaxSeedFiles {
			common.ErrorStrResp(c, "invalid seed file count", 400)
			return
		}
		// 目录先展开成文件，能力探测与生成才能对同一批文件做判断
		entries, expandErr := fs.ExpandSeedSources(c.Request.Context(), user, req.Paths, false)
		if expandErr != nil {
			common.ErrorResp(c, expandErr, 400)
			return
		}
		if len(entries) == 0 {
			common.ErrorStrResp(c, "no files found under the selected paths", 400)
			return
		}
		files := make([]gin.H, 0, len(entries))
		var estimatedTraffic int64
		existing := make(map[string]bool)
		for _, entry := range entries {
			requestedPath := entry.Requested
			fullPath := entry.FullPath
			obj := entry.Obj
			meta, metaErr := op.GetNearestMeta(fullPath)
			if metaErr != nil && !errors.Is(errors.Cause(metaErr), errs.MetaNotFound) {
				common.ErrorResp(c, metaErr, 500, true)
				return
			}
			storage, actualPath, getErr := op.GetStorageAndActualPath(fullPath)
			if getErr != nil {
				common.ErrorResp(c, getErr, 400)
				return
			}
			if obj == nil {
				obj, getErr = op.Get(c.Request.Context(), storage, actualPath)
				if getErr != nil {
					common.ErrorResp(c, fmt.Errorf("seed path must be a readable file: %s", requestedPath), 400)
					return
				}
			}
			available := make([]string, 0, 3)
			hashInfo := obj.GetHash()
			for _, hashType := range []*utils.HashType{utils.MD5, utils.SHA1, utils.SHA256} {
				if hashInfo.GetHash(hashType) != "" {
					available = append(available, hashType.Name)
					existing[hashType.Name] = true
				}
			}
			requiresDownload := len(available) < 3
			var fileTraffic int64
			if requiresDownload {
				fileTraffic = obj.GetSize()
				estimatedTraffic += fileTraffic
			}
			// Probe whether the storage can be streamed for server-side hashing.
			streamable := false
			if link, _, linkErr := op.StreamLink(c.Request.Context(), storage, actualPath, model.LinkArgs{}); linkErr == nil && link != nil {
				if _, rrErr := stream.GetRangeReaderFromLink(obj.GetSize(), link); rrErr == nil {
					streamable = true
				}
				_ = link.Close()
			}
			files = append(files, gin.H{
				"path": requestedPath, "name": obj.GetName(), "size": obj.GetSize(),
				"available_hashes": available, "requires_download": requiresDownload,
				"requires_fetch": requiresDownload, "estimated_traffic": fileTraffic,
				"streamable": streamable, "share_available": user.CanShare(),
				"direct_source_available": directSourceAvailable(meta, fullPath),
			})
		}
		existingHashes := make([]string, 0, len(existing))
		for _, name := range []string{"md5", "sha1", "sha256"} {
			if existing[name] {
				existingHashes = append(existingHashes, name)
			}
		}
		common.SuccessResp(c, gin.H{
			"formats": gin.H{"oss": true, "torrent": true, "cas": true},
			"files":   files, "existing_hashes": existingHashes, "estimated_traffic": estimatedTraffic,
			"default_matrix": loadSeedDefaultMatrix(), "trackers": loadSeedDefaultTrackers(),
		})
		return
	}
	_, seed, _, err := decodeSeedData(req.SeedDataReq)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	dstPath, err := user.JoinPath(req.Path)
	if err != nil {
		common.ErrorResp(c, err, 403)
		return
	}
	meta, err := op.GetNearestMeta(dstPath)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		common.ErrorResp(c, err, 500, true)
		return
	}
	if (!user.CanWriteContent() && !common.CanWriteContentBypassUserPerms(meta, dstPath)) || !common.CanWrite(user, meta, dstPath) {
		common.ErrorResp(c, errs.PermissionDenied, 403)
		return
	}
	storage, _, err := op.GetStorageAndActualPath(dstPath)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	rapidUploader := seedRapidUploaderFor(storage)
	_, putURL := storage.(driver.PutURL)
	_, putURLResult := storage.(driver.PutURLResult)
	files := make([]gin.H, 0, len(seed.Files))
	for _, file := range seed.Files {
		hasCAS := seedFileSupportsRapidUpload(rapidUploader, file)
		hasSource := firstUsableSeedSource(file) != ""
		method := "download_required"
		if hasCAS {
			method = "rapid_upload"
		} else if hasSource && (putURL || putURLResult) {
			method = "put_url"
		} else if hasSource {
			method = "offline_download"
		}
		files = append(files, gin.H{"path": file.Path, "method": method, "requires_download": method == "download_required"})
	}
	globalPolicy := setting.GetStr(conf.SeedAutoGeneratePolicy, "off")
	policy := strings.ToLower(strings.TrimSpace(req.Override))
	if policy == "" || policy == "inherit" {
		policy = globalPolicy
	}
	if policy != "on" && policy != "off" {
		common.ErrorStrResp(c, "policy must be off, on, or inherit", 400)
		return
	}
	// Describe the destination driver's rapid-transfer capability surface so the
	// frontend can show which hashes are reusable for instant upload.
	rapidAlgos := []string{}
	usesPieces := false
	if rapidUploader != nil {
		for _, ht := range rapidUploader.RapidHashAlgos() {
			rapidAlgos = append(rapidAlgos, ht.Name)
		}
		usesPieces = rapidUploader.RapidHashNeedsPieces()
	}
	driverSupports := gin.H{
		"cas_rapid":         rapidUploader != nil,
		"put_url":           putURL || putURLResult,
		"offline_download":  true,
		"rapid_hash_algos":  rapidAlgos,
		"rapid_uses_pieces": usesPieces,
	}
	common.SuccessResp(c, gin.H{
		"driver": storage.Config().Name, "global_policy": globalPolicy,
		"resolved_policy": policy, "files": files, "driver_supports": driverSupports,
	})
}

// UpdateSeedChannels updates public discovery metadata and keeps the requested container.
func UpdateSeedChannels(c *gin.Context) {
	UpdateSeed(c)
}

// applySeedUpdateOptions folds the frontend options passthrough into typed fields.
func applySeedUpdateOptions(req *SeedUpdateReq) {
	if req.Options == nil {
		return
	}
	if req.Comment == nil {
		if v, ok := req.Options["comment"].(string); ok {
			req.Comment = &v
		}
	}
	if !req.Recalculate {
		if v, ok := req.Options["recalculate"].(bool); ok {
			req.Recalculate = v
		}
	}
}

// validateSeedSource enforces the metadata contract for editable share/direct sources.
func validateSeedSource(src torrent.SeedSource) error {
	if src.Type != "openlist-direct" && src.Type != "openlist-share" {
		return fmt.Errorf("unsupported seed source type %q", src.Type)
	}
	u, err := url.Parse(src.URL)
	if err != nil {
		return fmt.Errorf("invalid seed source URL for %q", src.Type)
	}
	if err := validateSeedHost(u); err != nil {
		return err
	}
	if src.Type == "openlist-direct" && !strings.HasPrefix(u.EscapedPath(), "/d/") {
		return fmt.Errorf("openlist-direct source URL must start with /d/")
	}
	if src.Type == "openlist-share" && !strings.HasPrefix(u.EscapedPath(), "/sd/") {
		return fmt.Errorf("openlist-share source URL must start with /sd/")
	}
	return nil
}

// rehashSeedFile reads one server-side file and recomputes its whole and piece hashes.
// cas 为 true 时忽略传入的 pieceSize，改用 CASSliceSize(size)：CAS 的分片由文件大小
// 唯一决定，用户配置对它无效；同时回填最终分片摘要。
func rehashSeedFile(c *gin.Context, user *model.User, sourcePath string, pieceSize int64, cas bool) (torrent.SeedFile, error) {
	var out torrent.SeedFile
	fullPath, err := user.JoinPath(sourcePath)
	if err != nil {
		return out, err
	}
	meta, err := op.GetNearestMeta(fullPath)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		return out, err
	}
	if !common.CanRead(user, meta, fullPath) {
		return out, errs.PermissionDenied
	}
	storage, actualPath, err := op.GetStorageAndActualPath(fullPath)
	if err != nil {
		return out, err
	}
	obj, err := op.Get(c.Request.Context(), storage, actualPath)
	if err != nil || obj.IsDir() {
		return out, fmt.Errorf("recalculate path must be a readable file: %s", sourcePath)
	}
	if obj.GetSize() < 0 || obj.GetSize() > maxTorrentGenFileSize {
		return out, fmt.Errorf("recalculate file exceeds 1GB limit: %s", sourcePath)
	}
	link, _, err := op.StreamLink(c.Request.Context(), storage, actualPath, model.LinkArgs{})
	if err != nil {
		return out, fmt.Errorf("storage cannot stream %s: %v", sourcePath, err)
	}
	defer link.Close()
	rangeReader, err := stream.GetRangeReaderFromLink(obj.GetSize(), link)
	if err != nil {
		return out, fmt.Errorf("storage cannot stream %s", sourcePath)
	}
	rc, err := rangeReader.RangeRead(c.Request.Context(), http_range.Range{Length: obj.GetSize()})
	if err != nil {
		return out, err
	}
	defer rc.Close()
	if cas {
		pieceSize = torrent.CASSliceSize(obj.GetSize())
	}
	hasher := torrent.NewHashWriter(pieceSize, pieceSize, obj.GetSize())
	n, copyErr := io.Copy(hasher, io.LimitReader(rc, obj.GetSize()+1))
	if copyErr != nil {
		return out, fmt.Errorf("read %s: %w", sourcePath, copyErr)
	}
	if n != obj.GetSize() {
		return out, fmt.Errorf("read %s: got %d of %d bytes", sourcePath, n, obj.GetSize())
	}
	hasher.Finish()
	modified := ""
	if !obj.ModTime().IsZero() {
		modified = obj.ModTime().UTC().Format(time.RFC3339)
	}
	out = hasher.BuildSeedFile(stdpath.Base(sourcePath), modified)
	if cas {
		out.CASSliceMD5 = strings.ToLower(hasher.GetSliceMD5(out.Hashes.MD5))
	}
	return out, nil
}

// UpdateSeed edits seed metadata and optionally recalculates hashes from server files.
func UpdateSeed(c *gin.Context) {
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	var req SeedUpdateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	applySeedUpdateOptions(&req)
	rawData, seed, format, err := decodeSeedData(req.SeedDataReq)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if req.Comment != nil {
		seed.Comment = strings.TrimSpace(*req.Comment)
	}
	if req.Trackers != nil {
		seed.Trackers = req.Trackers
	}
	if req.Channels != nil {
		seed.Channels = req.Channels
	}
	for i := range seed.Files {
		if comment, ok := req.FileComments[seed.Files[i].Path]; ok {
			seed.Files[i].Comment = strings.TrimSpace(comment)
		}
		if sources, ok := req.FileSources[seed.Files[i].Path]; ok {
			for _, src := range sources {
				if srcErr := validateSeedSource(src); srcErr != nil {
					common.ErrorResp(c, srcErr, 400)
					return
				}
			}
			seed.Files[i].Sources = sources
		}
	}
	if len(req.RemoveFiles) > 0 {
		removeSet := make(map[string]struct{}, len(req.RemoveFiles))
		for _, path := range req.RemoveFiles {
			if trimmed := strings.TrimSpace(path); trimmed != "" {
				removeSet[trimmed] = struct{}{}
			}
		}
		if len(removeSet) == 0 {
			common.ErrorStrResp(c, "remove_files requires at least one non-empty path", 400)
			return
		}
		kept := make([]torrent.SeedFile, 0, len(seed.Files))
		for _, file := range seed.Files {
			if _, removed := removeSet[file.Path]; !removed {
				kept = append(kept, file)
			}
		}
		if len(kept) == 0 {
			common.ErrorStrResp(c, "cannot remove all files from a seed", 400)
			return
		}
		seed.Files = kept
		// 文件集合变了，整包 pieces 不再对应，不能直接复用
		seed.GlobalPieces = nil
	}
	if req.Recalculate {
		pieceSize := req.PieceSize
		if pieceSize <= 0 {
			pieceSize = seed.PieceSize
		}
		if pieceSize <= 0 {
			pieceSize = torrent.DefaultPieceSize
		}
		if pieceSize < 16*1024 || pieceSize > 64*1024*1024 {
			common.ErrorStrResp(c, "piece_size must be between 16384 and 67108864", 400)
			return
		}
		seed.PieceSize = pieceSize
		casFormat := format == "cas"
		matrix := normalizedSeedMatrix(req.HashMatrix, []string{format})
		recalcMap := make(map[string]string, len(req.RecalcFiles))
		for _, rf := range req.RecalcFiles {
			if strings.TrimSpace(rf.SourcePath) != "" {
				recalcMap[rf.Path] = rf.SourcePath
			}
		}
		if len(recalcMap) == 0 {
			common.ErrorStrResp(c, "recalculate requires at least one source_path", 400)
			return
		}
		if casFormat {
			// CAS 分片由文件大小唯一决定；所有文件同档时把种子级 piece_size 对齐过去
			if size, ok := torrent.CASUniformSliceSize(seed.Files); ok {
				seed.PieceSize = torrent.ClampSeedPieceSize(size)
			}
		}
		for i := range seed.Files {
			srcPath, ok := recalcMap[seed.Files[i].Path]
			if !ok {
				continue
			}
			rehashed, rehashErr := rehashSeedFile(c, user, srcPath, pieceSize, casFormat)
			if rehashErr != nil {
				common.ErrorResp(c, rehashErr, 400)
				return
			}
			rehashed.Path = seed.Files[i].Path
			rehashed.Comment = seed.Files[i].Comment
			rehashed.Sources = seed.Files[i].Sources
			rehashed.CASCreateTime = ""
			if !casFormat {
				rehashed.CASSliceMD5 = ""
			}
			applySeedMatrix(&rehashed, matrix)
			seed.Files[i] = rehashed
		}
		if casFormat {
			// 多个文件跨过分片档位时种子只能存一种切法，其余文件只留最终摘要
			for i := range seed.Files {
				seed.Files[i].DropInconsistentCASParts(seed.PieceSize)
			}
		}
		// 重算得到的是逐文件独立 pieces，不能再当整包 pieces 复用
		seed.GlobalPieces = nil
	}
	var data []byte
	commentOnly := !req.Recalculate && req.Trackers == nil && req.Channels == nil &&
		len(req.FileComments) == 0 && len(req.FileSources) == 0 && len(req.RemoveFiles) == 0
	if commentOnly {
		data = rawData
		if req.Comment != nil {
			data, err = torrent.UpdateSeedComment(rawData, format, seed.Comment)
		}
	} else {
		data, err = torrent.EncodeSeed(seed, format)
	}
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	result := gin.H{"format": format, "seed_data": base64.StdEncoding.EncodeToString(data), "seed": seed}
	outputPath := strings.TrimSpace(req.OutputPath)
	if outputPath == "" {
		outputPath = strings.TrimSpace(req.SavePath)
	}
	if outputPath != "" {
		fileName := stdpath.Base(seed.Name) + "." + format
		dstDir, joinErr := user.JoinPath(outputPath)
		if joinErr != nil {
			common.ErrorResp(c, joinErr, 403)
			return
		}
		meta, metaErr := op.GetNearestMeta(dstDir)
		if metaErr != nil && !errors.Is(errors.Cause(metaErr), errs.MetaNotFound) {
			common.ErrorResp(c, metaErr, 500, true)
			return
		}
		if (!user.CanWriteContent() && !common.CanWriteContentBypassUserPerms(meta, dstDir)) || !common.CanWrite(user, meta, dstDir) {
			common.ErrorResp(c, errs.PermissionDenied, 403)
			return
		}
		fileStream := &stream.FileStream{Ctx: c.Request.Context(), Obj: &model.Object{Name: fileName, Size: int64(len(data)), Modified: time.Now()}, Reader: bytes.NewReader(data), Mimetype: "application/octet-stream"}
		if putErr := fs.PutDirectly(c.Request.Context(), dstDir, fileStream); putErr != nil {
			common.ErrorResp(c, putErr, 500)
			return
		}
		result["path"] = stdpath.Join(outputPath, fileName)
	}
	shareStatus := checkSeedShareValidity(seed)
	if len(shareStatus) > 0 {
		result["share_status"] = shareStatus
	}
	common.SuccessResp(c, result)
}

// saveSeedFilesToPath saves selected seed files into one target directory.
// progress 可为 nil；非 nil 时逐文件上报任务进度（任务本身只是展示载体）。
func saveSeedFilesToPath(c *gin.Context, user *model.User, seed *torrent.Seed, req SeedQuickSaveReq, dstPath string, rapidOnly bool, allowOffline bool, progress *fs.SeedSaveTask) ([]gin.H, string, string, error) {
	results := make([]gin.H, 0, len(seed.Files))
	// 保存是同步进行的，只有把 IO 绑到任务上下文上，「取消」才能真正中断它；
	// 没有任务载体时退回请求上下文（客户端断开即停止）。
	ctx := c.Request.Context()
	if progress != nil {
		ctx = progress.Ctx()
	}
	fullPath, err := user.JoinPath(dstPath)
	if err != nil {
		return nil, "", "", err
	}
	meta, err := op.GetNearestMeta(fullPath)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		return nil, "", "", err
	}
	if (!user.CanWriteContent() && !common.CanWriteContentBypassUserPerms(meta, fullPath)) || !common.CanWrite(user, meta, fullPath) {
		return nil, "", "", errs.PermissionDenied
	}
	storage, actualPath, err := op.GetStorageAndActualPath(fullPath)
	if err != nil {
		return nil, "", "", err
	}
	dstDir, err := op.Get(ctx, storage, actualPath)
	if err != nil || !dstDir.IsDir() {
		return nil, "", "", errs.NotFolder
	}
	driverName, mountPath := "", ""
	if mounted := storage.GetStorage(); mounted != nil {
		driverName = strings.TrimSpace(mounted.Driver)
		mountPath = strings.TrimSpace(mounted.MountPath)
	}
	selected := make(map[string]struct{}, len(req.Files))
	for _, name := range req.Files {
		selected[name] = struct{}{}
	}
	selectedIndexes := make(map[int]struct{}, len(req.SelectedFiles))
	for _, index := range req.SelectedFiles {
		if index < 0 || index >= len(seed.Files) {
			return nil, "", "", fmt.Errorf("selected_files contains an invalid index")
		}
		selectedIndexes[index] = struct{}{}
	}
	rapidUploader := seedRapidUploaderFor(storage)
	_, putURL := storage.(driver.PutURL)
	_, putURLResult := storage.(driver.PutURLResult)
	// 先筛出真正要处理的文件，任务进度才能给出准确的分母
	pending := make([]torrent.SeedFile, 0, len(seed.Files))
	for index, file := range seed.Files {
		if len(selected) > 0 {
			if _, ok := selected[file.Path]; !ok {
				continue
			}
		} else if len(selectedIndexes) > 0 {
			if _, ok := selectedIndexes[index]; !ok {
				continue
			}
		}
		pending = append(pending, file)
	}
	for i, file := range pending {
		// 每个文件开始前检查一次：取消后不再继续排队下一个文件
		if err := ctx.Err(); err != nil {
			return results, driverName, mountPath, err
		}
		name := stdpath.Base(file.Path)
		if progress != nil {
			// Report 用的是「第几个文件」，从 1 开始；用下标会让第一个文件显示 0/N、进度条不动
			progress.Report(i+1, len(pending), name, "saving")
		}
		var rapidErr error
		if rapidUploader != nil {
			if blocker := seedRapidUploadBlocker(file); blocker != "" {
				rapidErr = errors.New(blocker)
			} else if seedFileSupportsRapidUpload(rapidUploader, file) {
				if rapidReq := buildSeedFileRapidUploadRequest(seed, file, seedContentOpener(seed, file, ctx)); rapidReq != nil {
					var obj model.Obj
					obj, rapidErr = rapidUploader.RapidUploadByHashes(ctx, dstDir, rapidReq, req.Overwrite)
					if rapidErr == nil {
						results = append(results, gin.H{"path": file.Path, "name": obj.GetName(), "method": "rapid_upload"})
						continue
					}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return results, driverName, mountPath, err
		}
		if rapidOnly {
			// 带上真实失败原因：只说「不能再利用哈希」会把「云端没有该文件」和
			// 「请求根本没发出去」混成同一个错误，无法定位
			reason := "target driver cannot reuse the available hashes"
			if rapidErr != nil {
				reason = fmt.Sprintf("rapid upload failed: %v", rapidErr)
			}
			results = append(results, gin.H{"path": file.Path, "name": name, "method": "unavailable", "error": reason})
			// 账号当日流量用尽是账号级状态：同批其余文件必然同样失败，
			// 一次性标完，不再逐个打服务端
			if rapidErr != nil && errors.Is(rapidErr, errs.DailyFlowLimitExceeded) {
				for _, rest := range pending[i+1:] {
					results = append(results, gin.H{"path": rest.Path, "name": stdpath.Base(rest.Path), "method": "unavailable", "error": reason})
				}
				break
			}
			continue
		}
		source := firstUsableSeedSource(file)
		if source == "" {
			results = append(results, gin.H{"path": file.Path, "name": name, "method": "unavailable", "error": "no usable source URL or compatible rapid-upload hashes"})
			continue
		}
		if putURL || putURLResult {
			if putErr := fs.PutURL(ctx, fullPath, name, source); putErr == nil {
				results = append(results, gin.H{"path": file.Path, "name": name, "method": "put_url"})
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			return results, driverName, mountPath, err
		}
		if !allowOffline {
			results = append(results, gin.H{"path": file.Path, "name": name, "method": "offline_download", "error": "transit requires a synchronous intermediate save (rapid upload or PutURL)"})
			continue
		}
		if !user.CanAddOfflineDownloadTasks() {
			results = append(results, gin.H{"path": file.Path, "name": name, "method": "offline_download", "error": "offline download permission is required"})
			continue
		}
		if req.Tool == "" {
			results = append(results, gin.H{"path": file.Path, "name": name, "method": "offline_download", "error": "offline download tool is required"})
			continue
		}
		t, addErr := tool.AddURL(ctx, &tool.AddURLArgs{URL: source, DstDirPath: fullPath, Tool: req.Tool, DeletePolicy: tool.DeletePolicy(req.DeletePolicy)})
		if addErr != nil {
			results = append(results, gin.H{"path": file.Path, "name": name, "method": "offline_download", "error": addErr.Error()})
			continue
		}
		result := gin.H{"path": file.Path, "name": name, "method": "offline_download"}
		if t != nil {
			result["task"] = getTaskInfo(t)
		}
		results = append(results, result)
	}
	return results, driverName, mountPath, nil
}

// resolveSeedTransitPath extracts the optional transit destination for a relayed save.
func resolveSeedTransitPath(req SeedQuickSaveReq) string {
	transitPath := strings.TrimSpace(req.TransitPath)
	if transitPath == "" && req.Options != nil {
		if mode, ok := req.Options["mode"].(string); ok && mode == "transfer" {
			if tp, ok := req.Options["transit_path"].(string); ok {
				transitPath = strings.TrimSpace(tp)
			}
		}
	}
	return transitPath
}

// transferSeedViaTransit first saves to an intermediate directory then relays to the final target.
func transferSeedViaTransit(c *gin.Context, user *model.User, seed *torrent.Seed, req SeedQuickSaveReq, transitPath string) {
	// 中转保存同样是同步请求，挂一个展示用任务，让「秒传 → 转存」整个过程可见
	progress := fs.NewSeedSaveTask(c.Request.Context(), user, "transfer seed "+seed.Name)
	fail := func(err error, code int) {
		progress.Finish(err)
		common.ErrorResp(c, err, code)
	}
	if !user.CanCopy() {
		fail(errs.PermissionDenied, 403)
		return
	}
	transitResults, _, _, err := saveSeedFilesToPath(c, user, seed, req, transitPath, false, false, progress)
	if err != nil {
		fail(err, seedSaveErrorCode(err))
		return
	}
	finalDst, err := user.JoinPath(req.Path)
	if err != nil {
		fail(err, 403)
		return
	}
	finalMeta, err := op.GetNearestMeta(finalDst)
	if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
		fail(err, 500)
		return
	}
	if (!user.CanWriteContent() && !common.CanWriteContentBypassUserPerms(finalMeta, finalDst)) || !common.CanWrite(user, finalMeta, finalDst) {
		fail(errs.PermissionDenied, 403)
		return
	}
	transitFullPath, err := user.JoinPath(transitPath)
	if err != nil {
		fail(err, 403)
		return
	}
	finalResults := make([]gin.H, 0, len(transitResults))
	relayTotal := len(transitResults)
	// 逐个文件转存，失败不再中断整批；但要统计失败数，
	// 否则任务页会把「部分文件没转过去」显示成成功
	failed := 0
	for i, res := range transitResults {
		if err := progress.Ctx().Err(); err != nil {
			fail(err, seedSaveErrorCode(err))
			return
		}
		method, _ := res["method"].(string)
		if method == "unavailable" || res["error"] != nil {
			failed++
			finalResults = append(finalResults, res)
			continue
		}
		name, _ := res["name"].(string)
		if name == "" {
			continue
		}
		// Asynchronous offline downloads cannot be relayed synchronously.
		if method == "offline_download" {
			failed++
			finalResults = append(finalResults, gin.H{"path": res["path"], "name": name, "method": "transfer", "error": "transit requires a synchronous intermediate save (rapid upload or PutURL)"})
			continue
		}
		progress.Report(i+1, relayTotal, name, "transferring")
		srcObjPath := stdpath.Join(transitFullPath, name)
		_, copyErr := fs.Copy(context.WithValue(progress.Ctx(), conf.NoTaskKey, struct{}{}), srcObjPath, finalDst)
		if err := progress.Ctx().Err(); err != nil {
			fail(err, seedSaveErrorCode(err))
			return
		}
		if copyErr != nil {
			failed++
			finalResults = append(finalResults, gin.H{"path": res["path"], "name": name, "method": "transfer", "error": copyErr.Error()})
			continue
		}
		finalResults = append(finalResults, gin.H{"path": res["path"], "name": name, "method": "transfer"})
	}
	if failed > 0 {
		// 任务状态按真实结果收尾（HTTP 仍返回逐文件结果，调用方可自行决定是否重试）
		progress.Finish(fmt.Errorf("%d/%d seed files failed to transfer", failed, relayTotal))
	} else {
		progress.Finish(nil)
	}
	common.SuccessResp(c, gin.H{"results": finalResults})
}

// seedSaveErrorCode maps a save error to an HTTP status code.
func seedSaveErrorCode(err error) int {
	// 用户取消：请求本身没出错，用 499（客户端主动断开）语义最接近，
	// 前端也不会把它当成服务端异常
	if errors.Is(err, context.Canceled) {
		return 499
	}
	if errors.Is(errors.Cause(err), errs.PermissionDenied) {
		return 403
	}
	if errors.Is(errors.Cause(err), errs.NotFolder) || errors.Is(errors.Cause(err), errs.ObjectNotFound) {
		return 400
	}
	return 500
}

// checkSeedShareValidity reports whether each openlist-share source still resolves to a valid sharing.
func checkSeedShareValidity(seed *torrent.Seed) gin.H {
	status := make(gin.H)
	for _, file := range seed.Files {
		for _, source := range file.Sources {
			if source.Type != "openlist-share" || strings.TrimSpace(source.ShareID) == "" {
				continue
			}
			shareID := strings.TrimSpace(source.ShareID)
			if _, checked := status[shareID]; checked {
				continue
			}
			valid := false
			if sharing, err := op.GetSharingById(shareID, true); err == nil && sharing != nil {
				valid = sharing.Valid()
			}
			status[shareID] = valid
		}
	}
	return status
}

// applyChannelUpdate reflects successful saves as channels and failed saves as missing channels.
func applyChannelUpdate(seed *torrent.Seed, driverName, mountPath string, results []gin.H) {
	if driverName == "" {
		return
	}
	successByPath := make(map[string]bool)
	for _, res := range results {
		filePath, _ := res["path"].(string)
		if filePath == "" {
			continue
		}
		method, _ := res["method"].(string)
		successByPath[filePath] = method != "unavailable"
	}
	anySuccess := false
	for _, ok := range successByPath {
		if ok {
			anySuccess = true
			break
		}
	}
	if anySuccess {
		exists := false
		for _, channel := range seed.Channels {
			if channel.Driver == driverName {
				exists = true
				break
			}
		}
		if !exists {
			seed.Channels = append(seed.Channels, torrent.SeedChannel{Driver: driverName, MountPath: mountPath})
		}
	}
	for i := range seed.Files {
		file := &seed.Files[i]
		ok, tracked := successByPath[file.Path]
		if !tracked {
			continue
		}
		if ok {
			file.MissingChannels = removeString(file.MissingChannels, driverName)
		} else if !containsString(file.MissingChannels, driverName) {
			file.MissingChannels = append(file.MissingChannels, driverName)
		}
	}
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func removeString(values []string, target string) []string {
	result := values[:0]
	for _, value := range values {
		if value != target {
			result = append(result, value)
		}
	}
	return result
}

// QuickSaveSeed imports selected files without downloading when the target supports it.
func QuickSaveSeed(c *gin.Context) {
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	var req SeedQuickSaveReq
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	_, seed, format, err := decodeSeedData(req.SeedDataReq)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	rapidOnly := strings.HasSuffix(c.FullPath(), "/rapid_upload")
	if transitPath := resolveSeedTransitPath(req); transitPath != "" {
		transferSeedViaTransit(c, user, seed, req, transitPath)
		return
	}
	// 秒传/中转保存本身是同步请求，这里挂一个只在任务列表里展示进度的任务，
	// 让用户能看到逐文件进度而不是干等 HTTP 响应。
	progress := fs.NewSeedSaveTask(c.Request.Context(), user, "save seed "+seed.Name)
	results, driverName, mountPath, err := saveSeedFilesToPath(c, user, seed, req, req.Path, rapidOnly, true, progress)
	if err != nil {
		progress.Finish(err)
		common.ErrorResp(c, err, seedSaveErrorCode(err))
		return
	}
	progressErr := seedSaveResultsError(results)
	if cancelErr := progress.Ctx().Err(); cancelErr != nil {
		progressErr = cancelErr
	}
	progress.Finish(progressErr)
	resp := gin.H{"results": results}
	if req.UpdateChannel {
		applyChannelUpdate(seed, driverName, mountPath, results)
		if data, encodeErr := torrent.EncodeSeed(seed, format); encodeErr == nil {
			resp["seed_data"] = base64.StdEncoding.EncodeToString(data)
			resp["seed"] = seed
		}
	}
	common.SuccessResp(c, resp)
}

func seedSaveResultsError(results []gin.H) error {
	failed := 0
	for _, result := range results {
		message, _ := result["error"].(string)
		if result["method"] == "unavailable" || message != "" {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d/%d seed files failed to save", failed, len(results))
	}
	return nil
}

// seedContentOpener returns a lazy content provider for a seed file.
//
// The source bytes are fetched from the file's first usable source URL, but
// only on the first call, letting hash-only drivers (e.g. 189pc) skip content
// entirely. Requests are deliberately anonymous and routed through
// seedSourceHTTPClient so redirects are re-validated (see its doc comment).
//
// The returned streamer is backed by a range reader rather than a fully
// buffered copy: drivers such as aliyundrive_open and quark_open only read a
// small proof window, and 115 reads a 128KiB prefix, so buffering up to 1GB in
// memory would be pure waste.
func seedContentOpener(seed *torrent.Seed, file torrent.SeedFile, ctx context.Context) func() (model.FileStreamer, error) {
	source := firstUsableSeedSource(file)
	if source == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return func() (model.FileStreamer, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, err
		}
		resp, err := seedSourceHTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to download seed content: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, fmt.Errorf("failed to download seed content: HTTP %d", resp.StatusCode)
		}
		// Content-Length is authoritative when present; fall back to the seed
		// metadata. Reject up-front rather than streaming an oversized body.
		size := resp.ContentLength
		if size < 0 {
			size = file.Size
		}
		if size > maxTorrentGenFileSize {
			resp.Body.Close()
			return nil, fmt.Errorf("seed content exceeds the size limit: %d", size)
		}
		if file.Size > 0 && resp.ContentLength >= 0 && resp.ContentLength != file.Size {
			resp.Body.Close()
			return nil, fmt.Errorf("seed content size mismatch: expected %d, got %d", file.Size, resp.ContentLength)
		}

		obj := &model.Object{
			Name:     stdpath.Base(file.Path),
			Size:     size,
			Modified: time.Now(),
			IsFolder: false,
		}
		fs := &stream.FileStream{
			Ctx:    ctx,
			Obj:    obj,
			Reader: io.LimitReader(resp.Body, maxTorrentGenFileSize),
		}
		// Keep the body alive for the lifetime of the streamer and expose range
		// reads over an in-memory prefix so proof/hash windows can be re-read.
		fs.Add(resp.Body)
		return fs, nil
	}
}

func firstUsableSeedSource(file torrent.SeedFile) string {
	if _, err := seedSiteConfig(); err != nil {
		return ""
	}
	for _, source := range file.Sources {
		candidate, parseErr := url.Parse(source.URL)
		if parseErr != nil {
			continue
		}
		if err := validateSeedHost(candidate); err != nil {
			continue
		}
		validPath := (source.Type == "openlist-direct" && strings.HasPrefix(candidate.EscapedPath(), "/d/")) ||
			(source.Type == "openlist-share" && strings.HasPrefix(candidate.EscapedPath(), "/sd/"))
		if !validPath {
			continue
		}
		if source.ExpiresAt != "" {
			expires, parseErr := time.Parse(time.RFC3339, source.ExpiresAt)
			if parseErr != nil || time.Now().After(expires) {
				continue
			}
		}
		return candidate.String()
	}
	return ""
}

func seedTotalSize(seed *torrent.Seed) int64 {
	var total int64
	for _, file := range seed.Files {
		total += file.Size
	}
	return total
}

func seedDiagnostics(seed *torrent.Seed) gin.H {
	return gin.H{
		"oss":     torrent.DiagnoseConversion(seed, "oss"),
		"torrent": torrent.DiagnoseConversion(seed, "torrent"),
		"cas":     torrent.DiagnoseConversion(seed, "cas"),
	}
}

// seedConversionStates 给出每个目标格式的可行性。
//
// 目标格式等于当前格式时直接标为可行：种子本身就是这个格式，不存在「转换」；
// 而 DiagnoseConversion 是按文件 pieces 判断能否重新编码成整包 torrent 的，
// 对本来就合法的 .torrent（pieces 跨文件、按文件拆不开）会误报不可转换。
func seedConversionStates(seed *torrent.Seed, sourceFormat string) gin.H {
	states := make(gin.H, 3)
	source := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(sourceFormat), "."))
	for _, format := range []string{"oss", "torrent", "cas"} {
		if format == source {
			states[format] = gin.H{"feasible": true, "missing": []string{}}
			continue
		}
		missing := torrent.DiagnoseConversion(seed, format)
		states[format] = gin.H{"feasible": len(missing) == 0, "missing": missing}
	}
	return states
}
