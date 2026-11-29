package manager

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Presikid/KurumiFrp/internal/childprocess"
	"github.com/Presikid/KurumiFrp/internal/version"
)

const (
	maxUpdateArchiveBytes = 160 << 20 // 160 MiB safety ceiling
	defaultGitHubWebBase  = "https://github.com"
)

// UpdateSettings stores optional proxy configuration in data/update_settings.json.
type UpdateSettings struct {
	ProxyURL string `json:"proxyURL"`
}

// ComponentUpdateStatus describes the check result for either KurumiFrp itself or bundled official fatedier/frp.
type ComponentUpdateStatus struct {
	Current       string `json:"current"`
	Latest        string `json:"latest"`
	HasUpdate     bool   `json:"hasUpdate"`
	CanAutoUpdate bool   `json:"canAutoUpdate"`
	UpdateMode    string `json:"updateMode,omitempty"`
	AssetName     string `json:"assetName,omitempty"`
	AssetURL      string `json:"assetURL,omitempty"`
	AssetSize     int64  `json:"assetSize,omitempty"`
	ReleaseURL    string `json:"releaseURL"`
	ManualHint    string `json:"manualHint,omitempty"`
	Error         string `json:"error,omitempty"`
	sha256        string
}

// CombinedUpdateCheck is returned by /api/update/check.
type CombinedUpdateCheck struct {
	ProxyURL string                `json:"proxyURL"`
	App      ComponentUpdateStatus `json:"app"`
	FRP      ComponentUpdateStatus `json:"frp"`
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	HTMLURL string    `json:"html_url"`
	Draft   bool      `json:"draft"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size,omitempty"`
	BrowserDownloadURL string `json:"browser_download_url"`
	sha256             string
}

// UpdateManager coordinates version checks, official FRP hot-updates, and KurumiFrp self-updates.
type UpdateManager struct {
	mu           sync.Mutex
	busy         atomic.Bool
	dataDir      string
	settingsPath string
	settings     UpdateSettings
	runtime      *RuntimeSupervisor
	onShutdown   func(exitCode int)
	webBase      string
	allowLocal   bool // enabled only in unit tests for 127.0.0.1 httptest servers
}

// errDownloadRangeStale 表示已有 .part 与服务器上的文件已对不上（Range 越界），必须丢弃重下。
var errDownloadRangeStale = errors.New("断点续传范围已失效")

// NewUpdateManager initializes UpdateManager and loads optional proxy settings.
func NewUpdateManager(dataDir string, rt *RuntimeSupervisor, onShutdown func(exitCode int)) *UpdateManager {
	// 进程启动时补一次旧自更新临时目录清理（Windows 安装器运行中删不掉，只能下次再清，#40）
	cleanupStaleUpdateTempDirs()
	um := &UpdateManager{
		dataDir:      dataDir,
		settingsPath: filepath.Join(dataDir, "update_settings.json"),
		runtime:      rt,
		onShutdown:   onShutdown,
		webBase:      defaultGitHubWebBase,
	}
	if raw, err := os.ReadFile(um.settingsPath); err == nil {
		var s UpdateSettings
		if json.Unmarshal(raw, &s) == nil {
			if norm, err := normalizeProxyURL(s.ProxyURL); err == nil {
				um.settings.ProxyURL = norm
			}
		}
	}
	return um
}

// ProxyURL returns the currently saved optional download proxy URL.
func (u *UpdateManager) ProxyURL() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.settings.ProxyURL
}

// SaveProxyURL validates and persists the optional HTTP/HTTPS/SOCKS5 download proxy URL.
func (u *UpdateManager) SaveProxyURL(raw string) (string, error) {
	norm, err := normalizeProxyURL(raw)
	if err != nil {
		return "", err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	next := UpdateSettings{ProxyURL: norm}
	b, _ := json.MarshalIndent(next, "", "  ")
	if _, err := writeIfChanged(u.settingsPath, append(b, '\n'), 0o600); err != nil {
		return "", err
	}
	u.settings = next
	return norm, nil
}

func normalizeProxyURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	parsed, err := url.Parse(s)
	if err != nil || parsed.Host == "" {
		return "", errors.New("代理地址格式无效，请填写如 http://127.0.0.1:7890 或 socks5://127.0.0.1:10808")
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", errors.New("代理协议仅支持 http://、https://、socks5:// 或 socks5h://")
	}
	return parsed.String(), nil
}

func (u *UpdateManager) resolveProxy(override *string) (string, error) {
	if override != nil {
		return u.SaveProxyURL(*override)
	}
	return u.ProxyURL(), nil
}

func (u *UpdateManager) httpClient(proxyStr string, timeout time.Duration) (*http.Client, error) {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
	effectiveProxy := proxyStr
	if effectiveProxy == "" && !u.allowLocal {
		effectiveProxy = detectPlatformSystemProxy()
	}
	if effectiveProxy != "" {
		pu, err := url.Parse(effectiveProxy)
		if err != nil {
			return nil, err
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	allowLocal := u.allowLocal
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if err := validateDownloadURL(req.URL, allowLocal); err != nil {
				return err
			}
			// Never forward Authorization headers across host redirects
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}, nil
}

func validateDownloadURL(u *url.URL, allowLocal bool) error {
	if u == nil {
		return errors.New("empty url")
	}
	host := strings.ToLower(u.Hostname())
	if allowLocal && (host == "127.0.0.1" || host == "localhost") {
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("拒绝非 HTTPS 下载源: %s", u.Scheme)
	}
	allowed := map[string]bool{
		"github.com":                           true,
		"raw.githubusercontent.com":            true,
		"objects.githubusercontent.com":        true,
		"release-assets.githubusercontent.com": true,
		"codeload.github.com":                  true,
	}
	if !allowed[host] {
		return fmt.Errorf("拒绝不受信任的下载域名: %s", host)
	}
	return nil
}

// CheckAll checks both KurumiFrp self-updates and upstream official fatedier/frp updates concurrently.
func (u *UpdateManager) CheckAll(ctx context.Context, proxyOverride *string) (CombinedUpdateCheck, error) {
	proxyStr, err := u.resolveProxy(proxyOverride)
	if err != nil {
		return CombinedUpdateCheck{}, err
	}
	client, err := u.httpClient(proxyStr, 15*time.Second)
	if err != nil {
		return CombinedUpdateCheck{}, err
	}

	var appStatus, frpStatus ComponentUpdateStatus
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		appStatus, _ = u.checkAppRelease(ctx, client)
	}()
	go func() {
		defer wg.Done()
		frpStatus, _ = u.checkFRPRelease(ctx, client)
	}()
	wg.Wait()

	return CombinedUpdateCheck{
		ProxyURL: proxyStr,
		App:      appStatus,
		FRP:      frpStatus,
	}, nil
}

func (u *UpdateManager) checkAppRelease(ctx context.Context, client *http.Client) (ComponentUpdateStatus, *ghRelease) {
	exePath, _ := os.Executable()
	canSelf, mode, hint := canPlatformSelfUpdateApp(exePath)
	st := ComponentUpdateStatus{
		Current:       version.Current,
		Latest:        version.Current,
		CanAutoUpdate: canSelf,
		UpdateMode:    mode,
		ReleaseURL:    "https://github.com/Presikid/KurumiFrp/releases",
		ManualHint:    hint,
	}

	rel, err := u.latestRelease(ctx, client, appRepo)
	if err != nil {
		st.Error = fmt.Sprintf("查询最新版本失败（可配置代理后重试）: %v", err)
		return st, nil
	}

	st.Latest = strings.TrimPrefix(rel.TagName, "v")
	if rel.HTMLURL != "" {
		st.ReleaseURL = rel.HTMLURL
	}
	st.HasUpdate = compareSemVer(st.Latest, st.Current) > 0

	if asset, ok := matchAppAsset(rel.Assets, st.Latest, canSelf); ok {
		st.AssetName = asset.Name
		st.AssetURL = asset.BrowserDownloadURL
		st.AssetSize = asset.Size
		st.sha256 = asset.sha256
	} else {
		st.CanAutoUpdate = false
	}
	return st, &rel
}

func matchAppAsset(assets []ghAsset, ver string, preferSelfUpdateArchive bool) (ghAsset, bool) {
	var wantNames []string
	switch runtime.GOOS {
	case "windows":
		wantNames = []string{fmt.Sprintf("KurumiFRP-%s-Setup.exe", ver)}
	case "linux":
		armVariant := "arm64"
		if runtime.GOARCH == "arm" {
			armVariant = detectLinuxARMVariant()
		}
		archMap := map[string]string{
			"amd64":    "amd64",
			"arm64":    "arm64",
			"arm":      armVariant,
			"riscv64":  "riscv64",
			"loong64":  "loong64",
			"mips":     "mips",
			"mipsle":   "mipsle",
			"mips64":   "mips64",
			"mips64le": "mips64le",
		}
		if a, ok := archMap[runtime.GOARCH]; ok {
			tarName := fmt.Sprintf("KurumiFRP-%s-linux-%s.tar.gz", ver, a)
			debArch := runtime.GOARCH
			if debArch == "arm" {
				if armVariant == "arm" {
					debArch = "armel"
				} else {
					debArch = "armhf"
				}
			}
			debName := fmt.Sprintf("kurumifrp_%s_%s.deb", ver, debArch)
			if preferSelfUpdateArchive {
				wantNames = []string{tarName}
			} else {
				wantNames = []string{debName, tarName}
			}
		}
	}
	for _, want := range wantNames {
		for _, a := range assets {
			if strings.EqualFold(a.Name, want) && a.BrowserDownloadURL != "" {
				return a, true
			}
		}
	}
	return ghAsset{}, false
}

func frpPlatformSlug() (string, string, bool) {
	switch runtime.GOOS {
	case "windows":
		if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
			return "windows_" + runtime.GOARCH, ".zip", true
		}
	case "linux":
		switch runtime.GOARCH {
		case "amd64", "arm64", "riscv64", "loong64", "mips", "mipsle", "mips64", "mips64le":
			return "linux_" + runtime.GOARCH, ".tar.gz", true
		case "arm":
			return "linux_" + detectLinuxARMVariant(), ".tar.gz", true
		}
	case "darwin":
		if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
			return "darwin_" + runtime.GOARCH, ".tar.gz", true
		}
	}
	return "", "", false
}

func (u *UpdateManager) checkFRPRelease(ctx context.Context, client *http.Client) (ComponentUpdateStatus, *ghRelease) {
	core := LocateBinaries(u.dataDir)
	curVer := core.FrpsVersion
	if curVer == "" || curVer == "unknown" {
		curVer = core.FrpcVersion
	}
	if core.FrpcVersion != "" && core.FrpcVersion != "unknown" && curVer != "" && curVer != "unknown" && compareSemVer(curVer, core.FrpcVersion) > 0 {
		curVer = core.FrpcVersion
	}
	if curVer == "" {
		curVer = "未安装"
	}

	slug, ext, supported := frpPlatformSlug()
	st := ComponentUpdateStatus{
		Current:       curVer,
		Latest:        curVer,
		CanAutoUpdate: supported,
		UpdateMode:    "hot-swap-data-bin",
		ReleaseURL:    "https://github.com/fatedier/frp/releases",
	}

	rel, err := u.latestRelease(ctx, client, frpRepo)
	if err != nil {
		st.Error = fmt.Sprintf("查询上游 fatedier/frp 版本失败（可配置代理后重试）: %v", err)
		return st, nil
	}

	latest := strings.TrimPrefix(rel.TagName, "v")
	if latest != "" {
		st.Latest = latest
	}
	if rel.HTMLURL != "" {
		st.ReleaseURL = rel.HTMLURL
	}
	st.HasUpdate = !core.FrpcFound || !core.FrpsFound || curVer == "unknown" || compareSemVer(st.Latest, curVer) > 0

	if supported && latest != "" {
		wantAsset := fmt.Sprintf("frp_%s_%s%s", latest, slug, ext)
		for _, a := range rel.Assets {
			if a.Name == wantAsset && a.BrowserDownloadURL != "" {
				st.AssetName = a.Name
				st.AssetURL = a.BrowserDownloadURL
				st.AssetSize = a.Size
				st.sha256 = a.sha256
				break
			}
		}
		if st.AssetURL == "" {
			st.CanAutoUpdate = false
		}
	}
	return st, &rel
}

// ApplyFRPUpdate downloads, SHA-256 verifies, and hot-swaps official frpc + frps into data/bin/ without any UAC popup.
func (u *UpdateManager) ApplyFRPUpdate(ctx context.Context, proxyOverride *string) (CoreBinaryInfo, int, error) {
	if !u.busy.CompareAndSwap(false, true) {
		return CoreBinaryInfo{}, 0, errors.New("已有更新任务正在进行中，请稍候")
	}
	defer u.busy.Store(false)

	proxyStr, err := u.resolveProxy(proxyOverride)
	if err != nil {
		return CoreBinaryInfo{}, 0, err
	}
	client, err := u.httpClient(proxyStr, 5*time.Minute)
	if err != nil {
		return CoreBinaryInfo{}, 0, err
	}

	st, rel := u.checkFRPRelease(ctx, client)
	if st.Error != "" {
		return CoreBinaryInfo{}, 0, errors.New(st.Error)
	}
	if !st.HasUpdate {
		return LocateBinaries(u.dataDir), 0, errFRPUpToDate
	}
	if !st.CanAutoUpdate || st.AssetURL == "" || st.sha256 == "" || rel == nil {
		return CoreBinaryInfo{}, 0, errors.New("当前系统架构暂不支持自动拉取上游 FRP 二进制包，或官方校验清单中缺少该架构的合法 SHA-256 摘要")
	}

	// 先落 data/updates/<name>.part 并支持断点续传：关页面/刷新中断后重试不必从 0 开始（#37）
	archiveBytes, archivePart, err := u.downloadBytesResumable(ctx, client, st.AssetURL, maxUpdateArchiveBytes, true)
	if err != nil {
		return CoreBinaryInfo{}, 0, fmt.Errorf("下载官方 FRP 压缩包失败: %w", err)
	}
	actualSum := sha256.Sum256(archiveBytes)
	if !strings.EqualFold(hex.EncodeToString(actualSum[:]), st.sha256) {
		discardDownloadedPart(archivePart)
		return CoreBinaryInfo{}, 0, errors.New("官方 FRP 压缩包 SHA-256 校验不一致，已拒绝安装")
	}
	// 校验通过后才把 .part 原子改名为正式压缩包，避免半截文件被当成完整包
	archivePath := filepath.Join(filepath.Dir(archivePart), safeAssetFileName(st.AssetName))
	if err := commitDownloadedPart(archivePart, archivePath, 0o600); err != nil {
		return CoreBinaryInfo{}, 0, fmt.Errorf("保存官方 FRP 压缩包失败: %w", err)
	}
	defer func() { _ = os.Remove(archivePath) }()

	frpcRaw, frpsRaw, licRaw, err := extractFRPMembers(st.AssetName, archiveBytes)
	if err != nil {
		return CoreBinaryInfo{}, 0, err
	}

	binDir := filepath.Join(u.dataDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return CoreBinaryInfo{}, 0, fmt.Errorf("创建核心目录 data/bin 失败: %w", err)
	}

	frpcName := binaryFileName("frpc")
	frpsName := binaryFileName("frps")
	frpcDst := filepath.Join(binDir, frpcName)
	frpsDst := filepath.Join(binDir, frpsName)
	frpcTmp := filepath.Join(binDir, frpcName+".new")
	frpsTmp := filepath.Join(binDir, frpsName+".new")
	defer func() {
		_ = os.Remove(frpcTmp)
		_ = os.Remove(frpsTmp)
	}()

	if err := os.WriteFile(frpcTmp, frpcRaw, 0o755); err != nil {
		return CoreBinaryInfo{}, 0, err
	}
	if err := os.WriteFile(frpsTmp, frpsRaw, 0o755); err != nil {
		return CoreBinaryInfo{}, 0, err
	}

	// frpc 与 frps 都必须在当前系统跑得起来：只跑 frpc 的部署会静默留下坏 frps（#39）
	smokeCtx, cancelSmoke := context.WithTimeout(ctx, 4*time.Second)
	defer cancelSmoke()
	if err := smokeTestFRPCore(smokeCtx, frpcTmp, "frpc"); err != nil {
		return CoreBinaryInfo{}, 0, err
	}
	if err := smokeTestFRPCore(smokeCtx, frpsTmp, "frps"); err != nil {
		return CoreBinaryInfo{}, 0, err
	}

	// Capture simple in-memory backup of existing data/bin/{frpc,frps} for clean in-place rollback
	prevFrpc, hadPrevFrpc := readOptionalFile(frpcDst)
	prevFrps, hadPrevFrps := readOptionalFile(frpsDst)

	rollbackFn := func() error {
		var rbErr error
		if hadPrevFrpc {
			if e := os.WriteFile(frpcDst, prevFrpc, 0o755); e != nil {
				rbErr = e
			}
		} else {
			_ = os.Remove(frpcDst)
		}
		if hadPrevFrps {
			if e := os.WriteFile(frpsDst, prevFrps, 0o755); e != nil && rbErr == nil {
				rbErr = e
			}
		} else {
			_ = os.Remove(frpsDst)
		}
		return rbErr
	}

	swapFn := func() error {
		if err := replaceFileAtomic(frpcTmp, frpcDst, 0o755); err != nil {
			// 两个失败分支都恢复已替换的核心，绝不能把上一版核心弄丢（#34）
			if rbErr := rollbackFn(); rbErr != nil {
				return fmt.Errorf("替换 %s 失败: %w（恢复原核心也失败: %v）", frpcName, err, rbErr)
			}
			return fmt.Errorf("替换 %s 失败: %w（已恢复原核心）", frpcName, err)
		}
		if err := replaceFileAtomic(frpsTmp, frpsDst, 0o755); err != nil {
			if rbErr := rollbackFn(); rbErr != nil {
				return fmt.Errorf("替换 %s 失败: %w（恢复原核心也失败: %v）", frpsName, err, rbErr)
			}
			return fmt.Errorf("替换 %s 失败: %w（已恢复原核心）", frpsName, err)
		}
		if len(licRaw) > 0 {
			_ = os.WriteFile(filepath.Join(binDir, "LICENSE"), licRaw, 0o644)
		}
		return nil
	}

	restarted := 0
	if u.runtime != nil {
		restarted, err = u.runtime.HotSwapBinaries(swapFn, rollbackFn)
		// HotSwapBinaries 在 swapFn 报错时只重启实例、不调用 rollback[0]()，
		// 所以 swapFn 每个失败分支都必须自己恢复原核心，保证重启用的是旧版本（#34）。
	} else {
		err = swapFn()
	}
	return LocateBinaries(u.dataDir), restarted, err
}

// smokeTestFRPCore 用 `-v` 对即将落盘的核心做一次自检；任一核心失败都拒绝整体安装，并把 stderr 回给 UI。
func smokeTestFRPCore(ctx context.Context, binPath, label string) error {
	cmd := exec.CommandContext(ctx, binPath, "-v")
	childprocess.Configure(cmd)
	out, runErr := cmd.CombinedOutput()
	detail := strings.TrimSpace(string(out))
	if runErr != nil {
		return fmt.Errorf("新下载的 %s 核心无法在当前系统运行: %v（%s）", label, runErr, truncateForError(detail, 240))
	}
	if detail == "" {
		return fmt.Errorf("新下载的 %s 核心自检无输出，已拒绝安装", label)
	}
	return nil
}

// truncateForError 截断子进程输出，避免把整段日志塞进 HTTP 错误响应。
func truncateForError(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func readOptionalFile(p string) ([]byte, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	return b, true
}

// ApplyAppUpdate downloads, verifies, and launches a silent self-update for KurumiFrp itself.
func (u *UpdateManager) ApplyAppUpdate(ctx context.Context, proxyOverride *string, listenSpec string, origArgs []string) (string, error) {
	if !u.busy.CompareAndSwap(false, true) {
		return "", errors.New("已有更新任务正在进行中，请稍候")
	}
	defer u.busy.Store(false)

	proxyStr, err := u.resolveProxy(proxyOverride)
	if err != nil {
		return "", err
	}
	client, err := u.httpClient(proxyStr, 8*time.Minute)
	if err != nil {
		return "", err
	}

	st, rel := u.checkAppRelease(ctx, client)
	if st.Error != "" {
		return "", errors.New(st.Error)
	}
	if !st.HasUpdate {
		return st.Current, errAppUpToDate
	}
	if !st.CanAutoUpdate || st.AssetURL == "" || st.sha256 == "" || rel == nil {
		if st.ManualHint != "" {
			return "", errors.New(st.ManualHint)
		}
		return "", errors.New("当前安装环境暂不支持自动覆盖升级，请点击发布页链接手动下载")
	}

	tmpDir, err := os.MkdirTemp("", "kurumifrp-update-*")
	if err != nil {
		return "", fmt.Errorf("创建临时更新目录失败: %w", err)
	}

	pkgBytes, partPath, err := u.downloadBytesResumable(ctx, client, st.AssetURL, maxUpdateArchiveBytes, true)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", fmt.Errorf("下载新版安装包 (%s) 失败: %w", st.AssetName, err)
	}
	got := sha256.Sum256(pkgBytes)
	if !strings.EqualFold(hex.EncodeToString(got[:]), st.sha256) {
		discardDownloadedPart(partPath)
		_ = os.RemoveAll(tmpDir)
		return "", errors.New("新版安装包 SHA-256 校验未通过，已中止升级")
	}

	pkgPath := filepath.Join(tmpDir, safeAssetFileName(st.AssetName))
	// 下载完成且摘要校验通过后才原子改名成正式安装包（#37）
	if err := commitDownloadedPart(partPath, pkgPath, 0o755); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}

	exePath, _ := os.Executable()
	if err := executePlatformSelfUpdate(pkgPath, exePath, u.dataDir, listenSpec, origArgs, u.onShutdown); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	return st.Latest, nil
}

// downloadBytes 下载 rawURL 到内存。仅用于无法自证完整性的小文件（如官方 SHA-256 清单）：
// 这类内容不能续传——否则两次请求之间上游若已更新，会拼出前后不一致的脏数据。
func (u *UpdateManager) downloadBytes(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	data, partPath, err := u.downloadBytesResumable(ctx, client, rawURL, maxBytes, false)
	// 小文件没有摘要可校验，也不值得留 .part 续传，读完就清掉
	discardDownloadedPart(partPath)
	return data, err
}

// downloadBytesResumable 把 rawURL 下载到 data/updates/<name>.part 并返回完整字节与 .part 路径。
// resume=true 时从已有 .part 的大小继续（Range: bytes=N-），供调用方按 SHA-256 校验的大文件使用；
// 调用方校验通过后应调用 commitDownloadedPart 原子落地，失败则 discardDownloadedPart。
func (u *UpdateManager) downloadBytesResumable(ctx context.Context, client *http.Client, rawURL string, maxBytes int64, resume bool) ([]byte, string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", err
	}
	if err := validateDownloadURL(parsed, u.allowLocal); err != nil {
		return nil, "", err
	}
	updatesDir := filepath.Join(u.dataDir, "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		return nil, "", fmt.Errorf("创建更新缓存目录 data/updates 失败: %w", err)
	}
	partPath := filepath.Join(updatesDir, downloadPartName(parsed))
	if !resume {
		_ = os.Remove(partPath)
	}

	var offset int64
	if st, err := os.Stat(partPath); err == nil && !st.IsDir() {
		offset = st.Size()
	}
	if offset > maxBytes {
		offset = 0
		_ = os.Remove(partPath)
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return nil, partPath, ctx.Err()
		}
		if _, err := u.downloadAttemptToPart(ctx, client, rawURL, partPath, offset, maxBytes); err != nil {
			if errors.Is(err, errDownloadRangeStale) {
				// 上游文件已变（Range 越界）：丢掉旧 .part 从头再来一次
				offset = 0
				_ = os.Remove(partPath)
				lastErr = err
				continue
			}
			return nil, partPath, err
		}
		data, err := os.ReadFile(partPath)
		if err != nil {
			return nil, partPath, err
		}
		if int64(len(data)) > maxBytes {
			_ = os.Remove(partPath)
			return nil, partPath, errors.New("下载文件超出安全体积上限")
		}
		return data, partPath, nil
	}
	if lastErr == nil {
		lastErr = errors.New("下载失败")
	}
	return nil, partPath, lastErr
}

// downloadAttemptToPart 发起一次带 Range 的 GET 并把响应追加写入 .part；返回已写入的总字节数。
func (u *UpdateManager) downloadAttemptToPart(ctx context.Context, client *http.Client, rawURL, partPath string, offset, maxBytes int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "KurumiFrp/"+version.Current)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	writeOffset := offset
	expected := int64(-1)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if offset == 0 {
			return 0, errors.New("服务器返回了非预期的分段响应")
		}
		total, ok := parseContentRangeTotal(resp.Header.Get("Content-Range"))
		if !ok || total > maxBytes {
			return 0, errors.New("下载文件超出安全体积上限或分段信息无效")
		}
		expected = total
	case http.StatusOK:
		// 首次下载，或服务器忽略 Range 只能整包重传：从 0 覆盖写入
		writeOffset = 0
		if resp.ContentLength > maxBytes {
			return 0, errors.New("下载文件超出安全体积上限")
		}
		expected = resp.ContentLength
	case http.StatusRequestedRangeNotSatisfiable:
		return 0, errDownloadRangeStale
	default:
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if err := f.Truncate(writeOffset); err != nil {
		return 0, err
	}
	if _, err := f.Seek(writeOffset, io.SeekStart); err != nil {
		return 0, err
	}
	written, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxBytes-writeOffset+1))
	if copyErr != nil {
		// 保留已写入的 .part，下次调用可从断点继续
		return writeOffset + written, copyErr
	}
	if writeOffset+written > maxBytes {
		_ = os.Remove(partPath)
		return 0, errors.New("下载文件超出安全体积上限")
	}
	if expected >= 0 && writeOffset+written != expected {
		// 长度对不上：留下 .part 供下次续传，不要当成完整文件
		return writeOffset + written, io.ErrUnexpectedEOF
	}
	return writeOffset + written, nil
}

// downloadPartName 由 URL 生成稳定的 .part 文件名：保留原始文件名便于排查，并用 URL 摘要区分不同版本/仓库。
func downloadPartName(parsed *url.URL) string {
	base := path.Base(strings.TrimSpace(parsed.Path))
	if base == "" || base == "." || base == "/" {
		base = "download"
	}
	var safe strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			safe.WriteRune(r)
		default:
			safe.WriteByte('_')
		}
	}
	name := strings.TrimLeft(safe.String(), ".")
	if name == "" {
		name = "download"
	}
	sum := sha256.Sum256([]byte(parsed.String()))
	return fmt.Sprintf("%s.%s.part", name, hex.EncodeToString(sum[:4]))
}

// commitDownloadedPart 在 SHA-256 校验通过后把完整 .part 原子改名为正式文件。
func commitDownloadedPart(partPath, finalPath string, perm os.FileMode) error {
	if strings.TrimSpace(partPath) == "" {
		return errors.New("缺少待落地的下载临时文件")
	}
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o700); err != nil {
		return err
	}
	return replaceFileAtomic(partPath, finalPath, perm)
}

// discardDownloadedPart 删除未通过校验或不再需要的 .part（宽容失败）。
func discardDownloadedPart(partPath string) {
	if strings.TrimSpace(partPath) == "" {
		return
	}
	_ = os.Remove(partPath)
}

// parseContentRangeTotal 解析 Content-Range 的总长度（"bytes 100-199/1000" → 1000）；"*" 表示未知。
func parseContentRangeTotal(header string) (int64, bool) {
	s := strings.TrimSpace(header)
	slash := strings.LastIndexByte(s, '/')
	if slash < 0 {
		return 0, false
	}
	totalStr := strings.TrimSpace(s[slash+1:])
	if totalStr == "*" || totalStr == "" {
		return -1, true
	}
	total, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || total < 0 {
		return 0, false
	}
	return total, true
}

// safeAssetFileName 把发布资产名收敛成安全的纯文件名，避免路径穿越。
func safeAssetFileName(raw string) string {
	base := path.Base(strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/")))
	switch base {
	case "", ".", "/", "..":
		return "update-package"
	}
	return base
}

func extractFRPMembers(assetName string, archiveBytes []byte) ([]byte, []byte, []byte, error) {
	wantFrpc := binaryFileName("frpc")
	wantFrps := binaryFileName("frps")
	var frpcRaw, frpsRaw, licRaw []byte

	if strings.HasSuffix(strings.ToLower(assetName), ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("解压官方 ZIP 失败: %w", err)
		}
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			base := path.Base(strings.ReplaceAll(f.Name, "\\", "/"))
			if base != wantFrpc && base != wantFrps && base != "LICENSE" {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, nil, nil, err
			}
			b, err := io.ReadAll(io.LimitReader(rc, maxUpdateArchiveBytes))
			rc.Close()
			if err != nil {
				return nil, nil, nil, err
			}
			switch base {
			case wantFrpc:
				frpcRaw = b
			case wantFrps:
				frpsRaw = b
			case "LICENSE":
				licRaw = b
			}
		}
	} else {
		gz, err := gzip.NewReader(bytes.NewReader(archiveBytes))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("解压官方 tar.gz 失败: %w", err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, nil, nil, err
			}
			if hdr.Typeflag != tar.TypeReg {
				continue
			}
			base := path.Base(hdr.Name)
			if base != wantFrpc && base != wantFrps && base != "LICENSE" {
				continue
			}
			b, err := io.ReadAll(io.LimitReader(tr, maxUpdateArchiveBytes))
			if err != nil {
				return nil, nil, nil, err
			}
			switch base {
			case wantFrpc:
				frpcRaw = b
			case wantFrps:
				frpsRaw = b
			case "LICENSE":
				licRaw = b
			}
		}
	}

	if len(frpcRaw) == 0 || len(frpsRaw) == 0 {
		return nil, nil, nil, errors.New("压缩包内未找到完整的 frpc 与 frps 可执行文件")
	}
	return frpcRaw, frpsRaw, licRaw, nil
}

// replaceFileAtomic 用改名替换目标文件，并保证任何一步失败后目标文件都还可用。
// 旧实现在 Windows 上先 os.Remove(dst) 再 Rename，第二次 Rename 失败时目标文件已经被删掉（#34）；
// 现在改为「tmp → dst」失败时先把 dst 备成 .old，再让 tmp 顶替，失败就把 .old 移回。
func replaceFileAtomic(tmpPath, dstPath string, perm os.FileMode) error {
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, dstPath); err == nil {
		return nil
	}
	if _, statErr := os.Stat(dstPath); statErr != nil {
		// 目标不存在时不需要备份，直接再试一次
		return os.Rename(tmpPath, dstPath)
	}

	backupPath := dstPath + ".old"
	_ = os.Remove(backupPath)
	if err := os.Rename(dstPath, backupPath); err != nil {
		// 备份失败：目标保持原样，直接报错
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		if rbErr := os.Rename(backupPath, dstPath); rbErr != nil {
			return fmt.Errorf("%w（回退旧文件失败: %v）", err, rbErr)
		}
		return err
	}
	_ = os.Remove(backupPath)
	return nil
}

// DetectedSystemProxy returns the currently active OS default proxy URL (e.g. Windows WinINET system proxy), if any.
func (u *UpdateManager) DetectedSystemProxy() string {
	return detectPlatformSystemProxy()
}

// parseWinINETProxyString converts Windows Internet Settings ProxyServer strings
// (such as "127.0.0.1:2080" or "https=127.0.0.1:2080;http=127.0.0.1:2080;socks=127.0.0.1:1080")
// into a standard proxy URL understood by Go net/http.Transport.
func parseWinINETProxyString(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "=") && !strings.Contains(s, ";") {
		norm, err := normalizeProxyURL(s)
		if err == nil {
			return norm
		}
		return ""
	}
	kv := make(map[string]string)
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if eq := strings.IndexByte(part, '='); eq > 0 {
			k := strings.ToLower(strings.TrimSpace(part[:eq]))
			v := strings.TrimSpace(part[eq+1:])
			if v != "" {
				kv[k] = v
			}
		} else if kv["default"] == "" {
			kv["default"] = part
		}
	}
	for _, key := range []string{"https", "http", "default"} {
		if v := kv[key]; v != "" {
			if norm, err := normalizeProxyURL(v); err == nil {
				return norm
			}
		}
	}
	if v := kv["socks"]; v != "" {
		if !strings.Contains(v, "://") {
			v = "socks5://" + v
		}
		if norm, err := normalizeProxyURL(v); err == nil {
			return norm
		}
	}
	return ""
}

func detectLinuxARMVariant() string {
	v := strings.TrimSpace(version.BuildVariant)
	if v == "arm" || v == "arm_hf" {
		return v
	}
	// Fallback: inspect ELF e_flags (EF_ARM_ABI_FLOAT_HARD = 0x00000400) on /proc/self/exe
	if exe, err := os.Executable(); err == nil {
		if hdr, err := os.ReadFile(exe); err == nil && len(hdr) >= 40 && hdr[0] == 0x7f && hdr[1] == 'E' && hdr[2] == 'L' && hdr[3] == 'F' && hdr[4] == 1 {
			// 32-bit little-endian ELF: e_flags at offset 36..40
			eFlags := uint32(hdr[36]) | uint32(hdr[37])<<8 | uint32(hdr[38])<<16 | uint32(hdr[39])<<24
			if eFlags&0x00000400 == 0 && eFlags != 0 {
				return "arm"
			}
		}
	}
	return "arm_hf"
}
