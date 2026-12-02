package manager

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Presikid/KurumiFrp/internal/childprocess"
)

const (
	logRingCapacity = 500
	// maxLogLineBytes 限制单条日志长度，超长行截断后继续读，避免一条巨型输出把实时日志拖停（#17）。
	maxLogLineBytes = 64 * 1024
	// maxPortBindRetries 与 portConflictWindow 用于「端口先 listen 再 close 后被抢占」的自愈重试（#19）。
	maxPortBindRetries = 3
	portConflictWindow = 800 * time.Millisecond
	// pollTickBudget / pollRequestBudget 让看板轮询总耗时可控，管理口卡死只影响它自己那一轮（#20）。
	pollTickBudget    = 2500 * time.Millisecond
	pollRequestBudget = 800 * time.Millisecond
)

// ringLogBuffer stores masked log lines in a fixed-size ring buffer and broadcasts live lines to SSE subscribers.
type ringLogBuffer struct {
	mu       sync.Mutex
	lines    []string
	head     int
	count    int
	replacer *strings.Replacer
	subs     map[chan string]struct{}
}

func newRingLogBuffer(secrets []string) *ringLogBuffer {
	var pairs []string
	seen := make(map[string]bool)
	sorted := append([]string(nil), secrets...)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	for _, s := range sorted {
		s = strings.TrimSpace(s)
		if len(s) >= 3 && !seen[s] {
			seen[s] = true
			pairs = append(pairs, s, "********")
		}
	}
	var rep *strings.Replacer
	if len(pairs) > 0 {
		rep = strings.NewReplacer(pairs...)
	}
	return &ringLogBuffer{
		lines:    make([]string, logRingCapacity),
		replacer: rep,
		subs:     make(map[chan string]struct{}),
	}
}

func (b *ringLogBuffer) Append(line string) {
	line = stripANSI(line)
	if b.replacer != nil {
		line = b.replacer.Replace(line)
	}
	stamped := time.Now().Format("15:04:05") + " " + line
	b.mu.Lock()
	b.lines[b.head] = stamped
	b.head = (b.head + 1) % len(b.lines)
	if b.count < len(b.lines) {
		b.count++
	}
	for ch := range b.subs {
		select {
		case ch <- stamped:
		default:
		}
	}
	b.mu.Unlock()
}

func (b *ringLogBuffer) Snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, b.count)
	start := (b.head - b.count + len(b.lines)) % len(b.lines)
	for i := 0; i < b.count; i++ {
		out = append(out, b.lines[(start+i)%len(b.lines)])
	}
	return out
}

func (b *ringLogBuffer) Subscribe() (chan string, func()) {
	ch := make(chan string, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

type proxyRateSample struct {
	inBytes  int64
	outBytes int64
	at       time.Time
}

type managedProc struct {
	id           string
	kind         string // "frps" or "frpc"
	cfgPath      string
	adminPort    int
	adminUser    string
	adminPass    string
	pluginSecret string
	commonSig    string
	procEnv      []string
	cmd          *exec.Cmd
	startedAt    time.Time
	done         chan struct{}
	logs         *ringLogBuffer

	mu            sync.Mutex
	state         string
	lastErr       string
	conns         map[string]ConnLiveItem
	rateSamples   map[string]proxyRateSample
	remoteClients map[string]*remoteClientSession
	tunnelStats   []TunnelLiveStatus
}

// RuntimeSupervisor manages official frps & frpc child processes, Connection Dashboard polling, and Remote Instance Bridges.
type RuntimeSupervisor struct {
	lifecycleMu  sync.Mutex
	mu           sync.RWMutex
	dataDir      string
	runtimeDir   string
	store        *Store
	procs        map[string]*managedProc
	historyLogs  map[string]*ringLogBuffer
	lastErrors   map[string]string
	idLocksMu    sync.Mutex
	idLocks      map[string]*sync.Mutex
	callbackAddr atomic.Value // stores string "127.0.0.1:<port>"
	onChange     func()
	stopPollCh   chan struct{}
	httpClient   *http.Client

	agentLn   net.Listener
	agentSrv  *http.Server
	agentPort int
	bridgeMu  sync.Mutex
	bridges   map[string]*visitorBridge
}

// NewRuntimeSupervisor creates the official FRP process supervisor and local loopback agent server.
func NewRuntimeSupervisor(dataDir string, store *Store, onChange func()) (*RuntimeSupervisor, error) {
	rtDir := filepath.Join(dataDir, "runtime")
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		return nil, err
	}
	rs := &RuntimeSupervisor{
		dataDir:     dataDir,
		runtimeDir:  rtDir,
		store:       store,
		procs:       make(map[string]*managedProc),
		historyLogs: make(map[string]*ringLogBuffer),
		lastErrors:  make(map[string]string),
		idLocks:     make(map[string]*sync.Mutex),
		onChange:    onChange,
		stopPollCh:  make(chan struct{}),
		httpClient:  &http.Client{Timeout: 2 * time.Second},
		bridges:     make(map[string]*visitorBridge),
	}
	if err := rs.startLoopbackAgentServer(); err != nil {
		return nil, fmt.Errorf("启动本地远控代理服务失败: %w", err)
	}
	go rs.pollLoop()
	return rs, nil
}

// SetCallbackAddr records the local HTTP listener address so frps HTTP plugins can call back into KurumiFrp.
func (rs *RuntimeSupervisor) SetCallbackAddr(addr string) {
	rs.callbackAddr.Store(addr)
}

// CallbackAddr returns the currently stored local HTTP callback address.
func (rs *RuntimeSupervisor) CallbackAddr() string {
	v, _ := rs.callbackAddr.Load().(string)
	return v
}

// AgentPort returns the persistent internal loopback HTTP server port.
func (rs *RuntimeSupervisor) AgentPort() int {
	return rs.agentPort
}

// ResetForConfigSwitch stops all running instances and clears in-memory logs/errors/bridges in-place without replacing the RuntimeSupervisor pointer (A04).
func (rs *RuntimeSupervisor) ResetForConfigSwitch() {
	rs.mu.RLock()
	ids := make([]string, 0, len(rs.procs))
	for id := range rs.procs {
		ids = append(ids, id)
	}
	rs.mu.RUnlock()

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(pid string) {
			defer wg.Done()
			_ = rs.StopInstance(pid)
		}(id)
	}
	wg.Wait()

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

	rs.mu.Lock()
	rs.historyLogs = make(map[string]*ringLogBuffer)
	rs.lastErrors = make(map[string]string)
	rs.mu.Unlock()
}

func (rs *RuntimeSupervisor) notifyChange() {
	if rs.onChange != nil {
		rs.onChange()
	}
}

// instanceMutex 返回某个实例独占的互斥锁（同一 id 永远同一把），供生命周期操作串行化（#15）。
func (rs *RuntimeSupervisor) instanceMutex(id string) *sync.Mutex {
	rs.idLocksMu.Lock()
	defer rs.idLocksMu.Unlock()
	if rs.idLocks == nil {
		rs.idLocks = make(map[string]*sync.Mutex)
	}
	lk, ok := rs.idLocks[id]
	if !ok {
		lk = &sync.Mutex{}
		rs.idLocks[id] = lk
	}
	return lk
}

// lockInstance 取得实例级锁并返回解锁函数；同一实例的启动/停止/重载因此不会并发执行（#15）。
func (rs *RuntimeSupervisor) lockInstance(id string) func() {
	lk := rs.instanceMutex(id)
	lk.Lock()
	return lk.Unlock
}

// currentProc 返回实例当前登记的进程（可能为 nil）。
func (rs *RuntimeSupervisor) currentProc(id string) *managedProc {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.procs[id]
}

// appendInstanceLog 往实例的实时/历史日志追加一行说明，供启动失败、端口重试等场景留痕。
func (rs *RuntimeSupervisor) appendInstanceLog(id, line string) {
	if _, buf := rs.Logs(id); buf != nil {
		buf.Append(line)
	}
}

// recordStartError 让启动失败可见：写 lastErrors（Views 会给出 error 状态）+ 实例日志一行 + 通知 UI（#21）。
func (rs *RuntimeSupervisor) recordStartError(id string, err error) {
	if err == nil || strings.TrimSpace(id) == "" {
		return
	}
	msg := err.Error()
	rs.mu.Lock()
	rs.lastErrors[id] = msg
	buf := rs.historyLogs[id]
	if p := rs.procs[id]; p != nil {
		buf = p.logs
	}
	if buf == nil {
		buf = newRingLogBuffer(nil)
		rs.historyLogs[id] = buf
	}
	rs.mu.Unlock()
	buf.Append("[KurumiFrp] 启动失败: " + msg)
	rs.notifyChange()
}

// StartAutoStarts launches all ServerProfiles and ClientProfiles configured with AutoStart: true.
func (rs *RuntimeSupervisor) StartAutoStarts() {
	_, doc := rs.store.Snapshot()
	for _, srv := range doc.Servers {
		if srv.AutoStart {
			srvCopy := srv
			go func() {
				// 自动启动失败不能静默，否则 UI 只显示「已停止」、日志里也没有原因（#21）。
				if err := rs.StartServer(srvCopy); err != nil {
					rs.recordStartError(srvCopy.ID, err)
				}
			}()
		}
	}
	for _, cli := range doc.Clients {
		if cli.AutoStart {
			cliCopy := cli
			go func() {
				if err := rs.StartClient(cliCopy); err != nil {
					rs.recordStartError(cliCopy.ID, err)
				}
			}()
		}
	}
}

// HotSwapBinaries temporarily stops running frps/frpc instances so binary files are unlocked on Windows,
// invokes swapFn to atomically replace binaries, and immediately restarts all previously running instances.
func (rs *RuntimeSupervisor) HotSwapBinaries(swapFn func() error, rollback ...func() error) (int, error) {
	rs.lifecycleMu.Lock()
	defer rs.lifecycleMu.Unlock()

	rs.mu.RLock()
	activeIDs := make(map[string]bool, len(rs.procs))
	for id, p := range rs.procs {
		p.mu.Lock()
		st := p.state
		p.mu.Unlock()
		if st == "running" || st == "starting" {
			activeIDs[id] = true
		}
	}
	rs.mu.RUnlock()

	var stopErrMu sync.Mutex
	var stopErr error
	var wg sync.WaitGroup
	for id := range activeIDs {
		wg.Add(1)
		go func(instanceID string) {
			defer wg.Done()
			if err := rs.StopInstance(instanceID); err != nil {
				stopErrMu.Lock()
				if stopErr == nil {
					stopErr = err
				}
				stopErrMu.Unlock()
			}
		}(id)
	}
	wg.Wait()

	_, doc := rs.store.Snapshot()
	if stopErr != nil {
		restarted, _ := rs.restoreSelectedInstances(doc, activeIDs)
		return restarted, stopErr
	}

	if err := swapFn(); err != nil {
		// 换核失败必须先回滚再重启（#34③）：updater 的 swapFn 内部已自行回滚，二者叠加是幂等的；
		// 回滚失败也不能拦住重启，至少把实例重新拉起来，错误照常返回给调用方。
		if len(rollback) > 0 && rollback[0] != nil {
			_ = rollback[0]()
		}
		restarted, _ := rs.restoreSelectedInstances(doc, activeIDs)
		return restarted, err
	}

	restarted, restoreErr := rs.restoreSelectedInstances(doc, activeIDs)
	if restoreErr != nil && len(rollback) > 0 && rollback[0] != nil {
		if rbErr := rollback[0](); rbErr == nil {
			rbRestarted, _ := rs.restoreSelectedInstances(doc, activeIDs)
			rs.notifyChange()
			return rbRestarted, fmt.Errorf("%w（已自动回退到原核心版本）", restoreErr)
		}
	}
	rs.notifyChange()
	return restarted, restoreErr
}

func (rs *RuntimeSupervisor) restoreSelectedInstances(doc ConfigDocument, activeIDs map[string]bool) (int, error) {
	restarted := 0
	var firstErr error
	for _, srv := range doc.Servers {
		if !activeIDs[srv.ID] {
			continue
		}
		if err := rs.StartServer(srv); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := rs.waitInstanceAdminReady(srv.ID, 2500*time.Millisecond); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		restarted++
	}
	for _, cli := range doc.Clients {
		if !activeIDs[cli.ID] {
			continue
		}
		if err := rs.StartClient(cli); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := rs.waitInstanceAdminReady(cli.ID, 2500*time.Millisecond); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		restarted++
	}
	return restarted, firstErr
}

func (rs *RuntimeSupervisor) waitInstanceAdminReady(id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	adminPort := 0
	for time.Now().Before(deadline) {
		p := rs.currentProc(id)
		if p == nil {
			return fmt.Errorf("实例 %s 未在运行中", id)
		}
		select {
		case <-p.done:
			return fmt.Errorf("实例 %s 启动后异常退出", id)
		default:
		}
		adminPort = p.adminPort
		if adminPort <= 0 {
			return nil
		}
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", adminPort), 150*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		time.Sleep(60 * time.Millisecond)
	}
	// 到点仍未连上不能再当成功：否则「进程活着但管理端口没起来」会被 restore 记成成功，
	// HotSwapBinaries 的自动回滚分支永远不会触发（#16）。
	err := fmt.Errorf("实例 %s 未在 %s 内就绪（本地管理端口 %d 无响应）", id, timeout, adminPort)
	rs.recordStartError(id, err)
	return err
}

// StopAll gracefully terminates all running frps and frpc child processes and internal visitor bridges.
func (rs *RuntimeSupervisor) StopAll() {
	select {
	case <-rs.stopPollCh:
	default:
		close(rs.stopPollCh)
	}
	rs.mu.RLock()
	ids := make([]string, 0, len(rs.procs))
	for id := range rs.procs {
		ids = append(ids, id)
	}
	rs.mu.RUnlock()

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(pid string) {
			defer wg.Done()
			_ = rs.StopInstance(pid)
		}(id)
	}
	wg.Wait()
	rs.stopLoopbackAgentAndBridges()
}

// IsInstanceRunning reports whether an frps or frpc instance is currently active.
func (rs *RuntimeSupervisor) IsInstanceRunning(id string) bool {
	rs.mu.RLock()
	p, ok := rs.procs[id]
	rs.mu.RUnlock()
	if !ok || p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state == "running"
}

// StartServer pre-verifies new configuration on a staging file BEFORE stopping any live frps instance (F04),
// and injects pluginSecret as a clean REST path segment to avoid double-'?' query truncation (F01).
func (rs *RuntimeSupervisor) StartServer(srv ServerProfile) error {
	if _, err := ValidateAllowPortsSpec(srv.AllowPorts); err != nil {
		return err
	}
	// 生命周期操作必须按实例串行：并发启动会互相覆盖 procs 登记，旧进程就此脱管（#15）。
	unlock := rs.lockInstance(srv.ID)
	defer unlock()
	return rs.startServer(srv)
}

func (rs *RuntimeSupervisor) startServer(srv ServerProfile) error {
	bins := LocateBinaries(rs.dataDir)
	if !bins.FrpsFound {
		return errors.New("未找到内置 frps 核心程序，请确认安装包完整或将官方 frps 放入 data/bin 目录")
	}

	adminPass := randomHex(16)
	pluginSecret := randomHex(20)
	cbAddr := rs.CallbackAddr()
	if rs.agentPort > 0 {
		cbAddr = fmt.Sprintf("127.0.0.1:%d", rs.agentPort)
	}

	cfgPath := filepath.Join(rs.runtimeDir, srv.ID+".toml")
	stagingPath := filepath.Join(rs.runtimeDir, srv.ID+".staging.toml")
	var lastConflict string

	for attempt := 1; attempt <= maxPortBindRetries; attempt++ {
		adminPort, err := pickFreeLoopbackPort()
		if err != nil {
			return fmt.Errorf("分配本地管理端口失败: %w", err)
		}

		rendered := RenderServerTOML(srv, ServerRuntimeInjections{
			Preview:        false,
			AdminPort:      adminPort,
			AdminUser:      "kurumi",
			AdminPass:      adminPass,
			KurumiCallback: cbAddr,
			PluginPath:     fmt.Sprintf("/internal/frps-plugin/%s/%s", srv.ID, pluginSecret),
		})

		if _, err := writeIfChanged(stagingPath, []byte(rendered.TOML), 0o600); err != nil {
			return fmt.Errorf("写入预检配置失败: %w", err)
		}
		if err := verifyConfigBinary(bins.FrpsPath, stagingPath, rendered.Env); err != nil {
			_ = os.Remove(stagingPath)
			return err
		}

		// Pre-verification passed: flush traffic counters & stop old instance before swapping live config
		rs.flushServerTrafficSnapshot(srv.ID)
		_ = rs.stopInstance(srv.ID)

		if err := replaceFileAtomic(stagingPath, cfgPath, 0o600); err != nil {
			_ = os.Remove(stagingPath)
			return fmt.Errorf("激活运行配置失败: %w", err)
		}

		proc, err := rs.spawnProcess(srv.ID, "frps", bins.FrpsPath, cfgPath, rendered, "", adminPort, "kurumi", adminPass, pluginSecret)
		if err != nil {
			return err
		}

		// pickFreeLoopbackPort 是先 listen 再 close 拿到的端口，spawn 前可能被抢占（并发启动、Windows 排除端口段）：
		// 800ms 内进程若因 address already in use 退出，就重新分配端口 → 重新渲染配置 → 重新拉起（#19）。
		conflict, errLine := detectPortConflict(proc, portConflictWindow)
		if !conflict {
			return nil
		}
		lastConflict = errLine
		if attempt < maxPortBindRetries {
			rs.appendInstanceLog(srv.ID, fmt.Sprintf("[KurumiFrp] 本地管理端口 %d 被抢占，正在重新分配（第 %d/%d 次）", adminPort, attempt+1, maxPortBindRetries))
		}
	}
	return fmt.Errorf("启动 frps 失败: 本地管理端口连续 %d 次被抢占: %s", maxPortBindRetries, lastConflict)
}

// StartClient pre-verifies new configuration on a staging file BEFORE stopping any live frpc instance.
func (rs *RuntimeSupervisor) StartClient(cli ClientProfile) error {
	unlock := rs.lockInstance(cli.ID)
	defer unlock()
	return rs.startClient(cli)
}

func (rs *RuntimeSupervisor) startClient(cli ClientProfile) error {
	bins := LocateBinaries(rs.dataDir)
	if !bins.FrpcFound {
		return errors.New("未找到内置 frpc 核心程序，请确认安装包完整或将官方 frpc 放入 data/bin 目录")
	}

	adminPass := randomHex(16)
	// frpc 也持有随机 pluginSecret：空密钥会让 plugin webhook 的 ConstantTimeCompare 直接放行（#3/#30/#57）。
	pluginSecret := randomHex(20)

	cfgPath := filepath.Join(rs.runtimeDir, cli.ID+".toml")
	stagingPath := filepath.Join(rs.runtimeDir, cli.ID+".staging.toml")
	var lastConflict string

	for attempt := 1; attempt <= maxPortBindRetries; attempt++ {
		adminPort, err := pickFreeLoopbackPort()
		if err != nil {
			return fmt.Errorf("分配本地管理端口失败: %w", err)
		}

		rendered := RenderClientTOML(cli, ClientRuntimeInjections{
			Preview:    false,
			AdminPort:  adminPort,
			AdminUser:  "kurumi",
			AdminPass:  adminPass,
			AgentPort:  rs.agentPort,
			ClientID:   cli.ID,
			ClientName: cli.Name,
			CtrlSecret: cli.CtrlSecret,
			AgentToken: cli.AgentToken,
		})

		if _, err := writeIfChanged(stagingPath, []byte(rendered.TOML), 0o600); err != nil {
			return fmt.Errorf("写入预检配置失败: %w", err)
		}
		if err := verifyConfigBinary(bins.FrpcPath, stagingPath, rendered.Env); err != nil {
			_ = os.Remove(stagingPath)
			return err
		}

		_ = rs.stopInstance(cli.ID)

		if err := replaceFileAtomic(stagingPath, cfgPath, 0o600); err != nil {
			_ = os.Remove(stagingPath)
			return fmt.Errorf("激活运行配置失败: %w", err)
		}

		proc, err := rs.spawnProcess(cli.ID, "frpc", bins.FrpcPath, cfgPath, rendered, clientCommonSignature(cli), adminPort, "kurumi", adminPass, pluginSecret)
		if err != nil {
			return err
		}

		conflict, errLine := detectPortConflict(proc, portConflictWindow)
		if !conflict {
			return nil
		}
		lastConflict = errLine
		if attempt < maxPortBindRetries {
			rs.appendInstanceLog(cli.ID, fmt.Sprintf("[KurumiFrp] 本地管理端口 %d 被抢占，正在重新分配（第 %d/%d 次）", adminPort, attempt+1, maxPortBindRetries))
		}
	}
	return fmt.Errorf("启动 frpc 失败: 本地管理端口连续 %d 次被抢占: %s", maxPortBindRetries, lastConflict)
}

// ReloadOrRestartClient uses official frpc /api/reload ONLY when common non-proxy settings AND secret env slice are unchanged (F02, F03);
// otherwise it gracefully restarts the subprocess after pre-verification.
func (rs *RuntimeSupervisor) ReloadOrRestartClient(cli ClientProfile) error {
	unlock := rs.lockInstance(cli.ID)
	defer unlock()
	return rs.reloadOrRestartClient(cli)
}

func (rs *RuntimeSupervisor) reloadOrRestartClient(cli ClientProfile) error {
	p := rs.currentProc(cli.ID)
	if p == nil {
		return nil
	}

	p.mu.Lock()
	adminPort := p.adminPort
	adminUser := p.adminUser
	adminPass := p.adminPass
	cfgPath := p.cfgPath
	oldSig := p.commonSig
	oldEnv := append([]string(nil), p.procEnv...)
	p.mu.Unlock()

	newSig := clientCommonSignature(cli)
	if oldSig != newSig {
		return rs.startClient(cli)
	}

	bins := LocateBinaries(rs.dataDir)
	if !bins.FrpcFound {
		return errors.New("未找到 frpc 核心程序")
	}

	rendered := RenderClientTOML(cli, ClientRuntimeInjections{
		Preview:    false,
		AdminPort:  adminPort,
		AdminUser:  adminUser,
		AdminPass:  adminPass,
		AgentPort:  rs.agentPort,
		ClientID:   cli.ID,
		ClientName: cli.Name,
		CtrlSecret: cli.CtrlSecret,
		AgentToken: cli.AgentToken,
	})
	if !equalStringSlices(oldEnv, rendered.Env) {
		return rs.startClient(cli)
	}

	stagingPath := cfgPath + ".staging"
	if _, err := writeIfChanged(stagingPath, []byte(rendered.TOML), 0o600); err != nil {
		return err
	}
	if err := verifyConfigBinary(bins.FrpcPath, stagingPath, rendered.Env); err != nil {
		_ = os.Remove(stagingPath)
		return err
	}
	if err := replaceFileAtomic(stagingPath, cfgPath, 0o600); err != nil {
		_ = os.Remove(stagingPath)
		return err
	}

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/reload", adminPort), nil)
	if err == nil {
		req.SetBasicAuth(adminUser, adminPass)
		resp, err := rs.httpClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if p.logs != nil {
					p.logs.Append("[KurumiFrp] 已通过官方热重载接口无缝更新隧道配置")
				}
				rs.notifyChange()
				return nil
			}
		}
	}
	return rs.startClient(cli)
}

func clientCommonSignature(cli ClientProfile) string {
	cp := cli
	cp.Tunnels = nil
	cp.StartProxies = nil
	cp.CoverAsset = ""
	cp.Note = ""
	cp.AutoStart = false
	b, _ := json.Marshal(cp)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// spawnProcess 拉起官方 frps/frpc 并登记到 procs。调用方必须已持有该实例的实例锁（#15）。
func (rs *RuntimeSupervisor) spawnProcess(id, kind, binPath, cfgPath string, rendered RenderedConfig, commonSig string, adminPort int, adminUser, adminPass, pluginSecret string) (*managedProc, error) {
	// 防御：登记表若已有存活进程，先停掉旧的，避免 procs[id] 被覆盖后旧进程永久脱管（#15）。
	// 这里用不加锁的 stopInstance —— 实例锁已由调用方持有。
	if rs.currentProc(id) != nil {
		_ = rs.stopInstance(id)
	}

	logs := newRingLogBuffer(rendered.Secrets)
	stdoutW := newLogLineWriter(logs)
	stderrW := newLogLineWriter(logs)

	cmd := exec.Command(binPath, "-c", cfgPath)
	cmd.Dir = rs.runtimeDir
	cmd.Env = append(os.Environ(), rendered.Env...)
	// 用行拆分写入器而不是 StdoutPipe：os/exec 会在 Wait 返回前把输出拷完，
	// 进程退出瞬间的最后几行（往往正是崩溃原因）不会再被 Wait 关管道的竞态截断（#17）。
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	childprocess.Configure(cmd)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s 进程失败: %w", kind, err)
	}

	proc := &managedProc{
		id:            id,
		kind:          kind,
		cfgPath:       cfgPath,
		adminPort:     adminPort,
		adminUser:     adminUser,
		adminPass:     adminPass,
		pluginSecret:  pluginSecret,
		commonSig:     commonSig,
		procEnv:       append([]string(nil), rendered.Env...),
		cmd:           cmd,
		startedAt:     time.Now(),
		done:          make(chan struct{}),
		logs:          logs,
		state:         "running",
		conns:         make(map[string]ConnLiveItem),
		rateSamples:   make(map[string]proxyRateSample),
		remoteClients: make(map[string]*remoteClientSession),
	}

	logs.Append(fmt.Sprintf("[KurumiFrp] 已启动官方 %s 核心 (PID=%d)", kind, cmd.Process.Pid))

	rs.mu.Lock()
	delete(rs.lastErrors, id)
	rs.procs[id] = proc
	rs.historyLogs[id] = logs
	rs.mu.Unlock()
	rs.notifyChange()

	go func() {
		waitErr := cmd.Wait()
		// 先把管道里剩余输出（含没有换行结尾的尾巴）落进日志，再宣布进程结束。
		stdoutW.Flush()
		stderrW.Flush()
		close(proc.done)
		var exitErrMsg string
		proc.mu.Lock()
		if waitErr != nil && proc.state != "stopping" {
			proc.state = "error"
			exitErrMsg = waitErr.Error()
			proc.lastErr = exitErrMsg
			logs.Append(fmt.Sprintf("[KurumiFrp] %s 异常退出: %v", kind, waitErr))
		} else {
			proc.state = "stopped"
			logs.Append(fmt.Sprintf("[KurumiFrp] %s 已停止", kind))
		}
		proc.mu.Unlock()

		rs.mu.Lock()
		if cur, exists := rs.procs[id]; exists && cur == proc {
			delete(rs.procs, id)
			if exitErrMsg != "" {
				rs.lastErrors[id] = exitErrMsg
			}
		}
		rs.mu.Unlock()
		rs.notifyChange()
	}()

	return proc, nil
}

// StopInstance stops a running frps or frpc instance outside the global mutex so UI requests never hang.
func (rs *RuntimeSupervisor) StopInstance(id string) error {
	unlock := rs.lockInstance(id)
	defer unlock()
	return rs.stopInstance(id)
}

// stopInstance 是 StopInstance 的无锁实现，调用方必须已持有实例锁。
func (rs *RuntimeSupervisor) stopInstance(id string) error {
	rs.flushServerTrafficSnapshot(id)
	rs.mu.Lock()
	delete(rs.lastErrors, id)
	p, ok := rs.procs[id]
	rs.mu.Unlock()
	// unlocked lookup completed above
	if !ok || p == nil {
		return nil
	}

	p.mu.Lock()
	p.state = "stopping"
	logs := p.logs
	p.mu.Unlock()

	// frps 侧残留的 offline proxy 原本只靠优雅关闭清理；优雅关闭不可用时先用官方 Admin API 兜底清一次（#18）。
	// 必须在 Terminate 之前调用——进程一停，管理 API 也就没了。
	if p.kind == "frps" {
		rs.CloseOfflineProxies(id)
	}
	if err := childprocess.Terminate(p.cmd); err != nil {
		// 不再静默：Windows 发行版以 -H=windowsgui 链接、没有控制台，CTRL_BREAK 必然失败，
		// 把降级原因写进实例日志，用户才能看懂为什么日志里没有优雅退出的收尾行（#18）。
		if logs != nil {
			logs.Append("[KurumiFrp] 优雅停止不可用: " + err.Error())
		}
	}
	select {
	case <-p.done:
	case <-time.After(4 * time.Second):
		_ = childprocess.Kill(p.cmd)
		select {
		case <-p.done:
		case <-time.After(1 * time.Second):
		}
	}

	rs.mu.Lock()
	if cur, exists := rs.procs[id]; exists && cur == p {
		delete(rs.procs, id)
	}
	rs.mu.Unlock()
	rs.terminateBridgesForServer(id)
	rs.notifyChange()
	return nil
}

// Views returns live runtime views for all ServerProfiles and ClientProfiles in doc.
func (rs *RuntimeSupervisor) Views(doc ConfigDocument) map[string]ProcessRuntimeView {
	rs.mu.RLock()
	defer rs.mu.RUnlock()

	out := make(map[string]ProcessRuntimeView)
	for _, srv := range doc.Servers {
		view := ProcessRuntimeView{
			ID:          srv.ID,
			Kind:        "frps",
			State:       "stopped",
			Connections: buildMergedConnections(srv, nil),
		}
		if p, ok := rs.procs[srv.ID]; ok {
			p.mu.Lock()
			view.Running = p.state == "running"
			view.State = p.state
			if p.cmd != nil && p.cmd.Process != nil {
				view.PID = p.cmd.Process.Pid
			}
			view.StartedAt = p.startedAt.UTC().Format(time.RFC3339)
			view.LastError = p.lastErr
			view.AdminPort = p.adminPort
			view.Connections = buildMergedConnections(srv, p.conns)
			view.RemoteClients = buildRemoteClientSummaries(srv.ID, p)
			p.mu.Unlock()
		} else if lastErr := rs.lastErrors[srv.ID]; lastErr != "" {
			view.State = "error"
			view.LastError = lastErr
		}
		out[srv.ID] = view
	}

	for _, cli := range doc.Clients {
		view := ProcessRuntimeView{
			ID:    cli.ID,
			Kind:  "frpc",
			State: "stopped",
		}
		if p, ok := rs.procs[cli.ID]; ok {
			p.mu.Lock()
			view.Running = p.state == "running"
			view.State = p.state
			if p.cmd != nil && p.cmd.Process != nil {
				view.PID = p.cmd.Process.Pid
			}
			view.StartedAt = p.startedAt.UTC().Format(time.RFC3339)
			view.LastError = p.lastErr
			view.AdminPort = p.adminPort
			view.TunnelStats = append([]TunnelLiveStatus(nil), p.tunnelStats...)
			p.mu.Unlock()
		} else if lastErr := rs.lastErrors[cli.ID]; lastErr != "" {
			view.State = "error"
			view.LastError = lastErr
		}
		out[cli.ID] = view
	}
	return out
}

// Logs returns buffered log lines and an optional SSE subscription channel for an instance.
func (rs *RuntimeSupervisor) Logs(id string) ([]string, *ringLogBuffer) {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if p, ok := rs.procs[id]; ok {
		return p.logs.Snapshot(), p.logs
	}
	if hist, ok := rs.historyLogs[id]; ok {
		return hist.Snapshot(), hist
	}
	return []string{}, nil
}

// HandleFRPSPlugin implements the official fatedier/frp HTTP Server Plugin webhook to enforce
// Connection Dashboard controls AND track connected KurumiFrp client instances for remote management.
func (rs *RuntimeSupervisor) HandleFRPSPlugin(w http.ResponseWriter, r *http.Request, routeRest string) {
	serverID := strings.Trim(routeRest, "/")
	pathToken := ""
	if slashIdx := strings.IndexByte(serverID, '/'); slashIdx > 0 {
		pathToken = serverID[slashIdx+1:]
		serverID = serverID[:slashIdx]
	}
	rs.mu.RLock()
	proc, ok := rs.procs[serverID]
	rs.mu.RUnlock()
	// 只有「在跑的 frps」且「持有非空 pluginSecret」才算合法目标：
	// 空密钥时 ConstantTimeCompare(got, "") 会把任意未登录请求放行，而这条路由挂在公开面板监听上（#3/#30/#57）。
	if !ok || proc == nil || proc.kind != "frps" || proc.pluginSecret == "" {
		http.Error(w, "unknown server instance", http.StatusNotFound)
		return
	}
	gotToken := pathToken
	if gotToken == "" {
		gotToken = r.URL.Query().Get("token")
		// Defensive strip if legacy query got '?op=' concatenated by upstream frps
		if qIdx := strings.IndexByte(gotToken, '?'); qIdx >= 0 {
			gotToken = gotToken[:qIdx]
		}
	}
	// 未知实例、错 key、空 key 一律 404：统一状态码消除「实例是否存在 / key 是否正确」的探测预言机（#3/#30/#57）。
	if gotToken == "" || subtle.ConstantTimeCompare([]byte(gotToken), []byte(proc.pluginSecret)) != 1 {
		http.Error(w, "unknown server instance", http.StatusNotFound)
		return
	}

	op := r.URL.Query().Get("op")
	var reqPayload struct {
		Version string         `json:"version"`
		Op      string         `json:"op"`
		Content map[string]any `json:"content"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	_ = json.Unmarshal(body, &reqPayload)
	if op == "" {
		op = strings.TrimSpace(reqPayload.Op)
	}
	if op == "" {
		op = stringField(reqPayload.Content, "op")
	}

	rs.recordRemoteClientEvent(serverID, proc, op, reqPayload.Content)

	proxyName := stringField(reqPayload.Content, "proxy_name")
	if proxyName != "" && !isInternalCtrlProxy(proxyName) && (op == "NewProxy" || op == "NewUserConn") {
		if reject, reason := rs.evaluateConnPolicy(serverID, proc, proxyName); reject {
			writeJSON(w, http.StatusOK, map[string]any{
				"reject":        true,
				"reject_reason": reason,
			})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"reject":   false,
		"unchange": true,
	})
}

func (rs *RuntimeSupervisor) evaluateConnPolicy(serverID string, proc *managedProc, proxyName string) (bool, string) {
	_, doc := rs.store.Snapshot()
	var srv *ServerProfile
	for i := range doc.Servers {
		if doc.Servers[i].ID == serverID {
			srv = &doc.Servers[i]
			break
		}
	}
	if srv == nil {
		return false, ""
	}
	pol, exists := srv.ConnPolicies[proxyName]
	if !exists {
		_ = rs.store.Update(func(d *ConfigDocument) error {
			for i := range d.Servers {
				if d.Servers[i].ID == serverID {
					if d.Servers[i].ConnPolicies == nil {
						d.Servers[i].ConnPolicies = make(map[string]ConnPolicy)
					}
					if _, has := d.Servers[i].ConnPolicies[proxyName]; !has {
						d.Servers[i].ConnPolicies[proxyName] = ConnPolicy{
							ProxyName: proxyName,
							Enabled:   true,
						}
					}
				}
			}
			return nil
		})
		return false, ""
	}

	if !pol.Enabled {
		return true, "该连接已在 KurumiFrp 连接看板关闭"
	}
	if strings.TrimSpace(pol.ExpiresAt) != "" {
		if exp, err := time.Parse(time.RFC3339, strings.TrimSpace(pol.ExpiresAt)); err == nil {
			if time.Now().After(exp) {
				return true, "该连接已到达限时截止时间 (" + exp.Local().Format("2006-01-02 15:04") + ")"
			}
		}
	}
	if pol.TrafficLimitMB > 0 {
		limitBytes := pol.TrafficLimitMB * 1024 * 1024
		totalUsed := pol.RecordedInBytes + pol.RecordedOutBytes
		if proc != nil {
			proc.mu.Lock()
			if live, has := proc.conns[proxyName]; has {
				totalUsed = live.TotalInBytes + live.TotalOutBytes
			}
			proc.mu.Unlock()
		}
		if totalUsed >= limitBytes {
			return true, fmt.Sprintf("该连接已达限流上限 (%d MB)", pol.TrafficLimitMB)
		}
	}
	return false, ""
}

// CloseOfflineProxies calls official frps Admin API DELETE /api/proxies?status=offline to purge closed proxies.
func (rs *RuntimeSupervisor) CloseOfflineProxies(serverID string) {
	rs.mu.RLock()
	p, ok := rs.procs[serverID]
	rs.mu.RUnlock()
	if !ok || p == nil {
		return
	}
	req, err := http.NewRequest(http.MethodDelete, fmt.Sprintf("http://127.0.0.1:%d/api/proxies?status=offline", p.adminPort), nil)
	if err != nil {
		return
	}
	req.SetBasicAuth(p.adminUser, p.adminPass)
	if resp, err := rs.httpClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func (rs *RuntimeSupervisor) pollLoop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-rs.stopPollCh:
			return
		case <-ticker.C:
			rs.pollOnce()
		}
	}
}

// frpsProxyItem 是官方 frps Admin API /api/proxy/<type> 返回的单条 proxy 记录。
type frpsProxyItem struct {
	Name            string         `json:"name"`
	TodayTrafficIn  int64          `json:"todayTrafficIn"`
	TodayTrafficOut int64          `json:"todayTrafficOut"`
	CurConns        int64          `json:"curConns"`
	LastStartTime   string         `json:"lastStartTime"`
	LastCloseTime   string         `json:"lastCloseTime"`
	Status          string         `json:"status"`
	ClientVersion   string         `json:"clientVersion"`
	Conf            map[string]any `json:"conf"`
}

// fetchProxyType 拉取单个 proxy 类型列表，单次请求用 800ms 截止掐断，避免卡死的管理口长期占用 tick（#20）。
func (rs *RuntimeSupervisor) fetchProxyType(ctx context.Context, p *managedProc, proxyType string) ([]frpsProxyItem, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, pollRequestBudget)
	defer cancel()
	reqURL := fmt.Sprintf("http://127.0.0.1:%d/api/proxy/%s", p.adminPort, proxyType)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, false
	}
	req.SetBasicAuth(p.adminUser, p.adminPass)
	resp, err := rs.httpClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var payload struct {
		Proxies []frpsProxyItem `json:"proxies"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil || payload.Proxies == nil {
		return nil, false
	}
	return payload.Proxies, true
}

func (rs *RuntimeSupervisor) pollOnce() {
	rs.reapStaleBridges()
	rs.mu.RLock()
	list := make([]*managedProc, 0, len(rs.procs))
	for _, p := range rs.procs {
		list = append(list, p)
	}
	rs.mu.RUnlock()

	_, doc := rs.store.Snapshot()
	srvMap := make(map[string]ServerProfile, len(doc.Servers))
	for _, s := range doc.Servers {
		srvMap[s.ID] = s
	}

	// 每个实例一个独立采集 goroutine：一台 frps 管理口卡死不再拖住其它实例的看板/限流/远控存活判定（#20）。
	// 整个 tick 有 2.5s 总预算，超预算的请求会被 ctx 取消，本轮该实例直接跳过。
	ctx, cancel := context.WithTimeout(context.Background(), pollTickBudget)
	defer cancel()

	var wg sync.WaitGroup
	var changedMu sync.Mutex
	changed := false
	markChanged := func() {
		changedMu.Lock()
		changed = true
		changedMu.Unlock()
	}
	for _, p := range list {
		wg.Add(1)
		go func(p *managedProc) {
			defer wg.Done()
			switch p.kind {
			case "frps":
				srv, ok := srvMap[p.id]
				if !ok {
					return
				}
				if rs.pollServerAdmin(ctx, p, srv) {
					markChanged()
				}
			case "frpc":
				if rs.pollClientAdmin(ctx, p) {
					markChanged()
				}
			}
		}(p)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(pollTickBudget + 500*time.Millisecond):
		// 预算内没能收尾的实例本轮直接跳过（多为磁盘写入卡住），不能让下一次 tick 也被拖住。
	}
	changedMu.Lock()
	shouldNotify := changed
	changedMu.Unlock()
	if shouldNotify {
		rs.notifyChange()
	}
}

func (rs *RuntimeSupervisor) pollServerAdmin(ctx context.Context, p *managedProc, srv ServerProfile) bool {
	proxyTypes := []string{"tcp", "udp", "http", "https", "stcp", "sudp", "xtcp", "tcpmux"}
	now := time.Now()
	discovered := make(map[string]ConnLiveItem)
	ctrlStatus := make(map[string]bool)
	sampledTypes := make(map[string]bool, len(proxyTypes))
	pendingSamples := make(map[string]proxyRateSample)

	// 8 个类型并发拉取：串行时每个 2s 超时会累积成十几秒，一台管理口卡死的 frps 就能让全局面板停摆（#20）。
	items := make([][]frpsProxyItem, len(proxyTypes))
	sampled := make([]bool, len(proxyTypes))
	var fetchWg sync.WaitGroup
	for idx, pt := range proxyTypes {
		fetchWg.Add(1)
		go func(idx int, pt string) {
			defer fetchWg.Done()
			if got, ok := rs.fetchProxyType(ctx, p, pt); ok {
				items[idx] = got
				sampled[idx] = true
			}
		}(idx, pt)
	}
	fetchWg.Wait()

	for idx, pt := range proxyTypes {
		if !sampled[idx] {
			continue
		}
		sampledTypes[pt] = true

		p.mu.Lock()
		for _, item := range items[idx] {
			if item.Name == "" {
				continue
			}
			if isInternalCtrlProxy(item.Name) {
				ctrlStatus[item.Name] = (item.Status == "online")
				continue
			}
			pol, hasPol := srv.ConnPolicies[item.Name]
			if !hasPol {
				pol = ConnPolicy{ProxyName: item.Name, Enabled: true}
			}
			deltaIn := trafficDelta(item.TodayTrafficIn, pol.LastRawInBytes)
			deltaOut := trafficDelta(item.TodayTrafficOut, pol.LastRawOutBytes)
			totalIn := pol.RecordedInBytes + deltaIn
			totalOut := pol.RecordedOutBytes + deltaOut
			sample := proxyRateSample{
				inBytes:  item.TodayTrafficIn,
				outBytes: item.TodayTrafficOut,
				at:       now,
			}
			if (deltaIn+deltaOut) >= 65536 || item.TodayTrafficIn < pol.LastRawInBytes || item.TodayTrafficOut < pol.LastRawOutBytes {
				pendingSamples[item.Name] = sample
			}

			var speedIn, speedOut int64
			if prev, ok := p.rateSamples[item.Name]; ok {
				dt := now.Sub(prev.at).Seconds()
				if dt >= 0.5 {
					if dIn := item.TodayTrafficIn - prev.inBytes; dIn > 0 {
						speedIn = int64(float64(dIn) / dt)
					}
					if dOut := item.TodayTrafficOut - prev.outBytes; dOut > 0 {
						speedOut = int64(float64(dOut) / dt)
					}
				}
			}
			p.rateSamples[item.Name] = sample

			status := item.Status
			blockReason := ""
			if !pol.Enabled {
				status = "blocked"
				blockReason = "已手动关闭"
			} else if strings.TrimSpace(pol.ExpiresAt) != "" {
				if exp, err := time.Parse(time.RFC3339, strings.TrimSpace(pol.ExpiresAt)); err == nil && now.After(exp) {
					status = "blocked"
					blockReason = "限时已到期"
				}
			}
			if blockReason == "" && pol.TrafficLimitMB > 0 && (totalIn+totalOut) >= pol.TrafficLimitMB*1024*1024 {
				status = "blocked"
				blockReason = fmt.Sprintf("已达限流 (%d MB)", pol.TrafficLimitMB)
			}
			if blockReason == "" && pol.SpeedLimitKBps > 0 && (speedIn+speedOut) > pol.SpeedLimitKBps*1024 {
				blockReason = fmt.Sprintf("超限速阈值 (%d KB/s)", pol.SpeedLimitKBps)
			}

			discovered[item.Name] = ConnLiveItem{
				ProxyName:      item.Name,
				ProxyType:      pt,
				ClientVersion:  item.ClientVersion,
				Status:         status,
				BlockReason:    blockReason,
				CurConns:       item.CurConns,
				TotalInBytes:   totalIn,
				TotalOutBytes:  totalOut,
				SpeedInBps:     speedIn,
				SpeedOutBps:    speedOut,
				Enabled:        pol.Enabled,
				TrafficLimitMB: pol.TrafficLimitMB,
				SpeedLimitKBps: pol.SpeedLimitKBps,
				ExpiresAt:      pol.ExpiresAt,
				Note:           pol.Note,
				LastSyncAt:     now.UTC().Format(time.RFC3339),
			}
		}
		p.mu.Unlock()
	}

	if len(sampledTypes) == 0 {
		return false
	}

	p.mu.Lock()
	prevCount := len(p.conns)
	for name, oldItem := range p.conns {
		if !sampledTypes[oldItem.ProxyType] {
			if _, exists := discovered[name]; !exists {
				discovered[name] = oldItem
			}
		}
	}
	p.conns = discovered
	for _, sess := range p.remoteClients {
		if online, seen := ctrlStatus[sess.ctrlProxyName]; seen {
			sess.ctrlReady = online
			sess.online = online
			if online {
				sess.lastPingAt = now
			}
		}
	}
	p.mu.Unlock()
	if len(pendingSamples) > 0 {
		rs.persistTrafficSamples(srv.ID, p, pendingSamples)
	}
	return prevCount > 0 || len(discovered) > 0 || len(ctrlStatus) > 0
}

func (rs *RuntimeSupervisor) pollClientAdmin(ctx context.Context, p *managedProc) bool {
	reqCtx, cancel := context.WithTimeout(ctx, pollRequestBudget)
	defer cancel()
	reqURL := fmt.Sprintf("http://127.0.0.1:%d/api/status", p.adminPort)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return false
	}
	req.SetBasicAuth(p.adminUser, p.adminPass)
	resp, err := rs.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}

	var statusMap map[string][]TunnelLiveStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&statusMap); err != nil {
		return false
	}
	var flat []TunnelLiveStatus
	for _, group := range statusMap {
		for _, item := range group {
			if isInternalCtrlProxy(item.Name) {
				continue
			}
			flat = append(flat, item)
		}
	}
	sort.Slice(flat, func(i, j int) bool { return flat[i].Name < flat[j].Name })

	p.mu.Lock()
	p.tunnelStats = flat
	p.mu.Unlock()
	return true
}

func buildMergedConnections(srv ServerProfile, live map[string]ConnLiveItem) []ConnLiveItem {
	merged := make(map[string]ConnLiveItem)
	for name, pol := range srv.ConnPolicies {
		if isInternalCtrlProxy(name) {
			continue
		}
		status := "offline"
		reason := ""
		if !pol.Enabled {
			status = "blocked"
			reason = "已手动关闭"
		} else if strings.TrimSpace(pol.ExpiresAt) != "" {
			if exp, err := time.Parse(time.RFC3339, strings.TrimSpace(pol.ExpiresAt)); err == nil && time.Now().After(exp) {
				status = "blocked"
				reason = "限时已到期"
			}
		}
		if reason == "" && pol.TrafficLimitMB > 0 && (pol.RecordedInBytes+pol.RecordedOutBytes) >= pol.TrafficLimitMB*1024*1024 {
			status = "blocked"
			reason = fmt.Sprintf("已达限流 (%d MB)", pol.TrafficLimitMB)
		}
		merged[name] = ConnLiveItem{
			ProxyName:      name,
			ProxyType:      "-",
			Status:         status,
			BlockReason:    reason,
			TotalInBytes:   pol.RecordedInBytes,
			TotalOutBytes:  pol.RecordedOutBytes,
			Enabled:        pol.Enabled,
			TrafficLimitMB: pol.TrafficLimitMB,
			SpeedLimitKBps: pol.SpeedLimitKBps,
			ExpiresAt:      pol.ExpiresAt,
			Note:           pol.Note,
		}
	}
	for name, item := range live {
		if !isInternalCtrlProxy(name) {
			merged[name] = item
		}
	}
	out := make([]ConnLiveItem, 0, len(merged))
	for _, v := range merged {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProxyName < out[j].ProxyName })
	return out
}

func verifyConfigBinary(binPath, cfgPath string, extraEnv []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "verify", "-c", cfgPath)
	cmd.Env = append(os.Environ(), extraEnv...)
	childprocess.Configure(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(bytes.TrimSpace(out)))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("官方核心配置预检未通过: %s", msg)
	}
	return nil
}

// logLineWriter 是交给 os/exec 的行拆分 io.Writer：内部保留跨 Write 的残余行，超长行截断后继续。
type logLineWriter struct {
	logs *ringLogBuffer
	buf  []byte
	drop bool // 当前行已超长，剩余部分丢弃直到换行
}

func newLogLineWriter(logs *ringLogBuffer) *logLineWriter {
	return &logLineWriter{logs: logs}
}

func (w *logLineWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if idx < 0 {
			w.appendChunk(p)
			break
		}
		w.appendChunk(p[:idx])
		w.flushLine()
		p = p[idx+1:]
	}
	return total, nil
}

func (w *logLineWriter) appendChunk(chunk []byte) {
	if w.drop || len(chunk) == 0 {
		return
	}
	if room := maxLogLineBytes - len(w.buf); len(chunk) > room {
		w.buf = append(w.buf, chunk[:room]...)
		w.drop = true
		return
	}
	w.buf = append(w.buf, chunk...)
}

func (w *logLineWriter) flushLine() {
	line := string(w.buf)
	if w.drop {
		line += " … [truncated]"
	}
	w.buf = w.buf[:0]
	w.drop = false
	w.logs.Append(strings.TrimSuffix(line, "\r"))
}

// Flush 把没有换行结尾的最后一段输出也写进日志（进程退出瞬间常见）。
func (w *logLineWriter) Flush() {
	if len(w.buf) > 0 || w.drop {
		w.flushLine()
	}
}

// detectPortConflict 在 spawn 后的短暂窗口内判断进程是否因本地管理端口被抢占而退出（#19）。
// 返回冲突与否，以及用于回传给调用方的错误日志行。
func detectPortConflict(p *managedProc, wait time.Duration) (bool, string) {
	if p == nil {
		return false, ""
	}
	select {
	case <-p.done:
	case <-time.After(wait):
		return false, ""
	}
	for _, line := range p.logs.Snapshot() {
		if strings.Contains(strings.ToLower(line), "address already in use") {
			return true, strings.TrimSpace(line)
		}
	}
	return false, ""
}

func pickFreeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func stripANSI(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] == 0x1b && i+1 < n && s[i+1] == '[' {
			i += 2
			for i < n && ((s[i] >= '0' && s[i] <= '9') || s[i] == ';') {
				i++
			}
			continue
		}
		if s[i] == '[' && i+2 < n && s[i+1] >= '0' && s[i+1] <= '9' {
			j := i + 1
			for j < n && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';') {
				j++
			}
			if j < n && s[j] == 'm' && j-i <= 8 {
				i = j
				continue
			}
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

func trafficDelta(raw, previous int64) int64 {
	if raw < previous {
		return maxInt64(0, raw)
	}
	return raw - previous
}

func (rs *RuntimeSupervisor) persistTrafficSamples(serverID string, owner *managedProc, samples map[string]proxyRateSample) {
	if len(samples) == 0 {
		return
	}
	rs.mu.RLock()
	currentOwner := rs.procs[serverID]
	rs.mu.RUnlock()
	if owner != nil && currentOwner != owner {
		return
	}
	// 3 秒一次的采样走轻量路径：不顶掉「最后更新时间」，内容未变时不落盘（避免磨 SD 卡）。
	_ = rs.store.UpdateTraffic(func(doc *ConfigDocument) error {
		for i := range doc.Servers {
			if doc.Servers[i].ID == serverID {
				if doc.Servers[i].ConnPolicies == nil {
					doc.Servers[i].ConnPolicies = make(map[string]ConnPolicy)
				}
				for name, sample := range samples {
					pol, ok := doc.Servers[i].ConnPolicies[name]
					if !ok {
						pol = ConnPolicy{ProxyName: name, Enabled: true}
					}
					pol.RecordedInBytes += trafficDelta(sample.inBytes, pol.LastRawInBytes)
					pol.RecordedOutBytes += trafficDelta(sample.outBytes, pol.LastRawOutBytes)
					pol.LastRawInBytes = sample.inBytes
					pol.LastRawOutBytes = sample.outBytes
					doc.Servers[i].ConnPolicies[name] = pol
				}
				return nil
			}
		}
		return nil
	})
}

// CurrentProxyRawTraffic returns the latest sampled raw todayTrafficIn/Out for a proxy on a running frps instance.
func (rs *RuntimeSupervisor) CurrentProxyRawTraffic(serverID, proxyName string) (int64, int64) {
	rs.mu.RLock()
	p, ok := rs.procs[serverID]
	rs.mu.RUnlock()
	if !ok || p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.rateSamples[proxyName]; ok {
		return s.inBytes, s.outBytes
	}
	return 0, 0
}

func (rs *RuntimeSupervisor) flushServerTrafficSnapshot(serverID string) {
	rs.mu.RLock()
	p, ok := rs.procs[serverID]
	rs.mu.RUnlock()
	if !ok || p == nil {
		return
	}
	p.mu.Lock()
	samples := make(map[string]proxyRateSample, len(p.conns))
	for name := range p.conns {
		if s, ok := p.rateSamples[name]; ok {
			samples[name] = s
		}
	}
	p.mu.Unlock()
	rs.persistTrafficSamples(serverID, p, samples)
}

// ClearInstanceError clears retained crash errors, buffered logs, and runtime TOML artifacts when an instance profile is deleted (A08).
func (rs *RuntimeSupervisor) ClearInstanceError(id string) {
	rs.mu.Lock()
	delete(rs.lastErrors, id)
	delete(rs.historyLogs, id)
	rs.mu.Unlock()
	if strings.TrimSpace(id) != "" && filepath.Base(id) == id {
		_ = os.Remove(filepath.Join(rs.runtimeDir, id+".toml"))
		_ = os.Remove(filepath.Join(rs.runtimeDir, id+".staging.toml"))
		_ = os.Remove(filepath.Join(rs.runtimeDir, id+".toml.staging"))
	}
}
