package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newV010RemoteProc 搭一个带有 srv-A frps 进程与一条客户端配置的最小远控环境。
func newV010RemoteProc(t *testing.T) (*RuntimeSupervisor, *managedProc) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntimeSupervisor(dir, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.StopAll)
	proc := &managedProc{
		id:            "srv-A",
		kind:          "frps",
		state:         "running",
		conns:         make(map[string]ConnLiveItem),
		remoteClients: make(map[string]*remoteClientSession),
	}
	rt.mu.Lock()
	rt.procs["srv-A"] = proc
	rt.mu.Unlock()
	return rt, proc
}

// loginMeta 构造一次 frps HTTP Server Plugin Login 回调的 content。
func loginMeta(clientID, runID, frpUser, ctrlKey, agentTok string) map[string]any {
	metas := map[string]any{
		"kurumi_client_id":   clientID,
		"kurumi_client_name": "客户端 " + clientID,
		"kurumi_ctrl_proxy":  internalCtrlProxyPrefix + clientID,
		"kurumi_ctrl_key":    ctrlKey,
		"kurumi_agent_token": agentTok,
	}
	content := map[string]any{
		"user":     frpUser,
		"hostname": "host-" + clientID,
		"metas":    metas,
	}
	if runID != "" {
		content["run_id"] = runID
	}
	return content
}

// #27：客户端自报的 kurumi_client_id 含路径穿越/非法字符时必须整条事件丢弃，不能进文件路径。
func TestV010RejectsUnsafeRemoteClientID(t *testing.T) {
	rt, proc := newV010RemoteProc(t)

	for _, bad := range []string{
		"../../etc/passwd",
		"..\\..\\win",
		"a/b",
		"../tmp/evil",
		"cli.id",
		"cli id",
		"",
		strings.Repeat("a", 65),
	} {
		rt.recordRemoteClientEvent("srv-A", proc, "Login", loginMeta(bad, "run-1", "u1", "ck", "at"))
	}
	proc.mu.Lock()
	n := len(proc.remoteClients)
	proc.mu.Unlock()
	if n != 0 {
		t.Fatalf("非法 clientID 不应建立会话，实际建立了 %d 条", n)
	}

	// 合法 ID 仍能建档；run_id 参与会话键。
	rt.recordRemoteClientEvent("srv-A", proc, "Login", loginMeta("cli-ok", "run-1", "u1", "ck-1", "at-1"))
	proc.mu.Lock()
	sess := proc.remoteClients[remoteSessionKey("cli-ok", "run-1")]
	proc.mu.Unlock()
	if sess == nil {
		t.Fatalf("合法 clientID 应建立会话，实际 %+v", proc.remoteClients)
	}
	if sess.runID != "run-1" || sess.agentToken != "at-1" {
		t.Fatalf("会话内容异常: %+v", sess)
	}
}

// #27：清理桥接配置文件的删除路径也要校验文件名，绝不删外部拼出来的路径。
func TestV010RemoveBridgeConfigGuard(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "evil.toml")
	bridge := filepath.Join(dir, bridgeConfigPrefix+"deadbeef.toml")
	for _, p := range []string{keep, bridge} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeBridgeConfig(keep)
	removeBridgeConfig(filepath.Join(dir, "nope.toml"))
	removeBridgeConfig("")
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("非 bridge_*.toml 不能被删除: %v", err)
	}
	removeBridgeConfig(bridge)
	if _, err := os.Stat(bridge); !os.IsNotExist(err) {
		t.Fatalf("bridge_*.toml 应被删除: %v", err)
	}
}

// #28：同 clientID 的两个实例按 runID 并存，互不覆盖 ctrlKey / agent token；缺 runID 时拒绝歧义路由。
func TestV010RemoteSessionsIsolatedByRunID(t *testing.T) {
	rt, proc := newV010RemoteProc(t)
	rt.recordRemoteClientEvent("srv-A", proc, "Login", loginMeta("cli-shared", "run-a", "u1", "ck-a", "at-a"))
	rt.recordRemoteClientEvent("srv-A", proc, "Login", loginMeta("cli-shared", "run-b", "u1", "ck-b", "at-b"))

	// 无 run_id 的 Ping 不能改写任何已绑定 run_id 的会话（#28 伪造 clientID 顶不掉真身）。
	ping := loginMeta("cli-shared", "", "u1", "ck-attacker", "at-attacker")
	rt.recordRemoteClientEvent("srv-A", proc, "Ping", ping)

	proc.mu.Lock()
	if len(proc.remoteClients) != 2 {
		proc.mu.Unlock()
		t.Fatalf("应有 2 条独立会话，实际 %d", len(proc.remoteClients))
	}
	if got := proc.remoteClients[remoteSessionKey("cli-shared", "run-a")]; got == nil || got.agentToken != "at-a" || got.ctrlSecret != "ck-a" {
		proc.mu.Unlock()
		t.Fatalf("run-a 会话被覆盖: %+v", got)
	}
	if got := proc.remoteClients[remoteSessionKey("cli-shared", "run-b")]; got == nil || got.agentToken != "at-b" {
		proc.mu.Unlock()
		t.Fatalf("run-b 会话被覆盖: %+v", got)
	}
	// 摘要保持 clientId 字段不变，同时给出 runId 供精确路由。
	sums := buildRemoteClientSummaries("srv-A", proc)
	proc.mu.Unlock()
	if len(sums) != 2 {
		t.Fatalf("摘要应有 2 条，实际 %d", len(sums))
	}
	seen := map[string]string{}
	for _, s := range sums {
		if s.ClientID != "cli-shared" {
			t.Fatalf("clientId 字段必须保持原值，实际 %q", s.ClientID)
		}
		seen[s.RunID] = s.ClientID
	}
	if _, ok := seen["run-a"]; !ok {
		t.Fatalf("摘要缺少 run-a: %+v", sums)
	}
	if _, ok := seen["run-b"]; !ok {
		t.Fatalf("摘要缺少 run-b: %+v", sums)
	}

	// 精确路由：给定 runId 命中对应实例的 agent token。
	proc.mu.Lock()
	for _, s := range proc.remoteClients {
		s.directAgentURL = "http://127.0.0.1:" + s.runID
	}
	proc.mu.Unlock()
	_, sessA, err := rt.resolveRemoteAgentEndpoint("srv-A", "cli-shared", "run-a")
	if err != nil {
		t.Fatalf("按 runId 路由失败: %v", err)
	}
	if sessA.runID != "run-a" || sessA.agentToken != "at-a" {
		t.Fatalf("路由到错误实例: %+v", sessA)
	}
	// 兼容旧调用：只给 clientID 且存在多实例时明确拒绝，而不是随机投到其中一个。
	if _, _, err := rt.resolveRemoteAgentEndpoint("srv-A", "cli-shared", ""); err == nil || !strings.Contains(err.Error(), "runId") {
		t.Fatalf("同名多实例时无 runId 应报错，实际: %v", err)
	}
}

// #33：只回传在线/最近 10 分钟的会话，且周期轮询会真正淘汰超时会话。
func TestV010ReapStaleRemoteSessions(t *testing.T) {
	rt, proc := newV010RemoteProc(t)
	now := time.Now()
	proc.mu.Lock()
	proc.remoteClients[remoteSessionKey("cli-fresh", "run-1")] = &remoteClientSession{
		serverID: "srv-A", clientID: "cli-fresh", runID: "run-1",
		connectedAt: now, lastPingAt: now, online: true, ctrlProxyName: "__kurumi_ctrl_cli-fresh",
	}
	proc.remoteClients[remoteSessionKey("cli-stale", "run-2")] = &remoteClientSession{
		serverID: "srv-A", clientID: "cli-stale", runID: "run-2",
		connectedAt: now.Add(-time.Hour), lastPingAt: now.Add(-20 * time.Minute), online: true,
	}
	sums := buildRemoteClientSummaries("srv-A", proc)
	proc.mu.Unlock()
	if len(sums) != 1 || sums[0].ClientID != "cli-fresh" {
		t.Fatalf("超时 20 分钟的会话不应出现在面板: %+v", sums)
	}

	rt.reapStaleRemoteSessions()
	proc.mu.Lock()
	n := len(proc.remoteClients)
	proc.mu.Unlock()
	if n != 1 {
		t.Fatalf("周期清理后应只剩 1 条会话，实际 %d", n)
	}
}

// #31：远端快照掩码后的密钥原样提交时必须还原为库中现值。
func TestV010MergeMaskedRemoteSecrets(t *testing.T) {
	prev := ClientProfile{
		ID:               "cli-1",
		AuthToken:        "real-auth",
		OIDCClientSecret: "real-oidc",
		Tunnels: []TunnelRule{
			{ID: "t1", Name: "ssh", Mode: "proxy", Type: "stcp", SecretKey: "real-sk", HTTPPassword: "real-http", PluginPassword: "real-plugin"},
		},
	}
	masked := RenderClientTOML(prev, ClientRuntimeInjections{Preview: true, MaskSecrets: true})
	if strings.Contains(masked.TOML, "real-auth") || strings.Contains(masked.TOML, "real-sk") {
		t.Fatalf("远端预览不应包含明文密钥:\n%s", masked.TOML)
	}

	upd := ClientProfile{
		ID:               "cli-1",
		AuthToken:        maskedRemoteSecret,
		OIDCClientSecret: maskedRemoteSecret,
		Tunnels: []TunnelRule{
			{ID: "t1", Name: "ssh", Mode: "proxy", Type: "stcp", SecretKey: maskedRemoteSecret, HTTPPassword: maskedRemoteSecret, PluginPassword: maskedRemoteSecret},
		},
	}
	got := mergeMaskedRemoteSecrets(prev, upd)
	if got.AuthToken != "real-auth" || got.OIDCClientSecret != "real-oidc" {
		t.Fatalf("顶层密钥未还原: %+v", got)
	}
	tn := got.Tunnels[0]
	if tn.SecretKey != "real-sk" || tn.HTTPPassword != "real-http" || tn.PluginPassword != "real-plugin" {
		t.Fatalf("隧道密钥未还原: %+v", tn)
	}
	// 非掩码值仍然按用户输入覆盖。
	upd.Tunnels[0].SecretKey = "new-sk"
	if got := mergeMaskedRemoteSecrets(prev, upd); got.Tunnels[0].SecretKey != "new-sk" {
		t.Fatalf("非掩码密钥应被覆盖，实际 %q", got.Tunnels[0].SecretKey)
	}
	// 重命名隧道（ID 不变、Name 变化）时，掩码密钥仍须按 ID 还原，不能把 ******** 落盘。
	renamed := ClientProfile{
		ID: "cli-1",
		Tunnels: []TunnelRule{
			{ID: "t1", Name: "ssh-renamed", Mode: "proxy", Type: "stcp", SecretKey: maskedRemoteSecret, HTTPPassword: maskedRemoteSecret, PluginPassword: maskedRemoteSecret},
		},
	}
	gotRenamed := mergeMaskedRemoteSecrets(prev, renamed)
	if tn := gotRenamed.Tunnels[0]; tn.SecretKey != "real-sk" || tn.HTTPPassword != "real-http" || tn.PluginPassword != "real-plugin" {
		t.Fatalf("重命名隧道后掩码密钥未按 ID 还原: %+v", tn)
	}
}

// #29：锁定上游要连传输方式一起回滚；允许改上游时也必须校验地址与端口。
func TestV010PreserveUpstreamIdentityAndValidate(t *testing.T) {
	prev := ClientProfile{
		ServerAddr: "203.0.113.10", ServerPort: 7000, AuthMethod: "token", AuthToken: "tok",
		Protocol: "kcp", TLSEnable: true, TLSServerName: "frps.example.com",
	}
	upd := ClientProfile{
		ServerAddr: "", ServerPort: 6000, AuthMethod: "oidc", AuthToken: "other",
		Protocol: "quic", TLSEnable: false, TLSServerName: "evil.example.com",
	}
	locked := preserveUpstreamIdentity(prev, upd)
	if locked.ServerAddr != prev.ServerAddr || locked.ServerPort != prev.ServerPort ||
		locked.AuthMethod != prev.AuthMethod || locked.AuthToken != prev.AuthToken ||
		locked.Protocol != prev.Protocol || locked.TLSEnable != prev.TLSEnable ||
		locked.TLSServerName != prev.TLSServerName {
		t.Fatalf("上游身份未完整锁定: %+v", locked)
	}

	if err := validateRemoteUpstream(prev); err != nil {
		t.Fatalf("合法上游被拒: %v", err)
	}
	if err := validateRemoteUpstream(ClientProfile{ServerAddr: "  ", ServerPort: 7000}); err == nil {
		t.Fatal("空 serverAddr 应被拒绝")
	}
	for _, port := range []int{0, -1, 65536} {
		if err := validateRemoteUpstream(ClientProfile{ServerAddr: "1.2.3.4", ServerPort: port}); err == nil {
			t.Fatalf("非法端口 %d 应被拒绝", port)
		}
	}
}

// #32：P2P 被访问端与访问端是同一实例时直接拒绝，避免旧快照覆盖刚下发的隧道。
func TestV010P2PRejectsSameHostAndVisitor(t *testing.T) {
	rt, _ := newV010RemoteProc(t)
	_, err := rt.OrchestrateRemoteP2P(context.Background(), P2PPairRequest{
		ServerID:        "srv-A",
		HostClientID:    "cli-same",
		VisitorClientID: "cli-same",
		HostLocalPort:   3389,
	})
	if err == nil || !strings.Contains(err.Error(), "同一个实例") {
		t.Fatalf("同实例 P2P 应被拒绝，实际: %v", err)
	}
}

// #31 + #29：客户端 agent 的 snapshot 不再回传明文密钥；把掩码 profile 原样 save 回去必须保留库中密钥，
// 允许改上游时仍要校验地址/端口。
func TestV010AgentSnapshotMasksAndSaveKeepsSecrets(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	if err := store.Update(func(d *ConfigDocument) error {
		d.Clients = append(d.Clients, ClientProfile{
			ID: "cli-agent-mask", Name: "掩码客户端", ServerAddr: "203.0.113.9", ServerPort: 7000,
			AuthMethod: "token", AuthToken: "real-auth", OIDCClientSecret: "real-oidc",
			CtrlSecret: "real-ctrl", AgentToken: "tok-agent", RemoteCtrlEnabled: &enabled,
			Tunnels: []TunnelRule{{
				ID: "t1", Name: "stcp-x", Mode: "proxy", Type: "stcp", Enabled: true,
				SecretKey: "real-sk", HTTPPassword: "real-http", PluginPassword: "real-plugin",
			}},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntimeSupervisor(dir, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.StopAll()

	snap := func() (*httptest.ResponseRecorder, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/internal/client-agent/cli-agent-mask/snapshot", nil)
		req.Header.Set("X-Kurumi-Agent-Token", "tok-agent")
		rec := httptest.NewRecorder()
		rt.handleClientAgentHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}
	rec, out := snap()
	if rec.Code != http.StatusOK {
		t.Fatalf("snapshot 失败: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, secret := range []string{"real-auth", "real-oidc", "real-ctrl", "real-sk", "real-http", "real-plugin"} {
		if strings.Contains(body, secret) {
			t.Fatalf("snapshot 泄漏明文密钥 %q:\n%s", secret, body)
		}
	}
	if !strings.Contains(body, maskedRemoteSecret) {
		t.Fatalf("snapshot 应回传掩码:\n%s", body)
	}
	rawProfile, _ := json.Marshal(out["profile"])
	var masked ClientProfile
	if err := json.Unmarshal(rawProfile, &masked); err != nil {
		t.Fatal(err)
	}

	// 原样提交掩码 profile（不允许改上游）：库中密钥必须原封不动。
	save := func(prof ClientProfile, allowUpstream bool) int {
		payload, _ := json.Marshal(map[string]any{"profile": prof, "allowUpstreamChange": allowUpstream})
		req := httptest.NewRequest(http.MethodPost, "/internal/client-agent/cli-agent-mask/save", bytes.NewReader(payload))
		req.Header.Set("X-Kurumi-Agent-Token", "tok-agent")
		rec := httptest.NewRecorder()
		rt.handleClientAgentHTTP(rec, req)
		return rec.Code
	}
	if code := save(masked, false); code != http.StatusOK {
		t.Fatalf("掩码 save 失败: %d", code)
	}
	_, doc := store.Snapshot()
	cur := doc.Clients[0]
	if cur.AuthToken != "real-auth" || cur.OIDCClientSecret != "real-oidc" || cur.CtrlSecret != "real-ctrl" || cur.AgentToken != "tok-agent" {
		t.Fatalf("顶层密钥被掩码写坏: %+v", cur)
	}
	if len(cur.Tunnels) != 1 || cur.Tunnels[0].SecretKey != "real-sk" || cur.Tunnels[0].HTTPPassword != "real-http" || cur.Tunnels[0].PluginPassword != "real-plugin" {
		t.Fatalf("隧道密钥被掩码写坏: %+v", cur.Tunnels)
	}

	// 允许改上游：空地址必须 400，且不落库。
	bad := cur
	bad.ServerAddr = "   "
	if code := save(bad, true); code != http.StatusBadRequest {
		t.Fatalf("空 serverAddr 应返回 400，实际 %d", code)
	}
	_, doc = store.Snapshot()
	if doc.Clients[0].ServerAddr != "203.0.113.9" {
		t.Fatalf("非法上游不应落库: %+v", doc.Clients[0])
	}

	// 允许改上游 + 合法新地址：地址生效，掩码 AuthToken 保留原值。
	ok := doc.Clients[0]
	ok.ServerAddr = "198.51.100.7"
	ok.ServerPort = 7100
	ok.AuthToken = maskedRemoteSecret
	if code := save(ok, true); code != http.StatusOK {
		t.Fatalf("改上游 save 失败: %d", code)
	}
	_, doc = store.Snapshot()
	if doc.Clients[0].ServerAddr != "198.51.100.7" || doc.Clients[0].ServerPort != 7100 {
		t.Fatalf("合法上游修改未生效: %+v", doc.Clients[0])
	}
	if doc.Clients[0].AuthToken != "real-auth" {
		t.Fatalf("掩码 AuthToken 应保留原值，实际 %q", doc.Clients[0].AuthToken)
	}
}
