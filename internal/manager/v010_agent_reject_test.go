package manager

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #57：客户端远控 agent 路由的鉴权负路径必须全部拒绝。
// 未知实例 404（不暴露「实例是否存在」），关闭远控 403，缺/错 X-Kurumi-Agent-Token 403。
// frps plugin webhook 那一半（错 pluginSecret/非 frps 实例/未知实例 → 404）已由
// TestV010PluginWebhookRejectsEmptySecret 覆盖，这里只补 client-agent 这一半。
func TestV010ClientAgentRejectsUnauthorized(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	enabled, disabled := true, false
	if err := store.Update(func(d *ConfigDocument) error {
		d.Clients = append(d.Clients,
			ClientProfile{ID: "cli-on", Name: "开启远控", AgentToken: "tok-on", RemoteCtrlEnabled: &enabled},
			ClientProfile{ID: "cli-off", Name: "关闭远控", AgentToken: "tok-off", RemoteCtrlEnabled: &disabled},
			// RemoteCtrlEnabled 为 nil 表示沿用旧配置（默认允许），只校验 token。
			ClientProfile{ID: "cli-default", Name: "默认允许", AgentToken: "tok-default"},
		)
		return nil
	}); err != nil {
		t.Fatalf("seed clients: %v", err)
	}

	rt, err := NewRuntimeSupervisor(dir, store, nil)
	if err != nil {
		t.Fatalf("NewRuntimeSupervisor: %v", err)
	}
	defer rt.StopAll()

	cases := []struct {
		name  string
		path  string
		token string
		want  int
	}{
		{"未知实例 404", "/internal/client-agent/cli-missing/snapshot", "tok-on", http.StatusNotFound},
		{"未知实例即便带任意 token 也 404", "/internal/client-agent/cli-missing/snapshot", "tok-missing", http.StatusNotFound},
		{"关闭远控 403（token 正确也不行）", "/internal/client-agent/cli-off/snapshot", "tok-off", http.StatusForbidden},
		{"关闭远控 403（错 token 仍是 403）", "/internal/client-agent/cli-off/snapshot", "tok-wrong", http.StatusForbidden},
		{"缺 X-Kurumi-Agent-Token 403", "/internal/client-agent/cli-on/snapshot", "", http.StatusForbidden},
		{"错 X-Kurumi-Agent-Token 403", "/internal/client-agent/cli-on/snapshot", "tok-wrong", http.StatusForbidden},
		{"同一前缀但长度不同的 token 也拒绝", "/internal/client-agent/cli-on/snapshot", "tok-o", http.StatusForbidden},
		{"RemoteCtrlEnabled 缺省时正确 token 放行", "/internal/client-agent/cli-default/snapshot", "tok-default", http.StatusOK},
		{"正确 token 放行", "/internal/client-agent/cli-on/snapshot", "tok-on", http.StatusOK},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.token != "" {
			req.Header.Set("X-Kurumi-Agent-Token", tc.token)
		}
		rec := httptest.NewRecorder()
		rt.handleClientAgentHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s: code=%d want=%d body=%s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
		if tc.want == http.StatusOK {
			continue
		}
		// 拒绝时不能回传客户端快照内容（尤其不能泄漏任何 token / 密钥）。
		if body := rec.Body.String(); strings.TrimSpace(body) == "" {
			t.Fatalf("%s: 拒绝响应体为空，无法确认拒绝原因: %q", tc.name, body)
		} else if strings.Contains(body, "tok-on") || strings.Contains(body, "tok-off") || strings.Contains(body, "tok-default") {
			t.Fatalf("%s: 拒绝响应泄漏客户端 token: %q", tc.name, body)
		}
	}
}
