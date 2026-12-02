package manager

import (
	"strings"
	"testing"
)

// #22：官方 {{ .Envs.X }} 模板必须原样交给 frp 单次渲染，不能被 KURUMI_* 环境变量二次包装。
func TestV010SecretTemplateNotDoubleWrapped(t *testing.T) {
	srv := ServerProfile{
		ID:         "srv-tpl",
		Name:       "模板转发端",
		BindAddr:   "0.0.0.0",
		BindPort:   7000,
		AuthMethod: "token",
		AuthToken:  "{{ .Envs.TOKEN }}",
	}
	res := RenderServerTOML(srv, ServerRuntimeInjections{Preview: false})
	if !strings.Contains(res.TOML, `auth.token = "{{ .Envs.TOKEN }}"`) {
		t.Fatalf("#22 regression: server template token was rewritten:\n%s", res.TOML)
	}
	if strings.Contains(res.TOML, "KURUMI_FRPS_TOKEN") {
		t.Fatalf("#22 regression: server template token got env indirection:\n%s", res.TOML)
	}
	if len(res.Env) != 0 {
		t.Fatalf("#22 regression: server template token exported env vars: %v", res.Env)
	}
	if len(res.Secrets) == 0 || res.Secrets[0] != "{{ .Envs.TOKEN }}" {
		t.Fatalf("#22 regression: template token must stay in Secrets for log masking: %v", res.Secrets)
	}

	// 普通明文密钥仍走环境变量间接注入，避免出现在配置文件里。
	plain := RenderServerTOML(ServerProfile{ID: "srv-plain", BindPort: 7000, AuthMethod: "token", AuthToken: "plain-secret"}, ServerRuntimeInjections{Preview: false})
	if !strings.Contains(plain.TOML, `auth.token = "{{ .Envs.KURUMI_FRPS_TOKEN }}"`) {
		t.Fatalf("#22 regression: plain secret lost env indirection:\n%s", plain.TOML)
	}
	if len(plain.Env) != 1 || plain.Env[0] != "KURUMI_FRPS_TOKEN=plain-secret" {
		t.Fatalf("#22 regression: unexpected secret env: %v", plain.Env)
	}

	cli := RenderClientTOML(ClientProfile{
		ID:         "cli-tpl",
		Name:       "模板客户端",
		ServerAddr: "127.0.0.1",
		ServerPort: 7000,
		AuthToken:  "{{ .Envs.FRP_TOKEN }}",
	}, ClientRuntimeInjections{Preview: false})
	if !strings.Contains(cli.TOML, `auth.token = "{{ .Envs.FRP_TOKEN }}"`) || strings.Contains(cli.TOML, "KURUMI_AUTH_TOKEN") {
		t.Fatalf("#22 regression: client template token was rewritten:\n%s", cli.TOML)
	}
	// 预览也不能把官方模板替换成星号，否则用户看不出模板是否被破坏。
	preview := RenderClientTOML(ClientProfile{ID: "cli-tpl2", ServerPort: 7000, AuthToken: "{{ .Envs.FRP_TOKEN }}"}, ClientRuntimeInjections{Preview: true, MaskSecrets: true})
	if !strings.Contains(preview.TOML, `auth.token = "{{ .Envs.FRP_TOKEN }}"`) {
		t.Fatalf("#22 regression: preview masked the official template:\n%s", preview.TOML)
	}
}

// #23：官方 allowPorts / httpPlugins 内联表数组必须被解析，且渲染不得重复输出同名键。
func TestV010InlineTableArraysParsedAndNotDuplicated(t *testing.T) {
	raw := `bindAddr = "0.0.0.0"
bindPort = 7000
allowPorts = [{ start = 2000, end = 3000 }, { single = 4000 }]
httpPlugins = [{ name = "hook", addr = "http://127.0.0.1:9000", path = "/h", ops = ["Login", "NewProxy"] }]
`
	srv, _, err := ParseTOMLAsProfile("内联表", "frps", raw)
	if err != nil {
		t.Fatalf("#23 regression: import failed: %v", err)
	}
	if srv.AllowPorts != "2000-3000,4000" {
		t.Fatalf("#23 regression: allowPorts not parsed from inline tables: %q", srv.AllowPorts)
	}
	if strings.Contains(srv.ExtraTOML, "allowPorts") {
		t.Fatalf("#23 regression: parsed allowPorts leaked into ExtraTOML: %q", srv.ExtraTOML)
	}
	if len(srv.HTTPPlugins) != 1 || srv.HTTPPlugins[0].Name != "hook" || srv.HTTPPlugins[0].Addr != "http://127.0.0.1:9000" ||
		srv.HTTPPlugins[0].Path != "/h" || len(srv.HTTPPlugins[0].Ops) != 2 {
		t.Fatalf("#23 regression: httpPlugins not parsed from inline tables: %+v", srv.HTTPPlugins)
	}
	if strings.Contains(srv.ExtraTOML, "httpPlugins") {
		t.Fatalf("#23 regression: parsed httpPlugins leaked into ExtraTOML: %q", srv.ExtraTOML)
	}

	out := RenderServerTOML(*srv, ServerRuntimeInjections{Preview: true})
	if strings.Count(out.TOML, "[[allowPorts]]") != 2 || strings.Contains(out.TOML, "allowPorts =") {
		t.Fatalf("#23 regression: unexpected allowPorts rendering:\n%s", out.TOML)
	}
	if strings.Count(out.TOML, "[[httpPlugins]]") != 1 || strings.Contains(out.TOML, "httpPlugins =") {
		t.Fatalf("#23 regression: unexpected httpPlugins rendering:\n%s", out.TOML)
	}

	// ExtraTOML 已自带定义时不再输出管理段，避免重复键让 frps 起不来。
	guarded := ServerProfile{
		ID:         "srv-dup",
		BindPort:   7000,
		AllowPorts: "9000-9100",
		ExtraTOML:  "allowPorts = [{ single = 8000 }]\nhttpPlugins = [{ name = \"custom\", addr = \"http://127.0.0.1:9100\" }]",
	}
	dupOut := RenderServerTOML(guarded, ServerRuntimeInjections{Preview: true})
	if strings.Contains(dupOut.TOML, "[[allowPorts]]") {
		t.Fatalf("#23 regression: duplicate allowPorts section emitted next to ExtraTOML definition:\n%s", dupOut.TOML)
	}
	if !strings.Contains(dupOut.TOML, "allowPorts = [{ single = 8000 }]") {
		t.Fatalf("#23 regression: ExtraTOML allowPorts must be preserved:\n%s", dupOut.TOML)
	}
	// 内联 httpPlugins 会被摘出来改写成 [[httpPlugins]]，第三方插件不能丢；
	if strings.Contains(dupOut.TOML, "httpPlugins =") {
		t.Fatalf("#23 regression: inline httpPlugins should be rewritten, not kept inline:\n%s", dupOut.TOML)
	}
	if strings.Count(dupOut.TOML, "[[httpPlugins]]") != 1 || !strings.Contains(dupOut.TOML, `name = "custom"`) {
		t.Fatalf("#23 regression: user httpPlugins must survive as managed table section:\n%s", dupOut.TOML)
	}
}

// #24：已知段内的未知键必须保留段前缀，不能掉到根层。
func TestV010KnownSectionUnknownKeysKeepPrefix(t *testing.T) {
	raw := `bindPort = 7000
[log]
level = "info"
to = "./frps.log"
maxDays = 3
[transport]
tcpMux = false
someUnknown = true
bindPort = 9999
`
	srv, _, err := ParseTOMLAsProfile("日志段", "frps", raw)
	if err != nil {
		t.Fatalf("#24 regression: import failed: %v", err)
	}
	if srv.LogLevel != "info" || srv.LogMaxDays != 3 {
		t.Fatalf("#24 regression: known log keys lost: %+v", srv)
	}
	if srv.BindPort != 7000 {
		t.Fatalf("#24 regression: section key leaked to root bindPort: %d", srv.BindPort)
	}
	for _, want := range []string{`log.to = "./frps.log"`, "transport.someUnknown = true", "transport.bindPort = 9999"} {
		if !strings.Contains(srv.ExtraTOML, want) {
			t.Fatalf("#24 regression: ExtraTOML missing %q: %q", want, srv.ExtraTOML)
		}
	}
	out := RenderServerTOML(*srv, ServerRuntimeInjections{Preview: true})
	if !strings.Contains(out.TOML, `log.to = "./frps.log"`) {
		t.Fatalf("#24 regression: log.to not rendered back:\n%s", out.TOML)
	}
	if strings.Contains(out.TOML, "\nto = ") {
		t.Fatalf("#24 regression: log.to fell back to root key:\n%s", out.TOML)
	}

	// 存在未知段时，根层的点号键必须排在段头之前，否则会被后续 [foo] 段头吞进去。
	mixed := `bindPort = 7000
[foo]
x = 1
[log]
to = "./frps.log"
`
	mixedSrv, _, err := ParseTOMLAsProfile("混合段", "frps", mixed)
	if err != nil {
		t.Fatalf("#24 regression: mixed section import failed: %v", err)
	}
	dottedAt := strings.Index(mixedSrv.ExtraTOML, "log.to =")
	sectionAt := strings.Index(mixedSrv.ExtraTOML, "[foo]")
	if dottedAt < 0 || sectionAt < 0 || dottedAt > sectionAt {
		t.Fatalf("#24 regression: dotted root keys must precede unknown section headers: %q", mixedSrv.ExtraTOML)
	}
}

// #25：三引号多行字符串（含 literal 形式）不得被判未闭合，且内容要能往返。
func TestV010TripleQuotedMultilineStrings(t *testing.T) {
	raw := `bindPort = 7000
custom404Page = """<html>
<body># not a comment</body>
</html>"""
`
	srv, _, err := ParseTOMLAsProfile("多行", "frps", raw)
	if err != nil {
		t.Fatalf("#25 regression: multiline string import failed: %v", err)
	}
	want := "<html>\n<body># not a comment</body>\n</html>"
	if srv.Custom404Page != want {
		t.Fatalf("#25 regression: multiline value mismatch:\n got %q\nwant %q", srv.Custom404Page, want)
	}

	literal := `bindPort = 7000
custom404Page = '''
<!doctype html>
'''
`
	litSrv, _, err := ParseTOMLAsProfile("字面多行", "frps", literal)
	if err != nil {
		t.Fatalf("#25 regression: literal multiline import failed: %v", err)
	}
	if litSrv.Custom404Page != "<!doctype html>\n" {
		t.Fatalf("#25 regression: literal multiline value mismatch: %q", litSrv.Custom404Page)
	}

	// 渲染后再导入必须保持同样内容（换行被转义成 \n，仍然是同一份 TOML）。
	roundTrip, err := ApplyTOMLToServer(*srv, RenderServerTOML(*srv, ServerRuntimeInjections{Preview: true}).TOML)
	if err != nil {
		t.Fatalf("#25 regression: multiline round-trip failed: %v", err)
	}
	if roundTrip.Custom404Page != want {
		t.Fatalf("#25 regression: multiline round-trip lost newlines: %q", roundTrip.Custom404Page)
	}

	// 真正未闭合的三引号仍然要报错。
	if _, _, err := ParseTOMLAsProfile("未闭合", "frps", "bindPort = 7000\ncustom404Page = \"\"\"abc\n"); err == nil {
		t.Fatalf("#25 regression: unclosed triple quote must fail")
	}
}

// #26：TOML 数字（下划线分隔、0x/0o/0b 前缀）必须正确解析；非法值要报错而不是静默变 0。
func TestV010TOMLIntLiteralsAndErrors(t *testing.T) {
	raw := `bindPort = 8_000
kcpBindPort = 0x1F40
userConnTimeout = 0o10
vhostHTTPTimeout = 0b1010
`
	srv, _, err := ParseTOMLAsProfile("数字", "frps", raw)
	if err != nil {
		t.Fatalf("#26 regression: TOML int forms rejected: %v", err)
	}
	if srv.BindPort != 8000 || srv.KCPBindPort != 8000 || srv.UserConnTimeout != 8 || srv.VhostHTTPTimeout != 10 {
		t.Fatalf("#26 regression: TOML int forms mis-parsed: %+v", srv)
	}

	cliRaw := `serverAddr = "1.2.3.4"
serverPort = 7_000
transport.heartbeatInterval = 0x1E
[[proxies]]
name = "ssh"
type = "tcp"
localPort = 0x16
remotePort = 60_22
`
	_, cli, err := ParseTOMLAsProfile("数字", "frpc", cliRaw)
	if err != nil {
		t.Fatalf("#26 regression: client TOML int forms rejected: %v", err)
	}
	if cli.ServerPort != 7000 || cli.HeartbeatInterval != 30 {
		t.Fatalf("#26 regression: client TOML int forms mis-parsed: %+v", cli)
	}
	if len(cli.Tunnels) != 1 || cli.Tunnels[0].LocalPort != 22 || cli.Tunnels[0].RemotePort != 6022 {
		t.Fatalf("#26 regression: tunnel port forms mis-parsed: %+v", cli.Tunnels)
	}

	if _, _, err := ParseTOMLAsProfile("坏数字", "frps", "bindPort = 8OOO\n"); err == nil || !strings.Contains(err.Error(), "bindPort") {
		t.Fatalf("#26 regression: invalid integer must fail with key context, got %v", err)
	}
	if n, err := parseTOMLInt("-0x10"); err != nil || n != -16 {
		t.Fatalf("#26 regression: parseTOMLInt sign/prefix: n=%d err=%v", n, err)
	}
}

// 官方 frps/frpc 全量样例逐字段过一遍：不能因为本轮改动丢字段（未知键必须落进 ExtraTOML 保留）。
func TestV010OfficialSampleFieldsPreserved(t *testing.T) {
	frpsSample := `bindAddr = "0.0.0.0"
bindPort = 7000
kcpBindPort = 7000
quicBindPort = 7000
udpPacketSize = 1500
allowPorts = [
  { start = 2000, end = 3000 },
  { single = 3001 },
  { single = 4000 }
]
maxPortsPerClient = 0
subDomainHost = "frps.com"
custom404Page = "/path/to/404.html"
proxyBindAddr = "127.0.0.1"
vhostHTTPPort = 80
vhostHTTPSPort = 443
vhostHTTPTimeout = 60
tcpmuxHTTPConnectPort = 1337
tcpmuxPassthrough = false
userConnTimeout = 10
natholeAnalysisDataReserveHours = 168

[sshTunnelGateway]
bindPort = 2200
privateKeyFile = "/path/to/ssh-private-key"
autoGenPrivateKeyPath = "/path/to/ssh-key"

[auth]
method = "token"
additionalScopes = ["HeartBeats", "NewWorkConns"]
token = "12345678"

[transport]
maxPoolCount = 5
tcpMux = true
tcpMuxKeepaliveInterval = 30
tcpKeepalive = 7200
heartbeatTimeout = 90

[transport.tls]
force = true
certFile = "/path/to/cert"
keyFile = "/path/to/key"
trustedCaFile = "/path/to/ca"

[transport.quic]
keepalivePeriod = 10
maxIdleTimeout = 30
maxIncomingStreams = 100000

[log]
to = "./frps.log"
level = "info"
maxDays = 3
disablePrintColor = false

[webServer]
addr = "127.0.0.1"
port = 7500
user = "admin"
password = "admin"
assetsDir = "./static/"
tls.certFile = "/path/to/cert"
tls.keyFile = "/path/to/key"
`
	srv, _, err := ParseTOMLAsProfile("官方样例", "frps", frpsSample)
	if err != nil {
		t.Fatalf("official frps sample rejected: %v", err)
	}
	if srv.BindPort != 7000 || srv.KCPBindPort != 7000 || srv.QUICBindPort != 7000 || srv.VhostHTTPPort != 80 ||
		srv.VhostHTTPSPort != 443 || srv.VhostHTTPTimeout != 60 || srv.TCPMuxHTTPConnectPort != 1337 ||
		srv.MaxPortsPerClient != 0 || srv.UDPPacketSize != 1500 || srv.UserConnTimeout != 10 ||
		srv.NatHoleAnalysisDataReserveHours != 168 {
		t.Fatalf("official frps sample fields lost: %+v", srv)
	}
	if srv.SubDomainHost != "frps.com" || srv.Custom404Page != "/path/to/404.html" || srv.ProxyBindAddr != "127.0.0.1" {
		t.Fatalf("official frps sample string fields lost: %+v", srv)
	}
	if srv.AllowPorts != "2000-3000,3001,4000" {
		t.Fatalf("official frps sample allowPorts lost: %q", srv.AllowPorts)
	}
	if srv.AuthMethod != "token" || srv.AuthToken != "12345678" || len(srv.AuthAdditionalScopes) != 2 {
		t.Fatalf("official frps sample auth lost: %+v", srv)
	}
	if srv.SSHGatewayBindPort != 2200 || srv.SSHPrivateKeyFile == "" || srv.SSHAutoGenPrivateKeyPath == "" {
		t.Fatalf("official frps sample ssh gateway lost: %+v", srv)
	}
	if srv.MaxPoolCount != 5 || srv.TCPMux == nil || !*srv.TCPMux || srv.TCPMuxKeepaliveInterval != 30 ||
		srv.TCPKeepalive != 7200 || srv.HeartbeatTimeout != 90 {
		t.Fatalf("official frps sample transport lost: %+v", srv)
	}
	if !srv.TLSForce || srv.TLSCertFile == "" || srv.TLSKeyFile == "" || srv.TLSTrustedCaFile == "" {
		t.Fatalf("official frps sample tls lost: %+v", srv)
	}
	if srv.QUICKeepalivePeriod != 10 || srv.QUICMaxIdleTimeout != 30 || srv.QUICMaxIncomingStreams != 100000 {
		t.Fatalf("official frps sample quic lost: %+v", srv)
	}
	if srv.LogLevel != "info" || srv.LogMaxDays != 3 {
		t.Fatalf("official frps sample log lost: %+v", srv)
	}
	// 本程序不管理的键必须原样保留，不能丢。
	for _, want := range []string{`log.to = "./frps.log"`, `webServer.assetsDir = "./static/"`, `webServer.tls.certFile = "/path/to/cert"`} {
		if !strings.Contains(srv.ExtraTOML, want) {
			t.Fatalf("official frps sample dropped %q: %q", want, srv.ExtraTOML)
		}
	}

	frpcSample := `serverAddr = "x.x.x.x"
serverPort = 7000
user = "your_name"
dnsServer = "8.8.8.8"
natHoleStunServer = "stun.easyvoip.com:3478"
loginFailExit = true
start = ["ssh"]
udpPacketSize = 1500
metadatas.az = "cn"
includes = ["./frpc-extra.toml"]

[auth]
method = "token"
additionalScopes = ["HeartBeats"]
token = "12345678"

[transport]
protocol = "quic"
poolCount = 5
dialServerTimeout = 10
dialServerKeepAlive = 7200
tcpMux = true
tcpMuxKeepaliveInterval = 30
heartbeatInterval = 30
heartbeatTimeout = 90

[transport.tls]
enable = true
disableCustomTLSFirstByte = true
serverName = "example.com"

[log]
to = "./frpc.log"
level = "info"
maxDays = 3

[[proxies]]
name = "ssh"
type = "tcp"
localIP = "127.0.0.1"
localPort = 22
remotePort = 6000
transport.useEncryption = true
transport.bandwidthLimit = "1MB"
transport.proxyProtocolVersion = "v2"
healthCheck.type = "tcp"
healthCheck.timeoutSeconds = 3
healthCheck.maxFailed = 1
healthCheck.intervalSeconds = 10
metadatas.env = "prod"

[[visitors]]
name = "p2p-visitor"
type = "xtcp"
serverName = "p2p-server"
secretKey = "abcdefg"
bindAddr = "127.0.0.1"
bindPort = 9000
`
	_, cli, err := ParseTOMLAsProfile("官方样例", "frpc", frpcSample)
	if err != nil {
		t.Fatalf("official frpc sample rejected: %v", err)
	}
	if cli.ServerAddr != "x.x.x.x" || cli.ServerPort != 7000 || cli.User != "your_name" ||
		cli.DNSServer != "8.8.8.8" || !cli.LoginFailExit || len(cli.StartProxies) != 1 || len(cli.Includes) != 1 {
		t.Fatalf("official frpc sample global fields lost: %+v", cli)
	}
	if cli.Protocol != "quic" || cli.PoolCount != 5 || cli.DialServerTimeout != 10 || cli.DialServerKeepAlive != 7200 ||
		cli.HeartbeatInterval != 30 || cli.HeartbeatTimeout != 90 || !cli.TLSEnable || !cli.TLSDisableCustomFirstByte {
		t.Fatalf("official frpc sample transport lost: %+v", cli)
	}
	if cli.Metadatas["az"] != "cn" || cli.LogLevel != "info" || cli.LogMaxDays != 3 {
		t.Fatalf("official frpc sample metadatas/log lost: %+v", cli)
	}
	if len(cli.Tunnels) != 2 {
		t.Fatalf("official frpc sample tunnels lost: %+v", cli.Tunnels)
	}
	proxy := cli.Tunnels[0]
	if proxy.Name != "ssh" || proxy.LocalPort != 22 || proxy.RemotePort != 6000 || !proxy.UseEncryption ||
		proxy.BandwidthLimit != "1MB" || proxy.ProxyProtocolVersion != "v2" || proxy.HealthCheckType != "tcp" ||
		proxy.HealthCheckTimeoutSeconds != 3 || proxy.HealthCheckMaxFailed != 1 || proxy.Metadatas["env"] != "prod" {
		t.Fatalf("official frpc sample proxy fields lost: %+v", proxy)
	}
	visitor := cli.Tunnels[1]
	if visitor.Mode != "visitor" || visitor.ServerName != "p2p-server" || visitor.SecretKey != "abcdefg" || visitor.LocalPort != 9000 {
		t.Fatalf("official frpc sample visitor fields lost: %+v", visitor)
	}
	if !strings.Contains(cli.ExtraTOML, `log.to = "./frpc.log"`) {
		t.Fatalf("official frpc sample dropped log.to: %q", cli.ExtraTOML)
	}
}

// 用户 ExtraTOML 用 [[httpPlugins]] 表数组加第三方插件时，内置看板插件必须继续注入（多插件可共存）。
func TestV010DashboardPluginCoexistsWithUserHTTPPlugins(t *testing.T) {
	srv := ServerProfile{
		ID:        "srv-plugin",
		BindPort:  7000,
		ExtraTOML: "[[httpPlugins]]\nname = \"hook\"\naddr = \"http://127.0.0.1:9100\"\npath = \"/h\"\nops = [\"Login\"]\n",
	}
	out := RenderServerTOML(srv, ServerRuntimeInjections{
		KurumiCallback: "http://127.0.0.1:7001",
		PluginPath:     "/plugin",
	})
	if got := strings.Count(out.TOML, "[[httpPlugins]]"); got != 2 {
		t.Fatalf("expected user + dashboard plugin sections, got %d:\n%s", got, out.TOML)
	}
	if !strings.Contains(out.TOML, `name = "hook"`) || !strings.Contains(out.TOML, "kurumi-dashboard-guard") {
		t.Fatalf("both plugins must be present:\n%s", out.TOML)
	}
}
