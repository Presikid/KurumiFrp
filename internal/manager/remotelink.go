package manager

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Presikid/KurumiFrp/internal/childprocess"
)

const (
	// remoteSessionIdleTTL 远控会话超过该时长没有心跳即视为失效（#33）。
	remoteSessionIdleTTL = 10 * time.Minute
	// remoteSessionMaxCount 单个 frps 实例的会话上限，防止伪造条目无限膨胀（#33）。
	remoteSessionMaxCount = 128
	// maskedRemoteSecret 与 RenderClientTOML(MaskSecrets: true) 输出的掩码一致（#31）。
	maskedRemoteSecret = "********"
	// bridgeConfigPrefix 远控桥接配置文件名固定前缀，删除时据此校验（#27）。
	bridgeConfigPrefix = "bridge_"
)

// remoteClientIDPattern 客户端自报的 kurumi_client_id 只允许安全字符：
// 它会进 JSON、桥接文件名和 TOML，必须先挡掉 "../" 之类的路径穿越片段（#27）。
var remoteClientIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// remoteRunIDPattern frp Login 的 run_id 只允许安全字符，非法值降级为无 runID 会话（#28）。
var remoteRunIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{0,64}$`)

// remoteClientSession tracks a live KurumiFrp client (frpc) instance connected to a local frps server.
type remoteClientSession struct {
	serverID       string
	clientID       string
	clientName     string
	frpUser        string
	hostname       string
	osName         string
	arch           string
	appVersion     string
	frpVersion     string
	remoteAddr     string
	runID          string
	ctrlProxyName  string
	ctrlSecret     string
	agentToken     string
	directAgentURL string // optional test/same-host loopback override
	connectedAt    time.Time
	lastPingAt     time.Time
	ctrlReady      bool
	online         bool
}

// visitorBridge maintains an ephemeral loopback frpc visitor process tunneling to a remote frpc's __kurumi_ctrl_<id> STCP endpoint.
type visitorBridge struct {
	key        string
	bindPort   int
	ctrlProxy  string
	ctrlSecret string
	cmd        *exec.Cmd
	done       chan struct{}
	cfgPath    string
	lastUsed   time.Time
}

// RemoteClientSnapshot is returned when an frps instance inspects one of its connected frpc instances.
type RemoteClientSnapshot struct {
	Summary RemoteClientSummary `json:"summary"`
	Profile ClientProfile       `json:"profile"`
	Runtime ProcessRuntimeView  `json:"runtime"`
	TOML    string              `json:"toml"`
	Logs    []string            `json:"logs"`
}

// P2PPairRequest orchestrates an XTCP (or STCP/SUDP) P2P pairing across connected/local frpc instances via an frps hub.
type P2PPairRequest struct {
	ServerID           string `json:"serverId"`
	TunnelBaseName     string `json:"tunnelBaseName"`
	P2PType            string `json:"p2pType"` // "xtcp" (default), "stcp", "sudp"
	SecretKey          string `json:"secretKey"`
	HostClientID       string `json:"hostClientId"`        // e.g., Client C (exposes local service)
	HostRunID          string `json:"hostRunId,omitempty"` // optional: 同 clientID 多实例时精确定位被访问端
	HostLocalIP        string `json:"hostLocalIP"`         // default 127.0.0.1
	HostLocalPort      int    `json:"hostLocalPort"`       // e.g., 3389 / 25565 / 7777
	VisitorClientID    string `json:"visitorClientId"`     // optional: e.g., Client E (if also controlled via Server A; empty if E configures locally)
	VisitorRunID       string `json:"visitorRunId,omitempty"`
	VisitorBindIP      string `json:"visitorBindIP"`      // default 127.0.0.1
	VisitorBindPort    int    `json:"visitorBindPort"`    // e.g., 17777
	KeepTunnelOpen     bool   `json:"keepTunnelOpen"`     // keep XTCP hole-punched link warm
	EnableSTCPFallback bool   `json:"enableStcpFallback"` // auto-create companion STCP fallback tunnel + fallbackTo
	Overwrite          bool   `json:"overwrite,omitempty"`
}

func (rs *RuntimeSupervisor) startLoopbackAgentServer() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	rs.agentLn = ln
	rs.agentPort = ln.Addr().(*net.TCPAddr).Port

	mux := http.NewServeMux()
	mux.HandleFunc("/internal/client-agent/", rs.handleClientAgentHTTP)
	// A05: Serve frps HTTP plugin webhooks on the persistent loopback agent port so WebUI port changes never interrupt active frps instances!
	mux.HandleFunc("/internal/frps-plugin/", func(w http.ResponseWriter, r *http.Request) {
		srvID := strings.TrimPrefix(r.URL.Path, "/internal/frps-plugin/")
		rs.HandleFRPSPlugin(w, r, srvID)
	})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	rs.agentSrv = srv
	go func() {
		_ = srv.Serve(ln)
	}()
	return nil
}

func (rs *RuntimeSupervisor) stopLoopbackAgentAndBridges() {
	if rs.agentSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = rs.agentSrv.Shutdown(ctx)
		cancel()
	}
	if rs.agentLn != nil {
		_ = rs.agentLn.Close()
	}
	rs.bridgeMu.Lock()
	bridges := make([]*visitorBridge, 0, len(rs.bridges))
	for _, b := range rs.bridges {
		bridges = append(bridges, b)
	}
	rs.bridges = make(map[string]*visitorBridge)
	rs.bridgeMu.Unlock()

	for _, b := range bridges {
		terminateVisitorBridge(b)
	}
}

func terminateVisitorBridge(b *visitorBridge) {
	if b == nil || b.cmd == nil {
		return
	}
	_ = childprocess.Terminate(b.cmd)
	select {
	case <-b.done:
	case <-time.After(1500 * time.Millisecond):
		_ = childprocess.Kill(b.cmd)
	}
	removeBridgeConfig(b.cfgPath)
}

// removeBridgeConfig 只删除本进程生成的 bridge_*.toml（#27 删除路径同样校验，避免外部字符串拼出任意路径）。
func removeBridgeConfig(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	base := filepath.Base(path)
	if !strings.HasPrefix(base, bridgeConfigPrefix) || !strings.HasSuffix(base, ".toml") {
		return
	}
	_ = os.Remove(path)
}

// handleClientAgentHTTP runs on the client host's 127.0.0.1:<agentPort> and strictly scopes operations
// to the single ClientProfile whose active frpc tunnel delivered the request.
func (rs *RuntimeSupervisor) handleClientAgentHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/internal/client-agent/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" {
		writeError(w, http.StatusNotFound, "invalid client agent path")
		return
	}
	clientID := strings.TrimSpace(parts[0])
	action := strings.TrimSpace(parts[1])
	gotTok := strings.TrimSpace(r.Header.Get("X-Kurumi-Agent-Token"))

	_, doc := rs.store.Snapshot()
	var target *ClientProfile
	for i := range doc.Clients {
		if doc.Clients[i].ID == clientID {
			target = &doc.Clients[i]
			break
		}
	}
	if target == nil {
		writeError(w, http.StatusNotFound, "远端未找到该客户端实例")
		return
	}
	if target.RemoteCtrlEnabled != nil && !*target.RemoteCtrlEnabled {
		writeError(w, http.StatusForbidden, "该客户端实例已在本地关闭服务端远控授权")
		return
	}
	if target.AgentToken == "" || subtle.ConstantTimeCompare([]byte(gotTok), []byte(target.AgentToken)) != 1 {
		writeError(w, http.StatusForbidden, "客户端连接凭证校验失败")
		return
	}

	switch action {
	case "snapshot":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		views := rs.Views(doc)
		lines, _ := rs.Logs(clientID)
		sanitized := maskRemoteClientSecrets(*target)
		sanitized.CtrlSecret = ""
		sanitized.AgentToken = ""
		// #31: 快照要过管理员浏览器，明文 auth token / OIDC secret / 隧道密钥 / HTTP/Plugin 密码一律掩码回传。
		rendered := RenderClientTOML(*target, ClientRuntimeInjections{Preview: true, MaskSecrets: true})
		writeJSON(w, http.StatusOK, map[string]any{
			"profile": sanitized,
			"runtime": views[clientID],
			"toml":    rendered.TOML,
			"logs":    lines,
		})

	case "save":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			Profile             ClientProfile `json:"profile"`
			AllowUpstreamChange bool          `json:"allowUpstreamChange"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var saved ClientProfile
		err := rs.store.Update(func(d *ConfigDocument) error {
			for i := range d.Clients {
				if d.Clients[i].ID == clientID {
					prev := d.Clients[i]
					upd := req.Profile
					upd.ID = prev.ID
					upd.RemoteCtrlEnabled = prev.RemoteCtrlEnabled
					upd.CtrlSecret = prev.CtrlSecret
					upd.AgentToken = prev.AgentToken
					if strings.TrimSpace(upd.Name) == "" {
						upd.Name = prev.Name
					}
					// #31: 快照里密钥是 ********，原样提交时按「掩码=保留原值」还原，不能把掩码写回库里。
					upd = mergeMaskedRemoteSecrets(prev, upd)
					if !req.AllowUpstreamChange {
						upd = preserveUpstreamIdentity(prev, upd)
					} else if vErr := validateRemoteUpstream(upd); vErr != nil {
						// #29: 允许改上游时也必须校验，否则会静默落成 127.0.0.1:7000 让客户端失联。
						return vErr
					}
					if upd.Tunnels == nil {
						upd.Tunnels = []TunnelRule{}
					}
					for j := range upd.Tunnels {
						if upd.Tunnels[j].ID == "" {
							upd.Tunnels[j].ID = newShortID("tun")
						}
					}
					d.Clients[i] = upd
					saved = upd
					return nil
				}
			}
			return errors.New("未找到客户端实例")
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := rs.ReloadOrRestartClient(saved); err != nil {
			rs.notifyChange()
			writeError(w, http.StatusBadRequest, "远端配置预检或重载失败: "+err.Error())
			return
		}
		rs.notifyChange()
		sanitized := maskRemoteClientSecrets(saved)
		sanitized.CtrlSecret = ""
		sanitized.AgentToken = ""
		rendered := RenderClientTOML(saved, ClientRuntimeInjections{Preview: true, MaskSecrets: true})
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"profile": sanitized,
			"toml":    rendered.TOML,
		})

	case "save-toml":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			TOML                string `json:"toml"`
			AllowUpstreamChange bool   `json:"allowUpstreamChange"`
		}
		if err := readJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var saved ClientProfile
		err := rs.store.Update(func(d *ConfigDocument) error {
			for i := range d.Clients {
				if d.Clients[i].ID == clientID {
					prev := d.Clients[i]
					upd, parseErr := ApplyTOMLToClient(prev, req.TOML)
					if parseErr != nil {
						return parseErr
					}
					if !req.AllowUpstreamChange {
						// #29: 锁定上游要连传输方式一起回滚，否则 KCP/TLS 相关字段会被 TOML 改掉导致连不上。
						upd = preserveUpstreamIdentity(prev, upd)
					} else if vErr := validateRemoteUpstream(upd); vErr != nil {
						return vErr
					}
					d.Clients[i] = upd
					saved = upd
					return nil
				}
			}
			return errors.New("未找到客户端实例")
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := rs.ReloadOrRestartClient(saved); err != nil {
			rs.notifyChange()
			writeError(w, http.StatusBadRequest, "远端配置预检或重载失败: "+err.Error())
			return
		}
		rs.notifyChange()
		sanitized := maskRemoteClientSecrets(saved)
		sanitized.CtrlSecret = ""
		sanitized.AgentToken = ""
		rendered := RenderClientTOML(saved, ClientRuntimeInjections{Preview: true, MaskSecrets: true})
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"profile": sanitized,
			"toml":    rendered.TOML,
		})

	case "reload":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if err := rs.ReloadOrRestartClient(*target); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	default:
		writeError(w, http.StatusNotFound, "unknown client agent action")
	}
}

// preserveUpstreamIdentity 锁定上游连接身份（#29）：Protocol / TLS 也在内，
// 否则管理员改一条隧道就可能把客户端指到别的服务端或换掉传输层而永久失联。
func preserveUpstreamIdentity(prev, upd ClientProfile) ClientProfile {
	upd.ServerAddr = prev.ServerAddr
	upd.ServerPort = prev.ServerPort
	upd.AuthMethod = prev.AuthMethod
	upd.AuthToken = prev.AuthToken
	upd.Protocol = prev.Protocol
	upd.TLSEnable = prev.TLSEnable
	upd.TLSServerName = prev.TLSServerName
	return upd
}

// validateRemoteUpstream 校验最终落库的上游连接参数（#29）：即使允许改上游，也不能是空地址/非法端口。
func validateRemoteUpstream(upd ClientProfile) error {
	if strings.TrimSpace(upd.ServerAddr) == "" {
		return errors.New("服务端地址不能为空")
	}
	if upd.ServerPort <= 0 || upd.ServerPort > 65535 {
		return errors.New("服务端端口需在 1~65535 之间")
	}
	return nil
}

// mergeMaskedRemoteSecrets 按「掩码 = 保留原值」还原被 MaskSecrets 掩掉的密钥（#31），
// 规则与 ApplyTOMLToClient 完全一致：AuthToken / OIDCClientSecret / 隧道 SecretKey / HTTPPassword / PluginPassword。
func mergeMaskedRemoteSecrets(prev, upd ClientProfile) ClientProfile {
	upd.Tunnels = append([]TunnelRule(nil), upd.Tunnels...)
	if upd.AuthToken == maskedRemoteSecret {
		upd.AuthToken = prev.AuthToken
	}
	if upd.OIDCClientSecret == maskedRemoteSecret {
		upd.OIDCClientSecret = prev.OIDCClientSecret
	}
	// 优先按隧道 ID 匹配：远控端重命名隧道时名称会变，但 ID 稳定；名称匹配仅作老数据回退。
	prevByID := make(map[string]TunnelRule, len(prev.Tunnels))
	prevByName := make(map[string]TunnelRule, len(prev.Tunnels))
	for _, pt := range prev.Tunnels {
		if pt.ID != "" {
			prevByID[pt.ID] = pt
		}
		if pt.Name != "" {
			prevByName[pt.Name] = pt
		}
	}
	for i := range upd.Tunnels {
		old, ok := TunnelRule{}, false
		if id := upd.Tunnels[i].ID; id != "" {
			old, ok = prevByID[id]
		}
		if !ok {
			old, ok = prevByName[upd.Tunnels[i].Name]
		}
		if !ok {
			continue
		}
		if upd.Tunnels[i].SecretKey == maskedRemoteSecret {
			upd.Tunnels[i].SecretKey = old.SecretKey
		}
		if upd.Tunnels[i].HTTPPassword == maskedRemoteSecret {
			upd.Tunnels[i].HTTPPassword = old.HTTPPassword
		}
		if upd.Tunnels[i].PluginPassword == maskedRemoteSecret {
			upd.Tunnels[i].PluginPassword = old.PluginPassword
		}
	}
	return upd
}

// maskRemoteClientSecrets 给回传给服务端管理员的 profile 副本打码（#31）：远端主机的明文密钥不该流到管理员浏览器，
// 前端把 ******** 原样提交回来时由 mergeMaskedRemoteSecrets 还原成库中现值。
func maskRemoteClientSecrets(upd ClientProfile) ClientProfile {
	// Tunnels 是切片，必须深拷贝后再打码，否则会把库里真实密钥就地改成 ********。
	upd.Tunnels = append([]TunnelRule(nil), upd.Tunnels...)
	if upd.AuthToken != "" {
		upd.AuthToken = maskedRemoteSecret
	}
	if upd.OIDCClientSecret != "" {
		upd.OIDCClientSecret = maskedRemoteSecret
	}
	for i := range upd.Tunnels {
		if upd.Tunnels[i].SecretKey != "" {
			upd.Tunnels[i].SecretKey = maskedRemoteSecret
		}
		if upd.Tunnels[i].HTTPPassword != "" {
			upd.Tunnels[i].HTTPPassword = maskedRemoteSecret
		}
		if upd.Tunnels[i].PluginPassword != "" {
			upd.Tunnels[i].PluginPassword = maskedRemoteSecret
		}
	}
	return upd
}

// recordRemoteClientEvent ingests Login / Ping / NewProxy metadata from official frps HTTP Server Plugin callbacks.
func (rs *RuntimeSupervisor) recordRemoteClientEvent(serverID string, proc *managedProc, op string, content map[string]any) {
	if proc == nil || content == nil {
		return
	}
	var metas map[string]any
	frpUser := stringField(content, "user")
	runID := stringField(content, "run_id")
	remoteAddr := stringField(content, "client_address")
	frpVer := stringField(content, "version")
	osName := stringField(content, "os")
	arch := stringField(content, "arch")
	host := stringField(content, "hostname")

	if m, ok := content["metas"].(map[string]any); ok {
		metas = m
	}
	if uObj, ok := content["user"].(map[string]any); ok {
		if frpUser == "" {
			frpUser = stringField(uObj, "user")
		}
		if runID == "" {
			runID = stringField(uObj, "run_id")
		}
		if m, ok2 := uObj["metas"].(map[string]any); ok2 && metas == nil {
			metas = m
		}
	}

	clientID := stringField(metas, "kurumi_client_id")
	// #27: clientID 全是客户端自报的，会进桥接配置文件名，先过白名单挡掉 "../" 等路径穿越片段。
	if !remoteClientIDPattern.MatchString(clientID) {
		return
	}
	if runID != "" && !remoteRunIDPattern.MatchString(runID) {
		runID = ""
	}
	clientName := nonEmptyStr(stringField(metas, "kurumi_client_name"), clientID)
	rawCtrlProxy := nonEmptyStr(stringField(metas, "kurumi_ctrl_proxy"), internalCtrlProxyPrefix+clientID)
	qualifiedCtrl := rawCtrlProxy
	if frpUser != "" && !strings.HasPrefix(rawCtrlProxy, frpUser+".") {
		qualifiedCtrl = frpUser + "." + rawCtrlProxy
	}
	ctrlKey := stringField(metas, "kurumi_ctrl_key")
	agentTok := stringField(metas, "kurumi_agent_token")
	metaHost := stringField(metas, "kurumi_hostname")
	if host == "" {
		host = metaHost
	}
	appVer := stringField(metas, "kurumi_app_ver")

	now := time.Now()
	// #28: 会话身份改为 (clientID, runID)。runID 由 frp 连接自身分配、客户端无法替别人指定，
	// 因此同 clientID 的多实例并存互不覆盖，伪造 clientID 也顶不掉真身（ctrlKey/agent token 各自独立）。
	sessKey := remoteSessionKey(clientID, runID)
	proc.mu.Lock()
	if proc.remoteClients == nil {
		proc.remoteClients = make(map[string]*remoteClientSession)
	}
	if runID == "" {
		// 已存在绑定了 run_id 的同名会话时，不带 run_id 的事件无法自证是同一实例，视为伪造直接丢弃，
		// 否则它会以旧式键另开一条影子会话，让管理员看到重影（#28）。
		for _, s := range proc.remoteClients {
			if s != nil && s.clientID == clientID && s.runID != "" {
				proc.mu.Unlock()
				return
			}
		}
	}
	sess, exists := proc.remoteClients[sessKey]
	if exists && sess != nil {
		// 只有携带同一 run_id / frp user 的事件才能更新既有会话。
		if sess.frpUser != "" && frpUser != "" && sess.frpUser != frpUser {
			proc.mu.Unlock()
			return
		}
	}
	if !exists || sess == nil {
		// #33: 会话表有上限；满了先淘汰超时条目，仍满则丢弃该事件，避免伪造条目挤掉真实会话。
		if len(proc.remoteClients) >= remoteSessionMaxCount && !pruneRemoteSessionsLocked(proc, now) {
			proc.mu.Unlock()
			return
		}
		sess = &remoteClientSession{
			serverID:    serverID,
			clientID:    clientID,
			runID:       runID,
			connectedAt: now,
		}
		proc.remoteClients[sessKey] = sess
	}
	sess.clientName = clientName
	if frpUser != "" {
		sess.frpUser = frpUser
	}
	if host != "" {
		sess.hostname = host
	}
	if osName != "" {
		sess.osName = osName
	}
	if arch != "" {
		sess.arch = arch
	}
	if appVer != "" {
		sess.appVersion = appVer
	}
	if frpVer != "" {
		sess.frpVersion = frpVer
	}
	if remoteAddr != "" {
		sess.remoteAddr = remoteAddr
	}
	sess.ctrlProxyName = qualifiedCtrl
	if ctrlKey != "" {
		sess.ctrlSecret = ctrlKey
	}
	if agentTok != "" {
		sess.agentToken = agentTok
	}
	if op == "Login" {
		sess.connectedAt = now
	}
	sess.lastPingAt = now
	sess.online = true

	proxyName := stringField(content, "proxy_name")
	if op == "NewProxy" && isInternalCtrlProxy(proxyName) {
		sess.ctrlReady = true
	}
	if op == "CloseProxy" && isInternalCtrlProxy(proxyName) {
		sess.ctrlReady = false
	}
	proc.mu.Unlock()
	rs.notifyChange()
}

func buildRemoteClientSummaries(serverID string, proc *managedProc) []RemoteClientSummary {
	if proc == nil {
		return nil
	}
	now := time.Now()
	out := make([]RemoteClientSummary, 0, len(proc.remoteClients))
	for _, s := range proc.remoteClients {
		if s == nil {
			continue
		}
		// #33: 只回传在线或最近 10 分钟内活跃过的会话，历史/伪造条目不再永久占面板并撑大 /api/state。
		if now.Sub(s.lastPingAt) >= remoteSessionIdleTTL {
			continue
		}
		pCount := 0
		for pName := range proc.conns {
			if s.frpUser != "" && strings.HasPrefix(pName, s.frpUser+".") {
				pCount++
			} else if s.frpUser == "" && !strings.Contains(pName, ".") {
				pCount++
			}
		}
		online := s.online && now.Sub(s.lastPingAt) < 120*time.Second
		out = append(out, RemoteClientSummary{
			ServerID:      serverID,
			ClientID:      s.clientID,
			ClientName:    s.clientName,
			FRPUser:       s.frpUser,
			Hostname:      s.hostname,
			OS:            s.osName,
			Arch:          s.arch,
			AppVersion:    s.appVersion,
			FRPVersion:    s.frpVersion,
			RemoteAddr:    s.remoteAddr,
			RunID:         s.runID,
			ConnectedAt:   s.connectedAt.UTC().Format(time.RFC3339),
			LastPingAt:    s.lastPingAt.UTC().Format(time.RFC3339),
			CtrlProxyName: s.ctrlProxyName,
			CtrlReady:     s.ctrlReady,
			Online:        online,
			ProxyCount:    pCount,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Online != out[j].Online {
			return out[i].Online
		}
		return out[i].ClientName < out[j].ClientName
	})
	return out
}

// remoteSessionKey 生成会话表键：#28 之后会话身份是 (clientID, runID)；
// 老客户端/旧 meta 不带 run_id 时退回只用 clientID（兼容旧行为，但不会覆盖已绑定 run_id 的会话）。
func remoteSessionKey(clientID, runID string) string {
	if runID == "" {
		return clientID
	}
	return clientID + "::" + runID
}

// pruneRemoteSessionsLocked 清理超过 remoteSessionIdleTTL 无心跳的会话，返回是否清理过（调用方需持 proc.mu）。
func pruneRemoteSessionsLocked(proc *managedProc, now time.Time) bool {
	if proc == nil {
		return false
	}
	pruned := false
	for k, s := range proc.remoteClients {
		if s == nil || now.Sub(s.lastPingAt) >= remoteSessionIdleTTL {
			delete(proc.remoteClients, k)
			pruned = true
		}
	}
	return pruned
}

// reapStaleRemoteSessions 随周期轮询淘汰长时间无心跳的远控会话（#33）。
func (rs *RuntimeSupervisor) reapStaleRemoteSessions() {
	now := time.Now()
	rs.mu.RLock()
	procs := make([]*managedProc, 0, len(rs.procs))
	for _, p := range rs.procs {
		procs = append(procs, p)
	}
	rs.mu.RUnlock()
	for _, p := range procs {
		if p == nil {
			continue
		}
		p.mu.Lock()
		pruneRemoteSessionsLocked(p, now)
		p.mu.Unlock()
	}
}

// resolveRemoteAgentEndpoint returns the loopback base URL and agent token to reach a connected frpc instance.
func (rs *RuntimeSupervisor) resolveRemoteAgentEndpoint(serverID, clientID, runID string) (string, *remoteClientSession, error) {
	rs.mu.RLock()
	proc, ok := rs.procs[serverID]
	rs.mu.RUnlock()
	if !ok || proc == nil {
		return "", nil, errors.New("所属 frps 服务端实例未在运行，无法建立连接远控")
	}

	proc.mu.Lock()
	var sessCopy remoteClientSession
	if runID != "" {
		if s, exists := proc.remoteClients[remoteSessionKey(clientID, runID)]; exists && s != nil {
			sessCopy = *s
		}
	} else {
		// #28: 只有 clientID 时按 clientID 扫一遍（兼容旧调用）；同名多实例则拒绝，避免把管理员操作投到别的实例。
		var matched []*remoteClientSession
		for _, s := range proc.remoteClients {
			if s != nil && s.clientID == clientID {
				matched = append(matched, s)
			}
		}
		if len(matched) > 1 {
			proc.mu.Unlock()
			return "", nil, errors.New("该客户端 ID 存在多个在线实例，请指定 runId 精确路由")
		}
		if len(matched) == 1 {
			sessCopy = *matched[0]
		}
	}
	proc.mu.Unlock()

	if sessCopy.clientID == "" {
		return "", nil, errors.New("该客户端实例尚未连接到当前 frps 服务端")
	}
	if sessCopy.agentToken == "" || sessCopy.ctrlSecret == "" {
		return "", nil, errors.New("该客户端缺少 KurumiFrp 远控握手凭证（请确认客户端版本为 v0.9.4+ 且已开启远控）")
	}

	if sessCopy.directAgentURL != "" {
		return strings.TrimRight(sessCopy.directAgentURL, "/"), &sessCopy, nil
	}

	if rs.agentPort > 0 {
		_, doc := rs.store.Snapshot()
		for _, c := range doc.Clients {
			if c.ID == clientID && subtle.ConstantTimeCompare([]byte(c.AgentToken), []byte(sessCopy.agentToken)) == 1 {
				return fmt.Sprintf("http://127.0.0.1:%d", rs.agentPort), &sessCopy, nil
			}
		}
	}

	_, doc := rs.store.Snapshot()
	var srv *ServerProfile
	for i := range doc.Servers {
		if doc.Servers[i].ID == serverID {
			srv = &doc.Servers[i]
			break
		}
	}
	if srv == nil {
		return "", nil, errors.New("未找到所属 frps 配置")
	}

	port, err := rs.ensureVisitorBridge(*srv, sessCopy, proc)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port), &sessCopy, nil
}

func (rs *RuntimeSupervisor) ensureVisitorBridge(srv ServerProfile, sess remoteClientSession, owner *managedProc) (int, error) {
	// #28: 桥接也按 (clientID, runID) 分开缓存，避免两个同名实例互相顶掉对方的 STCP 通道。
	key := srv.ID + "::" + remoteSessionKey(sess.clientID, sess.runID)

	rs.bridgeMu.Lock()
	if existing, ok := rs.bridges[key]; ok && existing != nil {
		select {
		case <-existing.done:
			removeBridgeConfig(existing.cfgPath)
			delete(rs.bridges, key)
		default:
			if existing.ctrlProxy == sess.ctrlProxyName && existing.ctrlSecret == sess.ctrlSecret {
				existing.lastUsed = time.Now()
				port := existing.bindPort
				rs.bridgeMu.Unlock()
				return port, nil
			}
			delete(rs.bridges, key)
			go terminateVisitorBridge(existing)
		}
	}
	rs.bridgeMu.Unlock()

	bins := LocateBinaries(rs.dataDir)
	if !bins.FrpcFound {
		return 0, errors.New("服务端主机缺少内置 frpc 组件，无法建立反向 STCP 远控桥接")
	}

	bindPort, err := pickFreeLoopbackPort()
	if err != nil {
		return 0, err
	}

	srvHost := strings.TrimSpace(srv.BindAddr)
	if srvHost == "" || srvHost == "0.0.0.0" || srvHost == "::" {
		srvHost = "127.0.0.1"
	}
	srvPort := srv.BindPort
	if srvPort <= 0 {
		srvPort = 7000
	}

	var tb strings.Builder
	var env []string
	fmt.Fprintf(&tb, "serverAddr = %s\n", tomlQuote(srvHost))
	fmt.Fprintf(&tb, "serverPort = %d\n", srvPort)
	tb.WriteString("loginFailExit = true\n")
	if srv.TLSForce {
		tb.WriteString("transport.tls.enable = true\n")
	}
	authMethod := strings.ToLower(strings.TrimSpace(srv.AuthMethod))
	if authMethod == "oidc" || (authMethod == "" && strings.TrimSpace(srv.OIDCIssuer) != "") {
		return 0, errors.New("当前 frps 启用了 OIDC 鉴权，服务端无法自动签发客户端 OIDC 令牌建立反向桥接；请改用 Token / 令牌文件鉴权或在客户端本机管理")
	}
	if scopes := cleanStringSlice(srv.AuthAdditionalScopes); len(scopes) > 0 {
		fmt.Fprintf(&tb, "auth.additionalScopes = %s\n", tomlStringArray(scopes))
	}
	if strings.TrimSpace(srv.AuthTokenSourceFile) != "" {
		tb.WriteString("auth.method = \"token\"\n")
		tb.WriteString("auth.tokenSource.type = \"file\"\n")
		fmt.Fprintf(&tb, "auth.tokenSource.file.path = %s\n", tomlQuote(strings.TrimSpace(srv.AuthTokenSourceFile)))
	} else if strings.TrimSpace(srv.AuthToken) != "" {
		tb.WriteString("auth.method = \"token\"\n")
		tb.WriteString("auth.token = \"{{ .Envs.KURUMI_BRIDGE_AUTH }}\"\n")
		env = append(env, "KURUMI_BRIDGE_AUTH="+tomlInnerEscape(srv.AuthToken))
	}
	tb.WriteString("\n[[visitors]]\n")
	fmt.Fprintf(&tb, "name = %s\n", tomlQuote("__kurumi_mgr_"+sess.clientID+"_"+randomHex(3)))
	tb.WriteString("type = \"stcp\"\n")
	fmt.Fprintf(&tb, "serverName = %s\n", tomlQuote(sess.ctrlProxyName))
	tb.WriteString("secretKey = \"{{ .Envs.KURUMI_BRIDGE_KEY }}\"\n")
	env = append(env, "KURUMI_BRIDGE_KEY="+tomlInnerEscape(sess.ctrlSecret))
	tb.WriteString("bindAddr = \"127.0.0.1\"\n")
	fmt.Fprintf(&tb, "bindPort = %d\n", bindPort)
	tb.WriteString("transport.useEncryption = true\n")

	// #27: 文件名只用内部随机串，任何客户端自报字段都不再参与路径拼接（防 "../" 穿越写宿主机 .toml）。
	cfgPath := filepath.Join(rs.runtimeDir, fmt.Sprintf("%s%s.toml", bridgeConfigPrefix, randomHex(8)))
	if err := os.WriteFile(cfgPath, []byte(tb.String()), 0o600); err != nil {
		return 0, err
	}

	cmd := exec.Command(bins.FrpcPath, "-c", cfgPath)
	cmd.Dir = rs.runtimeDir
	cmd.Env = append(os.Environ(), env...)
	childprocess.Configure(cmd)
	if err := cmd.Start(); err != nil {
		removeBridgeConfig(cfgPath)
		return 0, fmt.Errorf("启动远控桥接进程失败: %w", err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	br := &visitorBridge{
		key:        key,
		bindPort:   bindPort,
		ctrlProxy:  sess.ctrlProxyName,
		ctrlSecret: sess.ctrlSecret,
		cmd:        cmd,
		done:       done,
		cfgPath:    cfgPath,
		lastUsed:   time.Now(),
	}

	deadline := time.Now().Add(3500 * time.Millisecond)
	ready := false
	for time.Now().Before(deadline) {
		select {
		case <-done:
			removeBridgeConfig(cfgPath)
			return 0, errors.New("远控桥接握手失败，请检查客户端实例是否在线")
		default:
		}
		conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", bindPort), 150*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if !ready {
		terminateVisitorBridge(br)
		return 0, errors.New("等待客户端远控通道就绪超时")
	}

	rs.mu.RLock()
	ownerAlive := (owner == nil || rs.procs[srv.ID] == owner)
	rs.mu.RUnlock()
	if !ownerAlive {
		terminateVisitorBridge(br)
		return 0, errors.New("所属服务端实例已停止，已取消远控桥接")
	}

	rs.bridgeMu.Lock()
	if existing, ok := rs.bridges[key]; ok && existing != nil {
		select {
		case <-existing.done:
			removeBridgeConfig(existing.cfgPath)
		default:
			if existing.ctrlProxy == sess.ctrlProxyName && existing.ctrlSecret == sess.ctrlSecret {
				existing.lastUsed = time.Now()
				p := existing.bindPort
				rs.bridgeMu.Unlock()
				terminateVisitorBridge(br)
				return p, nil
			}
			go terminateVisitorBridge(existing)
		}
	}
	rs.bridges[key] = br
	rs.bridgeMu.Unlock()
	return bindPort, nil
}

func (rs *RuntimeSupervisor) doRemoteClientJSON(ctx context.Context, serverID, clientID, runID, method, subPath string, reqBody any, out any) (*remoteClientSession, error) {
	baseURL, sess, err := rs.resolveRemoteAgentEndpoint(serverID, clientID, runID)
	if err != nil {
		return nil, err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, mErr := json.Marshal(reqBody)
		if mErr != nil {
			return nil, mErr
		}
		bodyReader = bytes.NewReader(raw)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	// 路径段用会话里已过白名单校验的 clientID，不接受调用方随手拼的字符串。
	fullURL := fmt.Sprintf("%s/internal/client-agent/%s/%s", baseURL, sess.clientID, subPath)
	req, err := http.NewRequestWithContext(reqCtx, method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Kurumi-Agent-Token", sess.agentToken)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("通过连接访问远端客户端实例失败: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBytes, &errObj) == nil && errObj.Error != "" {
			return nil, errors.New(errObj.Error)
		}
		return nil, fmt.Errorf("远端客户端返回 HTTP %d", resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return nil, err
		}
	}
	return sess, nil
}

// optionalRemoteRunID 取可选的 runId 实参（#28）：不传=按 clientID 兼容路由；传了=精确路由到该条 frp 连接。
func optionalRemoteRunID(runIDs []string) string {
	if len(runIDs) == 0 {
		return ""
	}
	return strings.TrimSpace(runIDs[0])
}

// FetchRemoteClient retrieves the live ClientProfile, runtime status, generated TOML, and logs of a connected frpc instance.
// 可选 runIDs[0] 用于同 clientID 多实例时精确路由。
func (rs *RuntimeSupervisor) FetchRemoteClient(ctx context.Context, serverID, clientID string, runIDs ...string) (RemoteClientSnapshot, error) {
	var raw struct {
		Profile ClientProfile      `json:"profile"`
		Runtime ProcessRuntimeView `json:"runtime"`
		TOML    string             `json:"toml"`
		Logs    []string           `json:"logs"`
	}
	sess, err := rs.doRemoteClientJSON(ctx, serverID, clientID, optionalRemoteRunID(runIDs), http.MethodGet, "snapshot", nil, &raw)
	if err != nil {
		return RemoteClientSnapshot{}, err
	}
	return RemoteClientSnapshot{
		Summary: RemoteClientSummary{
			ServerID:      serverID,
			ClientID:      sess.clientID,
			ClientName:    nonEmptyStr(raw.Profile.Name, sess.clientName),
			FRPUser:       nonEmptyStr(raw.Profile.User, sess.frpUser),
			Hostname:      sess.hostname,
			OS:            sess.osName,
			Arch:          sess.arch,
			AppVersion:    sess.appVersion,
			FRPVersion:    sess.frpVersion,
			RemoteAddr:    sess.remoteAddr,
			RunID:         sess.runID,
			ConnectedAt:   sess.connectedAt.UTC().Format(time.RFC3339),
			LastPingAt:    sess.lastPingAt.UTC().Format(time.RFC3339),
			CtrlProxyName: sess.ctrlProxyName,
			CtrlReady:     sess.ctrlReady,
			Online:        true,
		},
		Profile: raw.Profile,
		Runtime: raw.Runtime,
		TOML:    raw.TOML,
		Logs:    raw.Logs,
	}, nil
}

// SaveRemoteClient pushes a structured ClientProfile update over the active connection and hot-reloads the remote frpc instance.
func (rs *RuntimeSupervisor) SaveRemoteClient(ctx context.Context, serverID, clientID string, profile ClientProfile, allowUpstreamChange bool, runIDs ...string) (ClientProfile, string, error) {
	var out struct {
		Profile ClientProfile `json:"profile"`
		TOML    string        `json:"toml"`
	}
	_, err := rs.doRemoteClientJSON(ctx, serverID, clientID, optionalRemoteRunID(runIDs), http.MethodPost, "save", map[string]any{
		"profile":             profile,
		"allowUpstreamChange": allowUpstreamChange,
	}, &out)
	if err != nil {
		return ClientProfile{}, "", err
	}
	return out.Profile, out.TOML, nil
}

// SaveRemoteClientTOML pushes edited raw frpc.toml code over the active connection, parses it on the remote client, and hot-reloads.
func (rs *RuntimeSupervisor) SaveRemoteClientTOML(ctx context.Context, serverID, clientID, rawTOML string, allowUpstreamChange bool, runIDs ...string) (ClientProfile, string, error) {
	var out struct {
		Profile ClientProfile `json:"profile"`
		TOML    string        `json:"toml"`
	}
	_, err := rs.doRemoteClientJSON(ctx, serverID, clientID, optionalRemoteRunID(runIDs), http.MethodPost, "save-toml", map[string]any{
		"toml":                rawTOML,
		"allowUpstreamChange": allowUpstreamChange,
	}, &out)
	if err != nil {
		return ClientProfile{}, "", err
	}
	return out.Profile, out.TOML, nil
}

// ReloadRemoteClient triggers a zero-downtime hot reload on a connected remote frpc instance.
func (rs *RuntimeSupervisor) ReloadRemoteClient(ctx context.Context, serverID, clientID string, runIDs ...string) error {
	_, err := rs.doRemoteClientJSON(ctx, serverID, clientID, optionalRemoteRunID(runIDs), http.MethodPost, "reload", map[string]any{}, nil)
	return err
}

// OrchestrateRemoteP2P configures a P2P tunnel (XTCP/STCP/SUDP) on HostClientID (e.g. Home PC C) and optionally VisitorClientID (e.g. Friend PC E)
// through their active connections to ServerID (Cloud Server A), returning ready-to-use visitor config & TOML if VisitorClientID is external.
func (rs *RuntimeSupervisor) OrchestrateRemoteP2P(ctx context.Context, req P2PPairRequest) (map[string]any, error) {
	baseName := strings.TrimSpace(req.TunnelBaseName)
	if baseName == "" {
		baseName = "p2p-link"
	}
	p2pType := strings.ToLower(strings.TrimSpace(req.P2PType))
	if p2pType != "xtcp" && p2pType != "stcp" && p2pType != "sudp" {
		p2pType = "xtcp"
	}
	secret := strings.TrimSpace(req.SecretKey)
	if secret == "" {
		secret = randomTokenHex(12)
	}
	hostLocalIP := nonEmptyStr(req.HostLocalIP, "127.0.0.1")
	if req.HostLocalPort <= 0 || req.HostLocalPort > 65535 {
		return nil, errors.New("被访问端本地端口需在 1~65535 之间")
	}

	// Pre-read both endpoints up front so we can check collisions (F17), align cross-user allowUsers (F16), and rollback cleanly on partial failure (F18)
	var (
		hasHost     = strings.TrimSpace(req.HostClientID) != ""
		hasVisitor  = strings.TrimSpace(req.VisitorClientID) != ""
		origHost    ClientProfile
		hostProf    ClientProfile
		vProf       ClientProfile
		hostUser    string
		visitorUser string
	)

	// #32: P2P 必须两个实例。选成同一个实例时第二次保存会用下发前的旧快照覆盖刚写好的被访问端隧道，
	// 接口还回成功，静默丢失配置；这里直接拒绝。
	if hasHost && hasVisitor && strings.TrimSpace(req.HostClientID) == strings.TrimSpace(req.VisitorClientID) {
		return nil, errors.New("被访问端与访问端不能是同一个实例")
	}

	if hasHost {
		snap, err := rs.FetchRemoteClient(ctx, req.ServerID, req.HostClientID, req.HostRunID)
		if err != nil {
			return nil, fmt.Errorf("读取被访问端 (%s) 配置失败: %w", req.HostClientID, err)
		}
		origHost = cloneClientProfile(snap.Profile)
		hostProf = cloneClientProfile(snap.Profile)
		hostUser = strings.TrimSpace(hostProf.User)
		if !req.Overwrite {
			for _, t := range hostProf.Tunnels {
				if t.Name == baseName || (p2pType == "xtcp" && req.EnableSTCPFallback && t.Name == baseName+"-fallback") {
					return nil, fmt.Errorf("被访问端已存在同名隧道 %q（如需覆盖已有规则请勾选允许覆盖同名规则或更换标识基名）", t.Name)
				}
			}
		}
	}

	if hasVisitor {
		vSnap, err := rs.FetchRemoteClient(ctx, req.ServerID, req.VisitorClientID, req.VisitorRunID)
		if err != nil {
			return nil, fmt.Errorf("读取访问发起端 (%s) 配置失败: %w", req.VisitorClientID, err)
		}
		vProf = cloneClientProfile(vSnap.Profile)
		visitorUser = strings.TrimSpace(vProf.User)
		if !req.Overwrite {
			for _, t := range vProf.Tunnels {
				if t.Name == baseName+"-visitor" || (p2pType == "xtcp" && req.EnableSTCPFallback && t.Name == baseName+"-fb-visitor") {
					return nil, fmt.Errorf("访问发起端已存在同名访问端规则 %q（如需覆盖已有规则请勾选允许覆盖同名规则或更换标识基名）", t.Name)
				}
			}
		}
	}

	// F16: Compute STCP/XTCP/SUDP allowUsers when FRP user namespaces differ (or when generating offline snippet for unknown peer user)
	var hostAllowUsers []string
	if !hasVisitor {
		hostAllowUsers = []string{"*"}
	} else if visitorUser != hostUser {
		if visitorUser == "" {
			hostAllowUsers = []string{"*"}
		} else {
			hostAllowUsers = []string{visitorUser}
		}
	}

	hostApplied := false
	if hasHost {
		upsertTunnelRule(&hostProf.Tunnels, TunnelRule{
			Name:           baseName,
			Mode:           "proxy",
			Type:           p2pType,
			Enabled:        true,
			LocalIP:        hostLocalIP,
			LocalPort:      req.HostLocalPort,
			SecretKey:      secret,
			AllowUsers:     hostAllowUsers,
			UseEncryption:  true,
			UseCompression: true,
			Note:           "由服务端 P2P 协同中心下发",
		})
		if p2pType == "xtcp" && req.EnableSTCPFallback {
			upsertTunnelRule(&hostProf.Tunnels, TunnelRule{
				Name:           baseName + "-fallback",
				Mode:           "proxy",
				Type:           "stcp",
				Enabled:        true,
				LocalIP:        hostLocalIP,
				LocalPort:      req.HostLocalPort,
				SecretKey:      secret,
				AllowUsers:     hostAllowUsers,
				UseEncryption:  true,
				UseCompression: true,
				Note:           "XTCP 打洞回退保底通道",
			})
		}
		if _, _, err := rs.SaveRemoteClient(ctx, req.ServerID, req.HostClientID, hostProf, false, req.HostRunID); err != nil {
			return nil, fmt.Errorf("下发被访问端 (%s) P2P 配置失败: %w", req.HostClientID, err)
		}
		hostApplied = true
	}

	visitorBindIP := nonEmptyStr(req.VisitorBindIP, "127.0.0.1")
	visitorBindPort := req.VisitorBindPort
	if visitorBindPort <= 0 {
		visitorBindPort = 10000 + (req.HostLocalPort % 50000)
	}

	visitorRule := TunnelRule{
		Name:           baseName + "-visitor",
		Mode:           "visitor",
		Type:           p2pType,
		Enabled:        true,
		ServerName:     baseName,
		ServerUser:     hostUser,
		SecretKey:      secret,
		LocalIP:        visitorBindIP,
		LocalPort:      visitorBindPort,
		KeepTunnelOpen: req.KeepTunnelOpen,
		UseEncryption:  true,
		UseCompression: true,
		Note:           "P2P 访问发起端规则",
	}
	var fallbackVisitor *TunnelRule
	if p2pType == "xtcp" && req.EnableSTCPFallback {
		fbName := baseName + "-fb-visitor"
		visitorRule.FallbackTo = fbName
		visitorRule.FallbackTimeoutMs = 800
		fallbackVisitor = &TunnelRule{
			Name:           fbName,
			Mode:           "visitor",
			Type:           "stcp",
			Enabled:        true,
			ServerName:     baseName + "-fallback",
			ServerUser:     hostUser,
			SecretKey:      secret,
			LocalIP:        visitorBindIP,
			LocalPort:      -1,
			UseEncryption:  true,
			UseCompression: true,
			Note:           "XTCP 自动回退 STCP 访问端（无独立端口）",
		}
	}

	visitorApplied := false
	if hasVisitor {
		if fallbackVisitor != nil {
			upsertTunnelRule(&vProf.Tunnels, *fallbackVisitor)
		}
		upsertTunnelRule(&vProf.Tunnels, visitorRule)
		if _, _, err := rs.SaveRemoteClient(ctx, req.ServerID, req.VisitorClientID, vProf, false, req.VisitorRunID); err != nil {
			// F18: Automatically rollback step-1 host changes so half-configured rules are never left behind!
			if hostApplied {
				_, _, rbErr := rs.SaveRemoteClient(ctx, req.ServerID, req.HostClientID, origHost, false, req.HostRunID)
				if rbErr != nil {
					return nil, fmt.Errorf("下发访问发起端失败 (%v)，且回滚被访问端失败 (%v)", err, rbErr)
				}
			}
			return nil, fmt.Errorf("下发访问发起端 (%s) P2P 配置失败（已自动回滚被访问端变更）: %w", req.VisitorClientID, err)
		}
		visitorApplied = true
	}

	sampleCli := ClientProfile{
		Name:       "P2P-Peer",
		ServerAddr: "127.0.0.1",
		ServerPort: 7000,
		Tunnels:    []TunnelRule{visitorRule},
	}
	if fallbackVisitor != nil {
		sampleCli.Tunnels = append([]TunnelRule{*fallbackVisitor}, sampleCli.Tunnels...)
	}
	// 这里的密钥是本接口刚生成/入参携带的配对密钥，同一响应里已明文回传，故不清零以便直接粘贴使用。
	visitorPreview := RenderClientTOML(sampleCli, ClientRuntimeInjections{Preview: true, MaskSecrets: false})
	idx := strings.Index(visitorPreview.TOML, "[[visitors]]")
	visitorSnippet := visitorPreview.TOML
	if idx >= 0 {
		visitorSnippet = strings.TrimSpace(visitorPreview.TOML[idx:])
	}

	return map[string]any{
		"ok":                 true,
		"tunnelBaseName":     baseName,
		"p2pType":            p2pType,
		"secretKey":          secret,
		"serverUser":         hostUser,
		"hostApplied":        hostApplied,
		"visitorApplied":     visitorApplied,
		"visitorRule":        visitorRule,
		"visitorTomlSnippet": visitorSnippet,
	}, nil
}

func cloneClientProfile(in ClientProfile) ClientProfile {
	raw, _ := json.Marshal(in)
	var out ClientProfile
	_ = json.Unmarshal(raw, &out)
	return out
}

func upsertTunnelRule(list *[]TunnelRule, rule TunnelRule) {
	for i := range *list {
		if (*list)[i].Name == rule.Name {
			rule.ID = (*list)[i].ID
			(*list)[i] = rule
			return
		}
	}
	if rule.ID == "" {
		rule.ID = newShortID("tun")
	}
	*list = append(*list, rule)
}

// terminateBridgesForServer cleans up any visitorBridge processes tied to a stopped/deleted frps server (A06).
func (rs *RuntimeSupervisor) terminateBridgesForServer(serverID string) {
	prefix := serverID + "::"
	rs.bridgeMu.Lock()
	var victim []*visitorBridge
	for k, b := range rs.bridges {
		if strings.HasPrefix(k, prefix) {
			victim = append(victim, b)
			delete(rs.bridges, k)
		}
	}
	rs.bridgeMu.Unlock()
	for _, b := range victim {
		terminateVisitorBridge(b)
	}
}

// reapStaleBridges removes exited or >10m idle visitorBridge subprocesses during periodic polling (A06).
func (rs *RuntimeSupervisor) reapStaleBridges() {
	now := time.Now()
	rs.bridgeMu.Lock()
	var victim []*visitorBridge
	for k, b := range rs.bridges {
		if b == nil {
			delete(rs.bridges, k)
			continue
		}
		exited := false
		select {
		case <-b.done:
			exited = true
		default:
		}
		if exited || now.Sub(b.lastUsed) > 10*time.Minute {
			victim = append(victim, b)
			delete(rs.bridges, k)
		}
	}
	rs.bridgeMu.Unlock()
	for _, b := range victim {
		terminateVisitorBridge(b)
	}
	// #33: 同一轮轮询顺手淘汰失效的远控会话，避免历史/伪造条目长期占面板。
	rs.reapStaleRemoteSessions()
}
