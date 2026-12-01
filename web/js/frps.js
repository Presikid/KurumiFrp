/* KurumiFrp · 服务端（frps）面板
 * 渲染到 #paneFrps；选中实例来自 App.state.selectedSrv。
 * 只依赖 core.js 暴露的 window.App。
 *
 * 区块：
 *  1. 实例详情卡（状态徽标 / 监听地址 / 连接数·流量·运行时长 / 启动·停止·重启 / 保存·复制·删除）
 *  2. 参数配置（App.SERVER_FIELDS + renderFields/collectFields，合并保存，端口校验）
 *  3. TOML 双向（只读渲染结果 + 可编辑 + 保存回写 / 从 TOML 新建实例）
 *  4. 连接看板（隧道表：排序 / 筛选 / 开关 / 限流弹窗） + 接入客户端远控列表
 *  5. 实时日志（GET 初始 + SSE 追加，最多 500 行，暂停 / 清空 / 复制）
 *  子标签记忆在 localStorage。
 */
(function () {
  "use strict";

  const A = window.App;
  if (!A || !A.register) return;

  const esc = A.esc;
  const fmtBytes = A.fmtBytes;

  const $ = (sel, root) => (root || document).querySelector(sel);
  const $$ = (sel, root) => Array.from((root || document).querySelectorAll(sel));

  const LS_TAB = "kfrp.frps.tab";
  const LOG_MAX = 500;
  const TABS = [["params", "参数配置"], ["board", "连接看板"], ["logs", "实时日志"]];
  const CONN_ST = {
    online: { t: "在线", c: "ok" },
    blocked: { t: "已阻断", c: "err" },
    offline: { t: "离线", c: "off" },
  };

  /* ------------------------------------------------------------------ *
   * 样式兜底：只针对本文件用到的 p- 类；CONTRACT 里标了「CSS 待补」的
   * .form-grid / .pill.err / .is-err 也在这里给一份最小实现，
   * 样式代理把正式规则写进 style.css 后可以整段删掉。
   * ------------------------------------------------------------------ */
  const FALLBACK_CSS = `
.form-grid>.field.field-wide{grid-column:1/-1}
.field.is-err>span{color:var(--crimson)}
.field.is-err .input,
.field.is-err>input,
.field.is-err>select,
.field.is-err>textarea{border-color:rgba(191,58,79,.55);box-shadow:0 0 0 3px rgba(191,58,79,.12)}
.p-toolbar{display:flex;align-items:center;gap:8px;flex-wrap:wrap;margin:0 0 10px}
.p-toolbar .search{width:min(230px,100%);height:32px}
.p-toolbar select.input{width:auto;min-width:118px;height:32px}
.p-toolbar .p-dim{margin-left:auto}
.p-sub{display:block;margin-top:2px;font:400 9.5px/1.5 var(--mono);color:var(--ink-3);white-space:normal;max-width:280px}
.p-dim{font:400 10px/1.5 var(--mono);color:var(--ink-3)}
.p-dirty{font:400 10px/1.5 var(--mono);color:var(--crimson)}
.p-btnrow{display:flex;align-items:center;gap:7px;flex-wrap:wrap}
.p-center{justify-content:center}
.p-wrap{flex-wrap:wrap;row-gap:6px}
.p-two{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr);gap:12px;align-items:start}
.p-toml-ta{flex:1;min-width:0;border:0;outline:none;resize:none;padding:9px 10px;font:400 11px/1.62 var(--mono);color:var(--ink);background:transparent;white-space:pre;overflow:auto;tab-size:2}
.p-toml-ta::placeholder{color:var(--ink-3)}
.p-logbox{max-height:420px}
.p-logbox .log{padding:5px 10px}
.p-logbox .empty{padding:28px 12px}
.p-gap{margin-top:12px}
.p-side-kv{grid-template-columns:repeat(2,minmax(0,1fr));margin-bottom:10px}
.p-side-kv>div.p-wide{grid-column:1/-1}
@media (max-width:1100px){.p-two{grid-template-columns:minmax(0,1fr)}}
`;
  function injectFallbackCss() {
    if (document.getElementById("p-frps-style")) return;
    const el = document.createElement("style");
    el.id = "p-frps-style";
    el.textContent = FALLBACK_CSS;
    document.head.appendChild(el);
  }
  injectFallbackCss();

  /* ------------------------------------------------------------------ *
   * 字段：在 core 的 SERVER_FIELDS 上补齐官方 frps 的可标量字段
   * （数组/表类字段 httpPlugins、authAdditionalScopes 不在表单里，
   *  通过「附加 TOML」覆盖，避免把 JSON 类型塞进文本输入框。）
   * ------------------------------------------------------------------ */
  const EXTRA_FIELDS = [
    { group: "虚拟主机与 TCPMux", key: "vhostHTTPTimeout", label: "HTTP 虚拟主机超时（秒）", type: "number", placeholder: "留空默认" },
    { key: "tcpmuxHTTPConnectPort", label: "TCPMux HTTP CONNECT 端口", type: "number", placeholder: "留空不启用" },
    { key: "tcpmuxPassthrough", label: "TCPMux 透传", type: "bool" },
    { key: "custom404Page", label: "自定义 404 页面路径", placeholder: "可选" },
    { group: "传输扩展", key: "tcpKeepalive", label: "TCP Keepalive（秒）", type: "number", placeholder: "0 表示系统默认" },
    { key: "quicKeepalivePeriod", label: "QUIC 保活周期（秒）", type: "number", placeholder: "留空默认" },
    { key: "quicMaxIdleTimeout", label: "QUIC 最大空闲超时（秒）", type: "number", placeholder: "留空默认" },
    { key: "quicMaxIncomingStreams", label: "QUIC 最大入站流", type: "number", placeholder: "留空默认" },
    { key: "natholeAnalysisDataReserveHours", label: "NAT 打洞数据保留（小时）", type: "number", placeholder: "留空默认" },
    { key: "detailedErrorsToClient", label: "向客户端返回详细错误", type: "bool" },
    { key: "disablePrintColor", label: "日志禁用颜色", type: "bool" },
    { key: "tlsTrustedCaFile", label: "TLS 受信 CA 文件", placeholder: "可选" },
    { group: "SSH 隧道网关", key: "sshGatewayBindPort", label: "SSH 网关端口", type: "number", hint: "frp v0.53+；留空不启用" },
    { key: "sshPrivateKeyFile", label: "SSH 主机私钥文件", placeholder: "可选" },
    { key: "sshAutoGenPrivateKeyPath", label: "自动生成私钥路径", placeholder: "可选" },
    { key: "sshAuthorizedKeysFile", label: "授权公钥文件", placeholder: "可选" },
    { group: "OIDC 鉴权", key: "oidcIssuer", label: "OIDC Issuer", placeholder: "鉴权方式选 OIDC 时必填" },
    { key: "oidcAudience", label: "OIDC Audience", placeholder: "可选" },
    { key: "oidcSkipExpiryCheck", label: "跳过过期校验", type: "bool" },
    { key: "oidcSkipIssuerCheck", label: "跳过 Issuer 校验", type: "bool" },
  ];
  function ensureFields() {
    const fields = A.SERVER_FIELDS;
    if (!Array.isArray(fields)) return [];
    const keys = new Set(fields.map((f) => f.key));
    const missing = EXTRA_FIELDS.filter((f) => !keys.has(f.key));
    if (missing.length) {
      // 插在「其他 / 附加 TOML」之前，让高级官方字段跟在日志组后面，附加 TOML 保持收尾。
      let at = fields.findIndex((f) => f.key === "extraToml");
      if (at < 0) at = fields.length;
      fields.splice.apply(fields, [at, 0].concat(missing));
    }
    return fields;
  }
  const FIELDS = ensureFields();

  /* ------------------------------------------------------------------ *
   * 模块状态
   * ------------------------------------------------------------------ */
  const st = {
    sig: "",
    srvId: "",
    tab: (function () {
      try {
        const v = localStorage.getItem(LS_TAB);
        return TABS.some((t) => t[0] === v) ? v : "params";
      } catch (e) { return "params"; }
    })(),
    sortKey: "proxyName",
    sortDir: 1,
    filter: "",
    filterStatus: "",
    dirty: false,
    force: true,
    tomlEdit: null,
    logId: "",
    logES: null,
    logLines: [],
    logPainted: -1,
    logPaused: false,
    paintTimer: null,
  };

  /* ------------------------------------------------------------------ *
   * 小工具
   * ------------------------------------------------------------------ */
  function num(v) { const n = Number(v); return isFinite(n) ? n : 0; }
  function pad(n) { return String(n).padStart(2, "0"); }
  function fmtDur(ms) {
    if (!isFinite(ms) || ms < 0) return "—";
    const total = Math.floor(ms / 1000);
    const d = Math.floor(total / 86400);
    const h = Math.floor((total % 86400) / 3600);
    const m = Math.floor((total % 3600) / 60);
    const s = total % 60;
    const clock = pad(h) + ":" + pad(m) + ":" + pad(s);
    return d > 0 ? d + " 天 " + clock : clock;
  }
  function fmtTime(iso) {
    if (!iso) return "—";
    const d = new Date(iso);
    if (isNaN(d.getTime())) return String(iso);
    return d.getFullYear() + "-" + pad(d.getMonth() + 1) + "-" + pad(d.getDate()) + " " + pad(d.getHours()) + ":" + pad(d.getMinutes());
  }
  function isoToLocalInput(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (isNaN(d.getTime())) return "";
    return d.getFullYear() + "-" + pad(d.getMonth() + 1) + "-" + pad(d.getDate()) + "T" + pad(d.getHours()) + ":" + pad(d.getMinutes());
  }
  function currentSrv() {
    const S = A.state;
    if (!S.servers || !S.servers.length) return null;
    let s = S.servers.find((x) => x.id === S.selectedSrv);
    if (!s) { s = S.servers[0]; S.selectedSrv = s.id; }
    return s;
  }
  function connsOf(srv) {
    const rt = A.runtime(srv.id) || {};
    const list = rt.connections || rt.conns || [];
    return Array.isArray(list) ? list.slice() : [];
  }
  function remotesOf(srv) {
    const rt = A.runtime(srv.id) || {};
    return Array.isArray(rt.remoteClients) ? rt.remoteClients.slice() : [];
  }
  function srvStatus(rt) {
    if (rt && rt.state === "running") return { t: "运行中", c: "ok" };
    if (rt && rt.state === "starting") return { t: "启动中", c: "warn" };
    if (rt && rt.state === "error") return { t: "异常", c: "err" };
    return { t: "已停止", c: "off" };
  }
  function userTyping(pane) {
    const el = document.activeElement;
    if (!el || !pane || !pane.contains(el)) return false;
    return /^(INPUT|SELECT|TEXTAREA)$/.test(el.tagName);
  }
  function emptyBox(title, text, sticker) {
    return '<div class="empty">' +
      (sticker ? '<img class="sticker" src="assets/' + sticker + '" alt="" loading="lazy" />' : "") +
      '<p class="empty-t">' + esc(title) + "</p>" +
      '<p class="empty-s">' + esc(text) + "</p></div>";
  }

  /* ------------------------------------------------------------------ *
   * 客户端侧 frps TOML 渲染（与后端 RenderServerTOML 的 Preview 分支对齐）
   * ------------------------------------------------------------------ */
  function tq(s) { return JSON.stringify(String(s == null ? "" : s)); }
  function tArr(arr) { return "[" + arr.map(tq).join(", ") + "]"; }
  function renderServerTOML(srv) {
    if (!srv) return "";
    const L = ["# Generated by KurumiFrp (Official frps TOML v1)"];
    L.push("bindAddr = " + tq(srv.bindAddr || "0.0.0.0"));
    L.push("bindPort = " + (num(srv.bindPort) || 7000));
    if (num(srv.kcpBindPort) > 0) L.push("kcpBindPort = " + num(srv.kcpBindPort));
    if (num(srv.quicBindPort) > 0) L.push("quicBindPort = " + num(srv.quicBindPort));
    if (srv.proxyBindAddr) L.push("proxyBindAddr = " + tq(String(srv.proxyBindAddr).trim()));
    if (num(srv.vhostHTTPPort) > 0) L.push("vhostHTTPPort = " + num(srv.vhostHTTPPort));
    if (num(srv.vhostHTTPSPort) > 0) L.push("vhostHTTPSPort = " + num(srv.vhostHTTPSPort));
    if (num(srv.vhostHTTPTimeout) > 0) L.push("vhostHTTPTimeout = " + num(srv.vhostHTTPTimeout));
    if (num(srv.tcpmuxHTTPConnectPort) > 0) L.push("tcpmuxHTTPConnectPort = " + num(srv.tcpmuxHTTPConnectPort));
    if (srv.tcpmuxPassthrough) L.push("tcpmuxPassthrough = true");
    if (srv.subDomainHost) L.push("subDomainHost = " + tq(String(srv.subDomainHost).trim()));
    if (srv.custom404Page) L.push("custom404Page = " + tq(String(srv.custom404Page).trim()));
    if (num(srv.maxPortsPerClient) > 0) L.push("maxPortsPerClient = " + num(srv.maxPortsPerClient));
    if (num(srv.userConnTimeout) > 0) L.push("userConnTimeout = " + num(srv.userConnTimeout));
    if (num(srv.udpPacketSize) > 0) L.push("udpPacketSize = " + num(srv.udpPacketSize));
    if (num(srv.natholeAnalysisDataReserveHours) > 0) L.push("natholeAnalysisDataReserveHours = " + num(srv.natholeAnalysisDataReserveHours));
    if (typeof srv.detailedErrorsToClient === "boolean") L.push("detailedErrorsToClient = " + srv.detailedErrorsToClient);
    if (srv.logLevel) L.push("log.level = " + tq(srv.logLevel));
    if (num(srv.logMaxDays) > 0) L.push("log.maxDays = " + num(srv.logMaxDays));
    if (srv.disablePrintColor) L.push("log.disablePrintColor = true");
    if (num(srv.maxPoolCount) > 0) L.push("transport.maxPoolCount = " + num(srv.maxPoolCount));
    if (typeof srv.tcpMux === "boolean") L.push("transport.tcpMux = " + srv.tcpMux);
    if (num(srv.tcpMuxKeepaliveInterval) > 0) L.push("transport.tcpMuxKeepaliveInterval = " + num(srv.tcpMuxKeepaliveInterval));
    if (srv.tcpKeepalive != null && num(srv.tcpKeepalive) !== 0) L.push("transport.tcpKeepalive = " + num(srv.tcpKeepalive));
    if (srv.heartbeatTimeout != null && num(srv.heartbeatTimeout) !== 0) L.push("transport.heartbeatTimeout = " + num(srv.heartbeatTimeout));
    if (num(srv.quicKeepalivePeriod) > 0) L.push("transport.quic.keepalivePeriod = " + num(srv.quicKeepalivePeriod));
    if (num(srv.quicMaxIdleTimeout) > 0) L.push("transport.quic.maxIdleTimeout = " + num(srv.quicMaxIdleTimeout));
    if (num(srv.quicMaxIncomingStreams) > 0) L.push("transport.quic.maxIncomingStreams = " + num(srv.quicMaxIncomingStreams));
    if (srv.tlsForce) L.push("transport.tls.force = true");
    if (srv.tlsCertFile) L.push("transport.tls.certFile = " + tq(String(srv.tlsCertFile).trim()));
    if (srv.tlsKeyFile) L.push("transport.tls.keyFile = " + tq(String(srv.tlsKeyFile).trim()));
    if (srv.tlsTrustedCaFile) L.push("transport.tls.trustedCaFile = " + tq(String(srv.tlsTrustedCaFile).trim()));
    if (num(srv.sshGatewayBindPort) > 0) {
      L.push("sshTunnelGateway.bindPort = " + num(srv.sshGatewayBindPort));
      if (srv.sshPrivateKeyFile) L.push("sshTunnelGateway.privateKeyFile = " + tq(String(srv.sshPrivateKeyFile).trim()));
      if (srv.sshAutoGenPrivateKeyPath) L.push("sshTunnelGateway.autoGenPrivateKeyPath = " + tq(String(srv.sshAutoGenPrivateKeyPath).trim()));
      if (srv.sshAuthorizedKeysFile) L.push("sshTunnelGateway.authorizedKeysFile = " + tq(String(srv.sshAuthorizedKeysFile).trim()));
    }
    const scopes = (srv.authAdditionalScopes || []).filter(Boolean);
    if (srv.authMethod === "oidc" || (!srv.authMethod && srv.oidcIssuer)) {
      L.push('auth.method = "oidc"');
      if (scopes.length) L.push("auth.additionalScopes = " + tArr(scopes));
      if (srv.oidcIssuer) L.push("auth.oidc.issuer = " + tq(String(srv.oidcIssuer).trim()));
      if (srv.oidcAudience) L.push("auth.oidc.audience = " + tq(String(srv.oidcAudience).trim()));
      if (srv.oidcSkipExpiryCheck) L.push("auth.oidc.skipExpiryCheck = true");
      if (srv.oidcSkipIssuerCheck) L.push("auth.oidc.skipIssuerCheck = true");
    } else if (srv.authTokenSourceFile) {
      L.push('auth.method = "token"');
      if (scopes.length) L.push("auth.additionalScopes = " + tArr(scopes));
      L.push('auth.tokenSource.type = "file"');
      L.push("auth.tokenSource.file.path = " + tq(String(srv.authTokenSourceFile).trim()));
    } else if (srv.authToken) {
      L.push('auth.method = "token"');
      if (scopes.length) L.push("auth.additionalScopes = " + tArr(scopes));
      L.push("auth.token = " + tq(srv.authToken));
    }
    const extra = String(srv.extraToml || "").trim();
    if (extra) L.push("", "# Custom full-parameter TOML", extra);
    if (String(srv.allowPorts || "").trim() && !/^\s*allowPorts\s*=/m.test(extra) && !/\[\[\s*allowPorts\s*\]\]/.test(extra)) {
      String(srv.allowPorts).split(",").forEach((part) => {
        const p = part.trim();
        if (!p) return;
        const dash = p.indexOf("-");
        if (dash > 0) {
          const a = parseInt(p.slice(0, dash), 10);
          const b = parseInt(p.slice(dash + 1), 10);
          if (a > 0 && b >= a) L.push("", "[[allowPorts]]", a === b ? "single = " + a : "start = " + a + "\nend = " + b);
        } else {
          const n = parseInt(p, 10);
          if (n > 0) L.push("", "[[allowPorts]]", "single = " + n);
        }
      });
    }
    (srv.httpPlugins || []).forEach((hp) => {
      if (!hp || !hp.name || !hp.addr) return;
      if (String(hp.name).trim() === "kurumi-dashboard-guard") return;
      L.push("", "[[httpPlugins]]", "name = " + tq(String(hp.name).trim()), "addr = " + tq(String(hp.addr).trim()));
      L.push("path = " + tq(String(hp.path || "/handler").trim()));
      if (hp.ops && hp.ops.length) L.push("ops = " + tArr(hp.ops.map(String)));
      if (hp.tlsVerify) L.push("tlsVerify = true");
    });
    return L.join("\n") + "\n";
  }

  function tomlHighlight(code) {
    return String(code || "").split("\n").map((line) => {
      if (/^\s*#/.test(line)) return '<span class="cm">' + esc(line) + "</span>";
      if (/^\s*\[\[?/.test(line)) return '<span class="sec">' + esc(line) + "</span>";
      const m = line.match(/^(\s*)([A-Za-z0-9_.\-]+)(\s*=\s*)([\s\S]*)$/);
      if (!m) return esc(line);
      const val = m[4];
      const cls = /^"/.test(val) ? "s" : /^(true|false|\d)/.test(val) ? "n" : "";
      return esc(m[1]) + '<span class="k">' + esc(m[2]) + "</span>" + esc(m[3]) +
        (cls ? '<span class="' + cls + '">' + esc(val) + "</span>" : esc(val));
    }).join("\n");
  }
  function gutterHTML(text) {
    const n = String(text || "").split("\n").length;
    let out = "";
    for (let i = 1; i <= n; i++) out += "<div>" + i + "</div>";
    return out;
  }

  /* ------------------------------------------------------------------ *
   * 详情卡
   * ------------------------------------------------------------------ */
  function headHTML(srv) {
    const rt = A.runtime(srv.id) || {};
    const stt = srvStatus(rt);
    const conns = connsOf(srv);
    let cur = 0, inb = 0, outb = 0;
    conns.forEach((c) => { cur += num(c.curConns); inb += num(c.totalInBytes); outb += num(c.totalOutBytes); });
    const dur = rt.running && rt.startedAt ? fmtDur(Date.now() - Date.parse(rt.startedAt)) : "—";
    const addr = (srv.bindAddr || "0.0.0.0") + ":" + (srv.bindPort || 7000);
    const meta = ["运行时长 " + dur, "ID " + srv.id];
    if (rt.pid) meta.push("PID " + rt.pid);
    if (srv.autoStart) meta.push("随软件启动");

    return '<header class="sec-head">' +
        '<span class="ribbon-mark"></span>' +
        "<h2>" + esc(srv.name || "未命名实例") + "</h2>" +
        '<span class="pill ' + stt.c + '">' + esc(stt.t) + "</span>" +
        '<span class="spacer"></span>' +
        '<span class="sec-sub">' + esc(meta.join(" · ")) + "</span>" +
      "</header>" +
      '<dl class="kv">' +
        "<div><dt>监听地址</dt><dd>" + esc(addr) + "</dd></div>" +
        "<div><dt>连接数</dt><dd>" + cur + "</dd></div>" +
        "<div><dt>入站流量</dt><dd>" + esc(fmtBytes(inb)) + "</dd></div>" +
        "<div><dt>出站流量</dt><dd>" + esc(fmtBytes(outb)) + "</dd></div>" +
      "</dl>" +
      (rt.lastError
        ? '<div class="warn-band"><svg class="i"><use href="#i-warn"/></svg><span>' + esc(rt.lastError) + "</span></div>"
        : "") +
      '<div class="hero-actions">' +
        (rt.running
          ? '<button type="button" class="btn btn-ghost" data-act="stop"><svg class="i"><use href="#i-stop"/></svg>停止</button>'
          : '<button type="button" class="btn btn-primary" data-act="start"><svg class="i"><use href="#i-play"/></svg>启动</button>') +
        '<button type="button" class="btn btn-ghost" data-act="restart"><svg class="i"><use href="#i-reload"/></svg>重启</button>' +
        '<button type="button" class="btn btn-ghost" data-act="save"><svg class="i"><use href="#i-save"/></svg>保存参数</button>' +
        '<button type="button" class="btn btn-ghost" data-act="duplicate"><svg class="i"><use href="#i-copy"/></svg>复制副本</button>' +
        '<button type="button" class="btn btn-danger" data-act="delete"><svg class="i"><use href="#i-trash"/></svg>删除</button>' +
      "</div>";
  }

  /* ------------------------------------------------------------------ *
   * 子标签
   * ------------------------------------------------------------------ */
  function subnavHTML(srv) {
    return TABS.map(function (t) {
      const on = st.tab === t[0];
      const count = t[0] === "board" && connsOf(srv).length ? ' <span class="badge-soft">' + connsOf(srv).length + "</span>" : "";
      return '<button type="button" class="sbtn' + (on ? " on" : "") + '" data-tab="' + t[0] + '" role="tab" aria-selected="' + on + '">' + esc(t[1]) + count + "</button>";
    }).join("");
  }

  /* ------------------------------------------------------------------ *
   * 参数配置 + TOML
   * ------------------------------------------------------------------ */
  function paramsHTML(srv) {
    const toml = st.tomlEdit != null ? st.tomlEdit : renderServerTOML(srv);
    const preview = renderServerTOML(srv);
    const lines = String(preview).split("\n").length - 1;
    return '<section class="panel-card board" data-allparams>' +
        '<header class="sec-head"><span class="ribbon-mark"></span><h2>参数配置</h2>' +
          '<span class="spacer"></span><span class="sec-sub">改完点保存写入草稿；运行中的实例会平滑重启</span></header>' +
        '<div data-p-form>' + A.renderFields(FIELDS, srv) + "</div>" +
        '<div data-p-extra>' +
          '<p class="form-group">鉴权附加作用域（auth.additionalScopes）</p>' +
          '<div class="p-scopes">' +
            scopeHTML("HeartBeats", srv) + scopeHTML("NewWorkConns", srv) +
          "</div>" +
          '<p class="form-group">HTTP 插件（[[httpPlugins]]）</p>' +
          '<div data-p-plugins>' + pluginRowsHTML(srv) + "</div>" +
          '<div class="p-btnrow"><button type="button" class="btn btn-tiny" data-p-plugin-add>+ 添加插件</button></div>' +
        "</div>" +
        '<div class="p-btnrow p-gap">' +
          '<button type="button" class="btn btn-primary" data-p-save><svg class="i"><use href="#i-save"/></svg>保存参数</button>' +
          '<button type="button" class="btn btn-ghost" data-p-reset><svg class="i"><use href="#i-reload"/></svg>还原为已保存</button>' +
          '<span class="p-dim" data-p-dirty></span>' +
        "</div>" +
      "</section>" +
      '<section class="panel-card board" data-p-tomlcard>' +
        '<header class="sec-head"><span class="ribbon-mark"></span><h2>TOML 双向编辑</h2>' +
          '<span class="spacer"></span><span class="sec-sub">左：当前渲染结果（只读）· 右：可编辑 frps.toml</span></header>' +
        '<div class="p-two">' +
          '<div class="toml">' +
            '<div class="toml-head"><span class="fd"></span><b>frps.toml</b><span class="cnt">' + lines + " 行</span>" +
              '<span class="spacer"></span><span class="p-dim">由表单参数生成</span></div>' +
            '<div class="toml-body">' +
              '<div class="gutter" data-p-pregutter>' + gutterHTML(preview) + "</div>" +
              '<pre class="toml-preview" data-p-tomlpre>' + tomlHighlight(preview) + "</pre>" +
            "</div>" +
            '<div class="toml-foot"><span>预览不含仅运行时注入的 webServer 段与密钥环境变量</span></div>' +
          "</div>" +
          '<div class="toml">' +
            '<div class="toml-head"><span class="fd"></span><b>编辑 frps.toml</b>' +
              '<span class="spacer"></span><span class="p-dim" data-p-tomlstate>未修改</span></div>' +
            '<div class="toml-body">' +
              '<div class="gutter" data-p-tomlgutter>' + gutterHTML(toml) + "</div>" +
              '<textarea class="p-toml-ta" data-p-toml id="pFrpsToml" spellcheck="false" autocomplete="off" placeholder="# 在这里直接写官方 frps TOML">' + esc(toml) + "</textarea>" +
            "</div>" +
            '<div class="toml-foot p-wrap">' +
              '<button type="button" class="btn btn-tiny" data-p-tomlsave title="保存并让运行中的实例平滑重启"><svg class="i"><use href="#i-save"/></svg>保存 TOML</button>' +
              '<button type="button" class="btn btn-tiny" data-p-tomlregen title="丢弃编辑，按表单参数重新生成"><svg class="i"><use href="#i-reload"/></svg>重新生成</button>' +
              '<button type="button" class="btn btn-tiny" data-p-tomlfile title="读取本机 .toml 文件到上面的编辑器"><svg class="i"><use href="#i-folder"/></svg>读取文件</button>' +
              '<button type="button" class="btn btn-tiny" data-p-tomlnew title="用这段 TOML 创建新实例"><svg class="i"><use href="#i-plus"/></svg>新建实例</button>' +
              '<input type="file" accept=".toml,text/plain" data-p-file hidden />' +
            "</div>" +
          "</div>" +
        "</div>" +
      "</section>";
  }

  /* ------------------------------------------------------------------ *
   * 连接看板
   * ------------------------------------------------------------------ */
  function thHTML(key, label, isNum) {
    const active = st.sortKey === key;
    const arrow = active ? (st.sortDir > 0 ? "▲" : "▼") : "↕";
    return '<th scope="col"' + (isNum ? ' class="num-col"' : "") + '><button type="button" class="sort" data-sort="' + key + '" aria-label="按' + esc(label) + '排序">' +
      esc(label) + '<span class="arw">' + arrow + "</span></button></th>";
  }
  function sortVal(item, key) {
    if (key === "speed") return num(item.speedInBps) + num(item.speedOutBps);
    if (key === "curConns") return num(item.curConns);
    if (key === "totalInBytes") return num(item.totalInBytes);
    if (key === "totalOutBytes") return num(item.totalOutBytes);
    return String(item[key] == null ? "" : item[key]);
  }
  function filterConns(list) {
    const q = st.filter.trim().toLowerCase();
    return list.filter(function (c) {
      if (st.filterStatus && String(c.status || "") !== st.filterStatus) return false;
      if (!q) return true;
      return [c.proxyName, c.proxyType, c.status, c.note, c.blockReason].join(" ").toLowerCase().indexOf(q) >= 0;
    }).sort(function (a, b) {
      const av = sortVal(a, st.sortKey), bv = sortVal(b, st.sortKey);
      if (typeof av === "number" && typeof bv === "number") return (av - bv) * st.sortDir;
      return String(av).localeCompare(String(bv), "zh-Hans-CN") * st.sortDir;
    });
  }
  function connRowHTML(c) {
    const stt = CONN_ST[c.status] || { t: c.status || "未知", c: "off" };
    const pol = [];
    if (num(c.trafficLimitMB) > 0) pol.push("限流 " + c.trafficLimitMB + " MB");
    if (num(c.speedLimitKBps) > 0) pol.push("限速 " + c.speedLimitKBps + " KB/s");
    if (c.expiresAt) pol.push("限时至 " + fmtTime(c.expiresAt));
    if (c.enabled === false) pol.push("已关停");
    const speed = num(c.speedInBps) + num(c.speedOutBps);
    return '<tr data-conn="' + esc(c.proxyName) + '">' +
      "<td><span class=\"nm\">" + esc(c.proxyName) + "</span>" + (c.note ? '<span class="p-sub">' + esc(c.note) + "</span>" : "") + "</td>" +
      '<td><span class="proto">' + esc(String(c.proxyType || "-").toUpperCase()) + "</span></td>" +
      '<td><span class="pill ' + stt.c + '">' + esc(stt.t) + "</span>" +
        (c.blockReason ? '<span class="p-sub">' + esc(c.blockReason) + "</span>" : "") +
        (pol.length ? '<span class="p-sub">' + esc(pol.join(" · ")) + "</span>" : "") + "</td>" +
      '<td class="num-col">' + num(c.curConns) + "</td>" +
      '<td class="num-col">' + esc(fmtBytes(num(c.totalInBytes))) + "</td>" +
      '<td class="num-col">' + esc(fmtBytes(num(c.totalOutBytes))) + "</td>" +
      '<td class="num-col">' + esc(fmtBytes(speed)) + "/s</td>" +
      '<td class="p-btnrow">' +
        '<button type="button" class="btn btn-tiny" data-conn-toggle="' + esc(c.proxyName) + '">' + (c.enabled === false ? "放行" : "阻断") + "</button>" +
        '<button type="button" class="btn btn-tiny" data-conn-policy="' + esc(c.proxyName) + '">限流</button>' +
      "</td>" +
    "</tr>";
  }
  function remoteRowHTML(rc, srv) {
    const ago = rc.lastPingAt ? (Date.now() - Date.parse(rc.lastPingAt)) / 1000 : NaN;
    const online = rc.online !== false;
    const lat = !isFinite(ago) ? "—" : ago < 1 ? "<1 s" : Math.round(ago) + " s";
    const host = rc.hostname || "—";
    const plat = [rc.os, rc.arch].filter(Boolean).join("/");
    const ver = [rc.appVersion ? "v" + rc.appVersion : "", rc.frpVersion ? "frp " + rc.frpVersion : ""].filter(Boolean).join(" · ");
    const run = rc.runId || "";
    return '<tr data-remote-row="' + esc(rc.clientId) + '" data-run-id="' + esc(run) + '">' +
      "<td><span class=\"nm\">" + esc(rc.clientName || rc.clientId) + "</span>" + (ver ? '<span class="p-sub">' + esc(ver) + "</span>" : "") + "</td>" +
      "<td>" + esc(host) + (plat ? ' <span class="p-dim">' + esc(plat) + "</span>" : "") + "</td>" +
      "<td>" + esc(rc.remoteAddr || "—") + "</td>" +
      '<td><span class="pill ' + (online ? "ok" : "off") + '">' + (online ? "在线" : "离线") + "</span></td>" +
      '<td class="num-col" title="由最近一次心跳推算">' + esc(lat) + "</td>" +
      '<td><button type="button" class="btn btn-tiny" data-remote-go="' + esc(rc.clientId) + '" data-run-id="' + esc(run) + '">进入远控</button></td>' +
    "</tr>";
  }
  function boardHTML(srv) {
    const all = connsOf(srv);
    const list = filterConns(all);
    const statusOpts = [["", "全部状态"], ["online", "在线"], ["blocked", "已阻断"], ["offline", "离线"]]
      .map(function (o) {
        return '<option value="' + o[0] + '"' + (st.filterStatus === o[0] ? " selected" : "") + ">" + o[1] + "</option>";
      }).join("");

    const connCard = '<section class="panel-card board">' +
        '<header class="sec-head"><span class="ribbon-mark"></span><h2>连接看板</h2>' +
          '<span class="spacer"></span><span class="sec-sub">共 ' + all.length + " 条 · 显示 " + list.length + " 条</span></header>" +
        (all.length === 0
          ? emptyBox("暂无活跃或已登记的隧道", "客户端在这台服务端上建立隧道后会自动出现在这里；可在此查看流量、开关连接、限流限速与限时。")
          : '<div class="p-toolbar">' +
              '<label class="search"><svg class="i"><use href="#i-search"/></svg>' +
                '<input type="search" id="pConnFilter" placeholder="筛选隧道 / 协议 / 状态" value="' + esc(st.filter) + '" /></label>' +
              '<select class="input" id="pConnStatus">' + statusOpts + "</select>" +
              '<span class="p-dim">点表头排序</span>' +
            "</div>" +
            '<div class="tbl-scroll"><table class="tbl">' +
              "<thead><tr>" +
                thHTML("proxyName", "隧道") + thHTML("proxyType", "协议") + thHTML("status", "状态") +
                thHTML("curConns", "连接数", true) + thHTML("totalInBytes", "入站", true) +
                thHTML("totalOutBytes", "出站", true) + thHTML("speed", "速率", true) +
                "<th scope=\"col\">操作</th>" +
              "</tr></thead>" +
              "<tbody>" + list.map(connRowHTML).join("") + "</tbody>" +
            "</table></div>") +
      "</section>";

    const remotes = remotesOf(srv);
    const remoteCard = '<section class="panel-card board">' +
        '<header class="sec-head"><span class="ribbon-mark"></span><h2>接入客户端远控</h2>' +
          '<span class="spacer"></span><span class="sec-sub">通过这台服务端的连接直接远控对端 frpc</span></header>' +
        (remotes.length === 0
          ? emptyBox("当前没有客户端接入", "客户端登录这台服务端并开启远控后会出现在这里，点进去就能改对端配置。")
          : '<div class="tbl-scroll"><table class="tbl"><thead><tr>' +
              "<th scope=\"col\">客户端</th><th scope=\"col\">主机</th><th scope=\"col\">来源</th>" +
              "<th scope=\"col\">在线</th><th scope=\"col\" class=\"num-col\" title=\"由最近一次心跳推算\">延迟</th>" +
              "<th scope=\"col\">操作</th></tr></thead><tbody>" +
              remotes.map(function (rc) { return remoteRowHTML(rc, srv); }).join("") +
            "</tbody></table></div>") +
      "</section>";
    return connCard + remoteCard;
  }

  /* ------------------------------------------------------------------ *
   * 实时日志
   * ------------------------------------------------------------------ */
  function logLineHTML(raw) {
    let s = String(raw == null ? "" : raw);
    let time = "";
    // 运行时日志缓冲给每行加了 "HH:MM:SS " 前缀
    let m = s.match(/^(\d{2}:\d{2}:\d{2})\s+([\s\S]*)$/);
    if (m) { time = m[1]; s = m[2]; }
    // 官方 frp 行首自带时间戳，去掉避免与左侧时间重复
    const dm = s.match(/^\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:\.\d+)?\s+([\s\S]*)$/);
    if (dm) s = dm[1];
    let lv = "";
    const lm = s.match(/^\[([A-Za-z])\]\s*([\s\S]*)$/);
    if (lm) { lv = lm[1].toUpperCase(); s = lm[2]; }
    const cls = lv === "E" || lv === "F" ? "err" : lv === "W" ? "warn" : lv ? "info" : "";
    return '<div class="log ' + cls + '">' +
      (time ? "<time>" + esc(time) + "</time>" : "") +
      (lv ? '<span class="lv">' + esc(lv) + "</span>" : "") +
      "<p>" + esc(s) + "</p></div>";
  }
  function logsHTML(srv) {
    return '<section class="panel-card board">' +
        '<header class="sec-head"><span class="ribbon-mark"></span><h2>实时日志</h2>' +
          '<span class="spacer"></span><span class="p-dim" data-p-logstate></span></header>' +
        '<div class="logs p-logbox" data-p-logbox></div>' +
        '<div class="logs-foot">' +
          '<span data-p-logcount>0 行</span><span>· 最多保留 ' + LOG_MAX + " 行</span>" +
          '<span class="spacer"></span>' +
          '<button type="button" class="btn btn-tiny" data-log="pause">暂停</button>' +
          '<button type="button" class="btn btn-tiny" data-log="clear">清空</button>' +
          '<button type="button" class="btn btn-tiny" data-log="copy"><svg class="i"><use href="#i-copy"/></svg>复制</button>' +
          '<button type="button" class="btn btn-tiny" data-log="bottom">跳到最新</button>' +
        "</div>" +
      "</section>";
  }
  function updateLogFoot() {
    const pane = document.getElementById("paneFrps");
    if (!pane) return;
    const cnt = pane.querySelector("[data-p-logcount]");
    if (cnt) cnt.textContent = st.logLines.length + " 行" + (st.logPaused ? "（已暂停）" : "");
    const state = pane.querySelector("[data-p-logstate]");
    if (state) state.textContent = st.logPaused ? "已暂停" : st.logES ? "LIVE · SSE 推送中" : "未连接";
    const pause = pane.querySelector('[data-log="pause"]');
    if (pause) pause.textContent = st.logPaused ? "继续" : "暂停";
  }
  function paintLogs(force) {
    const pane = document.getElementById("paneFrps");
    if (!pane) return;
    const box = pane.querySelector("[data-p-logbox]");
    if (!box) return;
    updateLogFoot();
    if (!force && st.logPaused) return;
    if (!force && st.logPainted === st.logLines.length) return;
    const atBottom = box.scrollTop + box.clientHeight >= box.scrollHeight - 12;
    box.innerHTML = st.logLines.length
      ? st.logLines.map(logLineHTML).join("")
      : '<div class="empty"><p class="empty-t">暂无日志</p><p class="empty-s">启动这个实例后，frps 的实时输出会流到这里。</p></div>';
    st.logPainted = st.logLines.length;
    if (atBottom || force) box.scrollTop = box.scrollHeight;
  }
  function schedulePaint() {
    if (st.paintTimer) return;
    st.paintTimer = setTimeout(function () {
      st.paintTimer = null;
      if (!st.logPaused) paintLogs(false);
      else updateLogFoot();
    }, 150);
  }
  function pushLog(line) {
    st.logLines.push(String(line));
    if (st.logLines.length > LOG_MAX) st.logLines.splice(0, st.logLines.length - LOG_MAX);
    schedulePaint();
  }
  function stopStream() {
    if (st.logES) { try { st.logES.close(); } catch (e) { /* ignore */ } }
    st.logES = null;
    st.logId = "";
  }
  function ensureStream(id) {
    if (st.logES && st.logId === id) return;
    stopStream();
    st.logId = id;
    st.logLines = [];
    st.logPainted = -1;
    A.api.get("/api/logs?id=" + encodeURIComponent(id)).then(function (res) {
      if (st.logId !== id || !res || !Array.isArray(res.lines)) return;
      st.logLines = res.lines.slice(-LOG_MAX);
      paintLogs(true);
    }).catch(function () { /* 日志读不到不影响面板 */ });

    let es;
    try { es = new EventSource("/api/logs/stream?id=" + encodeURIComponent(id)); } catch (e) { es = null; }
    if (!es) return;
    st.logES = es;
    es.onopen = function () {
      if (st.logId !== id) return;
      // 服务端在流建立后会重放历史，这里清空避免与 /api/logs 首屏重复。
      st.logLines = [];
      st.logPainted = -1;
      paintLogs(true);
    };
    es.onmessage = function (ev) {
      if (st.logId !== id) return;
      pushLog(ev.data);
    };
    es.onerror = function () { updateLogFoot(); };
  }

  /* ------------------------------------------------------------------ *
   * 右栏参数卡（frps 视图下接管 core 的默认参数卡）
   * ------------------------------------------------------------------ */
  function sideHTML(srv) {
    const rt = A.runtime(srv.id) || {};
    const stt = srvStatus(rt);
    const conns = connsOf(srv);
    let cur = 0, inb = 0, outb = 0;
    conns.forEach(function (c) { cur += num(c.curConns); inb += num(c.totalInBytes); outb += num(c.totalOutBytes); });
    const dur = rt.running && rt.startedAt ? fmtDur(Date.now() - Date.parse(rt.startedAt)) : "—";
    const items = [
      ["监听", (srv.bindAddr || "0.0.0.0") + ":" + (srv.bindPort || 7000), true],
      ["连接数", String(cur), false],
      ["鉴权", srv.authMethod || "token", false],
      ["入站", fmtBytes(inb), false],
      ["出站", fmtBytes(outb), false],
      ["白名单", srv.allowPorts || "全部", true],
    ];
    return '<div class="list-head"><h2>服务端参数</h2><span class="pill ' + stt.c + '">' + esc(stt.t) + "</span></div>" +
      '<div class="kv p-side-kv">' +
        items.map(function (kv) {
          return '<div' + (kv[2] ? ' class="p-wide"' : "") + "><span>" + esc(kv[0]) + "</span><b>" + esc(kv[1]) + "</b></div>";
        }).join("") +
      "</div>" +
      (rt.lastError ? '<div class="warn-band">' + esc(rt.lastError) + "</div>" : "") +
      '<div class="side-actions">' +
        '<button type="button" class="btn btn-tiny btn-ghost" data-side="params"><svg class="i"><use href="#i-gear"/></svg>全部参数</button>' +
        '<button type="button" class="btn btn-tiny btn-ghost" data-side="logs"><svg class="i"><use href="#i-logout"/></svg>实时日志</button>' +
      "</div>" +
      '<p class="side-foot">frps 运行时长 ' + esc(dur) + " · " + conns.length + " 条隧道</p>";
  }
  function renderSidePane(srv) {
    if (!A.setSide) return;
    A.setSide(sideHTML(srv));
    const side = document.getElementById("sidePane");
    if (!side) return;
    $$("[data-side]", side).forEach(function (b) {
      b.onclick = function () {
        setTab(b.dataset.side);
        if (b.dataset.side === "params") {
          const el = document.querySelector("#paneFrps [data-allparams]");
          if (el && el.scrollIntoView) el.scrollIntoView({ block: "start", behavior: "smooth" });
        }
      };
    });
  }

  /* ------------------------------------------------------------------ *
   * 详情卡动作
   * ------------------------------------------------------------------ */
  function runBtn(btn, fn) {
    if (!btn || btn.disabled) return Promise.resolve();
    btn.disabled = true;
    return Promise.resolve()
      .then(fn)
      .catch(function (e) { A.toast((e && e.message) || "操作失败", "err"); })
      .then(function () { btn.disabled = false; });
  }
  async function headAct(act, srv) {
    if (act === "start" || act === "stop" || act === "restart") {
      await A.api.post("/api/servers/control", { id: srv.id, action: act });
      A.toast(act === "start" ? "已启动实例" : act === "stop" ? "已停止实例" : "已重启实例");
      await A.refresh(true);
      return;
    }
    if (act === "save") {
      setTab("params");
      const r = document.getElementById("paneFrps");
      const b = r && r.querySelector("[data-p-save]");
      if (b) await runBtn(b, function () { return saveParams(srv); });
      return;
    }
    if (act === "duplicate") {
      const res = await A.api.post("/api/servers/duplicate", { id: srv.id });
      A.toast("已创建副本");
      await A.refresh(true);
      if (res && res.id) {
        A.state.selectedSrv = res.id;
        st.force = true;
        A.rerender();
      }
      return;
    }
    if (act === "delete") {
      A.confirmDialog(
        "删除服务端实例",
        "确定删除「" + (srv.name || srv.id) + "」？该实例的监听参数、TOML 与连接管控策略会一起删除，操作不可恢复。",
        "删除实例",
        async function () {
          await A.api.post("/api/servers/delete", { id: srv.id });
          A.toast("已删除实例");
          if (A.state.selectedSrv === srv.id) A.state.selectedSrv = "";
          await A.refresh(true);
          st.force = true;
          A.rerender();
        }
      );
    }
  }

  /* ------------------------------------------------------------------ *
   * 参数保存与校验
   * ------------------------------------------------------------------ */
  function clearErrors(form) {
    $$(".is-err", form).forEach(function (w) {
      w.classList.remove("is-err");
      const e = w.querySelector(".err");
      if (e) e.remove();
    });
  }
  function fieldError(form, key, msg) {
    const el = form.querySelector('[data-key="' + key + '"]');
    if (!el) return;
    const wrap = el.closest(".field") || el.closest(".sw-row") || el.parentElement;
    if (!wrap) return;
    wrap.classList.add("is-err");
    let e = wrap.querySelector(".err");
    if (!e) { e = document.createElement("em"); e.className = "err"; wrap.appendChild(e); }
    e.textContent = msg;
  }
  const PORT_FIELDS = [
    { key: "bindPort", label: "主监听端口", required: true },
    { key: "kcpBindPort", label: "KCP 端口" },
    { key: "quicBindPort", label: "QUIC 端口" },
    { key: "vhostHTTPPort", label: "HTTP 虚拟主机端口" },
    { key: "vhostHTTPSPort", label: "HTTPS 虚拟主机端口" },
    { key: "tcpmuxHTTPConnectPort", label: "TCPMux HTTP CONNECT 端口" },
    { key: "sshGatewayBindPort", label: "SSH 网关端口" },
  ];
  function validateServer(v) {
    const errs = [];
    if (!String(v.name == null ? "" : v.name).trim()) errs.push({ key: "name", msg: "实例名称不能为空" });
    PORT_FIELDS.forEach(function (p) {
      const n = num(v[p.key]);
      if (!n) {
        if (p.required) errs.push({ key: p.key, msg: p.label + "必填，取值 1~65535" });
        return;
      }
      if (!Number.isInteger(n) || n < 1 || n > 65535) errs.push({ key: p.key, msg: p.label + "需为 1~65535 之间的整数" });
    });
    ["maxPortsPerClient", "maxPoolCount", "userConnTimeout", "udpPacketSize", "logMaxDays"].forEach(function (k) {
      const raw = v[k];
      if (raw === "" || raw == null) return;
      const n = num(raw);
      if (!Number.isInteger(n) || n < 0) {
        const f = FIELDS.find(function (x) { return x.key === k; });
        errs.push({ key: k, msg: (f ? f.label : k) + "需为非负整数" });
      }
    });
    const allow = String(v.allowPorts == null ? "" : v.allowPorts).trim();
    if (allow && !/^[0-9,\-\s]+$/.test(allow)) errs.push({ key: "allowPorts", msg: "格式形如 2000-3000,3001（逗号分隔端口或区间）" });
    if (String(v.authMethod) === "oidc" && !String(v.oidcIssuer || "").trim()) errs.push({ key: "oidcIssuer", msg: "鉴权方式为 OIDC 时必须填写 Issuer" });
    return errs;
  }
  async function saveParams(srv) {
    const pane = document.getElementById("paneFrps");
    if (!pane) return;
    const form = pane.querySelector("[data-p-form]");
    if (!form) { A.toast("参数表单还没渲染好，请切到「参数配置」", "err"); return; }
    clearErrors(form);
    const values = A.collectFields(form, FIELDS);
    const extra = pane.querySelector("[data-p-extra]");
    if (extra) {
      values.authAdditionalScopes = $$("[data-p-scope]", extra).filter(function (x) { return x.checked; }).map(function (x) { return x.dataset.pScope; });
      values.httpPlugins = readPluginRows(extra);
    }
    const cur = A.state.servers.find(function (x) { return x.id === srv.id; }) || srv;
    // 布尔字段在存储里是「未设置」时，不要把未勾选误解成显式 false（tcpMux / detailedErrorsToClient 官方默认 true）。
    FIELDS.forEach(function (f) {
      if (f.type !== "bool") return;
      if ((cur[f.key] === undefined || cur[f.key] === null) && values[f.key] === false) delete values[f.key];
    });
    const errs = validateServer(Object.assign({}, cur, values));
    if (errs.length) {
      errs.forEach(function (e) { fieldError(form, e.key, e.msg); });
      const first = form.querySelector(".is-err [data-key], .is-err input, .is-err select, .is-err textarea");
      if (first) {
        if (first.scrollIntoView) first.scrollIntoView({ block: "center", behavior: "smooth" });
        if (first.focus) first.focus({ preventScroll: true });
      }
      A.toast(errs[0].msg, "err");
      return;
    }
    const payload = Object.assign({}, cur, values);
    payload.id = cur.id; // 保留实例 id；connPolicies / httpPlugins 等未展示字段由 cur 带过来
    await A.api.post("/api/servers/save", payload);
    st.dirty = false;
    A.toast("服务端参数已保存");
    await A.refresh(true);
  }

  /* ------------------------------------------------------------------ *
   * TOML 保存 / 新建
   * ------------------------------------------------------------------ */
  async function saveToml(srv) {
    const pane = document.getElementById("paneFrps");
    const ta = pane && pane.querySelector("[data-p-toml]");
    if (!ta) return;
    const toml = ta.value;
    if (!String(toml || "").trim()) { A.toast("TOML 内容为空", "err"); return; }
    const res = await A.api.post("/api/servers/save-toml", { id: srv.id, toml: toml });
    st.dirty = false;
    st.tomlEdit = null;
    A.toast("TOML 已保存并生效");
    await A.refresh(true);
    const pane2 = document.getElementById("paneFrps");
    const ta2 = pane2 && pane2.querySelector("[data-p-toml]");
    if (ta2 && res && typeof res.toml === "string") {
      ta2.value = res.toml;
      syncGutter(pane2, ta2);
    }
  }
  async function createFromToml() {
    const pane = document.getElementById("paneFrps");
    const ta = pane && pane.querySelector("[data-p-toml]");
    if (!ta) return;
    const toml = String(ta.value || "").trim();
    if (!toml) { A.toast("TOML 内容为空", "err"); return; }
    const parsed = await A.api.post("/api/toml/parse", { kind: "frps", toml: toml });
    const srv = parsed && parsed.server;
    if (!srv) throw new Error("TOML 解析结果为空");
    srv.name = String(srv.name || "").trim() || "导入的服务端 " + (A.state.servers.length + 1);
    srv.id = "";
    const saved = await A.api.post("/api/servers/save", srv);
    A.toast("已从 TOML 新建服务端实例");
    await A.refresh(true);
    if (saved && saved.id) {
      A.state.selectedSrv = saved.id;
      st.force = true;
      A.rerender();
    }
  }
  function syncGutter(pane, ta) {
    if (!pane || !ta) return;
    const g = pane.querySelector("[data-p-tomlgutter]");
    if (!g) return;
    const n = String(ta.value || "").split("\n").length;
    if (g.childElementCount !== n) g.innerHTML = gutterHTML(ta.value);
    g.scrollTop = ta.scrollTop;
  }

  /* ------------------------------------------------------------------ *
   * 连接管控
   * ------------------------------------------------------------------ */
  function findConn(srv, name) {
    return connsOf(srv).find(function (c) { return c.proxyName === name; }) || null;
  }
  async function postPolicy(srv, item, patch) {
    const body = {
      serverId: srv.id,
      proxyName: item.proxyName,
      enabled: item.enabled !== false,
      trafficLimitMB: num(item.trafficLimitMB),
      speedLimitKBps: num(item.speedLimitKBps),
      expiresAt: item.expiresAt || "",
      note: item.note || "",
    };
    Object.assign(body, patch || {});
    await A.api.post("/api/servers/conn-policy", body);
    await A.refresh(true);
    // 后端每 3 秒从 frps admin API 采样一次隧道状态，这里补一次刷新让看板尽快跟上。
    setTimeout(function () { A.refresh(true).catch(function () { /* ignore */ }); }, 3400);
  }
  function openPolicyModal(srv, item) {
    const body = '<p class="hint">关闭开关、设置到期时间或流量配额后，服务端插件会立即拦截新建连接与重连；硬性限速请在客户端隧道里设置 bandwidthLimit。</p>' +
      '<div class="form-grid">' +
        '<label class="field"><span>流量配额上限（MB）</span><input class="input" id="pPolTraffic" type="number" min="0" step="1" value="' + num(item.trafficLimitMB) + '" /><em class="hint">0 为不限配额</em></label>' +
        '<label class="field"><span>限速阈值（KB/s）</span><input class="input" id="pPolSpeed" type="number" min="0" step="1" value="' + num(item.speedLimitKBps) + '" /><em class="hint">0 为不限速</em></label>' +
        '<label class="field"><span>到期自动阻断</span><input class="input" id="pPolExpires" type="datetime-local" value="' + esc(isoToLocalInput(item.expiresAt)) + '" /><em class="hint">留空表示长期有效</em></label>' +
        '<label class="field"><span>策略备注</span><input class="input" id="pPolNote" type="text" value="' + esc(item.note || "") + '" placeholder="如：临时远程协助" /></label>' +
      "</div>" +
      '<label class="sw-row"><span>允许该隧道转发（总开关）</span><input type="checkbox" class="sw" id="pPolEnabled"' + (item.enabled !== false ? " checked" : "") + " /><i class=\"sw-ui\"></i></label>" +
      '<label class="sw-row"><span>同时清零历史累计流量</span><input type="checkbox" class="sw" id="pPolReset" /><i class="sw-ui"></i></label>';
    const foot = '<button type="button" class="btn btn-ghost" data-close>取消</button><span class="spacer"></span>' +
      '<button type="button" class="btn btn-primary" id="pPolSave">保存策略</button>';
    A.openModal({ title: "连接管控 · " + item.proxyName, body: body, foot: foot, width: "560px" });
    const save = document.getElementById("pPolSave");
    if (!save) return;
    save.onclick = function () {
      runBtn(save, async function () {
        const dt = document.getElementById("pPolExpires").value.trim();
        const iso = dt ? new Date(dt).toISOString() : "";
        await postPolicy(srv, item, {
          enabled: document.getElementById("pPolEnabled").checked,
          trafficLimitMB: Math.max(0, parseInt(document.getElementById("pPolTraffic").value, 10) || 0),
          speedLimitKBps: Math.max(0, parseInt(document.getElementById("pPolSpeed").value, 10) || 0),
          expiresAt: iso,
          note: document.getElementById("pPolNote").value.trim(),
          resetTraffic: document.getElementById("pPolReset").checked,
        });
        A.closeModal();
        A.toast("连接策略已更新");
      });
    };
  }
  function openRemote(serverId, clientId, runId) {
    A.state.remoteTarget = { serverId: serverId, clientId: clientId, runId: runId || "" };
    if (A.state.view !== "topology") A.setView("topology");
    else A.rerender();
    A.toast("已切到「远控与 P2P」：" + clientId);
  }

  /* ------------------------------------------------------------------ *
   * 事件绑定
   * ------------------------------------------------------------------ */
  function wireHead(pane, srv) {
    $$("[data-act]", pane.querySelector("[data-p-head]") || pane).forEach(function (btn) {
      btn.onclick = function () { runBtn(btn, function () { return headAct(btn.dataset.act, srv); }); };
    });
  }
  function wireTabs(pane) {
    $$("[data-tab]", pane).forEach(function (b) {
      b.onclick = function () { setTab(b.dataset.tab); };
    });
  }
  function scopeHTML(scope, srv) {
    const on = (srv.authAdditionalScopes || []).indexOf(scope) >= 0;
    return '<label class="sw-row"><span>' + esc(scope) + "：" + (scope === "HeartBeats" ? "客户端上报心跳" : "新工作连接") + "</span>" +
      '<input type="checkbox" data-p-scope="' + scope + '"' + (on ? " checked" : "") + "></label>";
  }
  function pluginRowHTML(hp, idx) {
    hp = hp || {};
    const v = function (k) { return esc(hp[k] == null ? "" : hp[k]); };
    return '<div class="p-plugin-row">' +
      '<input class="input" data-p-plugin-field="name" placeholder="插件名" value="' + v("name") + '" aria-label="插件名 ' + (idx + 1) + '">' +
      '<input class="input" data-p-plugin-field="addr" placeholder="http://127.0.0.1:9000" value="' + v("addr") + '" aria-label="插件地址">' +
      '<input class="input" data-p-plugin-field="path" placeholder="/handler" value="' + v("path") + '" aria-label="插件路径">' +
      '<input class="input" data-p-plugin-field="ops" placeholder="Login,NewProxy" value="' + esc((hp.ops || []).join(",")) + '" aria-label="触发操作">' +
      '<label class="p-plugin-tls"><input type="checkbox" data-p-plugin-field="tlsVerify"' + (hp.tlsVerify ? " checked" : "") + "> TLS 校验</label>" +
      '<button type="button" class="btn btn-tiny btn-danger" data-p-plugin-del aria-label="删除插件">×</button>' +
      "</div>";
  }
  function pluginRowsHTML(srv) {
    const list = srv.httpPlugins || [];
    if (!list.length) return '<p class="hint">没有自定义 HTTP 插件；内置连接看板插件会自动注入。</p>';
    return list.map(function (hp, i) { return pluginRowHTML(hp, i); }).join("");
  }
  function readPluginRows(extra) {
    return $$(".p-plugin-row", extra).map(function (row) {
      const pick = function (k) { const el = row.querySelector('[data-p-plugin-field="' + k + '"]'); return el ? el.value.trim() : ""; };
      const tlsEl = row.querySelector('[data-p-plugin-field="tlsVerify"]');
      return { name: pick("name"), addr: pick("addr"), path: pick("path") || "/handler", ops: pick("ops").split(/[,\s]+/).filter(Boolean), tlsVerify: !!(tlsEl && tlsEl.checked) };
    }).filter(function (hp) { return hp.name && hp.addr; });
  }
  function draftFromForm(body, srv) {
    const form = body.querySelector("[data-p-form]");
    const extra = body.querySelector("[data-p-extra]");
    const values = form ? A.collectFields(form, FIELDS) : {};
    if (extra) {
      values.authAdditionalScopes = $$("[data-p-scope]", extra).filter(function (x) { return x.checked; }).map(function (x) { return x.dataset.pScope; });
      values.httpPlugins = readPluginRows(extra);
    }
    const cur = A.state.servers.find(function (x) { return x.id === srv.id; }) || srv;
    FIELDS.forEach(function (f) {
      if (f.type !== "bool") return;
      if ((cur[f.key] === undefined || cur[f.key] === null) && values[f.key] === false) delete values[f.key];
    });
    return Object.assign({}, cur, values);
  }
  function scheduleTomlPreview(body, srv) {
    clearTimeout(st.previewTimer);
    st.previewTimer = setTimeout(function () { updateTomlPreview(body, srv); }, 120);
  }
  function updateTomlPreview(body, srv) {
    const pre = body.querySelector("[data-p-tomlpre]");
    if (!pre) return;
    const text = renderServerTOML(draftFromForm(body, srv));
    pre.innerHTML = tomlHighlight(text);
    const g = body.querySelector("[data-p-pregutter]");
    if (g) g.innerHTML = gutterHTML(text);
    const card = body.querySelector("[data-p-tomlcard]");
    const cnt = card && card.querySelector(".cnt");
    if (cnt) cnt.textContent = (text.split("\n").length - 1) + " 行";
  }

  function wireParams(body, srv) {
    const mark = function () { st.dirty = true; refreshDirtyHint(body); scheduleTomlPreview(body, srv); };
    const form = body.querySelector("[data-p-form]");
    if (form) {
      form.addEventListener("input", mark);
      form.addEventListener("change", mark);
    }
    const extraBox = body.querySelector("[data-p-extra]");
    if (extraBox) {
      // 作用域勾选、插件增删/编辑同样属于未保存修改：必须标脏，否则后台轮询会整块重绘冲掉它们。
      extraBox.addEventListener("input", mark);
      extraBox.addEventListener("change", mark);
      const add = extraBox.querySelector("[data-p-plugin-add]");
      if (add) add.onclick = function () {
        const list = extraBox.querySelector("[data-p-plugins]");
        if (list) list.insertAdjacentHTML("beforeend", pluginRowHTML({}, list.children.length));
        mark();
      };
      extraBox.addEventListener("click", function (e) {
        const del = e.target.closest("[data-p-plugin-del]");
        if (!del) return;
        const row = del.closest(".p-plugin-row");
        if (row) row.remove();
        mark();
      });
    }
    const saveBtn = body.querySelector("[data-p-save]");
    if (saveBtn) saveBtn.onclick = function () { runBtn(saveBtn, function () { return saveParams(srv); }); };
    const resetBtn = body.querySelector("[data-p-reset]");
    if (resetBtn) resetBtn.onclick = function () {
      st.dirty = false;
      st.force = true;
      render();
      A.toast("已还原为已保存的参数");
    };
    const ta = body.querySelector("[data-p-toml]");
    if (ta) {
      ta.addEventListener("input", function () {
        st.tomlEdit = ta.value;
        st.dirty = true;
        syncGutter(body, ta);
        const s = body.querySelector("[data-p-tomlstate]");
        if (s) s.textContent = "有未保存的 TOML 修改";
        refreshDirtyHint(body);
      });
      ta.addEventListener("scroll", function () { syncGutter(body, ta); });
    }
    const pre = body.querySelector("[data-p-tomlpre]");
    if (pre) pre.addEventListener("scroll", function () {
      const g = body.querySelector("[data-p-pregutter]");
      if (g) g.scrollTop = pre.scrollTop;
    });
    const saveTomlBtn = body.querySelector("[data-p-tomlsave]");
    if (saveTomlBtn) saveTomlBtn.onclick = function () { runBtn(saveTomlBtn, function () { return saveToml(srv); }); };
    const regenBtn = body.querySelector("[data-p-tomlregen]");
    if (regenBtn) regenBtn.onclick = function () {
      st.tomlEdit = null;
      st.dirty = false;
      st.force = true;
      render();
      A.toast("已按当前参数重新生成 TOML");
    };
    const newBtn = body.querySelector("[data-p-tomlnew]");
    if (newBtn) newBtn.onclick = function () { runBtn(newBtn, createFromToml); };
    const fileBtn = body.querySelector("[data-p-tomlfile]");
    const fileInput = body.querySelector("[data-p-file]");
    if (fileBtn && fileInput) {
      fileBtn.onclick = function () { fileInput.click(); };
      fileInput.onchange = function () {
        const f = fileInput.files && fileInput.files[0];
        if (!f) return;
        const reader = new FileReader();
        reader.onload = function () {
          const text = String(reader.result || "");
          if (ta) { ta.value = text; st.tomlEdit = text; st.dirty = true; syncGutter(body, ta); refreshDirtyHint(body); }
          A.toast("已读取 " + f.name);
        };
        reader.readAsText(f);
      };
    }
    refreshDirtyHint(body);
  }
  function refreshDirtyHint(body) {
    const el = body && body.querySelector("[data-p-dirty]");
    if (!el) return;
    el.textContent = st.dirty ? "有未保存的修改" : "已与已保存参数一致";
    el.className = st.dirty ? "p-dirty" : "p-dim";
  }
  function wireBoard(body, srv) {
    $$("[data-sort]", body).forEach(function (b) {
      b.onclick = function () {
        const k = b.dataset.sort;
        if (st.sortKey === k) st.sortDir = -st.sortDir;
        else { st.sortKey = k; st.sortDir = 1; }
        st.force = true;
        render();
      };
    });
    const filter = body.querySelector("#pConnFilter");
    if (filter) {
      filter.oninput = function () {
        st.filter = filter.value;
        const pane = document.getElementById("paneFrps");
        const keepFocus = document.activeElement === filter;
        st.force = true;
        render();
        if (keepFocus) {
          const f2 = pane && pane.querySelector("#pConnFilter");
          if (f2) { f2.focus(); f2.setSelectionRange(f2.value.length, f2.value.length); }
        }
      };
    }
    const status = body.querySelector("#pConnStatus");
    if (status) {
      status.onchange = function () {
        st.filterStatus = status.value;
        st.force = true;
        render();
      };
    }
    $$("[data-conn-toggle]", body).forEach(function (b) {
      b.onclick = function () {
        runBtn(b, async function () {
          const item = findConn(srv, b.dataset.connToggle);
          if (!item) return;
          await postPolicy(srv, item, { enabled: item.enabled === false });
          A.toast((item.enabled === false ? "已放行 " : "已阻断 ") + item.proxyName);
        });
      };
    });
    $$("[data-conn-policy]", body).forEach(function (b) {
      b.onclick = function () {
        const item = findConn(srv, b.dataset.connPolicy);
        if (item) openPolicyModal(srv, item);
      };
    });
    $$("[data-remote-go]", body).forEach(function (b) {
      b.onclick = function (e) {
        e.stopPropagation();
        openRemote(srv.id, b.dataset.remoteGo, b.dataset.runId);
      };
    });
    $$("[data-remote-row]", body).forEach(function (tr) {
      tr.onclick = function () { openRemote(srv.id, tr.dataset.remoteRow, tr.dataset.runId); };
    });
  }
  function wireLogs(body) {
    $$("[data-log]", body).forEach(function (b) {
      b.onclick = function () {
        const act = b.dataset.log;
        if (act === "pause") {
          st.logPaused = !st.logPaused;
          if (!st.logPaused) paintLogs(true);
          updateLogFoot();
          return;
        }
        if (act === "clear") {
          st.logLines = [];
          st.logPainted = 0;
          paintLogs(true);
          A.toast("日志已清空");
          return;
        }
        if (act === "copy") {
          copyLogs();
          return;
        }
        if (act === "bottom") {
          const box = body.querySelector("[data-p-logbox]");
          if (box) box.scrollTop = box.scrollHeight;
        }
      };
    });
    paintLogs(true);
    updateLogFoot();
  }
  async function copyLogs() {
    const text = st.logLines.join("\n");
    if (!text) { A.toast("当前没有可复制的日志"); return; }
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
      } else {
        const ta = document.createElement("textarea");
        ta.value = text;
        ta.style.position = "fixed";
        ta.style.opacity = "0";
        document.body.appendChild(ta);
        ta.select();
        document.execCommand("copy");
        ta.remove();
      }
      A.toast("已复制 " + st.logLines.length + " 行日志");
    } catch (e) {
      A.toast("复制失败，请手动选择文本", "err");
    }
  }

  /* ------------------------------------------------------------------ *
   * 渲染
   * ------------------------------------------------------------------ */
  function bodyHTML(srv) {
    if (st.tab === "board") return boardHTML(srv);
    if (st.tab === "logs") return logsHTML(srv);
    return paramsHTML(srv);
  }
  function wireBody(pane, srv) {
    const body = pane.querySelector("[data-p-body]");
    if (!body) return;
    if (st.tab === "board") wireBoard(body, srv);
    else if (st.tab === "logs") wireLogs(body);
    else wireParams(body, srv);
  }
  function buildAll(pane, srv) {
    pane.innerHTML =
      '<section class="panel-card board" data-p-frps="1" data-p-head>' + headHTML(srv) + "</section>" +
      '<nav class="subnav" data-p-tabs role="tablist" aria-label="服务端子面板">' + subnavHTML(srv) + "</nav>" +
      '<div class="subpane" data-p-body>' + bodyHTML(srv) + "</div>";
    wireHead(pane, srv);
    wireTabs(pane);
    wireBody(pane, srv);
  }
  function updateDynamic(pane, srv) {
    const head = pane.querySelector("[data-p-head]");
    if (head) { head.innerHTML = headHTML(srv); wireHead(pane, srv); }
    const body = pane.querySelector("[data-p-body]");
    if (!body) { st.force = true; render(); return; }
    if (st.tab === "params") {
      if (!st.dirty && !userTyping(pane)) { body.innerHTML = paramsHTML(srv); wireParams(body, srv); }
      return;
    }
    if (st.tab === "board") {
      if (!userTyping(pane)) { body.innerHTML = boardHTML(srv); wireBoard(body, srv); }
      return;
    }
    paintLogs(false);
  }
  function emptyPanelHTML() {
    return '<section class="panel-card board">' +
        '<header class="sec-head"><span class="ribbon-mark"></span><h2>服务端（frps）</h2>' +
          '<span class="spacer"></span><span class="sec-sub">0 个实例</span></header>' +
        emptyBox("还没有服务端实例", "先在左侧目录新建一个 frps 实例，或在参数面板里用 TOML 导入一份现成配置。", "s_28.webp") +
        '<div class="p-btnrow p-center">' +
          '<button type="button" class="btn btn-primary" data-p-new><svg class="i"><use href="#i-plus"/></svg>新建服务端实例</button>' +
        "</div>" +
      "</section>";
  }
  function setTab(tab, opts) {
    if (!TABS.some(function (t) { return t[0] === tab; })) return;
    if (st.tab === tab) return;
    const go = function () {
      st.tab = tab;
      try { localStorage.setItem(LS_TAB, tab); } catch (e) { /* 隐私模式忽略 */ }
      if (tab !== "logs") stopStream();
      st.force = true;
      render();
    };
    // 未保存守卫：切子标签会重建表单，先确认一次。
    if (st.dirty && !(opts && opts.force)) {
      A.confirmDialog("有未保存的修改", "切换子标签会丢弃参数表单与 TOML 编辑框里还没保存的改动。", "丢弃并切换", go);
      return;
    }
    go();
  }
  function render() {
    const pane = document.getElementById("paneFrps");
    if (!pane) return;
    const srv = currentSrv();
    if (!srv) {
      stopStream();
      st.srvId = "";
      if (st.sig !== "empty" || !pane.querySelector("[data-p-frps]")) {
        pane.innerHTML = emptyPanelHTML();
        const btn = pane.querySelector("[data-p-new]");
        if (btn) btn.onclick = function () { runBtn(btn, function () { return A.createServer(); }); };
        st.sig = "empty";
        st.force = false;
      }
      return;
    }
    if (st.srvId !== srv.id) {
      st.srvId = srv.id;
      st.dirty = false;
      st.tomlEdit = null;
      st.logLines = [];
      st.logPainted = -1;
      stopStream();
      st.force = true;
    }
    const sig = srv.id + "|" + st.tab;
    if (!pane.querySelector("[data-p-frps]") || st.sig !== sig || st.force) {
      buildAll(pane, srv);
      st.sig = sig;
      st.force = false;
    } else {
      updateDynamic(pane, srv);
    }
    if (st.tab === "logs") ensureStream(srv.id);
    else stopStream();
    renderSidePane(srv);
  }

  /* 视图切换后及时关掉 SSE（render 只在 frps 视图里被调用）。 */
  setInterval(function () {
    if (st.logES && (A.state.view !== "frps" || st.tab !== "logs")) stopStream();
  }, 2000);

  A.register("frps", {
    render: render,
    closeStream: stopStream,
    save: function () {
      const srv = currentSrv();
      if (!srv) return;
      const pane = document.getElementById("paneFrps");
      if (!pane) return;
      if (st.tab === "params") {
        const btn = pane.querySelector("[data-p-save]");
        if (btn) { runBtn(btn, function () { return saveParams(srv); }); return; }
        saveParams(srv).catch(function (e) { A.toast(e.message || "保存失败", "err"); });
        return;
      }
      A.toast("切到「参数配置」再保存");
    },
  });
})();
