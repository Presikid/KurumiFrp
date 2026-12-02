/* KurumiFrp 前端核心：状态、API、路由、表单引擎、外壳渲染
 * 设计：d15 三栏工作台。所有功能面板在 js/frps.js 等模块里通过 App.register 注册。
 */
(function () {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const $$ = (sel, root) => Array.from((root || document).querySelectorAll(sel));
  const esc = (s) => String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  const pad2 = (n) => String(n).padStart(2, "0");
  const fmtBytes = (n) => {
    n = Number(n) || 0;
    const u = ["B", "KB", "MB", "GB", "TB"];
    let i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return (i === 0 ? n : n.toFixed(n >= 100 ? 0 : 1)) + " " + u[i];
  };
  const nowClock = () => { const d = new Date(); return pad2(d.getHours()) + ":" + pad2(d.getMinutes()) + ":" + pad2(d.getSeconds()); };
  const uid = (p) => (p || "x") + "-" + Math.random().toString(36).slice(2, 10);

  /* ---------------- API ---------------- */
  async function req(method, path, body) {
    const opt = { method, headers: { "X-Kurumi-Requested-With": "webui" } };
    if (body !== undefined) { opt.headers["Content-Type"] = "application/json"; opt.body = JSON.stringify(body); }
    const res = await fetch(path, opt);
    if (res.status === 401) { enterLogin("登录已过期，请重新登录"); throw new Error("unauthorized"); }
    if (res.status === 304) return { notModified: true };
    const ct = res.headers.get("content-type") || "";
    const data = ct.includes("json") ? await res.json().catch(() => ({})) : await res.text();
    if (!res.ok) {
      const err = new Error((data && data.error) || res.status + " " + res.statusText);
      err.status = res.status;
      throw err;
    }
    return data;
  }
  const api = {
    get: (p) => req("GET", p),
    post: (p, b) => req("POST", p, b || {}),
  };

  /* ---------------- 状态 ---------------- */
  const S = {
    ready: false, version: "0.10.0", user: "admin",
    servers: [], clients: [], runtime: {}, files: [], activeFile: "",
    view: "home", selectedSrv: "", selectedCli: "",
    panel: {}, hd: {}, core: {}, updateProxy: "", sysProxy: "",
    needsSetup: false, busy: false, assetToken: "",
  };
  let lastStateSeq = 0;
  let paneRenderers = {};

  // 素材 URL 加缓存令牌：拉完 HD 原画或切换档位后，浏览器必须立刻换图而不是吃旧缓存。
  function assetUrl(path) {
    if (!path) return path;
    const base = String(path).split("?")[0];
    if (!S.assetToken) return base;
    return base + "?v=" + encodeURIComponent(S.assetToken);
  }
  function hydrateAssets(root) {
    const scope = root && root.querySelectorAll ? root : document;
    scope.querySelectorAll('img[src*="assets/"]').forEach(function (img) {
      const raw = img.getAttribute("data-raw-src") || img.getAttribute("src");
      if (!raw) return;
      img.setAttribute("data-raw-src", raw);
      const next = assetUrl(raw);
      if (img.getAttribute("src") !== next) img.setAttribute("src", next);
    });
  }
  function watchAssets() {
    if (!window.MutationObserver) return;
    new MutationObserver(function (muts) {
      muts.forEach(function (m) {
        if (m.type !== "childList") return;
        m.addedNodes.forEach(function (n) {
          if (n.nodeType === 1) hydrateAssets(n);
        });
      });
    }).observe(document.body, { childList: true, subtree: true });
  }

  /* ---------------- 基础组件 ---------------- */
  function toast(msg, kind) {
    const box = $("toasts");
    if (!box) return;
    const el = document.createElement("div");
    el.className = "toast" + (kind === "err" ? " is-err" : "");
    el.textContent = msg;
    box.appendChild(el);
    setTimeout(() => el.classList.add("is-out"), 2400);
    setTimeout(() => el.remove(), 2900);
  }

  let modalStack = [];
  function openModal({ title, body, foot, onClose, width }) {
    const root = $("modal");
    const card = root.querySelector(".modal-panel");
    $("modalTitle").textContent = title || "对话框";
    $("modalBody").innerHTML = body || "";
    $("modalFoot").innerHTML = foot || "";
    card.style.maxWidth = width ? width : "";
    root.hidden = false;
    document.body.classList.add("modal-open");
    modalStack.push({ onClose });
    const first = root.querySelector("input,select,textarea,button");
    if (first) setTimeout(() => first.focus(), 30);
  }
  function closeModal() {
    const root = $("modal");
    if (!root || root.hidden) return;
    const top = modalStack.pop();
    root.hidden = true;
    $("modalBody").innerHTML = "";
    $("modalFoot").innerHTML = "";
    if (!modalStack.length) document.body.classList.remove("modal-open");
    if (top && top.onClose) top.onClose();
  }
  function confirmDialog(title, text, okLabel, onOk) {
    openModal({
      title,
      body: '<p class="confirm-text">' + esc(text) + "</p>",
      foot: '<button type="button" class="btn btn-ghost" data-close>取消</button><button type="button" class="btn btn-danger" id="cfmOk">' + esc(okLabel || "确认") + "</button>",
    });
    $("cfmOk").onclick = async () => { closeModal(); try { await onOk(); } catch (e) { toast(e.message, "err"); } };
  }

  /* ---------------- 表单引擎 ---------------- */
  // 字段定义：{key,label,type:text|number|select|bool|textarea|password,group,hint,placeholder,options}
  function fieldHTML(f, val) {
    const v = val == null ? "" : val;
    const common = ' data-key="' + f.key + '" data-type="' + (f.type || "text") + '"';
    if (f.type === "bool") {
      return '<label class="sw-row"><span>' + esc(f.label) + '</span><input type="checkbox" class="sw" data-key="' + f.key + '" data-type="bool"' + (v ? " checked" : "") + '><i class="sw-ui"></i>' + (f.hint ? '<em class="hint">' + esc(f.hint) + "</em>" : "") + "</label>";
    }
    if (f.type === "select") {
      const opts = (f.options || []).map((o) => '<option value="' + esc(o.v) + '"' + (String(v) === String(o.v) ? " selected" : "") + ">" + esc(o.t) + "</option>").join("");
      return '<label class="field"><span>' + esc(f.label) + "</span><select" + common + ">" + opts + "</select>" + (f.hint ? '<em class="hint">' + esc(f.hint) + "</em>" : "") + "</label>";
    }
    if (f.type === "textarea") {
      return '<label class="field field-wide"><span>' + esc(f.label) + "</span><textarea class=\"input\" rows=\"" + (f.rows || 4) + '"' + common + ' placeholder="' + esc(f.placeholder || "") + '">' + esc(v) + "</textarea></label>";
    }
    if (f.type === "password") {
      return '<label class="field"><span>' + esc(f.label) + '</span><span class="pwd-wrap"><input class="input" type="password"' + common + ' value="' + esc(v) + '" placeholder="' + esc(f.placeholder || "") + '"><button type="button" class="pwd-eye" data-eye-for="' + f.key + '"><svg class="i"><use href="#i-eye"/></svg></button></span></label>';
    }
    return '<label class="field"><span>' + esc(f.label) + '</span><input class="input" type="' + (f.type === "number" ? "number" : "text") + '"' + common + ' value="' + esc(v) + '" placeholder="' + esc(f.placeholder || "") + '">' + (f.hint ? '<em class="hint">' + esc(f.hint) + "</em>" : "") + "</label>";
  }
  function renderFields(fields, data) {
    let html = "", group = null;
    fields.forEach((f) => {
      if (f.group && f.group !== group) { group = f.group; html += '<p class="form-group">' + esc(group) + "</p>"; }
      html += fieldHTML(f, data ? data[f.key] : f.def);
    });
    return '<div class="form-grid">' + html + "</div>";
  }
  function collectFields(root, fields) {
    const out = {};
    fields.forEach((f) => {
      const el = root.querySelector('[data-key="' + f.key + '"]');
      if (!el) return;
      if (f.type === "bool") out[f.key] = el.checked;
      else if (f.type === "number") out[f.key] = el.value === "" ? 0 : Number(el.value);
      else out[f.key] = el.value.trim();
    });
    return out;
  }

  /* ---------------- 字段 schema ---------------- */
  const SERVER_FIELDS = [
    { group: "基本信息", key: "name", label: "实例名称", placeholder: "家里主服务器" },
    { key: "note", label: "备注", placeholder: "可选" },
    { key: "coverAsset", label: "卡片插画", placeholder: "k_02（可留空）" },
    { key: "autoStart", label: "随软件自动启动", type: "bool" },
    { group: "监听与端口", key: "bindAddr", label: "监听地址", placeholder: "0.0.0.0" },
    { key: "bindPort", label: "主监听端口", type: "number", placeholder: "7000" },
    { key: "kcpBindPort", label: "KCP 端口（UDP）", type: "number", placeholder: "留空不启用" },
    { key: "quicBindPort", label: "QUIC 端口（UDP）", type: "number", placeholder: "留空不启用" },
    { key: "proxyBindAddr", label: "代理对外地址", placeholder: "默认同监听地址" },
    { key: "vhostHTTPPort", label: "HTTP 虚拟主机端口", type: "number", placeholder: "留空不启用" },
    { key: "vhostHTTPSPort", label: "HTTPS 虚拟主机端口", type: "number", placeholder: "留空不启用" },
    { key: "subDomainHost", label: "子域名后缀", placeholder: "如 frp.example.com" },
    { group: "鉴权", key: "authMethod", label: "鉴权方式", type: "select", options: [{ v: "token", t: "Token" }, { v: "oidc", t: "OIDC" }] },
    { key: "authToken", label: "Token", type: "password", placeholder: "客户端需填写同一个 Token" },
    { key: "authTokenSourceFile", label: "Token 文件路径", placeholder: "可选，填了优先用文件" },
    { key: "tlsForce", label: "强制 TLS", type: "bool", hint: "客户端必须开启 TLS 才能连接" },
    { key: "maxPoolCount", label: "连接池大小", type: "number", placeholder: "5" },
    { group: "限流与配额", key: "allowPorts", label: "允许开放的端口", placeholder: "2000-3000,3001" },
    { key: "maxPortsPerClient", label: "单客户端端口上限", type: "number", placeholder: "留空不限" },
    { key: "userConnTimeout", label: "用户连接超时（秒）", type: "number", placeholder: "10" },
    { key: "udpPacketSize", label: "UDP 包大小", type: "number", placeholder: "1500" },
    { group: "传输", key: "tcpMux", label: "启用 TCP 多路复用", type: "bool" },
    { key: "tcpMuxKeepaliveInterval", label: "TCPMux 保活（秒）", type: "number", placeholder: "30" },
    { key: "heartbeatTimeout", label: "心跳超时（秒）", type: "number", placeholder: "90" },
    { key: "tlsCertFile", label: "TLS 证书文件", placeholder: "可选" },
    { key: "tlsKeyFile", label: "TLS 私钥文件", placeholder: "可选" },
    { group: "日志", key: "logLevel", label: "日志级别", type: "select", options: [{ v: "info", t: "info" }, { v: "warn", t: "warn" }, { v: "error", t: "error" }, { v: "debug", t: "debug" }, { v: "trace", t: "trace" }] },
    { key: "logMaxDays", label: "日志保留天数", type: "number", placeholder: "3" },
    { group: "其他", key: "extraToml", label: "附加 TOML", type: "textarea", rows: 5, placeholder: "未在表单中覆盖的官方字段可直接写这里" },
  ];

  const CLIENT_FIELDS = [
    { group: "基本信息", key: "name", label: "实例名称", placeholder: "学校电脑 B" },
    { key: "note", label: "备注", placeholder: "可选" },
    { key: "coverAsset", label: "卡片插画", placeholder: "k_02（可留空）" },
    { key: "autoStart", label: "随软件自动启动", type: "bool" },
    { key: "remoteCtrlEnabled", label: "允许服务端远控本机", type: "bool", hint: "关闭后只能在本机管理" },
    { group: "连接服务端", key: "serverAddr", label: "服务端地址", placeholder: "10.0.0.10" },
    { key: "serverPort", label: "服务端端口", type: "number", placeholder: "7000" },
    { key: "authMethod", label: "鉴权方式", type: "select", options: [{ v: "token", t: "Token" }, { v: "oidc", t: "OIDC" }] },
    { key: "authToken", label: "Token", type: "password" },
    { key: "protocol", label: "连接协议", type: "select", options: [{ v: "tcp", t: "TCP" }, { v: "kcp", t: "KCP" }, { v: "quic", t: "QUIC" }, { v: "websocket", t: "WebSocket" }, { v: "wss", t: "WSS" }] },
    { key: "user", label: "用户前缀", placeholder: "多客户端可留空" },
    { key: "clientId", label: "客户端 ID", placeholder: "留空自动生成" },
    { key: "loginFailExit", label: "登录失败即退出", type: "bool" },
    { group: "传输", key: "poolCount", label: "连接池大小", type: "number", placeholder: "留空默认" },
    { key: "tlsEnable", label: "启用 TLS", type: "bool" },
    { key: "tlsServerName", label: "TLS ServerName", placeholder: "可选" },
    { key: "dialServerTimeout", label: "拨号超时（秒）", type: "number", placeholder: "10" },
    { key: "heartbeatInterval", label: "心跳间隔（秒）", type: "number", placeholder: "30" },
    { key: "heartbeatTimeout", label: "心跳超时（秒）", type: "number", placeholder: "90" },
    { key: "proxyURL", label: "代理地址", placeholder: "如 socks5://127.0.0.1:1080" },
    { key: "dnsServer", label: "DNS 服务器", placeholder: "可选" },
    { group: "日志", key: "logLevel", label: "日志级别", type: "select", options: [{ v: "info", t: "info" }, { v: "warn", t: "warn" }, { v: "error", t: "error" }, { v: "debug", t: "debug" }, { v: "trace", t: "trace" }] },
    { key: "logMaxDays", label: "日志保留天数", type: "number", placeholder: "3" },
    { group: "其他", key: "extraToml", label: "附加 TOML", type: "textarea", rows: 5 },
  ];

  const TUNNEL_FIELDS = [
    { group: "基本", key: "name", label: "隧道名称", placeholder: "school-7777" },
    { key: "type", label: "协议", type: "select", options: ["tcp", "udp", "http", "https", "tcpmux", "stcp", "sudp", "xtcp"].map((v) => ({ v, t: v.toUpperCase() })) },
    { key: "enabled", label: "启用", type: "bool" },
    { group: "本机目标", key: "localIP", label: "本机地址", placeholder: "127.0.0.1" },
    { key: "localPort", label: "本机端口", type: "number", placeholder: "7777" },
    { group: "远端", key: "remotePort", label: "服务端端口", type: "number", placeholder: "9999" },
    { key: "customDomains", label: "自定义域名", placeholder: "nas.example.com（逗号分隔）" },
    { key: "subdomain", label: "子域名", placeholder: "可选" },
    { key: "secretKey", label: "密钥（P2P/私密）", type: "password", placeholder: "stcp/xtcp 需要" },
    { key: "serverName", label: "访问端目标名称", placeholder: "visitor 用" },
  ];

  /* ---------------- 外壳渲染 ---------------- */
  function runtime(id) { return S.runtime[id] || {}; }

  function statusOf(rt) {
    if (rt && rt.state === "running") return { t: "运行中", c: "ok" };
    if (rt && rt.state === "error") return { t: "异常", c: "err" };
    return { t: "已停止", c: "off" };
  }

  function renderRoster() {
    const box = $("rosterPane");
    if (!box) return;
    const item = (kind, it, idx) => {
      const rt = runtime(it.id);
      const st = statusOf(rt);
      const sel = kind === "srv" ? S.selectedSrv === it.id : S.selectedCli === it.id;
      const sub = kind === "srv"
        ? (it.bindAddr || "0.0.0.0") + ":" + (it.bindPort || 7000)
        : (it.serverAddr || "?") + ":" + (it.serverPort || 7000) + " · " + (it.tunnels || []).length + " 条隧道";
      return '<button type="button" class="roster-item' + (sel ? " is-active" : "") + '" data-kind="' + kind + '" data-id="' + esc(it.id) + '">' +
        '<span class="r-dot ' + st.c + '"></span><span class="r-main"><b>' + esc(it.name || "(未命名)") + "</b><small>" + esc(sub) + "</small></span>" +
        '<span class="pill">' + esc(st.t) + "</span></button>";
    };
    const srvRows = S.servers.map((x) => item("srv", x)).join("");
    const cliRows = S.clients.map((x) => item("cli", x)).join("");
    box.innerHTML =
      (S.configWarning ? '<div class="warn-band">' + esc(S.configWarning) + "</div>" : "") +
      '<div class="list-head"><h2>实例目录</h2><span class="badge-soft">' + (S.servers.length + S.clients.length) + " 个</span></div>" +
      '<label class="search"><svg class="i"><use href="#i-search"/></svg><input id="rosterSearch" type="search" placeholder="搜索实例" /></label>' +
      '<p class="group-label">服务端 <span>' + S.servers.length + '</span><button type="button" class="mini-add" data-new="srv" title="新建服务端">+</button></p>' +
      '<div class="roster" id="srvRoster">' + (srvRows || '<p class="empty-text">还没有服务端实例</p>') + "</div>" +
      '<p class="group-label">客户端 <span>' + S.clients.length + '</span><button type="button" class="mini-add" data-new="cli" title="新建客户端">+</button></p>' +
      '<div class="roster" id="cliRoster">' + (cliRows || '<p class="empty-text">还没有客户端实例</p>') + "</div>" +
      '<div class="mascot"><img class="sticker" src="assets/s_36.webp" alt="" loading="lazy" /><p class="bubble">选一个实例开始配置。</p></div>';
    $$(".roster-item", box).forEach((b) => {
      b.onclick = () => {
        const kind = b.dataset.kind;
        if (kind === "srv") { S.selectedSrv = b.dataset.id; if (S.view !== "frps") setView("frps"); }
        else { S.selectedCli = b.dataset.id; if (S.view !== "frpc") setView("frpc"); }
        rerenderActive();
      };
    });
    $$("[data-new]", box).forEach((b) => { b.onclick = () => (b.dataset.new === "srv" ? createServer() : createClient()); });
    const search = $("rosterSearch");
    if (search) search.oninput = () => {
      const q = search.value.trim().toLowerCase();
      $$(".roster-item", box).forEach((b) => { b.hidden = !!q && !b.textContent.toLowerCase().includes(q); });
    };
  }

  function renderTopbar() {
    $("brandVer").textContent = "v" + S.version;
    $("whoName").textContent = S.user || "admin";
    $("badgeFrps").textContent = S.servers.length;
    $("badgeFrpc").textContent = S.clients.length;
    let remote = 0;
    Object.keys(S.runtime).forEach((k) => { const r = S.runtime[k]; if (r && r.remoteClients) remote += r.remoteClients.length; });
    $("badgeRemotes").textContent = remote;
    const chip = $("schemeChip");
    $("schemeLabel").textContent = (S.activeFile || "default.json").replace(/\.json$/, "");
  }

  // [图片, 标题, 取景位置（可省略，默认 44% center）]
  const HERO_SLIDES = [
    ["assets/s_27.webp", "雪松午后", "68% 30%"], ["assets/s_14.webp", "黄昏天台"], ["assets/k_16.webp", "钟楼黄昏"],
    ["assets/s_06.webp", "银河铁道站台"], ["assets/s_08.webp", "天台烟花"], ["assets/s_03.webp", "红丝绒歌剧包厢"],
  ];
  let heroIdx = 0, heroTimer = null;
  function renderStage() {
    const st = $("stage");
    if (!st) return;
    if (S.view !== "home") { st.hidden = true; return; }
    st.hidden = false;
    const [src, title, pos] = HERO_SLIDES[heroIdx % HERO_SLIDES.length];
    st.innerHTML = '<div class="hero-frame"><img class="hero-img" src="' + src + '" alt="" fetchpriority="high"' + (pos ? ' style="object-position:' + pos + '"' : '') + ' /><div class="hero-scrim"></div>' +
      '<div class="hero-copy"><p class="eyebrow"><i class="dot13">13</i>KURUMIFRP</p><h1>KurumiFrp</h1>' +
      "<p class=\"lede\">服务端与客户端分开管理，参数全部可视化；表单与 TOML 实时同步；已连接的实例可以直接远控。</p>" +
      '<div class="hero-actions"><button class="btn btn-primary" data-jump="frps"><svg class="i"><use href="#i-server"/></svg>服务端</button>' +
      '<button class="btn btn-ghost" data-jump="frpc"><svg class="i"><use href="#i-plug"/></svg>客户端</button>' +
      '<button class="btn btn-ghost" data-jump="topology"><svg class="i"><use href="#i-node"/></svg>远控与 P2P</button></div></div>' +
      '<div class="hero-meta"><span>' + esc(title) + "</span><span>" + (heroIdx % HERO_SLIDES.length + 1) + " / " + HERO_SLIDES.length + "</span></div></div>";
    $$("[data-jump]", st).forEach((b) => { b.onclick = () => setView(b.dataset.jump); });
    if (heroTimer) clearInterval(heroTimer);
    heroTimer = setInterval(() => { if (S.view === "home" && !document.hidden) { heroIdx++; renderStage(); } }, 9000);
  }

  function renderHome() {
    const pane = $("paneHome");
    if (!pane) return;
    const online = S.servers.filter((s) => runtime(s.id).state === "running").length;
    const onlineCli = S.clients.filter((c) => runtime(c.id).state === "running").length;
    const tunnels = S.clients.reduce((n, c) => n + (c.tunnels || []).filter((t) => t.enabled !== false).length, 0);
    let remote = 0;
    Object.keys(S.runtime).forEach((k) => { const r = S.runtime[k]; if (r && r.remoteClients) remote += r.remoteClients.length; });
    pane.innerHTML =
      '<section class="sec"><header class="sec-head"><span class="ribbon-mark"></span><h2>运行概览</h2><span class="spacer"></span><span class="sec-sub">每 5 秒自动刷新</span></header>' +
      '<div class="cards">' + metric("在线服务端", online + " / " + S.servers.length, "i-server") + metric("在线客户端", onlineCli + " / " + S.clients.length, "i-plug") +
      metric("已启用隧道", tunnels, "i-link") + metric("可远控客户端", remote, "i-node") + "</div></section>" +
      '<section class="sec"><header class="sec-head"><span class="ribbon-mark"></span><h2>快捷操作</h2></header><div class="hero-actions">' +
      '<button class="btn btn-primary" data-act="new-srv"><svg class="i"><use href="#i-plus"/></svg>新建服务端实例</button>' +
      '<button class="btn btn-ghost" data-act="new-cli"><svg class="i"><use href="#i-plus"/></svg>新建客户端实例</button>' +
      '<button class="btn btn-ghost" data-act="gallery"><svg class="i"><use href="#i-image"/></svg>插画与动图</button>' +
      '<button class="btn btn-ghost" data-act="update"><svg class="i"><use href="#i-download"/></svg>检查更新</button></div></section>' +
      '<section class="sec"><header class="sec-head"><span class="ribbon-mark"></span><h2>实例速览</h2></header><div class="cards">' +
      (S.servers.slice(0, 2).map((s) => quickCard("srv", s)).join("") + S.clients.slice(0, 2).map((c) => quickCard("cli", c)).join("") || '<p class="empty-text">还没有实例，点上面新建一个。</p>') +
      "</div></section>";
    $$("[data-act]", pane).forEach((b) => {
      b.onclick = () => {
        if (b.dataset.act === "new-srv") createServer();
        if (b.dataset.act === "new-cli") createClient();
        if (b.dataset.act === "gallery") setView("system", { sys: "gallery" });
        if (b.dataset.act === "update") setView("system", { sys: "updates" });
      };
    });
    $$("[data-open]", pane).forEach((b) => {
      b.onclick = () => { if (b.dataset.open === "srv") { S.selectedSrv = b.dataset.id; setView("frps"); } else { S.selectedCli = b.dataset.id; setView("frpc"); } };
    });
  }
  function metric(label, value, icon) {
    return '<div class="tcard"><svg class="i"><use href="#' + icon + '"/></svg><b>' + esc(value) + "</b><span>" + esc(label) + "</span></div>";
  }
  function quickCard(kind, it) {
    const rt = runtime(it.id); const st = statusOf(rt);
    return '<button type="button" class="tcard is-click" data-open="' + kind + '" data-id="' + esc(it.id) + '"><b>' + esc(it.name) + '</b><span>' +
      (kind === "srv" ? esc((it.bindAddr || "0.0.0.0") + ":" + it.bindPort) : esc((it.serverAddr || "") + ":" + it.serverPort)) + "</span>" +
      '<span class="pill ' + st.c + '">' + st.t + "</span></button>";
  }

  /* ---------------- 侧栏 ---------------- */
  function setSide(html) { const s = $("sidePane"); if (s) s.innerHTML = html; }
  function renderSide() {
    const kind = S.view === "frpc" ? "cli" : S.view === "frps" ? "srv" : "";
    const id = kind === "srv" ? S.selectedSrv : kind === "cli" ? S.selectedCli : "";
    const obj = kind === "srv" ? S.servers.find((x) => x.id === id) : kind === "cli" ? S.clients.find((x) => x.id === id) : null;
    if (!obj) {
      setSide('<div class="list-head"><h2>当前选择</h2></div><p class="empty-text">在左侧或中间选择一个实例，这里会显示它的参数与日志。</p>');
      return;
    }
    const rt = runtime(obj.id); const st = statusOf(rt);
    const items = kind === "srv"
      ? [["监听", (obj.bindAddr || "0.0.0.0") + ":" + obj.bindPort], ["KCP", obj.kcpBindPort || "未启用"], ["QUIC", obj.quicBindPort || "未启用"], ["白名单", obj.allowPorts || "全部"], ["鉴权", obj.authMethod || "token"]]
      : [["服务端", (obj.serverAddr || "") + ":" + obj.serverPort], ["协议", (obj.protocol || "tcp").toUpperCase()], ["隧道", String((obj.tunnels || []).length)], ["远控", obj.remoteCtrlEnabled === false ? "关闭" : "开启"], ["鉴权", obj.authMethod || "token"]];
    setSide('<div class="list-head"><h2>参数</h2><span class="pill ' + st.c + '">' + st.t + "</span></div>" +
      '<div class="kv">' + items.map(([k, v]) => "<div><span>" + esc(k) + "</span><b>" + esc(v) + "</b></div>").join("") + "</div>" +
      (rt.lastError ? '<div class="warn-band">' + esc(rt.lastError) + "</div>" : "") +
      '<div class="side-actions"><button class="btn btn-tiny btn-ghost" id="sideTools">打开全部参数</button></div>');
    const t = $("sideTools");
    if (t) t.onclick = () => { const pane = kind === "srv" ? $("paneFrps") : $("paneFrpc"); const el = pane && pane.querySelector("[data-allparams]"); if (el) el.scrollIntoView({ behavior: "smooth", block: "start" }); };
  }

  /* ---------------- 路由 ---------------- */
  function setView(view, opts) {
    opts = opts || {};
    S.view = view;
    localStorage.setItem("kfrp.view", view);
    if (opts.sys && paneRenderers.system) paneRenderers.system.setTab(opts.sys);
    $$(".vbtn").forEach((b) => b.setAttribute("aria-selected", String(b.dataset.nav === view)));
    $$(".view-pane").forEach((p) => { p.hidden = p.dataset.pane !== view; });
    if (view === "home") { renderStage(); renderHome(); } else { $("stage").hidden = true; }
    renderSide();
    const r = paneRenderers[view];
    if (r && r.render) r.render();
  }
  function rerenderActive() {
    renderTopbar(); renderRoster(); renderSide();
    if (S.view === "home") { renderStage(); renderHome(); }
    else { const r = paneRenderers[S.view]; if (r && r.render) r.render(); }
  }

  /* ---------------- 状态刷新 ---------------- */
  async function refreshState(force) {
    const data = await api.get("/api/state");
    if (data && data.notModified) return;
    const seq = data.stateSeq || 0;
    if (!force && seq && seq === lastStateSeq) return;
    lastStateSeq = seq;
    S.version = data.version || S.version;
    S.user = data.username || S.user;
    S.needsSetup = !!data.needsPasswordSetup;
    S.activeFile = data.activeConfigFile || "";
    S.files = data.configFiles || [];
    const cfg = data.config || {};
    S.servers = cfg.servers || [];
    S.clients = cfg.clients || [];
    S.runtime = data.runtime || {};
    S.panel = data.panel || {};
    S.hd = data.hdAssets || {};
    S.core = data.core || {};
    S.updateProxy = data.updateProxy || "";
    S.sysProxy = data.systemProxy || "";
    S.configWarning = data.activeConfigMissing
      ? "当前配置方案文件丢失，已回退到 default.json（请检查 data/configs/）。"
      : (data.activeConfigCorrupt ? "检测到损坏的配置方案，已备份为 " + data.activeConfigCorrupt + "。" : "");
    if (!S.selectedSrv && S.servers[0]) S.selectedSrv = S.servers[0].id;
    if (!S.selectedCli && S.clients[0]) S.selectedCli = S.clients[0].id;
    S.ready = true;
    rerenderActive();
  }

  /* ---------------- 新建/删除 ---------------- */
  async function createServer() {
    const cover = HERO_SLIDES[S.servers.length % HERO_SLIDES.length][0].replace("assets/", "").replace(".webp", "");
    try {
      await api.post("/api/servers/save", { name: "服务端实例 " + String.fromCharCode(65 + S.servers.length % 26), bindAddr: "0.0.0.0", bindPort: 7000 + (S.servers.length * 10), authMethod: "token", authToken: Math.random().toString(36).slice(2, 18), coverAsset: cover });
      toast("已创建服务端实例");
      await refreshState(true);
      const last = S.servers[S.servers.length - 1]; if (last) { S.selectedSrv = last.id; setView("frps"); }
    } catch (e) { toast(e.message, "err"); }
  }
  async function createClient() {
    try {
      await api.post("/api/clients/save", { name: "客户端实例 " + String.fromCharCode(65 + S.clients.length % 26), serverAddr: "127.0.0.1", serverPort: 7000, authMethod: "token", authToken: "", protocol: "tcp", tunnels: [] });
      toast("已创建客户端实例");
      await refreshState(true);
      const last = S.clients[S.clients.length - 1]; if (last) { S.selectedCli = last.id; setView("frpc"); }
    } catch (e) { toast(e.message, "err"); }
  }
  async function deleteServer(id) {
    await api.post("/api/servers/delete", { id });
    toast("已删除"); if (S.selectedSrv === id) S.selectedSrv = ""; await refreshState(true);
  }
  async function deleteClient(id) {
    await api.post("/api/clients/delete", { id });
    toast("已删除"); if (S.selectedCli === id) S.selectedCli = ""; await refreshState(true);
  }

  /* ---------------- 登录 ---------------- */
  function enterLogin(msg) {
    // 401 过期退回登录页时，先关掉各面板正在跑的 SSE 日志流并清空旧 DOM，避免未认证状态下继续收数据/残留敏感内容。
    Object.keys(paneRenderers).forEach(function (k) {
      try { if (paneRenderers[k] && typeof paneRenderers[k].closeStream === "function") paneRenderers[k].closeStream(); } catch (e) { /* ignore */ }
    });
    closeModal();
    ["paneHome", "paneFrps", "paneFrpc", "paneTopology", "paneSystem", "sidePane", "stage"].forEach(function (id) {
      const el = $(id);
      if (el) el.innerHTML = "";
    });
    $("appShell").hidden = true;
    $("loginGate").hidden = false;
    if (msg) { const e = $("loginError"); e.hidden = false; e.textContent = msg; }
    closeModal();
  }
  async function doLogin(e) {
    e.preventDefault();
    const btn = $("loginBtn"); btn.disabled = true;
    try {
      const res = await api.post("/api/login", { username: $("loginUser").value.trim(), password: $("loginPass").value });
      $("loginGate").hidden = true; $("appShell").hidden = false;
      if (res && res.username) S.user = res.username;
      await refreshState(true);
      setView(localStorage.getItem("kfrp.view") || "home");
    } catch (err) {
      const box = $("loginError"); box.hidden = false; box.textContent = err.message === "unauthorized" ? "用户名或密码错误" : err.message;
    } finally { btn.disabled = false; }
  }
  async function boot() {
    try {
      const ses = await api.get("/api/session");
      S.assetToken = ses.assetCacheToken || S.assetToken || "";
      if (ses.authenticated) {
        $("loginGate").hidden = true; $("appShell").hidden = false;
        S.version = ses.version || S.version;
        await refreshState(true);
        setView(localStorage.getItem("kfrp.view") || "home");
      } else {
        $("loginVer").textContent = "v" + (ses.version || S.version);
        $("loginFirstRun").hidden = !ses.needsPasswordSetup;
      }
    } catch (e) { /* 未登录 */ }
  }

  /* ---------------- 时钟/表盘 ---------------- */

  /* ---------------- 表盘 ---------------- */
  function buildDial() {
    const el = $("miniDial");
    if (!el) return;
    let html = "";
    for (let i = 0; i < 12; i++) html += '<i class="d-tick' + (i % 3 === 0 ? " d-tick-main" : "") + '" style="transform:rotate(' + (i * 30) + 'deg)"></i>';
    html += '<i class="d-hand d-h" id="dialH"></i><i class="d-hand d-m" id="dialM"></i><i class="d-pin"></i>';
    el.innerHTML = html;
  }
  function tickDial() {
    const h = $("dialH"), m = $("dialM");
    if (!h || !m) return;
    const d = new Date();
    const mm = d.getMinutes(), hh = (d.getHours() % 12) * 5 + mm / 12;
    h.style.transform = "translate(-50%,-100%) rotate(" + hh * 6 + "deg)";
    m.style.transform = "translate(-50%,-100%) rotate(" + mm * 6 + "deg)";
  }
  function tick() {
    tickDial();
    const c = $("clockText"); if (c) c.textContent = nowClock();
  }

  /* ---------------- 全局绑定 ---------------- */
  function bind() {
    $("loginForm").addEventListener("submit", doLogin);
    $("logoutBtn").onclick = async () => { try { await api.post("/api/logout"); } catch (e) {} enterLogin(); };
    $$(".vbtn").forEach((b) => { b.onclick = () => setView(b.dataset.nav); });
    $("navToggle").onclick = () => {
      const open = document.body.classList.toggle("nav-open");
      $("navToggle").setAttribute("aria-expanded", String(open));
      $("navScrim").hidden = !open;
    };
    $("navScrim").onclick = () => { document.body.classList.remove("nav-open"); $("navToggle").setAttribute("aria-expanded", "false"); $("navScrim").hidden = true; };
    $("modalClose").onclick = closeModal;
    $("modal").addEventListener("click", (e) => { if (e.target === $("modal")) closeModal(); });
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape") { if (document.body.classList.contains("nav-open")) { document.body.classList.remove("nav-open"); $("navScrim").hidden = true; } else closeModal(); }
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") { e.preventDefault(); const r = paneRenderers[S.view]; if (r && r.save) r.save(); }
    });
    document.addEventListener("click", (e) => {
      const eye = e.target.closest("[data-eye-for]");
      if (eye) { const el = document.querySelector('[data-key="' + eye.dataset.eyeFor + '"]') || document.getElementById(eye.dataset.eyeFor); if (el) el.type = el.type === "password" ? "text" : "password"; }
      const close = e.target.closest("[data-close]");
      if (close) closeModal();
    });
    $("brandVer").parentElement.parentElement.onclick = () => setView("home");
    buildDial();
    watchAssets();
    setInterval(tick, 1000); tick();
    setInterval(() => { if (S.ready && !document.hidden) refreshState().catch(() => {}); }, 5000);
  }

  /* ---------------- 对外接口 ---------------- */
  window.App = {
    state: S, api, esc, fmtBytes, pad2, uid, toast, openModal, closeModal, confirmDialog,
    renderFields, collectFields, fieldHTML, SERVER_FIELDS, CLIENT_FIELDS, TUNNEL_FIELDS,
    setSide, rerender: rerenderActive, refresh: refreshState, setView, statusOf, runtime,
    asset: assetUrl, assetUrl: assetUrl, hydrateAssets,
    createServer, createClient, deleteServer, deleteClient,
    register(view, apiObj) { paneRenderers[view] = apiObj; },
    $, $$,
  };

  bind();
  boot();
})();
