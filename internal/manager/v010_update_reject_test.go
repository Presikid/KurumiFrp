package manager

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// v010ChecksumServer 模拟 fatedier/frp 的 releases/latest 重定向 + SHA-256 清单 + 资产下载。
// assetName/assetBody 为空时资产路径一律 404（用于「清单有摘要但下载地址不可用」之外的场景）。
func v010ChecksumServer(t *testing.T, checksumBody, assetName string, assetBody []byte) *httptest.Server {
	t.Helper()
	const repoBase = "/fatedier/frp/releases"
	const tag = "v0.99.0"
	var srvURL string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == repoBase+"/latest":
			http.Redirect(w, r, srvURL+repoBase+"/tag/"+tag, http.StatusFound)
		case r.URL.Path == repoBase+"/tag/"+tag:
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == repoBase+"/download/"+tag+"/frp_sha256_checksums.txt":
			_, _ = w.Write([]byte(checksumBody))
		case assetName != "" && r.URL.Path == repoBase+"/download/"+tag+"/"+assetName:
			_, _ = w.Write(assetBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	srvURL = ts.URL
	return ts
}

func v010NewFRPUpdateManager(t *testing.T, webBase string) (*UpdateManager, string) {
	t.Helper()
	dir := t.TempDir()
	um := NewUpdateManager(dir, nil, nil)
	// 走 httptest 的 127.0.0.1 必须显式允许本地地址。
	um.webBase = webBase
	um.allowLocal = true
	return um, dir
}

// v010SeedBinDir 预置 data/bin/frpc，便于断言失败路径「不改动既有核心、也不新增 frps」。
func v010SeedBinDir(t *testing.T, dataDir string) (frpcPath, frpsPath string) {
	t.Helper()
	binDir := filepath.Join(dataDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir data/bin: %v", err)
	}
	frpcPath = filepath.Join(binDir, "frpc")
	frpsPath = filepath.Join(binDir, "frps")
	if err := os.WriteFile(frpcPath, []byte("old-core"), 0o755); err != nil {
		t.Fatalf("seed frpc: %v", err)
	}
	return frpcPath, frpsPath
}

func v010AssertCoreUntouched(t *testing.T, frpcPath, frpsPath string) {
	t.Helper()
	if got := v010ReadFile(t, frpcPath); got != "old-core" {
		t.Fatalf("失败路径不应改动既有 frpc，实际 %q", got)
	}
	if _, err := os.Stat(frpsPath); !os.IsNotExist(err) {
		t.Fatalf("失败路径不应新增 frps，stat err=%v", err)
	}
	for _, suffix := range []string{".new", ".old"} {
		if _, err := os.Stat(frpcPath + suffix); !os.IsNotExist(err) {
			t.Fatalf("失败路径不应留下 %s 临时文件，stat err=%v", suffix, err)
		}
	}
}

// #58：清单摘要与下载内容不符时必须拒绝安装，data/bin 既不新增也不改动任何核心。
func TestV010Update_DigestMismatchRejectsAndKeepsBinDir(t *testing.T) {
	slug, ext, supported := frpPlatformSlug()
	if !supported {
		t.Skip("当前 GOOS/GOARCH 不支持自动更新")
	}
	assetName := fmt.Sprintf("frp_0.99.0_%s%s", slug, ext)
	// 清单里给一个格式合法但与内容不符的摘要（全 0）。
	checksumBody := strings.Repeat("0", 64) + "  " + assetName + "\n"
	ts := v010ChecksumServer(t, checksumBody, assetName, []byte("this-body-does-not-match-the-digest"))

	um, dataDir := v010NewFRPUpdateManager(t, ts.URL)
	frpcPath, frpsPath := v010SeedBinDir(t, dataDir)

	_, _, err := um.ApplyFRPUpdate(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "SHA-256 校验不一致") {
		t.Fatalf("摘要不符必须拒绝安装，实际 err=%v", err)
	}
	v010AssertCoreUntouched(t, frpcPath, frpsPath)

	// 被拒绝的下载不能把半截 .part 留在 data/updates 里。
	updatesDir := filepath.Join(dataDir, "updates")
	if entries, err := os.ReadDir(updatesDir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".part") {
				t.Fatalf("摘要不符后仍残留 .part: %s", e.Name())
			}
		}
	}
}

// #58：清单里没有当前平台的目标资产时必须报错，绝不能进入下载/安装。
func TestV010Update_MissingAssetInManifestRejects(t *testing.T) {
	for _, body := range []string{
		"", // 空清单：downloadChecksums 直接报错
		strings.Repeat("a", 64) + "  some-other-package.tar.gz\n", // 有内容但没有目标资产
	} {
		ts := v010ChecksumServer(t, body, "", nil)
		um, dataDir := v010NewFRPUpdateManager(t, ts.URL)
		frpcPath, frpsPath := v010SeedBinDir(t, dataDir)

		_, _, err := um.ApplyFRPUpdate(context.Background(), nil)
		if err == nil {
			t.Fatalf("清单缺少目标资产时必须报错（manifest=%q）", body)
		}
		v010AssertCoreUntouched(t, frpcPath, frpsPath)
	}
}

// #58：同一资产在清单里出现两个不同摘要 = 上游清单被污染，必须直接报冲突而不是任选其一。
func TestV010Update_ChecksumManifestConflictingDigests(t *testing.T) {
	dir := t.TempDir()
	um := NewUpdateManager(dir, nil, nil)
	client := v010NewLocalClient(t, um)

	serve := func(body string) *httptest.Server {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		return ts
	}

	conflict := strings.Repeat("a", 64) + "  KurumiFRP-0.10.0-linux-arm64.tar.gz\n" +
		strings.Repeat("b", 64) + "  KurumiFRP-0.10.0-linux-arm64.tar.gz\n"
	ts := serve(conflict)
	if _, err := um.downloadChecksums(context.Background(), client, ts.URL+"/frp_sha256_checksums.txt"); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatalf("同资产不同摘要必须报冲突，实际 err=%v", err)
	}

	// 重复但相同的摘要只是冗余，不应误报。
	dupSame := strings.Repeat("c", 64) + "  pkg.tar.gz\n" + strings.Repeat("c", 64) + "  ./pkg.tar.gz\n"
	ts2 := serve(dupSame)
	sums, err := um.downloadChecksums(context.Background(), client, ts2.URL+"/frp_sha256_checksums.txt")
	if err != nil {
		t.Fatalf("相同摘要的重复条目不应报错: %v", err)
	}
	if len(sums) != 1 || sums["pkg.tar.gz"] != strings.Repeat("c", 64) {
		t.Fatalf("清单解析结果异常: %v", sums)
	}
}

// #58：清单里的摘要不是 64 位 hex 时必须视为无效清单（不能静默当成可用摘要）。
func TestV010Update_ChecksumManifestInvalidDigestRejected(t *testing.T) {
	dir := t.TempDir()
	um := NewUpdateManager(dir, nil, nil)
	client := v010NewLocalClient(t, um)

	for name, body := range map[string]string{
		"63 位":      strings.Repeat("a", 63) + "  pkg.tar.gz\n",
		"65 位":      strings.Repeat("a", 65) + "  pkg.tar.gz\n",
		"非 hex":     strings.Repeat("z", 64) + "  pkg.tar.gz\n",
		"空摘要":       "  pkg.tar.gz\n",
		"完全无字段":     "\n",
		"只有文件名没有摘要": "pkg.tar.gz\n",
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		_, err := um.downloadChecksums(context.Background(), client, ts.URL+"/frp_sha256_checksums.txt")
		ts.Close()
		if err == nil {
			t.Fatalf("%s 的清单摘要不可用时必须报错", name)
		}
	}
}

// #58 + #60：非法更新包（Linux 非 tar.gz/非 gzip、Windows 非 MZ）必须在触碰可执行文件之前被拒绝。
func TestV010Update_SelfUpdateRejectsInvalidPackageKeepsExe(t *testing.T) {
	dir := t.TempDir()
	exeName := "kurumifrp"
	pkgName := "KurumiFRP-0.10.0-linux-" + "pkg" + ".tar.gz"
	if os.PathSeparator == '\\' {
		exeName = "kurumifrp.exe"
		pkgName = "KurumiFRP-0.10.0-Setup.exe"
	}
	exePath := filepath.Join(dir, exeName)
	oldExe := []byte("old-executable-bytes")
	if err := os.WriteFile(exePath, oldExe, 0o755); err != nil {
		t.Fatalf("seed exe: %v", err)
	}
	pkgPath := filepath.Join(dir, pkgName)
	if err := os.WriteFile(pkgPath, []byte("definitely-not-a-valid-update-package"), 0o600); err != nil {
		t.Fatalf("seed pkg: %v", err)
	}

	if err := executePlatformSelfUpdate(pkgPath, exePath, dir, "", nil, nil); err == nil {
		t.Fatal("非法更新包必须报错，不能让自更新继续")
	}
	if got := v010ReadFile(t, exePath); got != string(oldExe) {
		t.Fatalf("非法更新包不得改动当前可执行文件，实际 %q", got)
	}
	// 拒绝路径也不能在可执行文件目录里留下 .kurumifrp.new.* 临时文件。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".kurumifrp.new.") {
			t.Fatalf("拒绝路径残留临时可执行文件: %s", e.Name())
		}
	}
}
