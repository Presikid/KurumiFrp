package manager

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pbkdf2Iterations  = 600000
	sessionCookie     = "kurumi_session"
	sessionTTL        = 12 * time.Hour
	maxAttemptIPs     = 1000
	maxFailuresPerMin = 10
	// maxConcurrentVerify caps simultaneous 600k-iteration PBKDF2 computations.
	maxConcurrentVerify = 2
	// epochFileName stores the persisted session generation inside the data dir.
	epochFileName = "session-epoch"
)

// adminAccountFile stores the single global administrator's username and PBKDF2-SHA256 password hash.
type adminAccountFile struct {
	Version  int    `json:"version"`
	Username string `json:"username"`
	Salt     string `json:"salt"`
	Hash     string `json:"hash"`
}

type loginAttempt struct {
	count       int
	windowStart time.Time
	lastAttempt time.Time
}

// AuthManager manages single-user username+password authentication, local CLI token, and restart-resilient HMAC sessions.
type AuthManager struct {
	mu            sync.Mutex
	accountPath   string
	tokenPath     string
	epochPath     string
	localToken    string
	account       adminAccountFile
	emptyPassword bool
	// epoch is mixed into the session signing key; bumping it revokes every session (in memory and after restart).
	epoch uint64
	// verifySem bounds concurrent PBKDF2 work so unauthenticated login storms cannot pin all CPU cores.
	verifySem chan struct{}
	attempts  map[string]loginAttempt
}

// NewAuthManager initializes or migrates the single-user credential file and local control token.
func NewAuthManager(dataDir string) (*AuthManager, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	am := &AuthManager{
		accountPath: filepath.Join(dataDir, "admin-password.json"),
		tokenPath:   filepath.Join(dataDir, "access.token"),
		epochPath:   filepath.Join(dataDir, epochFileName),
		verifySem:   make(chan struct{}, maxConcurrentVerify),
		attempts:    make(map[string]loginAttempt),
	}
	tok, err := loadOrCreateToken(am.tokenPath)
	if err != nil {
		return nil, err
	}
	am.localToken = tok
	epoch, err := loadOrCreateSessionEpoch(am.epochPath)
	if err != nil {
		return nil, err
	}
	am.epoch = epoch
	if err := am.loadOrInitAccount(); err != nil {
		return nil, err
	}
	return am, nil
}

func loadOrCreateToken(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil {
		t := strings.TrimSpace(string(raw))
		if len(t) >= 32 {
			return t, nil
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf)
	if _, err := writeIfChanged(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// loadOrCreateSessionEpoch loads the persisted session generation or seeds a random one.
func loadOrCreateSessionEpoch(path string) (uint64, error) {
	if raw, err := os.ReadFile(path); err == nil {
		if v, perr := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); perr == nil {
			return v, nil
		}
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint64(buf[:])
	if v == 0 {
		v = 1
	}
	if _, err := writeIfChanged(path, []byte(strconv.FormatUint(v, 10)+"\n"), 0o600); err != nil {
		return 0, err
	}
	return v, nil
}

// newEmptyPasswordAccount builds a fresh credential record whose password is the empty string.
func newEmptyPasswordAccount() (adminAccountFile, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return adminAccountFile{}, err
	}
	sum := pbkdf2SHA256([]byte(""), salt, pbkdf2Iterations, sha256.Size)
	return adminAccountFile{
		Version:  2,
		Username: "admin",
		Salt:     base64.RawStdEncoding.EncodeToString(salt),
		Hash:     base64.RawStdEncoding.EncodeToString(sum),
	}, nil
}

func (a *AuthManager) loadOrInitAccount() error {
	raw, err := os.ReadFile(a.accountPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		acc, accErr := newEmptyPasswordAccount()
		if accErr != nil {
			return accErr
		}
		a.account = acc
		a.emptyPassword = true
		return a.saveAccountLocked()
	}
	var acc adminAccountFile
	parseErr := json.Unmarshal(raw, &acc)
	if parseErr == nil {
		acc.Username = strings.TrimSpace(acc.Username)
		if acc.Username == "" {
			acc.Username = "admin"
		}
		if acc.Version < 2 {
			acc.Version = 2
		}
		emptyOK, verr := verifyPasswordRecord(acc, "")
		if verr == nil {
			a.account = acc
			a.emptyPassword = emptyOK
			return a.saveAccountLocked()
		}
		parseErr = verr
	}
	// 凭据文件损坏时既起不来也登不进：改名留证后回退空密码初始化，保证 WebUI 仍可用。
	backup := a.accountPath + ".corrupt-" + time.Now().UTC().Format("20060102T150405Z")
	if renameErr := os.Rename(a.accountPath, backup); renameErr != nil {
		fmt.Fprintf(os.Stderr, "[KurumiFrp] 管理员凭据文件损坏 (%v)，且备份失败 (%v)，将以空密码重新初始化\n", parseErr, renameErr)
	} else {
		fmt.Fprintf(os.Stderr, "[KurumiFrp] 管理员凭据文件损坏 (%v)，已备份为 %s，并以空密码重新初始化\n", parseErr, filepath.Base(backup))
	}
	acc, accErr := newEmptyPasswordAccount()
	if accErr != nil {
		return accErr
	}
	a.account = acc
	a.emptyPassword = true
	return a.saveAccountLocked()
}

func (a *AuthManager) saveAccountLocked() error {
	b, err := json.MarshalIndent(a.account, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = writeIfChanged(a.accountPath, b, 0o600)
	return err
}

// ResetAdminCredentials backs up the administrator credential file inside dataDir and resets the password to empty.
// It reports whether an existing credential file was found and reset (false when the file does not exist).
func ResetAdminCredentials(dataDir string) (bool, error) {
	path := filepath.Join(dataDir, "admin-password.json")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	acc, err := newEmptyPasswordAccount()
	if err != nil {
		return false, err
	}
	b, err := json.MarshalIndent(acc, "", "  ")
	if err != nil {
		return false, err
	}
	backup := path + ".bak-" + time.Now().UTC().Format("20060102T150405Z")
	if err := os.Rename(path, backup); err != nil {
		return false, err
	}
	if _, err := writeIfChanged(path, append(b, '\n'), 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// Username returns the current single administrator's username.
func (a *AuthManager) Username() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.account.Username
}

// NeedsPasswordSetup reports whether the administrator password is still empty ("").
func (a *AuthManager) NeedsPasswordSetup() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.emptyPassword
}

// LocalToken returns the loopback CLI maintenance token.
func (a *AuthManager) LocalToken() string {
	return a.localToken
}

// VerifyLocalToken checks Authorization: Bearer <token> in constant time.
func (a *AuthManager) VerifyLocalToken(r *http.Request) bool {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if !strings.HasPrefix(hdr, prefix) {
		return false
	}
	got := strings.TrimSpace(hdr[len(prefix):])
	if len(got) != len(a.localToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(a.localToken)) == 1
}

// Authenticated checks whether the HTTP request carries a valid local Bearer token or HMAC-signed session cookie.
func (a *AuthManager) Authenticated(r *http.Request) (string, bool) {
	if a.VerifyLocalToken(r) {
		return a.Username(), true
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return "", false
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return "", false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || now.Unix() > expUnix {
		return "", false
	}
	expectedSig := a.signSessionPayloadLocked(parts[0] + "." + parts[1])
	if len(parts[2]) != len(expectedSig) || subtle.ConstantTimeCompare([]byte(parts[2]), []byte(expectedSig)) != 1 {
		return "", false
	}
	return a.account.Username, true
}

// Login validates the single-user username and password in constant time and issues an HMAC-signed session token.
// PBKDF2 runs outside a.mu (and behind verifySem) so unauthenticated login attempts never stall authenticated APIs.
func (a *AuthManager) Login(clientIP, username, password string) (string, error) {
	now := time.Now()
	a.mu.Lock()
	if a.isRateLimitedLocked(clientIP, now) {
		a.mu.Unlock()
		return "", errors.New("登录尝试过于频繁，请 1 分钟后再试")
	}
	// 进入即计数：校验已挪到锁外，若不先记账，并发撞库可绕过每分钟尝试上限。
	a.recordAttemptLocked(clientIP, now)
	account := a.account
	a.mu.Unlock()

	effUser := strings.TrimSpace(username)
	if effUser == "" {
		effUser = account.Username
	}
	userOK := constantTimeStringEqual(effUser, account.Username)
	passOK, err := a.verifyPassword(account, password)
	if err != nil || !userOK || !passOK {
		return "", errors.New("用户名或密码错误")
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.attempts, clientIP)
	return a.createSessionLocked(time.Now())
}

// verifyPassword bounds concurrent PBKDF2 work; callers must not hold a.mu.
func (a *AuthManager) verifyPassword(rec adminAccountFile, password string) (bool, error) {
	a.verifySem <- struct{}{}
	defer func() { <-a.verifySem }()
	return verifyPasswordRecord(rec, password)
}

// UpdateCredentialsConfirmed validates currentPassword, newUsername, newPassword, and confirmPassword (4-field WebUI form).
func (a *AuthManager) UpdateCredentialsConfirmed(currentPassword, newUsername, newPassword, confirmPassword string) error {
	if strings.TrimSpace(newUsername) == "" {
		return errors.New("新用户名不能为空")
	}
	if newPassword == "" {
		return errors.New("新密码不能为空")
	}
	if newPassword != confirmPassword {
		return errors.New("两次输入的新密码不一致，请重新核对")
	}
	a.mu.Lock()
	needOrig := !a.emptyPassword
	a.mu.Unlock()
	if needOrig && currentPassword == "" {
		return errors.New("请输入原密码以验证管理员身份")
	}
	return a.UpdateCredentials(currentPassword, newUsername, newPassword)
}

// UpdateCredentials updates the single administrator's username and/or password after verifying currentPassword.
// Because Salt and Hash rotate, all existing browser session tokens are immediately invalidated.
func (a *AuthManager) UpdateCredentials(currentPassword, newUsername, newPassword string) error {
	newUsername = strings.TrimSpace(newUsername)
	if len(newUsername) < 1 || len(newUsername) > 64 || strings.ContainsAny(newUsername, " \t\r\n") {
		return errors.New("用户名长度需在 1~64 个字符之间且不能包含空白字符")
	}
	if len(newPassword) > 256 {
		return errors.New("密码长度不能超过 256 个字符")
	}

	// 原密码校验与 600k 次 PBKDF2 都在锁外完成，避免设置密码时卡住全部已认证 API。
	a.mu.Lock()
	snapshot := a.account
	a.mu.Unlock()
	passOK, err := a.verifyPassword(snapshot, currentPassword)
	if err != nil || !passOK {
		return errors.New("原密码输入不正确，校验失败")
	}

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	sum := pbkdf2SHA256([]byte(newPassword), salt, pbkdf2Iterations, sha256.Size)
	nextAcc := adminAccountFile{
		Version:  2,
		Username: newUsername,
		Salt:     base64.RawStdEncoding.EncodeToString(salt),
		Hash:     base64.RawStdEncoding.EncodeToString(sum),
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.account.Salt != snapshot.Salt || a.account.Hash != snapshot.Hash || a.account.Username != snapshot.Username {
		return errors.New("管理员凭据已被其他操作更新，请重新提交")
	}
	b, err := json.MarshalIndent(nextAcc, "", "  ")
	if err != nil {
		return err
	}
	if _, err := writeIfChanged(a.accountPath, append(b, '\n'), 0o600); err != nil {
		return err
	}
	a.account = nextAcc
	a.emptyPassword = (newPassword == "")
	return nil
}

// Logout bumps the persisted session generation, revoking every issued session cookie (single-admin semantics).
// The request parameter is kept for call-site compatibility; the epoch bump is what invalidates the session.
func (a *AuthManager) Logout(_ *http.Request) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.epoch++
	if _, err := writeIfChanged(a.epochPath, []byte(strconv.FormatUint(a.epoch, 10)+"\n"), 0o600); err != nil {
		// 内存态已作废旧会话；持久化失败只影响重启后的残留，记一行提示即可。
		fmt.Fprintf(os.Stderr, "[KurumiFrp] 持久化会话代次失败（登出在重启后可能失效）: %v\n", err)
		return false
	}
	return true
}

func (a *AuthManager) createSessionLocked(now time.Time) (string, error) {
	nonceBuf := make([]byte, 12)
	if _, err := rand.Read(nonceBuf); err != nil {
		return "", err
	}
	expUnix := now.Add(sessionTTL).Unix()
	payload := fmt.Sprintf("%d.%s", expUnix, hex.EncodeToString(nonceBuf))
	sig := a.signSessionPayloadLocked(payload)
	return payload + "." + sig, nil
}

func (a *AuthManager) signSessionPayloadLocked(payload string) string {
	keySeed := a.localToken + "|" + a.account.Username + "|" + a.account.Salt + "|" + a.account.Hash + "|" + strconv.FormatUint(a.epoch, 10)
	key := sha256.Sum256([]byte(keySeed))
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *AuthManager) isRateLimitedLocked(ip string, now time.Time) bool {
	rec, ok := a.attempts[ip]
	if !ok {
		return false
	}
	if now.Sub(rec.windowStart) > time.Minute {
		delete(a.attempts, ip)
		return false
	}
	return rec.count >= maxFailuresPerMin
}

// recordAttemptLocked counts an attempt as soon as it starts (successful logins clear the counter afterwards).
func (a *AuthManager) recordAttemptLocked(ip string, now time.Time) {
	if len(a.attempts) >= maxAttemptIPs {
		var oldestIP string
		var oldestAt time.Time
		for k, v := range a.attempts {
			if now.Sub(v.windowStart) > time.Minute {
				delete(a.attempts, k)
				continue
			}
			if oldestIP == "" || v.lastAttempt.Before(oldestAt) {
				oldestIP = k
				oldestAt = v.lastAttempt
			}
		}
		if len(a.attempts) >= maxAttemptIPs && oldestIP != "" {
			delete(a.attempts, oldestIP)
		}
	}
	rec, ok := a.attempts[ip]
	if !ok || now.Sub(rec.windowStart) > time.Minute {
		a.attempts[ip] = loginAttempt{count: 1, windowStart: now, lastAttempt: now}
		return
	}
	rec.count++
	rec.lastAttempt = now
	a.attempts[ip] = rec
}

func constantTimeStringEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func verifyPasswordRecord(rec adminAccountFile, password string) (bool, error) {
	salt, err := base64.RawStdEncoding.DecodeString(rec.Salt)
	if err != nil {
		return false, err
	}
	want, err := base64.RawStdEncoding.DecodeString(rec.Hash)
	if err != nil {
		return false, err
	}
	if len(salt) == 0 || len(want) != sha256.Size {
		return false, errors.New("管理员凭据记录不完整")
	}
	got := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, sha256.Size)
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// pbkdf2SHA256 implements RFC 2898 PBKDF2-HMAC-SHA256 using only the Go standard library.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen
	var dk []byte
	var blockBuf [4]byte
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)

	for block := 1; block <= numBlocks; block++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(blockBuf[:], uint32(block))
		prf.Write(blockBuf[:])
		u = prf.Sum(u[:0])
		copy(t, u)
		for i := 2; i <= iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return bytes.Clone(dk[:keyLen])
}

func clientIPFromRequest(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
