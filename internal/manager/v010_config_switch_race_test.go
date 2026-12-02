package manager

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// v010RaceProc 构造一个「已退出」的假实例：done 已关闭，StopInstance 能立刻收尾，
// 让并发切换用例专注于 store/runtime 的锁与状态一致性而不是等 4 秒超时。
func v010RaceProc(id, kind string) *managedProc {
	done := make(chan struct{})
	close(done)
	return &managedProc{
		id:            id,
		kind:          kind,
		state:         "running",
		adminPort:     0,
		done:          done,
		logs:          newRingLogBuffer(nil),
		conns:         make(map[string]ConnLiveItem),
		rateSamples:   make(map[string]proxyRateSample),
		remoteClients: make(map[string]*remoteClientSession),
	}
}

// #62：预置 procs / bridges / historyLogs 后，8 个 goroutine 并发切换配置、2 个 goroutine 持续读 /api/state，
// -race 下必须无数据竞争、无 panic，且最终 activeConfigFile 落在被选集合内。
func TestV010ConcurrentConfigSwitchWithStateReaders(t *testing.T) {
	app, err := NewApp(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	defer app.Close()

	sid, err := app.auth.Login("127.0.0.1", "admin", "")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	names := []string{"plan-a", "plan-b", "plan-c", "plan-d"}

	// 预置运行时状态：切换配置时会并发 StopInstance / 清 historyLogs / 拆 bridge。
	app.runtime.mu.Lock()
	for _, id := range []string{"srv-race-1", "srv-race-2"} {
		app.runtime.procs[id] = v010RaceProc(id, "frps")
	}
	app.runtime.procs["cli-race"] = v010RaceProc("cli-race", "frpc")
	for _, id := range []string{"srv-race-1", "srv-race-2", "cli-race"} {
		app.runtime.historyLogs[id] = newRingLogBuffer(nil)
	}
	app.runtime.mu.Unlock()
	app.runtime.bridgeMu.Lock()
	closedDone := make(chan struct{})
	close(closedDone)
	app.runtime.bridges["srv-race-1::cli-race"] = &visitorBridge{
		key:  "srv-race-1::cli-race",
		done: closedDone,
	}
	app.runtime.bridgeMu.Unlock()

	var (
		errMu  sync.Mutex
		errs   []string
		getWG  sync.WaitGroup
		postWG sync.WaitGroup
		done   = make(chan struct{})
	)
	record := func(format string, args ...any) {
		errMu.Lock()
		errs = append(errs, fmt.Sprintf(format, args...))
		errMu.Unlock()
	}

	// 2 个 goroutine 持续读 /api/state，与切换写入交错。
	for i := 0; i < 2; i++ {
		getWG.Add(1)
		go func() {
			defer getWG.Done()
			defer func() {
				if r := recover(); r != nil {
					record("/api/state panic: %v", r)
				}
			}()
			for {
				select {
				case <-done:
					return
				default:
				}
				req := httptest.NewRequest(http.MethodGet, "http://panel/api/state", nil)
				req.Host = "panel"
				req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					record("/api/state = %d: %s", rec.Code, rec.Body.String())
				}
			}
		}()
	}

	// 8 个 goroutine × 5 轮并发切换配置。
	for i := 0; i < 8; i++ {
		postWG.Add(1)
		go func(worker int) {
			defer postWG.Done()
			defer func() {
				if r := recover(); r != nil {
					record("configs/select panic: %v", r)
				}
			}()
			for round := 0; round < 5; round++ {
				name := names[(worker+round)%len(names)]
				raw, _ := json.Marshal(map[string]string{"fileName": name})
				req := httptest.NewRequest(http.MethodPost, "http://panel/api/configs/select", bytes.NewReader(raw))
				req.Host = "panel"
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Origin", "http://panel")
				req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sid})
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					record("configs/select(%s) = %d: %s", name, rec.Code, rec.Body.String())
				}
			}
		}(i)
	}

	postWG.Wait()
	close(done)
	getWG.Wait()

	errMu.Lock()
	gotErrs := append([]string(nil), errs...)
	errMu.Unlock()
	for _, msg := range gotErrs {
		t.Errorf("并发切换发现问题: %s", msg)
	}

	activeFile, doc := app.store.Snapshot()
	allowed := make(map[string]bool, len(names))
	for _, n := range names {
		allowed[n+".json"] = true
	}
	if !allowed[activeFile] {
		t.Fatalf("最终 activeConfigFile=%q 不在被选集合 %v 内（doc.Name=%q）", activeFile, names, doc.Name)
	}
	// 切换后运行时状态必须自洽：没有残留的旧实例在跑。
	app.runtime.mu.RLock()
	leftover := len(app.runtime.procs)
	app.runtime.mu.RUnlock()
	if leftover != 0 {
		t.Fatalf("配置切换后仍有 %d 个旧实例残留", leftover)
	}
}
