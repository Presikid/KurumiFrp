package manager

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxConfigBytes = 32 << 20 // 32 MiB hard safety cap per config document

var validConfigSlug = regexp.MustCompile(`^[a-zA-Z0-9_\-\p{Han}]{1,64}$`)

// ErrConfigExists is returned when an imported document would silently overwrite an existing scheme.
var ErrConfigExists = errors.New("该方案已存在：请确认「覆盖同名方案」后重试")

// ErrInvalidConfigName is returned when a config file name contains characters outside the allowed slug set.
var ErrInvalidConfigName = errors.New("配置文件名不合法（仅允许字母、数字、中文、下划线与连字符）")

type activeMetaFile struct {
	ActiveFile string `json:"activeFile"`
}

// Store manages self-contained configuration files inside <dataDir>/configs/*.json.
type Store struct {
	mu         sync.RWMutex
	dataDir    string
	configsDir string
	metaPath   string
	activeFile string
	doc        ConfigDocument
	// activeConfigMissing 表示启动时活动指针指向的方案不存在/失效（已回退 default.json，供 WebUI 提示）。
	activeConfigMissing bool
	// activeConfigCorrupt 记录启动时被改名备份的损坏方案文件名（无则为空）。
	activeConfigCorrupt string
}

// NewStore initializes the self-contained config directory inside the software data folder.
func NewStore(dataDir string) (*Store, error) {
	configsDir := filepath.Join(dataDir, "configs")
	if err := os.MkdirAll(configsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create configs dir: %w", err)
	}
	s := &Store{
		dataDir:    dataDir,
		configsDir: configsDir,
		metaPath:   filepath.Join(dataDir, "active_config.json"),
	}
	if err := s.initOrLoad(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) initOrLoad() error {
	var meta activeMetaFile
	metaExists := false
	if raw, err := os.ReadFile(s.metaPath); err == nil {
		metaExists = true
		if err := json.Unmarshal(raw, &meta); err != nil {
			meta.ActiveFile = ""
		}
	}
	target := sanitizeConfigFileName(meta.ActiveFile)
	if target == "" {
		if metaExists && strings.TrimSpace(meta.ActiveFile) != "" {
			// 活动指针本身不合法（例如手工编辑成了含点号/路径的文件名）：不静默采用未知方案。
			s.activeConfigMissing = true
			fmt.Fprintf(os.Stderr, "[KurumiFrp] 活动配置指针无效 (%q)，已回退到 default.json\n", meta.ActiveFile)
		}
		target = "default.json"
	}
	fullPath := filepath.Join(s.configsDir, target)
	if _, err := os.Stat(fullPath); errors.Is(err, os.ErrNotExist) {
		// 指针失配（方案被删/改名/手写 meta）时不静默挑选目录里字典序第一个方案。
		if metaExists {
			s.activeConfigMissing = true
			fmt.Fprintf(os.Stderr, "[KurumiFrp] 活动配置 %s 不存在，已回退到 default.json\n", target)
		} else if other := s.firstConfigFileNameLocked(); other != "" && !sameConfigFileName(other, "default.json") {
			// active_config.json 本身丢失/损坏：现有方案都不是「当前方案」，如实告警而不是静默切换。
			s.activeConfigMissing = true
			fmt.Fprintf(os.Stderr, "[KurumiFrp] 活动配置指针丢失，已回退到 default.json；现有方案可在列表中手动切换\n")
		}
		target = "default.json"
		fullPath = filepath.Join(s.configsDir, target)
	}
	doc, err := readConfigDocument(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			doc = defaultConfigDocument()
			normalizeDocument(&doc, doc.Name)
			s.activeFile = target
			s.doc = doc
			if err := s.saveActiveLocked(); err != nil {
				return err
			}
			return s.saveMetaLocked()
		}
		// 活动方案损坏：改名留证并回退空默认方案，保证进程能起、WebUI 仍可恢复其它方案。
		corruptName := target + ".corrupt-" + time.Now().UTC().Format("20060102T150405Z")
		if renameErr := os.Rename(fullPath, filepath.Join(s.configsDir, corruptName)); renameErr != nil {
			fmt.Fprintf(os.Stderr, "[KurumiFrp] 活动配置 %s 解析失败 (%v)，改名备份亦失败 (%v)，将以空默认方案启动\n", target, err, renameErr)
		} else {
			fmt.Fprintf(os.Stderr, "[KurumiFrp] 活动配置 %s 解析失败 (%v)，已备份为 %s，并以空默认方案启动\n", target, err, corruptName)
			s.activeConfigCorrupt = corruptName
		}
		s.activeConfigMissing = true
		// 若 default.json 本身完好就复用它，绝不拿空方案覆盖已有数据。
		fallbackPath := filepath.Join(s.configsDir, "default.json")
		if fallback, readErr := readConfigDocument(fallbackPath); readErr == nil {
			doc = fallback
		} else {
			doc = defaultConfigDocument()
			normalizeDocument(&doc, doc.Name)
		}
		s.activeFile = "default.json"
		s.doc = doc
		if err := s.saveActiveLocked(); err != nil {
			return err
		}
		return s.saveMetaLocked()
	}
	s.activeFile = target
	s.doc = doc
	_ = s.saveActiveLocked()
	return s.saveMetaLocked()
}

// ActiveConfigMissing reports whether the persisted active-config pointer was missing or invalid at startup.
func (s *Store) ActiveConfigMissing() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeConfigMissing
}

// ActiveConfigCorruptFile returns the backup name of a corrupt active config renamed during startup ("" when none).
func (s *Store) ActiveConfigCorruptFile() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeConfigCorrupt
}

// firstConfigFileNameLocked returns the first valid *.json scheme in the configs dir ("" when none).
func (s *Store) firstConfigFileNameLocked() string {
	entries, err := os.ReadDir(s.configsDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || sanitizeConfigFileName(e.Name()) == "" {
			continue
		}
		return e.Name()
	}
	return ""
}

func defaultConfigDocument() ConfigDocument {
	return ConfigDocument{
		Version: 1,
		Name:    "默认配置方案",
		Updated: time.Now().UTC().Format(time.RFC3339),
		Servers: []ServerProfile{},
		Clients: []ClientProfile{},
	}
}

func readConfigDocument(path string) (ConfigDocument, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ConfigDocument{}, err
	}
	if len(raw) > maxConfigBytes {
		return ConfigDocument{}, errors.New("配置文件超过 32 MiB 安全上限")
	}
	var doc ConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ConfigDocument{}, fmt.Errorf("解析配置文件 %s 失败: %w", filepath.Base(path), err)
	}
	normalizeDocument(&doc, strings.TrimSuffix(filepath.Base(path), ".json"))
	return doc, nil
}

func normalizeDocument(doc *ConfigDocument, fallbackName string) {
	if doc.Version <= 0 {
		doc.Version = 1
	}
	if strings.TrimSpace(doc.Name) == "" {
		doc.Name = fallbackName
	}
	if doc.Servers == nil {
		doc.Servers = []ServerProfile{}
	}
	for i := range doc.Servers {
		if doc.Servers[i].ID == "" {
			doc.Servers[i].ID = newShortID("srv")
		}
		if doc.Servers[i].BindAddr == "" {
			doc.Servers[i].BindAddr = "0.0.0.0"
		}
		if doc.Servers[i].BindPort <= 0 {
			doc.Servers[i].BindPort = 7000
		}
		if doc.Servers[i].ConnPolicies == nil {
			doc.Servers[i].ConnPolicies = make(map[string]ConnPolicy)
		}
	}
	if doc.Clients == nil {
		doc.Clients = []ClientProfile{}
	}
	for i := range doc.Clients {
		if doc.Clients[i].ID == "" {
			doc.Clients[i].ID = newShortID("cli")
		}
		if doc.Clients[i].ServerPort <= 0 {
			doc.Clients[i].ServerPort = 7000
		}
		if doc.Clients[i].Protocol == "" {
			doc.Clients[i].Protocol = "tcp"
		}
		if strings.TrimSpace(doc.Clients[i].CtrlSecret) == "" {
			doc.Clients[i].CtrlSecret = randomTokenHex(16)
		}
		if strings.TrimSpace(doc.Clients[i].AgentToken) == "" {
			doc.Clients[i].AgentToken = randomTokenHex(20)
		}
		if doc.Clients[i].Tunnels == nil {
			doc.Clients[i].Tunnels = []TunnelRule{}
		}
		for j := range doc.Clients[i].Tunnels {
			if doc.Clients[i].Tunnels[j].ID == "" {
				doc.Clients[i].Tunnels[j].ID = newShortID("tun")
			}
			if doc.Clients[i].Tunnels[j].Mode == "" {
				doc.Clients[i].Tunnels[j].Mode = "proxy"
			}
			if doc.Clients[i].Tunnels[j].Type == "" {
				doc.Clients[i].Tunnels[j].Type = "tcp"
			}
		}
	}
}

// cloneConfigDocument returns a deep copy, so callers can never alias (and mutate) the store's live document.
func cloneConfigDocument(doc ConfigDocument) ConfigDocument {
	raw, _ := json.Marshal(doc)
	var cp ConfigDocument
	_ = json.Unmarshal(raw, &cp)
	return cp
}

// Snapshot returns a deep copy of the active ConfigDocument and its filename.
func (s *Store) Snapshot() (string, ConfigDocument) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := cloneConfigDocument(s.doc)
	normalizeDocument(&cp, s.doc.Name)
	return s.activeFile, cp
}

// Update applies a mutation function to the active ConfigDocument and writes to disk only if changed.
func (s *Store) Update(fn func(doc *ConfigDocument) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, _ := json.Marshal(s.doc)
	var draft ConfigDocument
	_ = json.Unmarshal(raw, &draft)
	normalizeDocument(&draft, s.doc.Name)

	if err := fn(&draft); err != nil {
		return err
	}
	normalizeDocument(&draft, draft.Name)
	draft.Updated = time.Now().UTC().Format(time.RFC3339)

	// Prepare-then-Commit: validate size limit and atomically persist to disk BEFORE mutating in-memory s.doc!
	b, err := json.MarshalIndent(draft, "", "  ")
	if err != nil {
		return err
	}
	if len(b) > maxConfigBytes {
		return errors.New("配置内容超过 32 MiB 上限")
	}
	full := filepath.Join(s.configsDir, s.activeFile)
	if _, err := writeIfChanged(full, append(b, '\n'), 0o600); err != nil {
		return err
	}
	s.doc = draft
	return nil
}

// UpdateTraffic applies a traffic-counter mutation without bumping the user-visible Updated timestamp,
// and skips the disk commit entirely when the serialized document is unchanged.
// 3 秒一次的流量采样走这条轻量路径，避免每次采样都重写整份配置并顶掉「最后更新时间」。
func (s *Store) UpdateTraffic(fn func(doc *ConfigDocument) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := json.Marshal(s.doc)
	if err != nil {
		return err
	}
	var draft ConfigDocument
	if err := json.Unmarshal(raw, &draft); err != nil {
		return err
	}
	// 让 fn 拿到与 Store.Update 一致的可写视图（nil map 等已补齐）。
	normalizeDocument(&draft, s.doc.Name)
	if err := fn(&draft); err != nil {
		return err
	}
	// 流量计数不属于方案内容变更：保留原 Updated 时间戳。
	draft.Updated = s.doc.Updated

	b, err := json.MarshalIndent(draft, "", "  ")
	if err != nil {
		return err
	}
	if len(b) > maxConfigBytes {
		return errors.New("配置内容超过 32 MiB 上限")
	}
	b = append(b, '\n')
	current, err := json.MarshalIndent(s.doc, "", "  ")
	if err != nil {
		return err
	}
	if bytes.Equal(append(current, '\n'), b) {
		return nil
	}
	full := filepath.Join(s.configsDir, s.activeFile)
	if _, err := writeIfChanged(full, b, 0o600); err != nil {
		return err
	}
	s.doc = draft
	return nil
}

// ListConfigFiles lists all self-contained config files inside <dataDir>/configs/.
func (s *Store) ListConfigFiles() ([]ConfigFileSummary, error) {
	s.mu.RLock()
	active := s.activeFile
	s.mu.RUnlock()

	entries, err := os.ReadDir(s.configsDir)
	if err != nil {
		return nil, err
	}
	var out []ConfigFileSummary
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		// 列举规则必须与操作侧 slug 规则一致：否则列表里会出现既不能切也不能删的死条目（#13）。
		if sanitizeConfigFileName(e.Name()) == "" {
			continue
		}
		full := filepath.Join(s.configsDir, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		doc, err := readConfigDocument(full)
		if err != nil {
			continue
		}
		out = append(out, ConfigFileSummary{
			FileName:    e.Name(),
			DisplayName: doc.Name,
			Active:      sameConfigFileName(e.Name(), active),
			ServerCount: len(doc.Servers),
			ClientCount: len(doc.Clients),
			Updated:     doc.Updated,
			SizeBytes:   info.Size(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		return out[i].FileName < out[j].FileName
	})
	return out, nil
}

// SelectOrCreateConfig switches to an existing config file in data/configs/ or creates a new empty one.
func (s *Store) SelectOrCreateConfig(fileName, displayName string) (ConfigDocument, error) {
	clean := sanitizeConfigFileName(fileName)
	if clean == "" {
		return ConfigDocument{}, ErrInvalidConfigName
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	full := filepath.Join(s.configsDir, clean)
	var doc ConfigDocument
	if _, err := os.Stat(full); err == nil {
		loaded, err := readConfigDocument(full)
		if err != nil {
			return ConfigDocument{}, err
		}
		doc = loaded
	} else {
		name := strings.TrimSpace(displayName)
		if name == "" {
			name = strings.TrimSuffix(clean, ".json")
		}
		doc = ConfigDocument{
			Version: 1,
			Name:    name,
			Updated: time.Now().UTC().Format(time.RFC3339),
			Servers: []ServerProfile{},
			Clients: []ClientProfile{},
		}
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return ConfigDocument{}, err
		}
		if _, err := writeIfChanged(full, append(b, '\n'), 0o600); err != nil {
			return ConfigDocument{}, err
		}
	}
	s.activeFile = clean
	s.doc = doc
	if err := s.saveMetaLocked(); err != nil {
		return ConfigDocument{}, err
	}
	// 返回深拷贝：调用方只用于响应序列化/脱敏，绝不能与 store 内部切片共享底层数组（#8）。
	return cloneConfigDocument(doc), nil
}

// ImportConfigDocument saves an uploaded ConfigDocument JSON into data/configs/ and activates it.
// An existing non-active scheme must be imported with overwrite=true (otherwise ErrConfigExists),
// and any overwritten file is backed up first so the old scheme stays recoverable.
func (s *Store) ImportConfigDocument(fileName string, raw []byte, activate, overwrite bool) (string, error) {
	if len(raw) > maxConfigBytes {
		return "", errors.New("导入文件超过 32 MiB 上限")
	}
	clean := ""
	if strings.TrimSpace(fileName) != "" {
		clean = sanitizeConfigFileName(fileName)
		if clean == "" {
			// 静默改名会让用户以为导入成功、实际写到了别的方案（#13）。
			return "", ErrInvalidConfigName
		}
	}
	if clean == "" {
		clean = "imported-" + time.Now().Format("20060102-150405") + ".json"
	}
	var doc ConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("无效的 JSON 配置文件: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !activate && sameConfigFileName(clean, s.activeFile) {
		return "", errors.New("不能在不激活状态下覆盖当前正在使用的配置文件，请勾选立即启用或更改导入文件名")
	}
	full := filepath.Join(s.configsDir, clean)
	_, statErr := os.Stat(full)
	fileExists := statErr == nil
	if fileExists && !overwrite && !sameConfigFileName(clean, s.activeFile) {
		return "", ErrConfigExists
	}
	// 导出文件里的 CtrlSecret/AgentToken 是脱敏空值：先按客户端 ID 与现有文档对齐，
	// 字段为空则沿用旧密钥，只有新 ID 才让 normalize 生成，避免「导出→导入」后远控失效（#10）。
	known := s.knownClientSecretsLocked(full, fileExists)
	for i := range doc.Clients {
		if doc.Clients[i].ID == "" {
			continue
		}
		prev, ok := known[doc.Clients[i].ID]
		if !ok {
			continue
		}
		if strings.TrimSpace(doc.Clients[i].CtrlSecret) == "" {
			doc.Clients[i].CtrlSecret = prev.CtrlSecret
		}
		if strings.TrimSpace(doc.Clients[i].AgentToken) == "" {
			doc.Clients[i].AgentToken = prev.AgentToken
		}
	}
	normalizeDocument(&doc, strings.TrimSuffix(clean, ".json"))
	doc.Updated = time.Now().UTC().Format(time.RFC3339)

	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	if len(b) > maxConfigBytes {
		return "", errors.New("导入文件超过 32 MiB 上限")
	}
	if fileExists {
		backup := full + ".bak-" + time.Now().UTC().Format("20060102T150405Z")
		if err := os.Rename(full, backup); err != nil {
			return "", fmt.Errorf("备份原方案失败，已取消导入: %w", err)
		}
	}
	if _, err := writeIfChanged(full, append(b, '\n'), 0o600); err != nil {
		return "", err
	}
	if activate {
		s.activeFile = clean
		s.doc = doc
		if err := s.saveMetaLocked(); err != nil {
			return "", err
		}
	}
	return clean, nil
}

// knownClientSecretsLocked collects the authoritative client secrets for an import:
// 目标文件现有内容优先，当前活动文档补齐（调用方必须持有 s.mu）。
func (s *Store) knownClientSecretsLocked(full string, fileExists bool) map[string]ClientProfile {
	known := make(map[string]ClientProfile)
	if fileExists {
		if prev, err := readConfigDocument(full); err == nil {
			for _, c := range prev.Clients {
				if c.ID != "" {
					known[c.ID] = c
				}
			}
		}
	}
	for _, c := range s.doc.Clients {
		if c.ID == "" {
			continue
		}
		if _, ok := known[c.ID]; !ok {
			known[c.ID] = c
		}
	}
	return known
}

// DeleteConfigFile deletes a non-active configuration file from data/configs/.
func (s *Store) DeleteConfigFile(fileName string) error {
	clean := sanitizeConfigFileName(fileName)
	if clean == "" {
		return errors.New("无效的配置文件名")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sameConfigFileName(clean, s.activeFile) {
		return errors.New("不能删除当前正在使用的配置文件，请先切换到其他配置文件")
	}
	full := filepath.Join(s.configsDir, clean)
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) saveActiveLocked() error {
	b, err := json.MarshalIndent(s.doc, "", "  ")
	if err != nil {
		return err
	}
	if len(b) > maxConfigBytes {
		return errors.New("配置内容超过 32 MiB 上限")
	}
	full := filepath.Join(s.configsDir, s.activeFile)
	_, err = writeIfChanged(full, append(b, '\n'), 0o600)
	return err
}

func (s *Store) saveMetaLocked() error {
	b, err := json.MarshalIndent(activeMetaFile{ActiveFile: s.activeFile}, "", "  ")
	if err != nil {
		return err
	}
	_, err = writeIfChanged(s.metaPath, append(b, '\n'), 0o600)
	return err
}

func sanitizeConfigFileName(name string) string {
	name = strings.TrimSpace(filepath.Base(name))
	name = strings.TrimSuffix(name, ".json")
	name = strings.TrimSuffix(name, ".JSON")
	if !validConfigSlug.MatchString(name) {
		return ""
	}
	return name + ".json"
}

func sameConfigFileName(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// writeIfChanged skips disk writes if identical, and otherwise performs an atomic temp-file + Sync + Rename commit.
func writeIfChanged(path string, data []byte, perm os.FileMode) (bool, error) {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return false, nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	tmpFile, err := os.CreateTemp(dir, ".kurumi-tmp-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return false, err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return false, err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return false, err
	}
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return false, err
	}
	return true, nil
}

func newShortID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func randomTokenHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func nonEmptyID(v, prefix string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return newShortID(prefix)
}

func nonEmptyStr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}
