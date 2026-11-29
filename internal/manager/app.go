package manager

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Presikid/KurumiFrp/internal/version"
	"github.com/Presikid/KurumiFrp/web"
)

// App wires together single-user AuthManager, self-contained Store, Official FRP RuntimeSupervisor, and WebUI static assets.
type App struct {
	dataDir  string
	auth     *AuthManager
	store    *Store
	runtime  *RuntimeSupervisor
	updater  *UpdateManager
	assets   *AssetPackManager
	panel    *PanelManager
	staticFS http.Handler
	// staticText 预压缩文本类内嵌资源（index.html/style.css/js/*.js），staticETag 记录内嵌图片的内容哈希。
	staticText map[string]*staticTextAsset
	staticETag map[string]string
	stateSeq   atomic.Uint64
	exitCode   atomic.Int32
	metaMu     sync.RWMutex
	listenSpec string
	origArgs   []string
	onShutdown func()
}

// NewApp initializes the complete KurumiFrp backend application.
func NewApp(dataDir string, onShutdown func()) (*App, error) {
	auth, err := NewAuthManager(dataDir)
	if err != nil {
		return nil, err
	}
	store, err := NewStore(dataDir)
	if err != nil {
		return nil, err
	}
	app := &App{
		dataDir:    dataDir,
		auth:       auth,
		store:      store,
		onShutdown: onShutdown,
	}
	app.stateSeq.Store(1)

	rt, err := NewRuntimeSupervisor(dataDir, store, func() {
		app.stateSeq.Add(1)
	})
	if err != nil {
		return nil, err
	}
	app.runtime = rt
	app.updater = NewUpdateManager(dataDir, rt, func(code int) {
		app.exitCode.Store(int32(code))
		if onShutdown != nil {
			onShutdown()
		}
	})
	app.assets = NewAssetPackManager(dataDir, app.updater, func() {
		app.stateSeq.Add(1)
	})
	app.panel = NewPanelManager(dataDir)

	subFS, err := fs.Sub(web.Files, ".")
	if err != nil {
		return nil, err
	}
	if err := app.initStaticAssets(subFS); err != nil {
		return nil, err
	}
	app.staticFS = http.FileServer(http.FS(subFS))
	return app, nil
}

// SetListenAddr informs RuntimeSupervisor of the local callback port, records CLI restart metadata, and triggers AutoStart profiles.
func (a *App) SetListenAddr(addr string) {
	a.runtime.SetCallbackAddr(addr)
	a.runtime.StartAutoStarts()
}

// UpdateCallbackAddr updates RuntimeSupervisor's fallback callback address after a live panel port switch.
func (a *App) UpdateCallbackAddr(addr string) {
	a.runtime.SetCallbackAddr(addr)
	a.bumpState()
}

// SetPanelRebindHandler registers the live WebUI listener rebinding callback from cmd/kurumi/main.go.
func (a *App) SetPanelRebindHandler(listenAddr string, fn PanelRebindFunc) {
	a.panel.SetRebindHandler(listenAddr, fn)
}

// SetRuntimeMeta records the bound TCP listener address and CLI arguments for seamless self-updates.
func (a *App) SetRuntimeMeta(listenSpec string, origArgs []string) {
	a.metaMu.Lock()
	a.listenSpec = listenSpec
	a.origArgs = append([]string(nil), origArgs...)
	a.metaMu.Unlock()
	if a.panel != nil {
		a.panel.RecordBoundAddr(listenSpec)
	}
}

func (a *App) getRuntimeMeta() (string, []string) {
	a.metaMu.RLock()
	defer a.metaMu.RUnlock()
	return a.listenSpec, append([]string(nil), a.origArgs...)
}

// Close gracefully stops all running frpc and frps child processes.
func (a *App) Close() {
	if a.runtime != nil {
		a.runtime.StopAll()
	}
}

// ExitCode returns any requested process exit status (e.g. 42 for systemd self-update restart).
func (a *App) ExitCode() int {
	return int(a.exitCode.Load())
}

// Auth exposes the AuthManager for CLI maintenance commands.
func (a *App) Auth() *AuthManager {
	return a.auth
}

func (a *App) bumpState() {
	a.stateSeq.Add(1)
}

// ServeHTTP dispatches internal FRP webhooks, REST APIs, and embedded Tokisaki Kurumi WebUI assets.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")

	path := r.URL.Path

	// 1. Internal official frps HTTP Server Plugin callback (authenticated by per-process random secret)
	if strings.HasPrefix(path, "/internal/frps-plugin/") {
		srvID := strings.TrimPrefix(path, "/internal/frps-plugin/")
		a.runtime.HandleFRPSPlugin(w, r, srvID)
		return
	}

	// 3. Public session check & login endpoint (/api/logout 需要有效会话，已移入认证门禁之后)
	if path == "/api/session" && r.Method == http.MethodGet {
		user, ok := a.auth.Authenticated(r)
		needsSetup := a.auth.NeedsPasswordSetup()
		// 未认证时不得泄露真实管理员用户名与密码是否为空（#14）；首启提示仍由 needsPasswordSetup 驱动。
		resp := map[string]any{
			"authenticated":      ok,
			"username":           "",
			"needsPasswordSetup": needsSetup,
			"version":            version.Current,
			"activeAssetTier":    a.assets.ActiveTier(),
			"assetCacheToken":    a.assets.CacheToken(),
		}
		if ok {
			resp["username"] = user
			resp["defaultUsername"] = a.auth.Username()
		} else if needsSetup {
			resp["defaultUsername"] = "admin"
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if path == "/api/login" && r.Method == http.MethodPost {
		if !sameOriginRequest(r) {
			writeError(w, http.StatusForbidden, "跨站请求已被拦截")
			return
		}
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		sid, err := a.auth.Login(clientIPFromRequest(r), req.Username, req.Password)
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		setSessionCookie(w, r, sid)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                 true,
			"username":           a.auth.Username(),
			"needsPasswordSetup": a.auth.NeedsPasswordSetup(),
		})
		return
	}

	// 4. Strictly Authenticated API routes (zero access before login!)
	if strings.HasPrefix(path, "/api/") {
		username, ok := a.auth.Authenticated(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "登录会话已失效，请重新输入用户名与密码")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !a.auth.VerifyLocalToken(r) && !sameOriginRequest(r) {
			writeError(w, http.StatusForbidden, "跨站修改请求已被拦截")
			return
		}
		a.handleAPI(w, r, username)
		return
	}

	// 5. Static WebUI assets (transparently overlays downloaded GitHub HD artworks when enabled)
	if (strings.HasPrefix(path, "/assets/k_") || strings.HasPrefix(path, "/assets/s_")) && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if a.assets != nil && a.assets.ServeIfHD(w, r) {
			return
		}
		w.Header().Set("X-Kurumi-Asset-Tier", "embedded")
		// 内嵌图带内容哈希 ETag：未变时浏览器只做 304，不重下 8MB 立绘。
		// 用 5 分钟 max-age 而非 immutable：HD 原画与内嵌同名同 URL，长缓存会让「切到 HD」延迟生效。
		w.Header().Set("Cache-Control", "public, max-age=300, must-revalidate")
		if etag, ok := a.staticETag[path]; ok {
			w.Header().Set("ETag", etag)
			if etagMatches(r.Header.Get("If-None-Match"), etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}

	// 文本类内嵌资源：预压缩 + 内容哈希 ETag + 长缓存，避免每次进页面重下脚本。
	if asset, ok := a.staticText[path]; ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		serveStaticTextAsset(w, r, asset)
		return
	}
	a.staticFS.ServeHTTP(w, r)
}

// staticTextAsset is a pre-compressed embedded text asset (index.html / style.css / js/*.js).
type staticTextAsset struct {
	contentType  string
	cacheControl string
	etag         string
	raw          []byte
	gzipped      []byte
}

// initStaticAssets pre-generates gzip payloads and content-hash ETags for the embedded WebUI assets.
func (a *App) initStaticAssets(subFS fs.FS) error {
	a.staticText = make(map[string]*staticTextAsset, 4)
	a.staticETag = make(map[string]string, 96)

	textAssets := []struct {
		path         string
		contentType  string
		cacheControl string
	}{
		{"index.html", "text/html; charset=utf-8", "no-cache"},
		{"style.css", "text/css; charset=utf-8", "public, max-age=31536000, immutable"},
	}
	// 新前端把脚本拆成多个模块（web/js/*.js），全部按文本资源处理：预压缩 + 内容哈希 ETag + 长缓存。
	if entries, err := fs.ReadDir(subFS, "js"); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
				continue
			}
			textAssets = append(textAssets, struct {
				path         string
				contentType  string
				cacheControl string
			}{"js/" + e.Name(), "text/javascript; charset=utf-8", "public, max-age=31536000, immutable"})
		}
	}
	for _, ta := range textAssets {
		raw, err := fs.ReadFile(subFS, ta.path)
		if err != nil {
			return fmt.Errorf("读取内嵌资源 %s 失败: %w", ta.path, err)
		}
		// style.css / js 模块用一年期 immutable，但它们的 URL 不带哈希：
		// 升级后必须换 URL 才不会被旧缓存锁住，所以在 index.html 里给这两处引用带上版本号。
		if ta.path == "index.html" && version.Current != "" {
			raw = bytes.ReplaceAll(raw, []byte(`href="style.css"`), []byte(`href="style.css?v=`+version.Current+`"`))
			raw = bytes.ReplaceAll(raw, []byte(`src="app.js"`), []byte(`src="app.js?v=`+version.Current+`"`))
			raw = bytes.ReplaceAll(raw, []byte(`src="js/`), []byte(`src="js/`))
			// 每个脚本引用都追加版本号，保证升级后浏览器拿到新模块
			for _, name := range []string{"core.js", "frps.js", "frpc.js", "topology.js", "system.js"} {
				raw = bytes.ReplaceAll(raw, []byte(`src="js/`+name+`"`), []byte(`src="js/`+name+`?v=`+version.Current+`"`))
			}
		}
		var gz bytes.Buffer
		zw, err := gzip.NewWriterLevel(&gz, gzip.BestSpeed)
		if err != nil {
			return err
		}
		if _, err := zw.Write(raw); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		asset := &staticTextAsset{
			contentType:  ta.contentType,
			cacheControl: ta.cacheControl,
			etag:         contentETag(raw),
			raw:          raw,
			gzipped:      gz.Bytes(),
		}
		a.staticText["/"+ta.path] = asset
	}
	// "/" 直接返回 index.html；同时保留 /index.html 的哈希 ETag，避免 FileServer 的 301 重定向。
	a.staticText["/"] = a.staticText["/index.html"]

	err := fs.WalkDir(subFS, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		f, err := subFS.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, f)
		_ = f.Close()
		if copyErr != nil {
			return copyErr
		}
		a.staticETag["/"+p] = `"` + hex.EncodeToString(h.Sum(nil)) + `"`
		return nil
	})
	if err != nil {
		return fmt.Errorf("扫描内嵌素材失败: %w", err)
	}
	return nil
}

func contentETag(content []byte) string {
	sum := sha256.Sum256(content)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// etagMatches implements a tolerant If-None-Match check (handles weak validators and comma lists).
func etagMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}

func serveStaticTextAsset(w http.ResponseWriter, r *http.Request, asset *staticTextAsset) {
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Cache-Control", asset.cacheControl)
	w.Header().Set("ETag", asset.etag)
	w.Header().Set("Vary", "Accept-Encoding")
	if etagMatches(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body := asset.raw
	if acceptsGzip(r.Header.Get("Accept-Encoding")) {
		body = asset.gzipped
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(strings.ToLower(header), ",") {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(part, "gzip") {
			continue
		}
		if strings.Contains(part, "q=0") && !strings.Contains(part, "q=0.") {
			continue
		}
		return true
	}
	return false
}

func sanitizeDocForBrowser(doc ConfigDocument) ConfigDocument {
	if len(doc.Clients) == 0 {
		return doc
	}
	// 先复制切片再打码：直接原地清空会通过共享底层数组清掉 store 内存态里的远控密钥（#8）。
	clients := make([]ClientProfile, len(doc.Clients))
	copy(clients, doc.Clients)
	for i := range clients {
		clients[i].CtrlSecret = ""
		clients[i].AgentToken = ""
	}
	doc.Clients = clients
	return doc
}

func (a *App) handleAPI(w http.ResponseWriter, r *http.Request, username string) {
	switch r.URL.Path {
	case "/api/state":
		etag := fmt.Sprintf(`"s-%d"`, a.stateSeq.Load())
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		activeFile, doc := a.store.Snapshot()
		files, _ := a.store.ListConfigFiles()
		views := a.runtime.Views(doc)
		writeJSON(w, http.StatusOK, map[string]any{
			"version":             version.Current,
			"username":            username,
			"needsPasswordSetup":  a.auth.NeedsPasswordSetup(),
			"activeConfigFile":    activeFile,
			"activeConfigMissing": a.store.ActiveConfigMissing(),
			"activeConfigCorrupt": a.store.ActiveConfigCorruptFile(),
			"configFiles":         files,
			"config":              sanitizeDocForBrowser(doc),
			"runtime":             views,
			"core":                LocateBinaries(a.dataDir),
			"updateProxy":         a.updater.ProxyURL(),
			"systemProxy":         a.updater.DetectedSystemProxy(),
			"hdAssets":            a.assets.Status(),
			"panel":               a.panel.Status(),
		})

	case "/api/logout":
		if !a.requireWrite(w, r) {
			return
		}
		_ = a.auth.Logout(r)
		clearSessionCookie(w)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/api/account":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			CurrentPassword string `json:"currentPassword"`
			NewUsername     string `json:"newUsername"`
			NewPassword     string `json:"newPassword"`
			ConfirmPassword string `json:"confirmPassword"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.auth.UpdateCredentialsConfirmed(req.CurrentPassword, req.NewUsername, req.NewPassword, req.ConfirmPassword); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		clearSessionCookie(w)
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                 true,
			"username":           a.auth.Username(),
			"needsPasswordSetup": a.auth.NeedsPasswordSetup(),
		})

	case "/api/panel/settings":
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, a.panel.Status())
			return
		}
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			Port     int    `json:"port"`
			BindHost string `json:"bindHost"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		st, changed, err := a.panel.UpdatePort(req.Port, req.BindHost, a.store, a.runtime)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"changed": changed,
			"panel":   st,
		})

	// ==================== Bidirectional Live TOML Preview & Parse ====================

	case "/api/toml/parse":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			Kind       string         `json:"kind"`
			TOML       string         `json:"toml"`
			PrevServer *ServerProfile `json:"prevServer,omitempty"`
			PrevClient *ClientProfile `json:"prevClient,omitempty"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Kind == "frps" {
			base := ServerProfile{BindAddr: "0.0.0.0", BindPort: 7000}
			if req.PrevServer != nil {
				base = *req.PrevServer
			}
			upd, err := ApplyTOMLToServer(base, req.TOML)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"server": upd})
			return
		}
		baseCli := ClientProfile{ServerAddr: "127.0.0.1", ServerPort: 7000, Protocol: "tcp", TLSEnable: true}
		if req.PrevClient != nil {
			baseCli = *req.PrevClient
		}
		updCli, err := ApplyTOMLToClient(baseCli, req.TOML)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		updCli.CtrlSecret = ""
		updCli.AgentToken = ""
		writeJSON(w, http.StatusOK, map[string]any{"client": updCli})

	// ==================== Section 1: Server (frps) & Connection Dashboard ====================
	case "/api/servers/save":
		if !a.requireWrite(w, r) {
			return
		}
		var srv ServerProfile
		if err := readJSONBody(r, &srv); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(srv.Name) == "" {
			writeError(w, http.StatusBadRequest, "转发端配置名称不能为空")
			return
		}
		if srv.BindPort <= 0 || srv.BindPort > 65535 {
			writeError(w, http.StatusBadRequest, "监听端口需在 1~65535 之间")
			return
		}
		if _, err := ValidateAllowPortsSpec(srv.AllowPorts); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var saved ServerProfile
		err := a.store.Update(func(doc *ConfigDocument) error {
			if srv.ID == "" {
				srv.ID = newShortID("srv")
				srv.ConnPolicies = make(map[string]ConnPolicy)
				doc.Servers = append(doc.Servers, srv)
				saved = srv
				return nil
			}
			for i := range doc.Servers {
				if doc.Servers[i].ID == srv.ID {
					// F33: Always preserve authoritative live ConnPolicies from Store so stale server form drafts never clobber traffic/quotas!
					srv.ConnPolicies = doc.Servers[i].ConnPolicies
					if srv.AuthToken == "********" {
						srv.AuthToken = doc.Servers[i].AuthToken
					}
					doc.Servers[i] = srv
					saved = srv
					return nil
				}
			}
			doc.Servers = append(doc.Servers, srv)
			saved = srv
			return nil
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if a.runtime.IsInstanceRunning(saved.ID) {
			if err := a.runtime.StartServer(saved); err != nil {
				a.bumpState()
				writeError(w, http.StatusBadRequest, "配置已写入草稿，但新配置校验或平滑重启失败（原运行实例未中断）: "+err.Error())
				return
			}
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": saved.ID})

	case "/api/servers/save-toml":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID   string `json:"id"`
			TOML string `json:"toml"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var saved ServerProfile
		err := a.store.Update(func(doc *ConfigDocument) error {
			for i := range doc.Servers {
				if doc.Servers[i].ID == req.ID {
					upd, parseErr := ApplyTOMLToServer(doc.Servers[i], req.TOML)
					if parseErr != nil {
						return parseErr
					}
					if upd.BindPort <= 0 || upd.BindPort > 65535 {
						return errors.New("TOML 中监听端口 bindPort 需在 1~65535 之间")
					}
					doc.Servers[i] = upd
					saved = upd
					return nil
				}
			}
			return errors.New("未找到该转发端实例")
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if a.runtime.IsInstanceRunning(saved.ID) {
			if err := a.runtime.StartServer(saved); err != nil {
				a.bumpState()
				writeError(w, http.StatusBadRequest, "TOML 新配置校验或平滑重启失败（原运行实例未中断）: "+err.Error())
				return
			}
		}
		a.bumpState()
		rendered := RenderServerTOML(saved, ServerRuntimeInjections{Preview: true, MaskSecrets: false})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "server": saved, "toml": rendered.TOML})

	case "/api/servers/duplicate":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var newID string
		err := a.store.Update(func(doc *ConfigDocument) error {
			for _, s := range doc.Servers {
				if s.ID == req.ID {
					raw, _ := json.Marshal(s)
					var cp ServerProfile
					_ = json.Unmarshal(raw, &cp)
					cp.ID = newShortID("srv")
					cp.Name = s.Name + " (副本)"
					cp.AutoStart = false
					if cp.BindPort < 65500 {
						cp.BindPort++
					}
					cp.VhostHTTPPort = 0
					cp.VhostHTTPSPort = 0
					cp.ConnPolicies = make(map[string]ConnPolicy)
					doc.Servers = append(doc.Servers, cp)
					newID = cp.ID
					return nil
				}
			}
			return errors.New("未找到要复制的转发端配置")
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": newID})

	case "/api/servers/delete":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = a.runtime.StopInstance(req.ID)
		a.runtime.ClearInstanceError(req.ID)
		err := a.store.Update(func(doc *ConfigDocument) error {
			out := make([]ServerProfile, 0, len(doc.Servers))
			for _, s := range doc.Servers {
				if s.ID != req.ID {
					out = append(out, s)
				}
			}
			doc.Servers = out
			return nil
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/api/servers/control":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID     string `json:"id"`
			Action string `json:"action"` // start, stop, restart
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_, doc := a.store.Snapshot()
		var target *ServerProfile
		for i := range doc.Servers {
			if doc.Servers[i].ID == req.ID {
				target = &doc.Servers[i]
				break
			}
		}
		if target == nil {
			writeError(w, http.StatusNotFound, "未找到该转发端配置")
			return
		}
		var err error
		switch req.Action {
		case "start", "restart":
			err = a.runtime.StartServer(*target)
		case "stop":
			err = a.runtime.StopInstance(target.ID)
		default:
			err = errors.New("未知控制动作")
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/api/servers/conn-policy":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ServerID       string `json:"serverId"`
			ProxyName      string `json:"proxyName"`
			Enabled        bool   `json:"enabled"`
			TrafficLimitMB int64  `json:"trafficLimitMB"`
			SpeedLimitKBps int64  `json:"speedLimitKBps"`
			ExpiresAt      string `json:"expiresAt"`
			Note           string `json:"note"`
			ResetTraffic   bool   `json:"resetTraffic"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.ProxyName = strings.TrimSpace(req.ProxyName)
		if req.ProxyName == "" {
			writeError(w, http.StatusBadRequest, "连接名称不能为空")
			return
		}
		if strings.TrimSpace(req.ExpiresAt) != "" {
			if _, err := time.Parse(time.RFC3339, strings.TrimSpace(req.ExpiresAt)); err != nil {
				writeError(w, http.StatusBadRequest, "限时截止时间格式无效（需为 ISO8601/RFC3339）")
				return
			}
		}
		err := a.store.Update(func(doc *ConfigDocument) error {
			for i := range doc.Servers {
				if doc.Servers[i].ID == req.ServerID {
					if doc.Servers[i].ConnPolicies == nil {
						doc.Servers[i].ConnPolicies = make(map[string]ConnPolicy)
					}
					prev := doc.Servers[i].ConnPolicies[req.ProxyName]
					rawIn, rawOut := a.runtime.CurrentProxyRawTraffic(req.ServerID, req.ProxyName)
					pol := ConnPolicy{
						ProxyName:        req.ProxyName,
						Enabled:          req.Enabled,
						TrafficLimitMB:   maxInt64(0, req.TrafficLimitMB),
						SpeedLimitKBps:   maxInt64(0, req.SpeedLimitKBps),
						ExpiresAt:        strings.TrimSpace(req.ExpiresAt),
						RecordedInBytes:  prev.RecordedInBytes,
						RecordedOutBytes: prev.RecordedOutBytes,
						LastRawInBytes:   prev.LastRawInBytes,
						LastRawOutBytes:  prev.LastRawOutBytes,
						Note:             strings.TrimSpace(req.Note),
					}
					if req.ResetTraffic {
						pol.RecordedInBytes = 0
						pol.RecordedOutBytes = 0
						pol.LastRawInBytes = rawIn
						pol.LastRawOutBytes = rawOut
					}
					doc.Servers[i].ConnPolicies[req.ProxyName] = pol
					return nil
				}
			}
			return errors.New("未找到对应转发端配置")
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !req.Enabled {
			a.runtime.CloseOfflineProxies(req.ServerID)
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	// ==================== Section 2: Client (frpc) & Tunnels ====================
	case "/api/clients/save":
		if !a.requireWrite(w, r) {
			return
		}
		var cli ClientProfile
		if err := readJSONBody(r, &cli); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(cli.Name) == "" {
			writeError(w, http.StatusBadRequest, "客户端配置名称不能为空")
			return
		}
		if strings.TrimSpace(cli.ServerAddr) == "" {
			writeError(w, http.StatusBadRequest, "远端服务器地址不能为空")
			return
		}
		if cli.ServerPort <= 0 || cli.ServerPort > 65535 {
			writeError(w, http.StatusBadRequest, "服务器端口需在 1~65535 之间")
			return
		}
		var saved ClientProfile
		err := a.store.Update(func(doc *ConfigDocument) error {
			if cli.ID == "" {
				cli.ID = newShortID("cli")
				cli.CtrlSecret = randomTokenHex(16)
				cli.AgentToken = randomTokenHex(20)
				if cli.Tunnels == nil {
					cli.Tunnels = []TunnelRule{}
				}
				doc.Clients = append(doc.Clients, cli)
				saved = cli
				return nil
			}
			for i := range doc.Clients {
				if doc.Clients[i].ID == cli.ID {
					prev := doc.Clients[i]
					if cli.Tunnels == nil {
						cli.Tunnels = prev.Tunnels
					}
					if cli.CtrlSecret == "" {
						cli.CtrlSecret = prev.CtrlSecret
					}
					if cli.AgentToken == "" {
						cli.AgentToken = prev.AgentToken
					}
					if cli.AuthToken == "********" {
						cli.AuthToken = prev.AuthToken
					}
					if cli.OIDCClientSecret == "********" {
						cli.OIDCClientSecret = prev.OIDCClientSecret
					}
					doc.Clients[i] = cli
					saved = cli
					return nil
				}
			}
			cli.CtrlSecret = randomTokenHex(16)
			cli.AgentToken = randomTokenHex(20)
			doc.Clients = append(doc.Clients, cli)
			saved = cli
			return nil
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.runtime.ReloadOrRestartClient(saved); err != nil {
			a.bumpState()
			writeError(w, http.StatusBadRequest, "客户端配置校验或热重载失败: "+err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": saved.ID})

	case "/api/clients/save-toml":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID   string `json:"id"`
			TOML string `json:"toml"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var saved ClientProfile
		err := a.store.Update(func(doc *ConfigDocument) error {
			for i := range doc.Clients {
				if doc.Clients[i].ID == req.ID {
					upd, parseErr := ApplyTOMLToClient(doc.Clients[i], req.TOML)
					if parseErr != nil {
						return parseErr
					}
					if strings.TrimSpace(upd.ServerAddr) == "" || upd.ServerPort <= 0 || upd.ServerPort > 65535 {
						return errors.New("TOML 中 serverAddr 不能为空且 serverPort 需在 1~65535 之间")
					}
					doc.Clients[i] = upd
					saved = upd
					return nil
				}
			}
			return errors.New("未找到该客户端实例")
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.runtime.ReloadOrRestartClient(saved); err != nil {
			a.bumpState()
			writeError(w, http.StatusBadRequest, "TOML 配置校验或热重载失败: "+err.Error())
			return
		}
		a.bumpState()
		rendered := RenderClientTOML(saved, ClientRuntimeInjections{Preview: true, MaskSecrets: false})
		sanitized := saved
		sanitized.CtrlSecret = ""
		sanitized.AgentToken = ""
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "client": sanitized, "toml": rendered.TOML})

	case "/api/clients/duplicate":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var newID string
		err := a.store.Update(func(doc *ConfigDocument) error {
			for _, c := range doc.Clients {
				if c.ID == req.ID {
					raw, _ := json.Marshal(c)
					var cp ClientProfile
					_ = json.Unmarshal(raw, &cp)
					cp.ID = newShortID("cli")
					cp.Name = c.Name + " (副本)"
					cp.AutoStart = false
					cp.CtrlSecret = randomTokenHex(16)
					cp.AgentToken = randomTokenHex(20)
					for i := range cp.Tunnels {
						cp.Tunnels[i].ID = newShortID("tun")
						cp.Tunnels[i].Enabled = false
					}
					doc.Clients = append(doc.Clients, cp)
					newID = cp.ID
					return nil
				}
			}
			return errors.New("未找到要复制的客户端配置")
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": newID})

	case "/api/clients/delete":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = a.runtime.StopInstance(req.ID)
		a.runtime.ClearInstanceError(req.ID)
		err := a.store.Update(func(doc *ConfigDocument) error {
			out := make([]ClientProfile, 0, len(doc.Clients))
			for _, c := range doc.Clients {
				if c.ID != req.ID {
					out = append(out, c)
				}
			}
			doc.Clients = out
			return nil
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/api/clients/control":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ID     string `json:"id"`
			Action string `json:"action"` // start, stop, restart, reload
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_, doc := a.store.Snapshot()
		var target *ClientProfile
		for i := range doc.Clients {
			if doc.Clients[i].ID == req.ID {
				target = &doc.Clients[i]
				break
			}
		}
		if target == nil {
			writeError(w, http.StatusNotFound, "未找到该客户端配置")
			return
		}
		var err error
		switch req.Action {
		case "start", "restart":
			err = a.runtime.StartClient(*target)
		case "reload":
			err = a.runtime.ReloadOrRestartClient(*target)
		case "stop":
			err = a.runtime.StopInstance(target.ID)
		default:
			err = errors.New("未知控制动作")
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	// ==================== Section 2B: Connection-Based Remote Client Control & P2P ====================
	case "/api/remote/client":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		serverID := strings.TrimSpace(r.URL.Query().Get("serverId"))
		clientID := strings.TrimSpace(r.URL.Query().Get("clientId"))
		runID := strings.TrimSpace(r.URL.Query().Get("runId"))
		snap, err := a.runtime.FetchRemoteClient(r.Context(), serverID, clientID, remoteRunIDArgs(runID)...)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, snap)

	case "/api/remote/client/save":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ServerID            string        `json:"serverId"`
			ClientID            string        `json:"clientId"`
			RunID               string        `json:"runId"`
			Profile             ClientProfile `json:"profile"`
			AllowUpstreamChange bool          `json:"allowUpstreamChange"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		saved, tomlOut, err := a.runtime.SaveRemoteClient(r.Context(), req.ServerID, req.ClientID, req.Profile, req.AllowUpstreamChange, remoteRunIDArgs(req.RunID)...)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": saved, "toml": tomlOut})

	case "/api/remote/client/save-toml":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ServerID            string `json:"serverId"`
			ClientID            string `json:"clientId"`
			RunID               string `json:"runId"`
			TOML                string `json:"toml"`
			AllowUpstreamChange bool   `json:"allowUpstreamChange"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		saved, tomlOut, err := a.runtime.SaveRemoteClientTOML(r.Context(), req.ServerID, req.ClientID, req.TOML, req.AllowUpstreamChange, remoteRunIDArgs(req.RunID)...)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": saved, "toml": tomlOut})

	case "/api/remote/client/reload":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ServerID string `json:"serverId"`
			ClientID string `json:"clientId"`
			RunID    string `json:"runId"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.runtime.ReloadRemoteClient(r.Context(), req.ServerID, req.ClientID, remoteRunIDArgs(req.RunID)...); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/api/remote/p2p-pair":
		if !a.requireWrite(w, r) {
			return
		}
		var req P2PPairRequest
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		res, err := a.runtime.OrchestrateRemoteP2P(r.Context(), req)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, res)

	// ==================== Section 3: App Control (Software-Internal Configs, Logs, Update) ====================
	case "/api/configs/select":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			FileName    string `json:"fileName"`
			DisplayName string `json:"displayName"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		doc, err := a.store.SelectOrCreateConfig(req.FileName, req.DisplayName)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.runtime.ResetForConfigSwitch()
		a.runtime.StartAutoStarts()
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": sanitizeDocForBrowser(doc)})

	case "/api/configs/import-json":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			FileName  string          `json:"fileName"`
			Content   json.RawMessage `json:"content"`
			Activate  bool            `json:"activate"`
			Overwrite bool            `json:"overwrite"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		savedFile, err := a.store.ImportConfigDocument(req.FileName, req.Content, req.Activate, req.Overwrite)
		if err != nil {
			if errors.Is(err, ErrConfigExists) {
				writeError(w, http.StatusConflict, err.Error())
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Activate {
			a.runtime.ResetForConfigSwitch()
			a.runtime.StartAutoStarts()
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "fileName": savedFile})

	case "/api/configs/export-json":
		activeFile, doc := a.store.Snapshot()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, activeFile))
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(sanitizeDocForBrowser(doc))

	case "/api/configs/delete":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			FileName string `json:"fileName"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := a.store.DeleteConfigFile(req.FileName); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/api/configs/import-toml":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			Name string `json:"name"`
			Kind string `json:"kind"` // "frps", "frpc", or "" (auto-detect)
			TOML string `json:"toml"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		srv, cli, err := ParseTOMLAsProfile(req.Name, req.Kind, req.TOML)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var createdID string
		err = a.store.Update(func(doc *ConfigDocument) error {
			if srv != nil {
				doc.Servers = append(doc.Servers, *srv)
				createdID = srv.ID
			}
			if cli != nil {
				doc.Clients = append(doc.Clients, *cli)
				createdID = cli.ID
			}
			return nil
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		kindOut := "frpc"
		if srv != nil {
			kindOut = "frps"
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": kindOut, "id": createdID})

	case "/api/logs":
		id := r.URL.Query().Get("id")
		lines, _ := a.runtime.Logs(id)
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "lines": lines})

	case "/api/logs/stream":
		id := r.URL.Query().Get("id")
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeError(w, http.StatusInternalServerError, "streaming unsupported")
			return
		}
		lines, buf := a.runtime.Logs(id)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		for _, line := range lines {
			fmt.Fprintf(w, "data: %s\n\n", strings.ReplaceAll(line, "\n", " "))
		}
		flusher.Flush()
		if buf == nil {
			return
		}
		ch, unsub := buf.Subscribe()
		defer unsub()
		keepAlive := time.NewTicker(15 * time.Second)
		defer keepAlive.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case line, open := <-ch:
				if !open {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", strings.ReplaceAll(line, "\n", " "))
				flusher.Flush()
			case <-keepAlive.C:
				fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
			}
		}

	case "/api/update/settings":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ProxyURL string `json:"proxyURL"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		saved, err := a.updater.SaveProxyURL(req.ProxyURL)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "proxyURL": saved})

	case "/api/update/check":
		var proxyOverride *string
		if r.Method == http.MethodPost {
			if !a.requireWrite(w, r) {
				return
			}
			var req struct {
				ProxyURL *string `json:"proxyURL"`
			}
			if err := readJSONBody(r, &req); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			proxyOverride = req.ProxyURL
		}
		res, err := a.updater.CheckAll(r.Context(), proxyOverride)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if proxyOverride != nil {
			a.bumpState()
		}
		writeJSON(w, http.StatusOK, res)

	case "/api/update/apply-frp":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ProxyURL *string `json:"proxyURL"`
		}
		if err := readOptionalJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		// FRP 核心包下载同样与页面生命周期解耦，避免关页面/刷新中断升级（#37）。
		upgradeCtx, cancelUpgrade := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Minute)
		defer cancelUpgrade()
		coreInfo, restarted, err := a.updater.ApplyFRPUpdate(upgradeCtx, req.ProxyURL)
		if errors.Is(err, errFRPUpToDate) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "upToDate": true, "core": coreInfo, "restarted": 0})
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"core":      coreInfo,
			"restarted": restarted,
		})

	case "/api/update/apply-app":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ProxyURL *string `json:"proxyURL"`
		}
		if err := readOptionalJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		lsSpec, oArgs := a.getRuntimeMeta()
		// 升级包下载不应随页面关闭/刷新而中断：脱离请求取消信号，只保留 30 分钟上限（#37）。
		upgradeCtx, cancelUpgrade := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Minute)
		defer cancelUpgrade()
		targetVer, err := a.updater.ApplyAppUpdate(upgradeCtx, req.ProxyURL, lsSpec, oArgs)
		if errors.Is(err, errAppUpToDate) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "upToDate": true, "restarting": false, "targetVersion": targetVer})
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"restarting":    true,
			"targetVersion": targetVer,
		})

	// ==================== On-Demand GitHub HD Asset Pack Control ====================
	case "/api/assets/hd/status":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, a.assets.Status())

	case "/api/assets/hd/pull":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			ProxyURL *string `json:"proxyURL"`
			Ref      string  `json:"ref"`
			PackID   string  `json:"packId"`
		}
		if err := readOptionalJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		st, err := a.assets.StartPull(req.ProxyURL, req.Ref, req.PackID)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, st)

	case "/api/assets/hd/cancel":
		if !a.requireWrite(w, r) {
			return
		}
		st := a.assets.CancelPull()
		a.bumpState()
		writeJSON(w, http.StatusOK, st)

	case "/api/assets/hd/mode":
		if !a.requireWrite(w, r) {
			return
		}
		var req struct {
			PreferHD bool `json:"preferHD"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		st, err := a.assets.SetPreferHD(req.PreferHD)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, st)

	case "/api/assets/hd/purge":
		if !a.requireWrite(w, r) {
			return
		}
		st, err := a.assets.Purge()
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.bumpState()
		writeJSON(w, http.StatusOK, st)

	case "/api/quit":
		if !a.requireWrite(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		if a.onShutdown != nil {
			go func() {
				time.Sleep(100 * time.Millisecond)
				a.onShutdown()
			}()
		}

	default:
		writeError(w, http.StatusNotFound, "未找到请求的 API 路径")
	}
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, sid string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   r != nil && r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// remoteRunIDArgs converts an optional runId into RuntimeSupervisor's variadic routing argument.
// 为空表示不指定实例（保持旧行为：同 clientID 多实例时后端返回明确的 400，而不是随机投递）。
func remoteRunIDArgs(runID string) []string {
	if id := strings.TrimSpace(runID); id != "" {
		return []string{id}
	}
	return nil
}

// requireWrite enforces the write-API contract: POST only, plus same-origin unless the loopback CLI token is used.
func (a *App) requireWrite(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	if a.auth.VerifyLocalToken(r) {
		return true
	}
	if !sameOriginRequest(r) {
		writeError(w, http.StatusForbidden, "跨站请求已被拦截")
		return false
	}
	return true
}

// sameOriginRequest blocks Cross-Site Request Forgery even when Origin is stripped by no-referrer policies or HTML forms (A02).
func sameOriginRequest(r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	// 表单/纯文本请求永远不接受：跨站表单正是最经典的 CSRF 载体。
	if strings.HasPrefix(ct, "application/x-www-form-urlencoded") || strings.HasPrefix(ct, "multipart/form-data") || strings.HasPrefix(ct, "text/plain") {
		return false
	}
	// 现代浏览器必带 Sec-Fetch-Site：只放行同源与用户直接发起（地址栏/书签）的请求。
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if origin == "null" {
			return false
		}
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
		return true
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		u, err := url.Parse(ref)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
		return true
	}
	if sfs == "same-origin" || sfs == "none" {
		return true
	}
	// 无浏览器指纹时才回退到显式 JSON 判定；不再把「ContentLength == 0」当同源证据（跨站表单可发空体）。
	return r.Header.Get("X-Kurumi-Requested-With") != "" || strings.HasPrefix(ct, "application/json")
}

func readJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("请求体为空")
	}
	reader := http.MaxBytesReader(nil, r.Body, maxConfigBytes)
	defer reader.Close()
	dec := json.NewDecoder(reader)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("解析请求 JSON 失败: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("JSON 请求包含多余内容或超出大小限制")
	}
	return nil
}

func readOptionalJSONBody(r *http.Request, dst any) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	reader := http.MaxBytesReader(nil, r.Body, maxConfigBytes)
	defer reader.Close()
	dec := json.NewDecoder(reader)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("解析请求 JSON 失败: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("JSON 请求包含多余内容或超出大小限制")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
