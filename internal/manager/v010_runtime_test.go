package manager

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newV010Runtime 起一个只用于单元测试的 RuntimeSupervisor（独立临时目录，不依赖真实 frps/frpc）。
func newV010Runtime(t *testing.T) *RuntimeSupervisor {
	t.Helper()
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := NewRuntimeSupervisor(dir, store, nil)
	if err != nil {
		t.Fatalf("NewRuntimeSupervisor: %v", err)
	}
	t.Cleanup(rt.StopAll)
	return rt
}

func v010TestProc(id, kind, secret string, adminPort int) *managedProc {
	return &managedProc{
		id:            id,
		kind:          kind,
		pluginSecret:  secret,
		adminPort:     adminPort,
		state:         "running",
		done:          make(chan struct{}),
		logs:          newRingLogBuffer(nil),
		conns:         make(map[string]ConnLiveItem),
		rateSamples:   make(map[string]proxyRateSample),
		remoteClients: make(map[string]*remoteClientSession),
	}
}

// v010DropProcs 在 StopAll（helper 注册的 cleanup 更早，LIFO 后执行）之前摘掉手工注入的假进程，
// 否则 StopInstance 会等它们的 done 通道（真实进程由 Wait 关闭，假进程没有）。
func v010DropProcs(t *testing.T, rt *RuntimeSupervisor, ids ...string) {
	t.Helper()
	t.Cleanup(func() {
		rt.mu.Lock()
		for _, id := range ids {
			delete(rt.procs, id)
		}
		rt.mu.Unlock()
	})
}

// #15：同一实例 id 必须始终映射到同一把锁，不同实例之间互不阻塞。
func TestV010InstanceLockTableIsStablePerID(t *testing.T) {
	rt := newV010Runtime(t)

	a := rt.instanceMutex("srv-a")
	b := rt.instanceMutex("srv-b")
	if a == b {
		t.Fatal("不同实例不应共用同一把锁")
	}
	if rt.instanceMutex("srv-a") != a {
		t.Fatal("同一实例必须复用同一把锁，否则实例级互斥失效")
	}

	a.Lock()
	if a.TryLock() {
		t.Fatal("已持有的实例锁不应能被再次获取")
	}
	a.Unlock()

	unlock := rt.lockInstance("srv-a")
	if a.TryLock() {
		t.Fatal("lockInstance 必须真的持有该实例的锁")
	}
	unlock()
	if !a.TryLock() {
		t.Fatal("unlock 后实例锁应可再次获取")
	}
	a.Unlock()
}

// #16：管理端口到 deadline 仍未就绪必须返回错误并写 lastErrors，不能再静默返回 nil。
func TestV010WaitInstanceAdminReadyTimesOut(t *testing.T) {
	rt := newV010Runtime(t)

	// 先 listen 再 close 得到一个确定没人监听的端口
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	proc := v010TestProc("srv-timeout", "frps", "sec", deadPort)
	rt.mu.Lock()
	rt.procs[proc.id] = proc
	rt.mu.Unlock()
	v010DropProcs(t, rt, proc.id)

	err = rt.waitInstanceAdminReady(proc.id, 300*time.Millisecond)
	if err == nil {
		t.Fatal("管理端口始终不可达时必须返回错误")
	}
	if !strings.Contains(err.Error(), "未在") {
		t.Fatalf("错误文案应说明超时未就绪，实际: %v", err)
	}
	rt.mu.RLock()
	lastErr := rt.lastErrors[proc.id]
	rt.mu.RUnlock()
	if lastErr == "" {
		t.Fatal("超时未就绪必须写入 lastErrors，供 Views/回滚判定使用")
	}
	if lines := proc.logs.Snapshot(); len(lines) == 0 {
		t.Fatal("启动失败原因应同时写进实例日志")
	}

	// adminPort <= 0 表示该实例没有管理端口，应保持成功语义
	noAdmin := v010TestProc("cli-noadmin", "frpc", "sec", 0)
	rt.mu.Lock()
	rt.procs[noAdmin.id] = noAdmin
	rt.mu.Unlock()
	v010DropProcs(t, rt, noAdmin.id)
	if err := rt.waitInstanceAdminReady(noAdmin.id, 200*time.Millisecond); err != nil {
		t.Fatalf("无管理端口的实例应直接视为就绪: %v", err)
	}
}

// #17：行拆分写入器必须保留跨 Write 的残余行、处理 CRLF、Flush 未以换行结尾的尾巴。
func TestV010LogLineWriterKeepsPartialLines(t *testing.T) {
	buf := newRingLogBuffer(nil)
	w := newLogLineWriter(buf)

	if _, err := w.Write([]byte("first li")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := w.Write([]byte("ne\nsecond line\r\nthi")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := w.Write([]byte("rd line")); err != nil {
		t.Fatalf("write: %v", err)
	}

	lines := buf.Snapshot()
	if len(lines) != 2 {
		t.Fatalf("换行前不应落盘未完成的行，got %d 行: %v", len(lines), lines)
	}
	if !strings.HasSuffix(lines[0], "first line") {
		t.Fatalf("跨 Write 的行没有拼回完整内容: %q", lines[0])
	}
	if !strings.HasSuffix(lines[1], "second line") || strings.HasSuffix(lines[1], "\r") {
		t.Fatalf("CRLF 应被去掉回车: %q", lines[1])
	}

	w.Flush()
	lines = buf.Snapshot()
	if len(lines) != 3 || !strings.HasSuffix(lines[2], "third line") {
		t.Fatalf("Flush 必须写出没有换行结尾的最后一行: %v", lines)
	}
}

// #17：单条超长日志必须截断，且截断后仍要继续处理后续行，不能把实时日志卡死。
func TestV010LogLineWriterTruncatesHugeLine(t *testing.T) {
	buf := newRingLogBuffer(nil)
	w := newLogLineWriter(buf)

	huge := strings.Repeat("A", maxLogLineBytes+4096)
	if _, err := w.Write([]byte(huge + "\nnext line\n")); err != nil {
		t.Fatalf("write: %v", err)
	}

	lines := buf.Snapshot()
	if len(lines) != 2 {
		t.Fatalf("超长行及其后续行都应有输出，got %d 行", len(lines))
	}
	if !strings.Contains(lines[0], "… [truncated]") {
		t.Fatalf("超长行应带截断标记: %q", lines[0][:minInt(len(lines[0]), 80)])
	}
	if len(lines[0]) > maxLogLineBytes+32 {
		t.Fatalf("超长行未被限制长度: %d", len(lines[0]))
	}
	if !strings.HasSuffix(lines[1], "next line") {
		t.Fatalf("截断后必须继续解析后续行: %q", lines[1])
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// #19：端口抢占检测只看进程是否因 address already in use 提前退出。
func TestV010DetectPortConflict(t *testing.T) {
	proc := v010TestProc("srv-19", "frps", "sec", 1234)
	proc.logs.Append("[E] listen tcp 127.0.0.1:1234: bind: address already in use")
	close(proc.done)

	conflict, line := detectPortConflict(proc, 200*time.Millisecond)
	if !conflict {
		t.Fatal("日志含 address already in use 且进程已退出时应判定端口冲突")
	}
	if !strings.Contains(strings.ToLower(line), "address already in use") {
		t.Fatalf("应把首行冲突日志回传给调用方: %q", line)
	}

	alive := v010TestProc("srv-19b", "frps", "sec", 1235)
	if conflict, _ := detectPortConflict(alive, 100*time.Millisecond); conflict {
		t.Fatal("进程仍在运行不应判定为端口冲突")
	}
}

// #3/#30/#57：空 pluginSecret、非 frps 实例、错 key 一律 404，正确 key 才放行。
func TestV010PluginWebhookRejectsEmptySecret(t *testing.T) {
	rt := newV010Runtime(t)

	emptySecret := v010TestProc("srv-empty-secret", "frps", "", 0)
	frpcProc := v010TestProc("cli-not-frps", "frpc", "sec-ok", 0)
	good := v010TestProc("srv-good", "frps", "sec-ok", 0)
	rt.mu.Lock()
	rt.procs[emptySecret.id] = emptySecret
	rt.procs[frpcProc.id] = frpcProc
	rt.procs[good.id] = good
	rt.mu.Unlock()
	v010DropProcs(t, rt, emptySecret.id, frpcProc.id, good.id)

	cases := []struct {
		name      string
		routeRest string
		wantCode  int
	}{
		{"空 pluginSecret 一律拒绝（含空 token）", "srv-empty-secret", http.StatusNotFound},
		{"空 pluginSecret 带上空 token 也不放行", "srv-empty-secret/", http.StatusNotFound},
		{"非 frps 实例不可被当作服务端插件", "cli-not-frps/sec-ok", http.StatusNotFound},
		{"未知实例 404", "srv-missing/sec-ok", http.StatusNotFound},
		{"缺 token 404", "srv-good", http.StatusNotFound},
		{"错 token 404（不再是 403，避免探测预言机）", "srv-good/wrong-key", http.StatusNotFound},
		{"正确 token 放行", "srv-good/sec-ok", http.StatusOK},
	}

	body, _ := json.Marshal(map[string]any{"content": map[string]any{}})
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/internal/frps-plugin/"+tc.routeRest+"?op=Login", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		rt.HandleFRPSPlugin(rec, req, tc.routeRest)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: code=%d want=%d body=%s", tc.name, rec.Code, tc.wantCode, rec.Body.String())
		}
	}
}

// #21：自动启动失败不能静默，lastErrors / 实例日志 / Views 都要能看到原因。
func TestV010StartAutoStartsSurfacesError(t *testing.T) {
	rt := newV010Runtime(t)

	const serverID = "srv-autostart-v010"
	if err := rt.store.Update(func(d *ConfigDocument) error {
		d.Servers = append(d.Servers, ServerProfile{
			ID:         serverID,
			Name:       "自动启动失败用例",
			BindPort:   17001,
			AllowPorts: "这不是端口", // 预检在定位二进制之前就会失败，无需真实 frps
			AutoStart:  true,
		})
		return nil
	}); err != nil {
		t.Fatalf("store.Update: %v", err)
	}

	rt.StartAutoStarts()

	deadline := time.Now().Add(3 * time.Second)
	var lastErr string
	for time.Now().Before(deadline) {
		rt.mu.RLock()
		lastErr = rt.lastErrors[serverID]
		rt.mu.RUnlock()
		if lastErr != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lastErr == "" {
		t.Fatal("自动启动失败必须写入 lastErrors，否则 UI 只会显示「已停止」")
	}

	_, doc := rt.store.Snapshot()
	view := rt.Views(doc)[serverID]
	if view.State != "error" {
		t.Fatalf("Views 应给出 error 状态，实际 %q", view.State)
	}
	if !strings.Contains(view.LastError, "allowPorts") {
		t.Fatalf("Views.LastError 应带失败原因，实际 %q", view.LastError)
	}

	lines, _ := rt.Logs(serverID)
	if len(lines) == 0 {
		t.Fatal("自动启动失败应往实例 ring buffer 追加一行原因")
	}
	found := false
	for _, ln := range lines {
		if strings.Contains(ln, "启动失败") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("日志里应出现「启动失败」，实际: %v", lines)
	}

	// 互斥表在自动启动路径上也必须是并发安全的（-race 下无告警）
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = rt.Logs(serverID)
		}()
	}
	wg.Wait()
}

// #20：一台 frps 管理口卡死不能让其它实例的看板采集一起停摆。
func TestV010PollOnceDoesNotStallOnHungAdminPort(t *testing.T) {
	rt := newV010Runtime(t)

	// 卡死的管理口：接受连接但永不响应，只能靠超时/ctx 取消脱身
	hungSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hungSrv.Close()

	// 正常的 frps 管理口：任意 /api/proxy/<type> 都返回一条在线 proxy
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"proxies":[{"name":"ssh-prod","status":"online","todayTrafficIn":10,"todayTrafficOut":20}]}`))
	}))
	defer fastSrv.Close()

	hung := v010TestProc("srv-hung", "frps", "sec", v010URLPort(t, hungSrv.URL))
	fast := v010TestProc("srv-fast", "frps", "sec", v010URLPort(t, fastSrv.URL))
	rt.mu.Lock()
	rt.procs[hung.id] = hung
	rt.procs[fast.id] = fast
	rt.mu.Unlock()
	v010DropProcs(t, rt, hung.id, fast.id)

	if err := rt.store.Update(func(d *ConfigDocument) error {
		d.Servers = append(d.Servers,
			ServerProfile{ID: hung.id, Name: "卡死实例", BindPort: 18001},
			ServerProfile{ID: fast.id, Name: "正常实例", BindPort: 18002},
		)
		return nil
	}); err != nil {
		t.Fatalf("store.Update: %v", err)
	}

	started := time.Now()
	rt.pollOnce()
	elapsed := time.Since(started)

	// 串行实现会被卡死实例拖到 8×(2s 超时) ≈ 16s；并发 + 800ms 单次预算应远低于 2s。
	if elapsed > 3*time.Second {
		t.Fatalf("pollOnce 被卡死实例拖慢，耗时 %v", elapsed)
	}
	fast.mu.Lock()
	_, discovered := fast.conns["ssh-prod"]
	fast.mu.Unlock()
	if !discovered {
		t.Fatal("正常实例的代理列表应与卡死实例并行采集到")
	}
}

// v010URLPort 取出 httptest 服务端的端口。
func v010URLPort(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %q: %v", rawURL, err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split %q: %v", u.Host, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi %q: %v", portStr, err)
	}
	return port
}

// #34③：换核（swapFn）失败时必须先回滚再重启，回滚是幂等的可以叠加。
func TestV010HotSwapRollsBackWhenSwapFails(t *testing.T) {
	rt := newV010Runtime(t)

	var rollbackCalls int32
	restarted, err := rt.HotSwapBinaries(
		func() error { return errors.New("模拟换核失败") },
		func() error {
			atomic.AddInt32(&rollbackCalls, 1)
			return nil
		},
	)
	if err == nil {
		t.Fatal("swapFn 失败必须把错误返回给调用方")
	}
	if got := atomic.LoadInt32(&rollbackCalls); got != 1 {
		t.Fatalf("swap 失败分支必须先调用 rollback，实际调用 %d 次", got)
	}
	if restarted != 0 {
		t.Fatalf("没有运行中的实例时不应报告已重启数量，实际 %d", restarted)
	}
}
