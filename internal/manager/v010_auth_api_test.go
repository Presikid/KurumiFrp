package manager

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func v010SessionRequest(cookieValue string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	if cookieValue != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookieValue})
	}
	return r
}

// #4: 登出改为持久化 session epoch，重启后旧 cookie 不能在 12h TTL 内复活。
func TestV010LogoutEpochSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	am1, err := NewAuthManager(dir)
	if err != nil {
		t.Fatalf("NewAuthManager: %v", err)
	}
	sid, err := am1.Login("127.0.0.1", "admin", "")
	if err != nil {
		t.Fatalf("initial empty-password login: %v", err)
	}
	if _, ok := am1.Authenticated(v010SessionRequest(sid)); !ok {
		t.Fatal("expected fresh session to be valid")
	}

	am2, err := NewAuthManager(dir)
	if err != nil {
		t.Fatalf("restart NewAuthManager: %v", err)
	}
	if _, ok := am2.Authenticated(v010SessionRequest(sid)); !ok {
		t.Fatal("expected session to survive a daemon restart")
	}
	if !am2.Logout(v010SessionRequest(sid)) {
		t.Fatal("expected logout epoch to be persisted")
	}
	if _, ok := am2.Authenticated(v010SessionRequest(sid)); ok {
		t.Fatal("expected session to be revoked after logout")
	}

	am3, err := NewAuthManager(dir)
	if err != nil {
		t.Fatalf("second restart NewAuthManager: %v", err)
	}
	if _, ok := am3.Authenticated(v010SessionRequest(sid)); ok {
		t.Fatal("revoked session must not resurrect after restart")
	}
}

// #2: 登录校验在锁外执行，PBKDF2 排队时已认证 API（读 a.mu）不应被卡住。
func TestV010LoginDoesNotHoldAuthMutex(t *testing.T) {
	dir := t.TempDir()
	am, err := NewAuthManager(dir)
	if err != nil {
		t.Fatalf("NewAuthManager: %v", err)
	}
	// 占满并发验证闸，让 Login 阻塞在 PBKDF2 之前的排队处。
	am.verifySem <- struct{}{}
	am.verifySem <- struct{}{}
	defer func() {
		// 兜底释放，避免测试失败时把令牌留在闸里。
		for len(am.verifySem) > 0 {
			<-am.verifySem
		}
	}()

	done := make(chan error, 1)
	go func() {
		_, loginErr := am.Login("127.0.0.1", "admin", "")
		done <- loginErr
	}()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	if !am.NeedsPasswordSetup() {
		t.Fatal("expected empty password to require setup on fresh install")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("NeedsPasswordSetup blocked on PBKDF2 for %s; a.mu is still held during verification", elapsed)
	}

	<-am.verifySem
	<-am.verifySem
	select {
	case loginErr := <-done:
		if loginErr != nil {
			t.Fatalf("login should succeed once the verification gate opens: %v", loginErr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("login did not finish after verification gate opened")
	}
}

// #2: 「进入即计数、成功再清零」的尝试记账与每分钟上限。
func TestV010LoginAttemptAccounting(t *testing.T) {
	am := &AuthManager{attempts: make(map[string]loginAttempt)}
	now := time.Now()
	ip := "203.0.113.7"
	for i := 0; i < maxFailuresPerMin; i++ {
		if am.isRateLimitedLocked(ip, now) {
			t.Fatalf("attempt %d should still be allowed", i+1)
		}
		am.recordAttemptLocked(ip, now)
	}
	if !am.isRateLimitedLocked(ip, now) {
		t.Fatalf("expected rate limit after %d attempts", maxFailuresPerMin)
	}
	if am.isRateLimitedLocked(ip, now.Add(2*time.Minute)) {
		t.Fatal("expected rate limit window to reset after one minute")
	}
}

// #7: 凭据文件损坏时改名为 .corrupt-<ts>，并以空密码重新初始化，保证既起得来也登得进。
func TestV010CorruptCredentialRecoversWithEmptyPassword(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "admin-password.json")
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	am, err := NewAuthManager(dir)
	if err != nil {
		t.Fatalf("NewAuthManager must not fail on a corrupt credential file: %v", err)
	}
	if !am.NeedsPasswordSetup() {
		t.Fatal("expected corrupted credentials to fall back to the empty first-run password")
	}
	backups, err := filepath.Glob(path + ".corrupt-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected exactly one .corrupt-* backup, got %v (err=%v)", backups, err)
	}
	if _, err := am.Login("127.0.0.1", "admin", ""); err != nil {
		t.Fatalf("expected empty-password login after recovery: %v", err)
	}
}

// #7: 维护命令 reset-admin 备份旧凭据并重置为空密码。
func TestV010ResetAdminCredentials(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewAuthManager(dir); err != nil {
		t.Fatalf("NewAuthManager: %v", err)
	}
	reset, err := ResetAdminCredentials(dir)
	if err != nil || !reset {
		t.Fatalf("expected reset=true, err=nil, got reset=%v err=%v", reset, err)
	}
	backups, err := filepath.Glob(filepath.Join(dir, "admin-password.json.bak-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one credential backup, got %v (err=%v)", backups, err)
	}
	am, err := NewAuthManager(dir)
	if err != nil {
		t.Fatalf("NewAuthManager after reset: %v", err)
	}
	if !am.NeedsPasswordSetup() {
		t.Fatal("expected reset admin to require password setup again")
	}
	if _, err := am.Login("127.0.0.1", "admin", ""); err != nil {
		t.Fatalf("expected empty-password login after reset: %v", err)
	}

	// 没有凭据文件时不做任何事。
	if reset, err := ResetAdminCredentials(t.TempDir()); err != nil || reset {
		t.Fatalf("expected reset=false, err=nil for missing credentials, got reset=%v err=%v", reset, err)
	}
}

// #6: 同源判定收紧后，跨站/表单/无指纹请求都不再被放行。
func TestV010SameOriginMatrix(t *testing.T) {
	const host = "panel.example:9000"
	build := func(method, contentType string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(method, "http://"+host+"/api/state", nil)
		r.Host = host
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	cases := []struct {
		name string
		req  *http.Request
		want bool
	}{
		{"sec-fetch cross-site", build(http.MethodPost, "", map[string]string{"Sec-Fetch-Site": "cross-site"}), false},
		{"sec-fetch same-site", build(http.MethodPost, "", map[string]string{"Sec-Fetch-Site": "same-site"}), false},
		{"sec-fetch same-origin", build(http.MethodPost, "", map[string]string{"Sec-Fetch-Site": "same-origin"}), true},
		{"origin same host", build(http.MethodPost, "", map[string]string{"Origin": "http://" + host}), true},
		{"origin cross host", build(http.MethodPost, "", map[string]string{"Origin": "http://evil.example"}), false},
		{"origin null", build(http.MethodPost, "", map[string]string{"Origin": "null"}), false},
		{"form urlencoded", build(http.MethodPost, "application/x-www-form-urlencoded", nil), false},
		{"text plain", build(http.MethodPost, "text/plain", nil), false},
		{"referer same host", build(http.MethodPost, "", map[string]string{"Referer": "http://" + host + "/ui"}), true},
		{"referer cross host", build(http.MethodPost, "", map[string]string{"Referer": "http://evil.example/ui"}), false},
		{"json without fingerprint", build(http.MethodPost, "application/json", nil), true},
		{"empty no fingerprint", build(http.MethodPost, "", nil), false},
	}
	for _, tc := range cases {
		if got := sameOriginRequest(tc.req); got != tc.want {
			t.Errorf("%s: sameOriginRequest = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// #6: requireWrite 拒绝非 POST（405）与跨站 POST（403），但对本地 CLI Bearer 令牌豁免。
func TestV010RequireWriteGate(t *testing.T) {
	app := &App{auth: &AuthManager{localToken: "cli-token"}}

	check := func(name string, req *http.Request, wantOK bool, wantCode int) {
		t.Helper()
		rec := httptest.NewRecorder()
		ok := app.requireWrite(rec, req)
		if ok != wantOK || rec.Code != wantCode {
			t.Fatalf("%s: requireWrite=%v code=%d, want ok=%v code=%d", name, ok, rec.Code, wantOK, wantCode)
		}
	}

	getReq := httptest.NewRequest(http.MethodGet, "http://panel/api/state", nil)
	getReq.Host = "panel"
	check("GET rejected", getReq, false, http.StatusMethodNotAllowed)

	cross := httptest.NewRequest(http.MethodPost, "http://panel/api/quit", nil)
	cross.Host = "panel"
	cross.Header.Set("Origin", "http://evil.example")
	check("cross-site POST rejected", cross, false, http.StatusForbidden)

	same := httptest.NewRequest(http.MethodPost, "http://panel/api/quit", nil)
	same.Host = "panel"
	same.Header.Set("Sec-Fetch-Site", "same-origin")
	check("same-origin POST allowed", same, true, http.StatusOK)

	tok := httptest.NewRequest(http.MethodPost, "http://panel/api/quit", nil)
	tok.Host = "panel"
	tok.Header.Set("Origin", "http://evil.example")
	tok.Header.Set("Authorization", "Bearer cli-token")
	check("loopback token bypasses origin check", tok, true, http.StatusOK)
}

// #14: 未认证的 /api/session 不泄露真实用户名；logout 必须在认证门禁之后。
func TestV010SessionEndpointPrivacyAndLogoutGate(t *testing.T) {
	dir := t.TempDir()
	app, err := NewApp(dir, nil)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	sessionBody := func(r *http.Request) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("/api/session status = %d", rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode /api/session: %v", err)
		}
		return body
	}

	first := sessionBody(httptest.NewRequest(http.MethodGet, "/api/session", nil))
	if first["username"] != "" {
		t.Fatalf("unauthenticated session must not expose username, got %v", first["username"])
	}
	if first["defaultUsername"] != "admin" || first["needsPasswordSetup"] != true {
		t.Fatalf("first-run hint should still expose defaultUsername=admin + needsPasswordSetup, got %v", first)
	}

	if err := app.auth.UpdateCredentials("", "kurumi", "zafkiel-secret"); err != nil {
		t.Fatalf("UpdateCredentials: %v", err)
	}
	afterSetup := sessionBody(httptest.NewRequest(http.MethodGet, "/api/session", nil))
	if afterSetup["username"] != "" {
		t.Fatalf("unauthenticated session must not expose username, got %v", afterSetup["username"])
	}
	if _, present := afterSetup["defaultUsername"]; present {
		t.Fatalf("defaultUsername must be omitted once a password is set, got %v", afterSetup["defaultUsername"])
	}

	authedReq := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	authedReq.Header.Set("Authorization", "Bearer "+app.auth.LocalToken())
	authed := sessionBody(authedReq)
	if authed["username"] != "kurumi" || authed["defaultUsername"] != "kurumi" {
		t.Fatalf("authenticated session should expose username, got %v", authed)
	}

	// 未登录 POST /api/logout 必须 401（已移入认证门禁之后），不能灌爆任何全局状态。
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://panel/api/logout", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated logout should be 401, got %d", rec.Code)
	}
}

// 静态资源：预压缩 + ETag 304 + 入口页 no-cache。
func TestV010StaticAssetCompressionAndETag(t *testing.T) {
	app, err := NewApp(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	req := httptest.NewRequest(http.MethodGet, "/js/core.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/js/core.js status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip content encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected immutable cache for js module, got %q", rec.Header().Get("Cache-Control"))
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || len(rec.Body.Bytes()) == 0 {
		t.Fatalf("expected non-empty ETag and body, got etag=%q len=%d", etag, rec.Body.Len())
	}

	again := httptest.NewRequest(http.MethodGet, "/js/core.js", nil)
	again.Header.Set("Accept-Encoding", "gzip")
	again.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	app.ServeHTTP(rec2, again)
	if rec2.Code != http.StatusNotModified || rec2.Body.Len() != 0 {
		t.Fatalf("expected 304 without body, got %d (%d bytes)", rec2.Code, rec2.Body.Len())
	}

	indexReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rec3 := httptest.NewRecorder()
	app.ServeHTTP(rec3, indexReq)
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), "<html") {
		t.Fatalf("expected / to serve index.html, got %d", rec3.Code)
	}
	if got := rec3.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("index.html cache-control = %q, want no-cache", got)
	}

	assetReq := httptest.NewRequest(http.MethodGet, "/assets/k_02.webp", nil)
	rec4 := httptest.NewRecorder()
	app.ServeHTTP(rec4, assetReq)
	if rec4.Code != http.StatusOK {
		t.Fatalf("embedded artwork status = %d", rec4.Code)
	}
	if rec4.Header().Get("ETag") == "" {
		t.Fatal("expected content-hash ETag for embedded artwork")
	}
}

// #9: 覆盖已存在的非活动方案时，HTTP 层必须回 409 并要求显式 overwrite。
func TestV010ImportJSONConflictStatus(t *testing.T) {
	app, err := NewApp(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	sid, err := app.auth.Login("127.0.0.1", "admin", "")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	post := func(overwrite bool) (int, map[string]any) {
		payload := map[string]any{
			"fileName":  "plan-x",
			"activate":  false,
			"overwrite": overwrite,
			"content":   json.RawMessage(`{"version":1,"name":"x","servers":[],"clients":[]}`),
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "http://panel/api/configs/import-json", strings.NewReader(string(raw)))
		req.Host = "panel"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://panel")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}

	if code, _ := post(false); code != http.StatusOK {
		t.Fatalf("first import status = %d, want 200", code)
	}
	code, body := post(false)
	if code != http.StatusConflict {
		t.Fatalf("duplicate import status = %d, want 409 (body=%v)", code, body)
	}
	if code, _ := post(true); code != http.StatusOK {
		t.Fatalf("overwrite import status = %d, want 200", code)
	}
}

// #28 CROSS-FILE: 可选 runId 转成可变参；空值必须保持「不指定实例」的旧行为。
func TestV010RemoteRunIDArgs(t *testing.T) {
	if got := remoteRunIDArgs(""); got != nil {
		t.Fatalf("empty runId must not be passed as a routing arg, got %v", got)
	}
	if got := remoteRunIDArgs("  "); got != nil {
		t.Fatalf("blank runId must not be passed as a routing arg, got %v", got)
	}
	got := remoteRunIDArgs(" run-42 ")
	if len(got) != 1 || got[0] != "run-42" {
		t.Fatalf("unexpected runId args: %v", got)
	}
}
