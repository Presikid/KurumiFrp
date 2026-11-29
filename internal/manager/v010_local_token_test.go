package manager

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// v010FreeLoopbackPort 取一个当前空闲的本地端口，避免面板设置用例和内部 agent 端口撞车。
func v010FreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// #59：本地 Bearer 令牌必须能免 CSRF 完成 GET/POST（CLI 运维通道），
// 而错误令牌、缺 Bearer 前缀、长度差 1 一律 401。
func TestV010LocalBearerTokenGatesCSRF(t *testing.T) {
	app, err := NewApp(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	token := app.auth.LocalToken()
	if len(token) < 32 {
		t.Fatalf("本地令牌长度异常: %q", token)
	}
	port := v010FreeLoopbackPort(t)

	// 带跨站 Origin 仍然成功：证明本地令牌绕过 same-origin 检查。
	settingsBody := func() *strings.Reader {
		raw, _ := json.Marshal(map[string]any{"port": port, "bindHost": "127.0.0.1"})
		return strings.NewReader(string(raw))
	}

	do := func(method, path, authHeader string, body *strings.Reader) *httptest.ResponseRecorder {
		var req *http.Request
		if body == nil {
			req = httptest.NewRequest(method, "http://panel"+path, nil)
		} else {
			req = httptest.NewRequest(method, "http://panel"+path, body)
			req.Header.Set("Content-Type", "application/json")
		}
		req.Host = "panel"
		req.Header.Set("Origin", "http://evil.example")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	// 正确令牌：GET /api/state 必须 200，且认证为管理员。
	rec := do(http.MethodGet, "/api/state", "Bearer "+token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("Bearer GET /api/state = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var state map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode /api/state: %v", err)
	}
	if state["username"] != app.auth.Username() {
		t.Fatalf("Bearer 令牌应以管理员身份访问，username=%v", state["username"])
	}

	// 正确令牌 + 跨站 Origin：POST /api/panel/settings 必须 200（免 CSRF）。
	rec = do(http.MethodPost, "/api/panel/settings", "Bearer "+token, settingsBody())
	if rec.Code != http.StatusOK {
		t.Fatalf("Bearer POST /api/panel/settings = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var settingsResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &settingsResp); err != nil {
		t.Fatalf("decode /api/panel/settings: %v", err)
	}
	if settingsResp["ok"] != true {
		t.Fatalf("面板设置响应异常: %v", settingsResp)
	}

	// 无令牌时同一跨站 POST 必须被 CSRF 门禁拦住（403），证明上面的 200 确实来自令牌豁免。
	rec = do(http.MethodPost, "/api/panel/settings", "", settingsBody())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌 POST = %d, want 401", rec.Code)
	}

	badTokens := []struct {
		name   string
		header string
	}{
		{"错误令牌（同长度）", "Bearer " + strings.Repeat("0", len(token))},
		{"缺 Bearer 前缀", token},
		{"Bearer 前缀大小写不符", "bearer " + token},
		{"长度差 1（少一位）", "Bearer " + token[:len(token)-1]},
		{"长度差 1（多一位）", "Bearer " + token + "0"},
		{"仅 Bearer 无令牌", "Bearer "},
		{"空 Authorization", "   "},
	}
	for _, tc := range badTokens {
		for _, path := range []string{"/api/state"} {
			rec := do(http.MethodGet, path, tc.header, nil)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s: GET %s = %d, want 401", tc.name, path, rec.Code)
			}
		}
		rec := do(http.MethodPost, "/api/panel/settings", tc.header, settingsBody())
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: POST /api/panel/settings = %d, want 401", tc.name, rec.Code)
		}
	}
}
