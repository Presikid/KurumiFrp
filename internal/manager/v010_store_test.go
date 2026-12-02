package manager

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func v010ClientFixture(id, secret, token string) ClientProfile {
	return ClientProfile{
		ID:         id,
		Name:       "客户端 " + id,
		ServerAddr: "127.0.0.1",
		ServerPort: 7000,
		Protocol:   "tcp",
		CtrlSecret: secret,
		AgentToken: token,
	}
}

// #10: 「导出→导入」时按客户端 ID 对齐，脱敏空值沿用旧远控密钥而不是随机重生成。
func TestV010ImportReusesClientSecretsByID(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Update(func(doc *ConfigDocument) error {
		doc.Clients = append(doc.Clients, v010ClientFixture("cli-1", "ctrl-secret-1", "agent-token-1"))
		return nil
	}); err != nil {
		t.Fatalf("seed client: %v", err)
	}

	_, snap := store.Snapshot()
	exported := sanitizeDocForBrowser(snap)
	if exported.Clients[0].CtrlSecret != "" || exported.Clients[0].AgentToken != "" {
		t.Fatal("export must strip remote-control secrets")
	}
	raw, err := json.Marshal(exported)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.ImportConfigDocument("plan-b.json", raw, false, false); err != nil {
		t.Fatalf("import into a new scheme: %v", err)
	}
	imported, err := readConfigDocument(filepath.Join(dir, "configs", "plan-b.json"))
	if err != nil {
		t.Fatalf("read imported doc: %v", err)
	}
	if len(imported.Clients) != 1 {
		t.Fatalf("expected 1 imported client, got %d", len(imported.Clients))
	}
	if imported.Clients[0].CtrlSecret != "ctrl-secret-1" {
		t.Fatalf("import must reuse existing CtrlSecret, got %q", imported.Clients[0].CtrlSecret)
	}
	if imported.Clients[0].AgentToken != "agent-token-1" {
		t.Fatalf("import must reuse existing AgentToken, got %q", imported.Clients[0].AgentToken)
	}

	// 新 ID 才允许生成全新密钥。
	if err := store.Update(func(doc *ConfigDocument) error {
		doc.Clients = append(doc.Clients, v010ClientFixture("cli-new", "", ""))
		return nil
	}); err != nil {
		t.Fatalf("seed new client: %v", err)
	}
	_, snap2 := store.Snapshot()
	for i := range snap2.Clients {
		snap2.Clients[i].CtrlSecret = ""
		snap2.Clients[i].AgentToken = ""
	}
	raw2, _ := json.Marshal(snap2)
	if _, err := store.ImportConfigDocument("plan-c.json", raw2, false, false); err != nil {
		t.Fatalf("import with a brand-new client: %v", err)
	}
	imported2, err := readConfigDocument(filepath.Join(dir, "configs", "plan-c.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range imported2.Clients {
		if c.ID == "cli-1" && (c.CtrlSecret != "ctrl-secret-1" || c.AgentToken != "agent-token-1") {
			t.Fatalf("existing client lost its secrets: %+v", c)
		}
		if c.ID == "cli-new" && (c.CtrlSecret == "" || c.AgentToken == "") {
			t.Fatalf("brand-new client should receive generated secrets: %+v", c)
		}
	}
}

// #9: 覆盖已存在非活动方案必须显式 overwrite，且覆盖前留 .bak- 备份；#13 非法文件名直接报错。
func TestV010ImportOverwriteGuardAndBackup(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	_, snap := store.Snapshot()
	raw, _ := json.Marshal(snap)

	if _, err := store.ImportConfigDocument("plan-b.json", raw, false, false); err != nil {
		t.Fatalf("first import: %v", err)
	}
	if _, err := store.ImportConfigDocument("plan-b.json", raw, false, false); !errors.Is(err, ErrConfigExists) {
		t.Fatalf("expected ErrConfigExists without overwrite, got %v", err)
	}
	if _, err := store.ImportConfigDocument("plan-b.json", raw, false, true); err != nil {
		t.Fatalf("overwrite import: %v", err)
	}
	backups, err := filepath.Glob(filepath.Join(dir, "configs", "plan-b.json.bak-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one backup of the overwritten scheme, got %v (err=%v)", backups, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "configs", "plan-b.json")); err != nil {
		t.Fatalf("overwritten scheme should still exist: %v", err)
	}

	if _, err := store.ImportConfigDocument("bad.name.json", raw, false, true); !errors.Is(err, ErrInvalidConfigName) {
		t.Fatalf("expected ErrInvalidConfigName for illegal slug, got %v", err)
	}
	if _, err := store.SelectOrCreateConfig("bad.name", ""); !errors.Is(err, ErrInvalidConfigName) {
		t.Fatalf("expected ErrInvalidConfigName when selecting illegal slug, got %v", err)
	}
}

// #13: 列表过滤掉操作侧无法处理（slug 非法）的 *.json，避免出现既不能切也不能删的死条目。
func TestV010ListConfigFilesHidesInvalidSlug(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	doc := defaultConfigDocument()
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(dir, "configs", "dotted.name.json"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := store.ListConfigFiles()
	if err != nil {
		t.Fatalf("ListConfigFiles: %v", err)
	}
	for _, f := range files {
		if f.FileName == "dotted.name.json" {
			t.Fatal("invalid slug must not be listed")
		}
	}
	if len(files) != 1 || files[0].FileName != "default.json" {
		t.Fatalf("expected only default.json, got %+v", files)
	}
}

// #12: 流量采样走轻量路径，不顶掉 Updated 时间戳。
func TestV010UpdateTrafficKeepsUpdated(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Update(func(doc *ConfigDocument) error {
		doc.Servers = append(doc.Servers, ServerProfile{
			ID:           "srv-1",
			Name:         "转发端",
			BindPort:     7000,
			ConnPolicies: map[string]ConnPolicy{},
		})
		return nil
	}); err != nil {
		t.Fatalf("seed server: %v", err)
	}
	_, before := store.Snapshot()

	if err := store.UpdateTraffic(func(doc *ConfigDocument) error {
		pol := doc.Servers[0].ConnPolicies["proxy-a"]
		pol.ProxyName = "proxy-a"
		pol.Enabled = true
		pol.RecordedInBytes += 4096
		doc.Servers[0].ConnPolicies["proxy-a"] = pol
		return nil
	}); err != nil {
		t.Fatalf("UpdateTraffic: %v", err)
	}
	_, after := store.Snapshot()
	if after.Updated != before.Updated {
		t.Fatalf("UpdateTraffic must not bump Updated: %q -> %q", before.Updated, after.Updated)
	}
	if got := after.Servers[0].ConnPolicies["proxy-a"].RecordedInBytes; got != 4096 {
		t.Fatalf("traffic counter not persisted, got %d", got)
	}

	// 内容未变的流量更新不产生任何状态变化。
	if err := store.UpdateTraffic(func(doc *ConfigDocument) error { return nil }); err != nil {
		t.Fatalf("no-op UpdateTraffic: %v", err)
	}
	if _, again := store.Snapshot(); again.Updated != before.Updated {
		t.Fatal("no-op UpdateTraffic must not bump Updated")
	}
}

// #8: 脱敏与 SelectOrCreateConfig 返回值都必须是深拷贝，不能清空 store 内存态的远控密钥。
func TestV010SanitizeDoesNotMutateStore(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Update(func(doc *ConfigDocument) error {
		doc.Clients = append(doc.Clients, v010ClientFixture("cli-1", "ctrl-secret-1", "agent-token-1"))
		return nil
	}); err != nil {
		t.Fatalf("seed client: %v", err)
	}

	doc, err := store.SelectOrCreateConfig("default.json", "")
	if err != nil {
		t.Fatalf("SelectOrCreateConfig: %v", err)
	}
	sanitized := sanitizeDocForBrowser(doc)
	sanitized.Clients[0].CtrlSecret = "mutated"
	doc.Clients[0].AgentToken = "mutated"

	_, snap := store.Snapshot()
	if snap.Clients[0].CtrlSecret != "ctrl-secret-1" || snap.Clients[0].AgentToken != "agent-token-1" {
		t.Fatalf("store document was mutated through a shared slice: %+v", snap.Clients[0])
	}

	// /api/state 与导出接口同样只拿到脱敏副本。
	_, snap2 := store.Snapshot()
	if s := sanitizeDocForBrowser(snap2); s.Clients[0].CtrlSecret != "" {
		t.Fatal("sanitized copy should hide secrets")
	}
	_, snap3 := store.Snapshot()
	if snap3.Clients[0].CtrlSecret != "ctrl-secret-1" {
		t.Fatal("sanitizing a snapshot must not touch the store")
	}
}

// #11: 活动指针失配时回退 default.json 并暴露 activeConfigMissing，不静默采用目录里的其它方案。
func TestV010ActivePointerMissingFallsBackToDefault(t *testing.T) {
	dir := t.TempDir()
	configs := filepath.Join(dir, "configs")
	if err := os.MkdirAll(configs, 0o700); err != nil {
		t.Fatal(err)
	}
	doc := defaultConfigDocument()
	doc.Name = "aaa"
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(configs, "aaa.json"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active_config.json"), []byte(`{"activeFile":"gone.json"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore must fall back instead of failing: %v", err)
	}
	if !store.ActiveConfigMissing() {
		t.Fatal("expected activeConfigMissing to be reported")
	}
	active, _ := store.Snapshot()
	if active != "default.json" {
		t.Fatalf("expected fallback to default.json, got %q", active)
	}
	if _, err := os.Stat(filepath.Join(configs, "default.json")); err != nil {
		t.Fatalf("expected a fresh default.json: %v", err)
	}
}

// #11: 活动方案损坏时改名留证并回退到完好的 default.json，保证进程能起。
func TestV010CorruptActiveConfigRecoversAndKeepsDefault(t *testing.T) {
	dir := t.TempDir()
	configs := filepath.Join(dir, "configs")
	if err := os.MkdirAll(configs, 0o700); err != nil {
		t.Fatal(err)
	}
	defaultDoc := defaultConfigDocument()
	defaultDoc.Servers = append(defaultDoc.Servers, ServerProfile{ID: "srv-keep", Name: "保留的转发端", BindPort: 7000})
	raw, _ := json.Marshal(defaultDoc)
	if err := os.WriteFile(filepath.Join(configs, "default.json"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configs, "broken.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active_config.json"), []byte(`{"activeFile":"broken.json"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore must recover from a corrupt active config: %v", err)
	}
	if store.ActiveConfigCorruptFile() == "" {
		t.Fatal("expected the corrupt file name to be reported")
	}
	backups, err := filepath.Glob(filepath.Join(configs, "broken.json.corrupt-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one .corrupt-* backup, got %v (err=%v)", backups, err)
	}
	active, doc := store.Snapshot()
	if active != "default.json" {
		t.Fatalf("expected fallback to default.json, got %q", active)
	}
	if len(doc.Servers) != 1 || doc.Servers[0].ID != "srv-keep" {
		t.Fatalf("healthy default.json must be preserved, got %+v", doc.Servers)
	}
}

// 覆盖当前激活方案同样要显式 overwrite：静默覆盖会直接丢掉正在使用的配置。
func TestV010ImportActiveSchemeRequiresOverwrite(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	_, snap := store.Snapshot()
	raw, _ := json.Marshal(snap)
	if _, err := store.ImportConfigDocument("default.json", raw, true, false); !errors.Is(err, ErrConfigExists) {
		t.Fatalf("expected ErrConfigExists for active scheme without overwrite, got %v", err)
	}
	if _, err := store.ImportConfigDocument("default.json", raw, true, true); err != nil {
		t.Fatalf("overwrite active scheme: %v", err)
	}
}
