package manager

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func v010ReadFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

// #34：替换失败时目标文件必须还在，成功时不留 .old 备份。
func TestV010Update_ReplaceFileAtomicKeepsTargetOnFailure(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "frps")
	if err := os.WriteFile(dst, []byte("old-core"), 0o755); err != nil {
		t.Fatal(err)
	}

	tmp := filepath.Join(dir, "frps.new")
	if err := os.WriteFile(tmp, []byte("new-core"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceFileAtomic(tmp, dst, 0o755); err != nil {
		t.Fatalf("replaceFileAtomic failed: %v", err)
	}
	if got := v010ReadFile(t, dst); got != "new-core" {
		t.Fatalf("dst = %q, want new-core", got)
	}
	if _, err := os.Stat(dst + ".old"); !os.IsNotExist(err) {
		t.Fatalf("expected .old cleaned up, stat err=%v", err)
	}

	// tmp 不存在 → 两步改名回退，dst 必须原样保留
	if err := replaceFileAtomic(filepath.Join(dir, "missing.new"), dst, 0o755); err == nil {
		t.Fatal("expected replaceFileAtomic to fail when tmp is missing")
	}
	if got := v010ReadFile(t, dst); got != "new-core" {
		t.Fatalf("dst lost after failed replace: %q", got)
	}
	if _, err := os.Stat(dst + ".old"); !os.IsNotExist(err) {
		t.Fatalf("expected no .old leftover after rollback, stat err=%v", err)
	}
}

func v010NewLocalClient(t *testing.T, um *UpdateManager) *http.Client {
	t.Helper()
	um.allowLocal = true
	client, err := um.httpClient("", 10*time.Second)
	if err != nil {
		t.Fatalf("httpClient: %v", err)
	}
	return client
}

// #37：已有 .part 时带 Range 续传，校验后原子改名。
func TestV010Update_DownloadResumesFromPartAndCommits(t *testing.T) {
	payload := bytes.Repeat([]byte("Kurumi"), 40) // 240 bytes
	var rangeMu sync.Mutex
	sawRange := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		rangeMu.Lock()
		sawRange = rng
		rangeMu.Unlock()
		if rng == "" {
			_, _ = w.Write(payload)
			return
		}
		var off int
		if _, err := fmt.Sscanf(rng, "bytes=%d-", &off); err != nil || off <= 0 || off >= len(payload) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[off:])
	}))
	defer ts.Close()

	dir := t.TempDir()
	um := NewUpdateManager(dir, nil, nil)
	client := v010NewLocalClient(t, um)

	rawURL := ts.URL + "/releases/download/v1.0.0/pkg.tar.gz"
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	updatesDir := filepath.Join(dir, "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	partPath := filepath.Join(updatesDir, downloadPartName(parsed))
	if err := os.WriteFile(partPath, payload[:100], 0o600); err != nil {
		t.Fatal(err)
	}

	data, gotPart, err := um.downloadBytesResumable(context.Background(), client, rawURL, int64(len(payload))+1024, true)
	if err != nil {
		t.Fatalf("downloadBytesResumable: %v", err)
	}
	if gotPart != partPath {
		t.Fatalf("part path = %q, want %q", gotPart, partPath)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("resumed bytes mismatch: len=%d", len(data))
	}
	rangeMu.Lock()
	rng := sawRange
	rangeMu.Unlock()
	if rng != "bytes=100-" {
		t.Fatalf("expected resume Range header, got %q", rng)
	}

	finalPath := filepath.Join(updatesDir, safeAssetFileName("pkg.tar.gz"))
	if err := commitDownloadedPart(gotPart, finalPath, 0o600); err != nil {
		t.Fatalf("commitDownloadedPart: %v", err)
	}
	if _, err := os.Stat(gotPart); !os.IsNotExist(err) {
		t.Fatalf("expected .part to be renamed away, stat err=%v", err)
	}
	if got := v010ReadFile(t, finalPath); got != string(payload) {
		t.Fatalf("committed file mismatch: len=%d", len(got))
	}
}

// #37：服务器忽略 Range（回 200 整包）时必须从头覆盖写，不能把旧 .part 拼进来。
func TestV010Update_DownloadRewritesWhenRangeIgnored(t *testing.T) {
	payload := []byte("FULL-BODY-PAYLOAD-WITHOUT-RESUME")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload) // 永远 200 整包，不理会 Range
	}))
	defer ts.Close()

	dir := t.TempDir()
	um := NewUpdateManager(dir, nil, nil)
	client := v010NewLocalClient(t, um)
	rawURL := ts.URL + "/pkg.bin"
	parsed, _ := url.Parse(rawURL)
	updatesDir := filepath.Join(dir, "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(updatesDir, downloadPartName(parsed)), []byte("STALE-PREFIX"), 0o600); err != nil {
		t.Fatal(err)
	}

	data, partPath, err := um.downloadBytesResumable(context.Background(), client, rawURL, 1<<20, true)
	if err != nil {
		t.Fatalf("downloadBytesResumable: %v", err)
	}
	defer discardDownloadedPart(partPath)
	if !bytes.Equal(data, payload) {
		t.Fatalf("expected whole-body rewrite, got %q", string(data))
	}

	// downloadBytes（校验清单这类小文件）不允许续传：必须整包重下
	var rangeMU sync.Mutex
	rangeSeen := ""
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeMU.Lock()
		rangeSeen = r.Header.Get("Range")
		rangeMU.Unlock()
		_, _ = w.Write([]byte("a  " + "x\n"))
	}))
	defer ts2.Close()
	if _, err := um.downloadBytes(context.Background(), client, ts2.URL+"/SHA256SUMS.txt", 1<<20); err != nil {
		t.Fatalf("downloadBytes: %v", err)
	}
	rangeMU.Lock()
	rng := rangeSeen
	rangeMU.Unlock()
	if rng != "" {
		t.Fatalf("checksum download must not resume, got Range %q", rng)
	}
}

func TestV010Update_ParseContentRangeTotal(t *testing.T) {
	cases := map[string]int64{
		"bytes 100-199/1000": 1000,
		"bytes 0-0/1":        1,
		"bytes 5-9/*":        -1,
	}
	for header, want := range cases {
		got, ok := parseContentRangeTotal(header)
		if !ok || got != want {
			t.Fatalf("parseContentRangeTotal(%q) = %d,%v want %d,true", header, got, ok, want)
		}
	}
	if _, ok := parseContentRangeTotal("garbage"); ok {
		t.Fatal("expected invalid Content-Range to be rejected")
	}
}

// #36：Purge 之后在途拉取任务的 gen 失效，不得再写回条目/PreferHD。
func TestV010Update_PurgeInvalidatesInFlightPullGeneration(t *testing.T) {
	dir := t.TempDir()
	m := NewAssetPackManager(dir, nil, nil)
	entry := AssetManifestEntry{ID: "02", Key: "k_02", Title: "场景"}
	meta := AssetFileMeta{Width: 1280, Height: 720}
	sha := strings.Repeat("a", 64)

	m.mu.Lock()
	m.pullGen = 7
	m.downloading = true
	m.mu.Unlock()

	m.recordVerifiedAsset(7, entry, meta, "k_02.jpg", sha, 32)
	if got := m.Status().InstalledCount; got != 1 {
		t.Fatalf("expected 1 recorded asset, got %d", got)
	}

	if _, err := m.Purge(); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	st := m.Status()
	if st.Downloading {
		t.Fatal("Purge must clear downloading flag")
	}
	if st.InstalledCount != 0 || st.PreferHD {
		t.Fatalf("unexpected status after purge: %+v", st)
	}

	// 旧 gen 的收尾写入必须被忽略
	m.recordVerifiedAsset(7, entry, meta, "k_02.jpg", sha, 32)
	st = m.Status()
	if st.InstalledCount != 0 || st.PreferHD || st.Installed {
		t.Fatalf("stale generation wrote state back: %+v", st)
	}

	// 新 gen 才能写回
	m.mu.Lock()
	m.pullGen++
	gen := m.pullGen
	m.mu.Unlock()
	m.recordVerifiedAsset(gen, entry, meta, "k_02.jpg", sha, 32)
	if got := m.Status().InstalledCount; got != 1 {
		t.Fatalf("expected fresh generation to record asset, got %d", got)
	}
}

// #38：摘要缺失/非法一律不算缓存命中，也不能被当作可下载条目。
func TestV010Update_SHA256Strictness(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "k_02.jpg")
	body := []byte("original-artwork-bytes")
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])

	if _, ok := verifyExistingFileSHA256(p, ""); ok {
		t.Fatal("empty digest must not be treated as cache hit")
	}
	if _, ok := verifyExistingFileSHA256(p, "deadbeef"); ok {
		t.Fatal("short digest must not be treated as cache hit")
	}
	if _, ok := verifyExistingFileSHA256(p, strings.Repeat("z", 64)); ok {
		t.Fatal("non-hex digest must not be treated as cache hit")
	}
	if _, ok := verifyExistingFileSHA256(p, strings.Repeat("0", 64)); ok {
		t.Fatal("mismatched digest must not be treated as cache hit")
	}
	if size, ok := verifyExistingFileSHA256(p, hexSum); !ok || size != int64(len(body)) {
		t.Fatalf("valid digest should hit: size=%d ok=%v", size, ok)
	}

	for _, bad := range []string{"", "abc", strings.Repeat("z", 64), strings.Repeat("a", 63), strings.Repeat("a", 65)} {
		if validSHA256Hex(bad) {
			t.Fatalf("validSHA256Hex(%q) should be false", bad)
		}
	}
	if !validSHA256Hex(hexSum) {
		t.Fatal("validSHA256Hex should accept a real digest")
	}

	// 摘要缺失的下载入口直接拒绝
	if _, err := downloadAndVerifyAsset(context.Background(), nil, "https://example.invalid/x.jpg", p, ""); err == nil {
		t.Fatal("expected downloadAndVerifyAsset to reject missing digest")
	}
}

func TestV010Update_SafeAssetFileName(t *testing.T) {
	cases := map[string]string{
		"KurumiFRP-0.10.0-linux-amd64.tar.gz": "KurumiFRP-0.10.0-linux-amd64.tar.gz",
		"../../etc/passwd":                    "passwd",
		`..\..\windows\system32\evil.exe`:     "evil.exe",
		"":                                    "update-package",
		"..":                                  "update-package",
	}
	for raw, want := range cases {
		if got := safeAssetFileName(raw); got != want {
			t.Fatalf("safeAssetFileName(%q) = %q, want %q", raw, got, want)
		}
	}
}

// #39：frps 冒烟失败必须整体拒绝安装，data/bin 保持原样、不留残骸。
func TestV010Update_FRPUpdateRejectsBrokenFrps(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("mock cores are shell scripts; linux only")
	}
	slug, ext, supported := frpPlatformSlug()
	if !supported {
		t.Skip("unsupported GOOS/GOARCH")
	}
	assetName := fmt.Sprintf("frp_0.99.0_%s%s", slug, ext)
	goodCore := []byte("#!/bin/sh\necho 0.99.0\n")
	badCore := []byte("#!/bin/sh\necho 'frps exploded' >&2; exit 3\n")

	var archiveBuf bytes.Buffer
	writeArchive := func(body map[string][]byte) []byte {
		archiveBuf.Reset()
		gz := gzip.NewWriter(&archiveBuf)
		tw := tar.NewWriter(gz)
		for name, b := range body {
			_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(b)), Typeflag: tar.TypeReg})
			_, _ = tw.Write(b)
		}
		_ = tw.Close()
		_ = gz.Close()
		return append([]byte(nil), archiveBuf.Bytes()...)
	}
	archiveBytes := writeArchive(map[string][]byte{
		"frp_0.99.0/frpc": goodCore,
		"frp_0.99.0/frps": badCore,
	})
	sum := sha256.Sum256(archiveBytes)
	sumHex := hex.EncodeToString(sum[:])

	var srvURL string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fatedier/frp/releases/latest":
			http.Redirect(w, r, srvURL+"/fatedier/frp/releases/tag/v0.99.0", http.StatusFound)
		case "/fatedier/frp/releases/tag/v0.99.0":
			w.WriteHeader(http.StatusOK)
		case "/fatedier/frp/releases/download/v0.99.0/frp_sha256_checksums.txt":
			_, _ = w.Write([]byte(sumHex + "  " + assetName + "\n"))
		case "/fatedier/frp/releases/download/v0.99.0/" + assetName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	srvURL = ts.URL

	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntimeSupervisor(dir, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.StopAll()

	um := NewUpdateManager(dir, rt, nil)
	um.webBase = ts.URL
	um.allowLocal = true

	_, _, err = um.ApplyFRPUpdate(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "frps") {
		t.Fatalf("expected frps smoke failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "frps exploded") {
		t.Fatalf("expected stderr detail in error, got %v", err)
	}
	binDir := filepath.Join(dir, "bin")
	if entries, err := os.ReadDir(binDir); err == nil && len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("data/bin must stay untouched, found %v", names)
	}
	updatesDir := filepath.Join(dir, "updates")
	if entries, err := os.ReadDir(updatesDir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".part") || strings.HasSuffix(e.Name(), ".new") {
				t.Fatalf("leftover temp file after rejected update: %s", e.Name())
			}
		}
	}
}

// #35：systemd 托管（INVOCATION_ID 存在）时自更新必须以退出码 42 结束，让 unit 重新拉起。
func TestV010Update_SystemdSelfUpdateExits42(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix shell scripts used as mock executables")
	}
	exeDir := t.TempDir()
	curExe := filepath.Join(exeDir, "kurumifrp")
	if err := os.WriteFile(curExe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	newMain := []byte("#!/bin/sh\nif [ \"$1\" = \"-version\" ]; then echo 0.10.0; fi\nexit 0\n")
	var archiveBuf bytes.Buffer
	gz := gzip.NewWriter(&archiveBuf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "kurumifrp", Mode: 0o755, Size: int64(len(newMain)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(newMain); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()

	pkgDir, err := os.MkdirTemp("", "kurumifrp-update-*")
	if err != nil {
		t.Fatal(err)
	}
	pkgPath := filepath.Join(pkgDir, "KurumiFRP-0.10.0-linux-amd64.tar.gz")
	if err := os.WriteFile(pkgPath, archiveBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("INVOCATION_ID", "test-invocation")
	exitCodes := make(chan int, 1)
	if err := executePlatformSelfUpdate(pkgPath, curExe, exeDir, "", nil, func(code int) {
		exitCodes <- code
	}); err != nil {
		t.Fatalf("executePlatformSelfUpdate: %v", err)
	}
	select {
	case code := <-exitCodes:
		if code != 42 {
			t.Fatalf("systemd self-update must exit 42, got %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onShutdown was never called")
	}
	if got := v010ReadFile(t, curExe); got != string(newMain) {
		t.Fatalf("binary not replaced: %q", got)
	}
}
