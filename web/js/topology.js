/* KurumiFrp 前端 · 远控与 P2P 面板（视图 topology / #paneTopology）
 *
 * 两个子标签：
 *   1) 已接入客户端：遍历 App.state.servers 的 runtime[id].remoteClients，卡片列出已接入的远端 frpc 实例；
 *      点卡片通过服务端连接拉取远端 profile，用 App.CLIENT_FIELDS + App.TUNNEL_FIELDS 编辑，
 *      保存走 /api/remote/client/save，另提供 save-toml 与 reload。
 *   2) P2P 向导：两步（被访问端 / 访问端 + 类型/端口/密钥）调 /api/remote/p2p-pair，
 *      成功后展示两端 TOML 片段与下发结果。
 *
 * 只依赖 core.js 暴露的 window.App，不修改任何其他文件。
 * 掩码约定：远端返回的密钥字段是 ********，原样提交表示保留远端原值（后端 mergeMaskedRemoteSecrets 处理）。
 */
(function () {
  "use strict";

  const A = window.App;
  if (!A) return;

  const esc = A.esc;
  const RC = "/api/remote/client";
  const P2P_ENDPOINT = "/api/remote/p2p-pair";
  const MASK = "********";
  const RTT_TTL = 120000; // 延迟测量缓存 120 秒
  const P2P_TYPES = {
    xtcp: { label: "XTCP", desc: "打洞直连，流量不过服务端；严格/对称 NAT 下成功率低，可勾选 STCP 回退保底。" },
    stcp: { label: "STCP", desc: "加密私密中继，由服务端转发；无需打洞，稳定但占服务端带宽。" },
    sudp: { label: "SUDP", desc: "加密私密中继（UDP），适合游戏、语音等 UDP 服务。" },
  };

  /* ---------------- 模块内状态 ---------------- */
  // 本面板新增 class 的兜底样式（p- 前缀；CSS 代理补正式规则前也能正确显示）
  function injectStyle() {
    if (document.getElementById("p-topo-style")) return;
    const el = document.createElement("style");
    el.id = "p-topo-style";
    el.textContent = [
      ".p-click{cursor:pointer}",
      ".p-click:focus-visible{outline:2px solid var(--cel-500);outline-offset:3px;border-radius:12px}",
      ".p-click:active{transform:translateY(1px)}",
      ".p-kv dd{word-break:break-word;overflow-wrap:anywhere}",
      ".p-topo-head{flex-wrap:wrap;row-gap:7px}",
      ".p-tc-foot{display:flex;flex-wrap:wrap;align-items:center;gap:6px;margin-top:5px;font:400 9.5px/1.5 var(--mono);color:var(--ink-3)}",
      ".p-tc-foot b{font-weight:600;color:var(--ink-2)}",
      ".p-tun-head{display:flex;align-items:center;gap:7px;flex-wrap:wrap}",
      ".p-tun-head .row-del{margin-left:auto}",
      ".p-toml-area{flex:1;min-width:0;border:0;outline:none;resize:none;padding:9px 10px;font:400 11px/1.62 var(--mono);color:var(--ink);background:transparent;white-space:pre;overflow:auto;tab-size:2}",
      ".p-toml-area:focus{background:rgba(240,250,249,.6)}",
      ".p2p-form{padding:12px 13px}",
      ".p2p-form .field{margin-bottom:11px}",
      ".p2p-out{min-height:220px}",
    ].join("\n");
    (document.head || document.documentElement).appendChild(el);
  }

  const st = {
    tab: "clients", // clients | p2p
    detail: null, // { serverId, clientId, runId, snap, draft, tomlDraft, loading, err, sub, rtt, allowUpstream }
    dirty: false, // 远端表单/TOML 有未下发改动
    saveErr: "",
    busy: false, // 远端保存中
    rtt: {}, // key -> { ok, ms, at, err }
    rttBusy: {},
    wizard: null,
    wizErr: "",
    result: null,
    p2pBusy: false,
  };

  /* ---------------- 小工具 ---------------- */
  const nowMs = () => (window.performance && performance.now ? performance.now() : Date.now());
  const cssEsc = (s) => (window.CSS && CSS.escape ? CSS.escape(String(s)) : String(s).replace(/["\\]/g, "\\$&"));
  const deepClone = (o) => { try { return JSON.parse(JSON.stringify(o == null ? null : o)); } catch (e) { return o; } };
  const srvOf = (id) => (A.state.servers || []).find((s) => s.id === id) || null;
  const srvName = (id) => { const s = srvOf(id); return s ? (s.name || s.id) : (id || "—"); };
  const splitList = (v) => String(v == null ? "" : v).split(/[,，]/).map((x) => x.trim()).filter(Boolean);
  const rand = (n) => {
    const bytes = new Uint8Array(n);
    if (window.crypto && window.crypto.getRandomValues) window.crypto.getRandomValues(bytes);
    else for (let i = 0; i < n; i++) bytes[i] = Math.floor(Math.random() * 256);
    return Array.prototype.map.call(bytes, (b) => (b % 36).toString(36)).join("");
  };
  const timeText = (iso) => {
    if (!iso) return "—";
    const d = new Date(iso);
    if (!d || isNaN(d.getTime())) return "—";
    return d.getFullYear() + "-" + A.pad2(d.getMonth() + 1) + "-" + A.pad2(d.getDate()) + " " +
      A.pad2(d.getHours()) + ":" + A.pad2(d.getMinutes()) + ":" + A.pad2(d.getSeconds());
  };
  const agoText = (sec) => {
    if (sec == null) return "—";
    if (sec <= 2) return "刚刚";
    if (sec < 60) return sec + " 秒前";
    if (sec < 3600) return Math.floor(sec / 60) + " 分钟前";
    return Math.floor(sec / 3600) + " 小时前";
  };
  const hbAge = (rc) => {
    if (!rc) return null;
    const t = Date.parse(rc.lastPingAt || "");
    if (!t) return null;
    return Math.max(0, Math.round((Date.now() - t) / 1000));
  };
  const ipOk = (v) => {
    const s = String(v == null ? "" : v).trim();
    if (!s) return false;
    if (/^(\d{1,3}\.){3}\d{1,3}$/.test(s)) return s.split(".").every((p) => Number(p) >= 0 && Number(p) <= 255);
    return /^[A-Za-z0-9_.:-]+$/.test(s);
  };
  const portOk = (v) => { const n = Number(v); return Number.isInteger(n) && n >= 1 && n <= 65535; };
  const itemKey = (rc) => String(rc.clientId || "") + (rc.runId ? "::" + rc.runId : "");
  const detailKey = (d) => String(d.serverId || "") + "|" + String(d.clientId || "") + "|" + String(d.runId || "");
  const splitItemKey = (k) => {
    const s = String(k || "");
    const i = s.indexOf("::");
    return i < 0 ? { clientId: s, runId: "" } : { clientId: s.slice(0, i), runId: s.slice(i + 2) };
  };
  const rcPath = (o) => {
    let p = RC + "?serverId=" + encodeURIComponent(o.serverId || "") + "&clientId=" + encodeURIComponent(o.clientId || "");
    if (o.runId) p += "&runId=" + encodeURIComponent(o.runId);
    return p;
  };
  const rttText = (r) => {
    if (!r) return "测量中…";
    if (r.ok) return r.ms + " ms";
    return "测量失败";
  };

  function row(icon, name, value) {
    return '<div class="cli-row"><svg class="i" aria-hidden="true"><use href="#' + icon + '"/></svg>' +
      '<span class="nm">' + esc(name) + '</span><span class="rt" title="' + esc(value) + '">' + esc(value) + '</span></div>';
  }

  function copyText(text, label) {
    const val = String(text == null ? "" : text);
    if (!val) { A.toast("没有可复制的内容", "err"); return; }
    const done = () => A.toast("已复制" + (label ? " " + label : ""));
    const fallback = () => {
      try {
        const ta = document.createElement("textarea");
        ta.value = val;
        ta.setAttribute("readonly", "readonly");
        ta.style.position = "fixed";
        ta.style.left = "-9999px";
        document.body.appendChild(ta);
        ta.select();
        const ok = document.execCommand("copy");
        ta.remove();
        if (ok) done(); else A.toast("复制失败，请手动选中复制", "err");
      } catch (e) { A.toast("复制失败：" + e.message, "err"); }
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(val).then(done).catch(fallback);
    } else fallback();
  }

  /* ---------------- 已接入客户端数据 ---------------- */
  function remoteItems() {
    const out = [];
    (A.state.servers || []).forEach((srv) => {
      const rt = A.runtime(srv.id) || {};
      (rt.remoteClients || []).forEach((rc) => {
        if (!rc || !rc.clientId) return;
        out.push({ serverId: srv.id, clientId: rc.clientId, runId: rc.runId || "", rc, srv });
      });
    });
    return out;
  }
  function findRemote(d) {
    if (!d) return null;
    return remoteItems().find((x) => x.serverId === d.serverId && x.clientId === d.clientId && x.runId === (d.runId || "")) || null;
  }
  function makeDetail(serverId, clientId, runId) {
    return {
      serverId: serverId, clientId: clientId, runId: runId || "",
      snap: null, draft: null, tomlDraft: "", loading: true, err: "",
      sub: "form", rtt: null, allowUpstream: false,
    };
  }

  /* ---------------- 跨面板跳转联动 ---------------- */
  // 其他面板（frps 的「远控」按钮等）可设置 App.state.remoteTarget = {serverId, clientId, runId}
  // 或 App.state.p2pTarget = {serverId}，进入本视图时自动打开对应详情/向导。
  function consumeJumps() {
    const s = A.state;
    if (!s) return;
    const t = s.remoteTarget;
    if (t && t.serverId && t.clientId) {
      s.remoteTarget = null;
      st.tab = "clients";
      st.dirty = false;
      st.saveErr = "";
      st.detail = makeDetail(t.serverId, t.clientId, t.runId || "");
      void fetchSnapshot(true);
    }
    const p = s.p2pTarget;
    if (p) {
      s.p2pTarget = null;
      st.tab = "p2p";
      const w = wizardState();
      if (p.serverId && (A.state.servers || []).some((x) => x.id === p.serverId)) {
        w.serverId = p.serverId;
        w.hostKey = "";
        w.visitorKey = "";
      }
    }
  }

  /* ---------------- 远端快照 ---------------- */
  async function fetchSnapshot(silent) {
    const d = st.detail;
    if (!d) return;
    const key = detailKey(d);
    d.loading = !silent;
    d.err = "";
    const t0 = nowMs();
    let snap;
    try {
      snap = await A.api.get(rcPath(d));
    } catch (e) {
      const cur = st.detail;
      if (!cur || detailKey(cur) !== key) return;
      cur.loading = false;
      cur.err = (e && e.message) || "未知错误";
      st.rtt[key] = { ok: false, at: Date.now(), err: cur.err };
      A.toast("读取远端配置失败：" + cur.err, "err");
      render();
      return;
    }
    const ms = Math.max(0, Math.round(nowMs() - t0));
    const cur = st.detail;
    if (!cur || detailKey(cur) !== key) return;
    cur.snap = snap || {};
    cur.draft = deepClone(cur.snap.profile || {});
    cur.tomlDraft = typeof cur.snap.toml === "string" ? cur.snap.toml : "";
    cur.loading = false;
    cur.rtt = ms;
    st.rtt[key] = { ok: true, ms: ms, at: Date.now() };
    st.dirty = false;
    if (!silent) A.toast("已读取远端客户端配置 · 往返 " + ms + " ms");
    render();
  }

  /* ---------------- 延迟测量 ---------------- */
  function autoMeasure() {
    if (st.tab !== "clients" || st.detail) return;
    if (document.hidden) return;
    const due = remoteItems().filter((it) => {
      const k = detailKey(it);
      const r = st.rtt[k];
      return (!r || Date.now() - r.at > RTT_TTL) && !st.rttBusy[k];
    }).slice(0, 8);
    due.forEach((it, i) => setTimeout(() => { void measureOne(it); }, i * 260));
  }
  async function measureOne(it) {
    const k = detailKey(it);
    if (st.rttBusy[k]) return;
    st.rttBusy[k] = true;
    const t0 = nowMs();
    try {
      await A.api.get(rcPath(it));
      st.rtt[k] = { ok: true, ms: Math.max(0, Math.round(nowMs() - t0)), at: Date.now() };
    } catch (e) {
      st.rtt[k] = { ok: false, at: Date.now(), err: (e && e.message) || "请求失败" };
    }
    delete st.rttBusy[k];
    const pane = A.$("paneTopology");
    const el = pane && pane.querySelector('[data-rtt="' + cssEsc(k) + '"]');
    if (el) el.textContent = rttText(st.rtt[k]);
  }

  /* ---------------- 渲染入口 ---------------- */
  function render() {
    const pane = A.$("paneTopology");
    if (!pane) return;
    consumeJumps();
    const focus = captureFocus(pane);
    pane.innerHTML = headerHTML() + bodyHTML();
    bindPane(pane);
    restoreFocus(pane, focus);
    A.setSide(sideHTML());
    autoMeasure();
  }

  function headerHTML() {
    const count = remoteItems().length;
    const servers = (A.state.servers || []).length;
    return '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>远控与 P2P</h2>' +
      '<span class="badge-soft">' + count + ' 台可远控</span><span class="spacer"></span>' +
      '<button type="button" class="btn btn-tiny btn-ghost" data-topo-act="refresh"><svg class="i" aria-hidden="true"><use href="#i-reload"/></svg>刷新状态</button></header>' +
      '<p class="sec-sub">服务端通过已建立的 frpc 连接直接修改远端客户端配置；也可以把两端客户端组成 XTCP / STCP / SUDP 点对点通道。当前 ' + servers + ' 个服务端实例。</p>' +
      '<nav class="subnav" aria-label="远控与 P2P 子标签">' +
      '<button type="button" class="sbtn' + (st.tab === "clients" ? " on" : "") + '" data-topo-act="tab:clients" aria-selected="' + (st.tab === "clients") + '">已接入客户端</button>' +
      '<button type="button" class="sbtn' + (st.tab === "p2p" ? " on" : "") + '" data-topo-act="tab:p2p" aria-selected="' + (st.tab === "p2p") + '">P2P 向导</button>' +
      '</nav></section>';
  }

  function bodyHTML() {
    if (st.tab === "p2p") return wizardHTML();
    if (st.detail) return detailHTML();
    return listHTML();
  }

  /* ---------------- 已接入客户端：列表 ---------------- */
  function listHTML() {
    const items = remoteItems();
    if (!items.length) {
      const srvCount = (A.state.servers || []).length;
      return '<section class="topo"><div class="empty">' +
        '<img class="sticker" src="assets/s_39.webp" alt="" loading="lazy" />' +
        '<p class="empty-t">还没有已接入的客户端</p>' +
        '<p class="empty-s">客户端连上服务端后会出现在这里。</p>' +
        '<p class="empty-s">在本机「客户端」实例里把服务端地址指向已启动的 frps 并启动 frpc，它就会上报远控控制通道，之后可以直接在这里读取和修改它的 frpc 配置。</p>' +
        '<div class="hero-actions">' +
        '<button type="button" class="btn btn-primary" data-topo-act="goto-frpc"><svg class="i" aria-hidden="true"><use href="#i-plug"/></svg>去配置客户端</button>' +
        '<button type="button" class="btn btn-ghost" data-topo-act="tab:p2p"><svg class="i" aria-hidden="true"><use href="#i-node"/></svg>直接打开 P2P 向导</button>' +
        (srvCount ? '' : '<button type="button" class="btn btn-ghost" data-topo-act="new-srv"><svg class="i" aria-hidden="true"><use href="#i-plus"/></svg>新建服务端实例</button>') +
        '</div></div></section>' +
        '<p class="hint">延迟 = 通过服务端连接向远端实例请求一次配置快照的往返时间；进入本页时自动测量，120 秒内不重复。</p>';
    }

    const bySrv = new Map();
    items.forEach((it) => {
      if (!bySrv.has(it.serverId)) bySrv.set(it.serverId, []);
      bySrv.get(it.serverId).push(it);
    });
    let html = "";
    bySrv.forEach((list, sid) => {
      const srv = srvOf(sid);
      const rt = A.runtime(sid) || {};
      const running = rt.state === "running";
      html += '<section class="sec">' +
        '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>' + esc(srv ? srv.name : sid) + '</h2>' +
        '<span class="sec-sub">' + esc(srv ? ((srv.bindAddr || "0.0.0.0") + ":" + srv.bindPort) : "服务端") + '</span>' +
        '<span class="spacer"></span>' +
        '<span class="badge-soft">' + list.length + ' 台已接入</span>' +
        '<span class="pill ' + (running ? "ok" : "off") + '">' + (running ? "服务端运行中" : "服务端未运行") + '</span>' +
        '<button type="button" class="btn btn-tiny btn-ghost" data-topo-act="p2p-for-server" data-srv="' + esc(sid) + '"><svg class="i" aria-hidden="true"><use href="#i-node"/></svg>用这台服务端做 P2P</button></header>' +
        '<p class="hint">该服务端可通过已建立的连接远控下列客户端；卡片上的延迟是刚刚一次快照请求的往返时间。</p>' +
        '<div class="tgrid">' + list.map(cardHTML).join("") + '</div></section>';
    });
    html += '<p class="hint">只读说明：卡片里的在线状态、来源地址、延迟与 runId 都来自远端上报，仅用于展示；点击卡片进入远控编辑后才会读取可修改的配置。</p>';
    return html;
  }

  function cardHTML(it) {
    const rc = it.rc;
    const k = detailKey(it);
    const online = !!rc.online;
    const hb = hbAge(rc);
    const host = rc.hostname || rc.clientName || it.clientId;
    const src = rc.remoteAddr ? " · " + rc.remoteAddr : "";
    const title = "主机 " + host + " · 客户端 " + (rc.clientName || it.clientId) + " · runId " + (it.runId || "（无）");
    return '<article class="tcard p-click" role="button" tabindex="0" data-topo-act="open" ' +
      'data-srv="' + esc(it.serverId) + '" data-cli="' + esc(it.clientId) + '" data-run="' + esc(it.runId) + '" ' +
      'title="' + esc(title) + '" aria-label="远控 ' + esc(rc.clientName || it.clientId) + '">' +
      '<div class="tc-top"><b>' + esc(rc.clientName || it.clientId) + '</b><span class="proto">' + esc(rc.os || "node") + '</span></div>' +
      '<p class="tc-rt">来源 host：' + esc(host + src) + '</p>' +
      '<p class="tc-rt">runId：' + esc(it.runId || "（未上报）") + ' · 心跳 ' + esc(agoText(hb)) + '</p>' +
      '<div class="tc-foot p-tc-foot"><span class="pill ' + (online ? "ok" : "off") + '">' + (online ? "在线" : "离线") + '</span>' +
      '<span>延迟 <b data-rtt="' + esc(k) + '">' + esc(rttText(st.rtt[k])) + '</b></span>' +
      '<span>' + (rc.proxyCount || 0) + ' 条映射</span></div></article>';
  }

  /* ---------------- 已接入客户端：详情 ---------------- */
  function subTab(key, label) {
    const d = st.detail;
    return '<button type="button" class="sbtn' + (d && d.sub === key ? " on" : "") + '" data-topo-act="sub:' + key + '" aria-selected="' + (d && d.sub === key) + '">' + esc(label) + '</button>';
  }

  function detailHTML() {
    const d = st.detail;
    let html = detailBannerHTML();
    if (d.err) {
      return html + '<section class="topo"><div class="empty">' +
        '<img class="sticker" src="assets/s_39.webp" alt="" loading="lazy" />' +
        '<p class="empty-t">读取远端客户端配置失败</p>' +
        '<p class="empty-s">' + esc(d.err) + '</p>' +
        '<p class="empty-s">常见原因：该客户端已断开连接、控制通道未就绪，或远端关闭了「允许服务端远控本机」。</p>' +
        '<div class="hero-actions"><button type="button" class="btn btn-primary" data-topo-act="refresh-snap"><svg class="i" aria-hidden="true"><use href="#i-reload"/></svg>重试</button>' +
        '<button type="button" class="btn btn-ghost" data-topo-act="back">返回列表</button></div></div></section>';
    }
    if (d.loading || !d.draft) {
      return html + '<section class="topo"><div class="load">' +
        '<div class="load-row"><b>连接</b><span class="load-bar"><i style="width:38%"></i></span></div>' +
        '<div class="load-row"><b>快照</b><span class="load-bar"><i style="width:66%"></i></span></div>' +
        '<div class="load-row"><b>TOML</b><span class="load-bar"><i style="width:52%"></i></span></div></div>' +
        '<p class="hint">正在通过服务端连接读取远端客户端配置…</p></section>';
    }
    html += detailMetaHTML();
    html += '<nav class="subnav" aria-label="远端详情子标签">' + subTab("form", "参数表单") + subTab("toml", "TOML 编辑") + subTab("logs", "运行信息（只读）") + '</nav>';
    if (d.sub === "toml") html += detailTomlHTML();
    else if (d.sub === "logs") html += detailLogsHTML();
    else html += detailFormHTML();
    return html;
  }

  function detailBannerHTML() {
    const d = st.detail;
    const srv = srvOf(d.serverId);
    const item = findRemote(d);
    const rc = item ? item.rc : null;
    const sum = (d.snap && d.snap.summary) || {};
    const online = rc ? !!rc.online : sum.online !== false;
    const ctrlOk = rc ? !!rc.ctrlReady : !!sum.ctrlReady;
    const hostname = sum.hostname || (rc && rc.hostname) || d.clientId;
    const name = (d.draft && d.draft.name) || (d.snap && d.snap.profile && d.snap.profile.name) || d.clientId;
    return '<section class="topo"><div class="topo-head p-topo-head">' +
      '<span class="topo-node"><svg class="i" aria-hidden="true"><use href="#i-server"/></svg><span><b>' + esc(srv ? srv.name : d.serverId) + '</b><em>' +
      esc(srv ? ((srv.bindAddr || "0.0.0.0") + ":" + srv.bindPort) : "服务端实例") + '</em></span></span>' +
      '<span class="topo-arrow" aria-hidden="true"></span>' +
      '<span class="topo-node"><svg class="i" aria-hidden="true"><use href="#i-plug"/></svg><span><b>' + esc(name) + '</b><em>' + esc(hostname) + '</em></span></span>' +
      '<span class="pill ' + (online ? "ok" : "off") + '">' + (online ? "在线" : "离线 / 已断开") + '</span>' +
      (ctrlOk ? "" : '<span class="pill warn">控制通道未就绪</span>') + '</div>' +
      '<p class="hint">这是「通过服务端连接远控的远端客户端」，不是本机实例；读取与下发都经由 frps 连接转发，断线后无法保存。</p>' +
      '<div class="hero-actions">' +
      '<button type="button" class="btn btn-ghost" data-topo-act="back"><svg class="i" aria-hidden="true"><use href="#i-chevron"/></svg>返回已接入列表</button>' +
      '<button type="button" class="btn btn-tiny" data-topo-act="refresh-snap"><svg class="i" aria-hidden="true"><use href="#i-reload"/></svg>刷新快照</button>' +
      '<button type="button" class="btn btn-tiny" data-topo-act="reload"><svg class="i" aria-hidden="true"><use href="#i-play"/></svg>远端热重载</button>' +
      '</div></section>';
  }

  function detailMetaHTML() {
    const d = st.detail;
    const snap = d.snap || {};
    const sum = snap.summary || {};
    const rt = snap.runtime || {};
    const item = findRemote(d);
    const rc = item ? item.rc : null;
    const key = detailKey(d);
    const rtt = d.rtt != null ? d.rtt + " ms" : rttText(st.rtt[key]);
    const plat = [sum.os, sum.arch].filter(Boolean).join(" / ") || "—";
    const ver = [sum.appVersion ? "本体 v" + sum.appVersion : "", sum.frpVersion ? "frp " + sum.frpVersion : ""].filter(Boolean).join(" · ") || "—";
    const runState = rt.state || (rc && rc.online ? "running" : "—");
    return '<dl class="kv p-kv">' +
      '<div><dt>远端主机</dt><dd>' + esc(sum.hostname || "—") + '</dd></div>' +
      '<div><dt>来源地址</dt><dd>' + esc(sum.remoteAddr || "NAT 后不可见") + '</dd></div>' +
      '<div><dt>平台</dt><dd>' + esc(plat) + '</dd></div>' +
      '<div><dt>版本</dt><dd>' + esc(ver) + '</dd></div>' +
      '<div><dt>接入时间</dt><dd>' + esc(timeText(sum.connectedAt)) + '</dd></div>' +
      '<div><dt>最后心跳</dt><dd>' + esc(agoText(hbAge(sum))) + '</dd></div>' +
      '<div><dt>本次往返</dt><dd>' + esc(rtt) + '</dd></div>' +
      '<div><dt>映射条数</dt><dd>' + esc(String(sum.proxyCount == null ? 0 : sum.proxyCount)) + '</dd></div>' +
      '</dl>' +
      '<div class="cli-rows">' +
      row("i-key", "runId", d.runId || "（未上报）") +
      row("i-node", "clientId", d.clientId) +
      row("i-link", "控制通道", sum.ctrlProxyName || (rc && rc.ctrlProxyName) || "—") +
      row("i-clock", "运行状态", String(runState) + (rt.pid ? " · PID " + rt.pid : "")) +
      '</div>' +
      '<p class="hint">以上为远端上报的只读运行信息；要修改配置请用下方表单，点「保存并热重载」后才会推送到远端。</p>';
  }

  function tunnelForm(t, i) {
    const type = String(t.type || "tcp").toUpperCase();
    const visitor = String(t.mode || "").toLowerCase() === "visitor";
    return '<div class="add-tunnel" data-tun="' + i + '">' +
      '<h4 class="p-tun-head">' + esc(t.name || "(未命名隧道)") + ' <span class="proto">' + esc(type) + '</span>' +
      (visitor ? ' <span class="pill warn">访问端</span>' : '') +
      (t.enabled === false ? ' <span class="pill off">已停用</span>' : '') +
      '<button type="button" class="row-del" data-topo-act="del-tun" data-idx="' + i + '" aria-label="删除隧道 ' + esc(t.name || "") + '">×</button></h4>' +
      A.renderFields(A.TUNNEL_FIELDS, t) + '</div>';
  }

  function detailFormHTML() {
    const d = st.detail;
    const prof = d.draft || {};
    const tunnels = Array.isArray(prof.tunnels) ? prof.tunnels : [];
    return '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>远端 frpc 参数</h2>' +
      '<span class="badge-soft">' + tunnels.length + ' 条隧道</span><span class="spacer"></span>' +
      '<span class="sec-sub">表单与远端 frpc.toml 双向对应</span></header>' +
      '<p class="hint">这里编辑的是「远端那台机器」上的客户端配置，不是本机实例。密钥字段显示 ' + MASK + ' 表示保留远端原值（原样提交即可，不会把掩码写回配置）。</p>' +
      '<div class="topo" id="rcGlobalBox">' + A.renderFields(A.CLIENT_FIELDS, prof) + '</div></section>' +
      '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>隧道规则</h2><span class="badge-soft">' + tunnels.length + ' 条</span><span class="spacer"></span>' +
      '<button type="button" class="btn btn-tiny btn-ghost" data-topo-act="add-tun"><svg class="i" aria-hidden="true"><use href="#i-plus"/></svg>新增隧道</button></header>' +
      (tunnels.length ? tunnels.map(tunnelForm).join("") : '<p class="empty-text">这个远端客户端还没有隧道规则。</p>') +
      '</section>' +
      '<section class="sec">' +
      '<div class="hero-actions">' +
      '<button type="button" class="btn btn-primary" data-topo-act="save"' + (st.busy ? " disabled" : "") + '><svg class="i" aria-hidden="true"><use href="#i-save"/></svg>' + (st.busy ? "下发中…" : "保存并热重载") + '</button>' +
      '<button type="button" class="btn btn-ghost" data-topo-act="refresh-snap"><svg class="i" aria-hidden="true"><use href="#i-reload"/></svg>重新读取远端</button>' +
      '</div>' +
      '<label class="sw-row"><span>允许修改上游连接参数（服务端地址 / 端口 / 鉴权 / 协议）；默认锁死，防止改错后远端失联</span><input type="checkbox" class="sw" data-detail="allowUpstream"' + (d.allowUpstream ? " checked" : "") + '><i class="sw-ui" aria-hidden="true"></i></label>' +
      (st.saveErr ? '<div class="err-band">' + esc(st.saveErr) + '</div>' : '') +
      '<p class="hint">「允许服务端远控本机」由远端实例本地决定：远端保存时会保留它自己的值（避免远控通道把自己关掉），这里的开关只对本地实例生效。Ctrl / ⌘ + S 也可以直接保存。</p>' +
      '</section>';
  }

  function detailTomlHTML() {
    const d = st.detail;
    const raw = String(d.tomlDraft || "");
    const lines = raw ? raw.split("\n").length : 0;
    return '<section class="sec">' +
      '<div class="toml"><div class="toml-head"><span class="fd" aria-hidden="true"></span><b>frpc.toml · 远端实例</b>' +
      '<span class="cnt" id="rcTomlCnt">' + lines + ' 行</span><span class="spacer"></span>' +
      '<button type="button" class="btn btn-tiny" data-topo-act="toml-reset">还原为远端快照</button></div>' +
      '<div class="toml-body"><textarea id="rcTomlText" class="p-toml-area" rows="16" spellcheck="false" aria-label="远端 frpc.toml">' + esc(raw) + '</textarea></div>' +
      '<div class="toml-foot"><span>远端会先解析这段 TOML 再热重载；' + MASK + ' 处表示保留原值</span><span class="spacer"></span>' +
      '<button type="button" class="btn btn-primary" data-topo-act="save-toml"><svg class="i" aria-hidden="true"><use href="#i-save"/></svg>保存 TOML 并热重载</button></div></div>' +
      '<p class="hint">整份 frpc.toml 直接下发：解析失败时远端会保留原配置；TOML 里没写的参数不会由表单补回，请谨慎删行。</p>' +
      (st.saveErr ? '<div class="err-band">' + esc(st.saveErr) + '</div>' : '') +
      '</section>';
  }

  function logLineHTML(raw) {
    const s = String(raw == null ? "" : raw);
    const m = s.match(/^(\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:?\d\d)?)\s+\[?([A-Za-z]+)\]?\s*(.*)$/);
    if (!m) return '<div class="log"><p>' + esc(s) + '</p></div>';
    const lv = m[2].toLowerCase();
    const cls = lv.indexOf("err") === 0 || lv === "fatal" ? "err" : (lv.indexOf("warn") === 0 ? "warn" : "info");
    return '<div class="log ' + cls + '"><time>' + esc(m[1].replace("T", " ").slice(11, 19)) + '</time>' +
      '<span class="lv">' + esc(m[2].toUpperCase()) + '</span><p>' + esc(m[3]) + '</p></div>';
  }

  function detailLogsHTML() {
    const d = st.detail;
    const rt = (d.snap && d.snap.runtime) || {};
    const logs = Array.isArray(d.snap && d.snap.logs) ? d.snap.logs : [];
    return '<section class="topo">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>远端运行信息</h2><span class="pill off">只读</span><span class="spacer"></span>' +
      '<span class="sec-sub">来自远端实例的实时快照</span></header>' +
      '<dl class="kv p-kv">' +
      '<div><dt>运行状态</dt><dd>' + esc(rt.state || "—") + '</dd></div>' +
      '<div><dt>PID</dt><dd>' + esc(rt.pid ? String(rt.pid) : "—") + '</dd></div>' +
      '<div><dt>启动时间</dt><dd>' + esc(timeText(rt.startedAt)) + '</dd></div>' +
      '<div><dt>最后错误</dt><dd>' + esc(rt.lastError || "无") + '</dd></div>' +
      '</dl>' +
      '<p class="hint">以下为远端 frpc 实例最近的日志输出，只读；密钥类字段已由远端脱敏。</p>' +
      '<div class="logs">' + (logs.length ? logs.map(logLineHTML).join("") : '<div class="log"><p>暂无远端日志输出</p></div>') + '</div>' +
      '</section>';
  }

  /* ---------------- 远端表单收集 / 校验 / 保存 ---------------- */
  function collectDetail() {
    const d = st.detail;
    const pane = A.$("paneTopology");
    if (!d || !d.draft || !pane) return d ? d.draft : null;
    const box = pane.querySelector("#rcGlobalBox");
    if (box) Object.assign(d.draft, A.collectFields(box, A.CLIENT_FIELDS));
    const tunnels = Array.isArray(d.draft.tunnels) ? d.draft.tunnels : [];
    Array.prototype.forEach.call(pane.querySelectorAll("[data-tun]"), (el) => {
      const i = Number(el.dataset.tun);
      if (!(i >= 0) || !tunnels[i]) return;
      const f = A.collectFields(el, A.TUNNEL_FIELDS);
      const t = Object.assign({}, tunnels[i]);
      t.name = f.name;
      t.type = f.type;
      t.enabled = !!f.enabled;
      t.localIP = f.localIP;
      t.localPort = f.localPort;
      t.remotePort = f.remotePort;
      t.customDomains = splitList(f.customDomains);
      t.subDomain = f.subdomain;
      t.secretKey = f.secretKey;
      t.serverName = f.serverName;
      tunnels[i] = t;
    });
    d.draft.tunnels = tunnels;
    return d.draft;
  }

  function validateProfile(p, allowUpstream) {
    if (!p) return "没有可保存的配置";
    if (!String(p.name || "").trim()) return "客户端实例名称不能为空";
    const tunnels = Array.isArray(p.tunnels) ? p.tunnels : [];
    const names = [];
    for (let i = 0; i < tunnels.length; i++) {
      const t = tunnels[i];
      const nm = String(t.name || "").trim();
      const label = "第 " + (i + 1) + " 条隧道";
      if (!nm) return label + "缺少名称";
      if (/\s/.test(nm) || /["'\\]/.test(nm) || nm.length > 64) return nm + "：名称不能有空格/引号，最长 64 个字符";
      if (names.indexOf(nm) >= 0) return "隧道名称重复：" + nm;
      names.push(nm);
      const visitor = String(t.mode || "").toLowerCase() === "visitor";
      // 访问端规则的 localPort 是本地监听端口：XTCP 自动回退的 visitors 会写成 -1（无独立端口），不能拦。
      if (!visitor && t.enabled !== false) {
        if (!portOk(t.localPort)) return nm + "：本机端口需在 1~65535 之间";
        if ((t.type === "tcp" || t.type === "udp") && Number(t.remotePort) > 65535) return nm + "：服务端端口需在 1~65535 之间";
      }
      if (visitor && Number(t.localPort) > 65535) return nm + "：本地绑定端口需在 1~65535 之间";
      if (!visitor && (t.type === "stcp" || t.type === "sudp" || t.type === "xtcp") && !String(t.secretKey || "").trim()) {
        return nm + "：STCP / SUDP / XTCP 规则必须填写密钥（保持 " + MASK + " 表示沿用远端原值）";
      }
    }
    if (allowUpstream) {
      if (!String(p.serverAddr || "").trim()) return "允许修改上游时必须填写服务端地址";
      if (!portOk(p.serverPort)) return "服务端端口需在 1~65535 之间";
    }
    return "";
  }

  function prepareProfile(p) {
    const out = deepClone(p) || {};
    out.tunnels = (Array.isArray(out.tunnels) ? out.tunnels : []).map((t) => {
      const c = Object.assign({}, t);
      if (typeof c.customDomains === "string") c.customDomains = splitList(c.customDomains);
      if (!Array.isArray(c.customDomains)) delete c.customDomains;
      if (c.subdomain !== undefined && c.subDomain === undefined) { c.subDomain = c.subdomain; delete c.subdomain; }
      return c;
    });
    return out;
  }

  function doSave() {
    const d = st.detail;
    if (!d || !d.draft) { A.toast("还没有读取到远端配置", "err"); return; }
    collectDetail();
    const err = validateProfile(d.draft, d.allowUpstream);
    if (err) { st.saveErr = err; render(); A.toast(err, "err"); return; }
    st.saveErr = "";
    const who = d.draft.name || d.clientId;
    A.confirmDialog("把配置下发到远端客户端？",
      "将通过服务端「" + srvName(d.serverId) + "」的连接，把这份 frpc 配置推送到远端实例「" + who + "」并立即热重载；密钥字段保持 " + MASK + " 时沿用远端原值。",
      "下发并热重载",
      async () => {
        const key = detailKey(d);
        try {
          st.busy = true;
          render();
          const res = await A.api.post(RC + "/save", {
            serverId: d.serverId,
            clientId: d.clientId,
            runId: d.runId,
            profile: prepareProfile(d.draft),
            allowUpstreamChange: !!d.allowUpstream,
          });
          const cur = st.detail;
          if (cur && detailKey(cur) === key) {
            cur.snap = cur.snap || {};
            if (res && res.profile) { cur.snap.profile = res.profile; cur.draft = deepClone(res.profile); }
            if (res && typeof res.toml === "string") { cur.snap.toml = res.toml; cur.tomlDraft = res.toml; }
          }
          st.busy = false;
          st.dirty = false;
          st.saveErr = "";
          A.toast("已下发远端配置并完成热重载");
          render();
          try { await A.refresh(true); } catch (e) { /* 状态刷新失败不影响已完成的保存 */ }
        } catch (e) {
          st.busy = false;
          st.saveErr = (e && e.message) || "下发失败";
          A.toast("下发失败：" + st.saveErr, "err");
          render();
        }
      });
  }

  function doSaveToml() {
    const d = st.detail;
    if (!d) return;
    const pane = A.$("paneTopology");
    const ta = pane && pane.querySelector("#rcTomlText");
    if (ta) d.tomlDraft = ta.value;
    const raw = String(d.tomlDraft || "");
    if (!raw.trim()) { A.toast("TOML 不能为空", "err"); return; }
    A.confirmDialog("覆盖远端 frpc.toml 并热重载？",
      "远端会先解析这段 TOML，解析失败会保留原配置，成功后立即热重载实例。",
      "保存 TOML",
      async () => {
        const key = detailKey(d);
        try {
          st.busy = true;
          render();
          const res = await A.api.post(RC + "/save-toml", {
            serverId: d.serverId,
            clientId: d.clientId,
            runId: d.runId,
            toml: raw,
            allowUpstreamChange: !!d.allowUpstream,
          });
          const cur = st.detail;
          if (cur && detailKey(cur) === key) {
            cur.snap = cur.snap || {};
            if (res && res.profile) { cur.snap.profile = res.profile; cur.draft = deepClone(res.profile); }
            if (res && typeof res.toml === "string") { cur.snap.toml = res.toml; cur.tomlDraft = res.toml; }
          }
          st.busy = false;
          st.dirty = false;
          st.saveErr = "";
          A.toast("已向远端下发 frpc.toml 并完成热重载");
          render();
          try { await A.refresh(true); } catch (e) { /* 忽略状态刷新失败 */ }
        } catch (e) {
          st.busy = false;
          st.saveErr = (e && e.message) || "TOML 下发失败";
          A.toast("TOML 下发失败：" + st.saveErr, "err");
          render();
        }
      });
  }

  function doReload() {
    const d = st.detail;
    if (!d) return;
    A.confirmDialog("让远端实例热重载？",
      "会通知远端 frpc 重新加载它磁盘上的当前配置（不会推送本页未保存的草稿）。",
      "立即热重载",
      async () => {
        try {
          await A.api.post(RC + "/reload", { serverId: d.serverId, clientId: d.clientId, runId: d.runId });
          A.toast("远端实例已热重载");
          await fetchSnapshot(true);
          try { await A.refresh(true); } catch (e) { /* 忽略状态刷新失败 */ }
        } catch (e) {
          A.toast("远端热重载失败：" + ((e && e.message) || "未知错误"), "err");
        }
      });
  }

  /* ---------------- P2P 向导 ---------------- */
  function wizardState() {
    if (!st.wizard) {
      const withRemote = (A.state.servers || []).find((s) => ((A.runtime(s.id) || {}).remoteClients || []).length);
      const fallback = srvOf(A.state.selectedSrv) || (A.state.servers || [])[0] || null;
      const srv = withRemote || fallback;
      st.wizard = {
        step: 1,
        serverId: srv ? srv.id : "",
        type: "xtcp",
        baseName: "p2p-" + rand(4),
        hostKey: "",
        hostIP: "127.0.0.1",
        hostPort: "7777",
        visitorKey: "",
        visitorPort: "17777",
        secret: rand(16),
        keepOpen: true,
        fallback: true,
        overwrite: false,
      };
    }
    const w = st.wizard;
    if (w.serverId && !srvOf(w.serverId)) { w.serverId = ""; w.hostKey = ""; w.visitorKey = ""; }
    return w;
  }

  function wizardRemotes(w) {
    const srv = srvOf(w.serverId);
    if (!srv) return [];
    return ((A.runtime(srv.id) || {}).remoteClients || []).filter((rc) => rc && rc.clientId);
  }
  function findWizardRemote(w, key) {
    if (!key) return null;
    const p = splitItemKey(key);
    return wizardRemotes(w).find((rc) => rc.clientId === p.clientId && (rc.runId || "") === p.runId) || null;
  }

  function defaultHostSnippet(w, secret) {
    const name = String(w.baseName || "p2p-link").trim() || "p2p-link";
    const sec = String(secret == null ? w.secret : secret) || "";
    const lines = [
      "# 被访问端（服务提供方）— 粘贴进它的 frpc.toml",
      "[[proxies]]",
      'name = "' + name + '"',
      'type = "' + String(w.type || "xtcp") + '"',
      'localIP = "' + (String(w.hostIP || "").trim() || "127.0.0.1") + '"',
      "localPort = " + (Number(w.hostPort) || 0),
      'secretKey = "' + sec + '"',
      "transport.useEncryption = true",
      "transport.useCompression = true",
    ];
    if (w.type === "xtcp" && w.fallback) {
      lines.push("", "# XTCP 打洞回退保底通道", "[[proxies]]", 'name = "' + name + '-fallback"', 'type = "stcp"',
        'localIP = "' + (String(w.hostIP || "").trim() || "127.0.0.1") + '"', "localPort = " + (Number(w.hostPort) || 0),
        'secretKey = "' + sec + '"', "transport.useEncryption = true", "transport.useCompression = true");
    }
    return lines.join("\n") + "\n";
  }

  function visitorSnippet(w) {
    const name = String(w.baseName || "p2p-link").trim() || "p2p-link";
    const sec = String(w.secret || "");
    const lines = [
      "# 访问端（发起方）— 粘贴进它的 frpc.toml",
      "[[visitors]]",
      'name = "' + name + '-visitor"',
      'type = "' + String(w.type || "xtcp") + '"',
      'serverName = "' + name + '"',
      'secretKey = "' + sec + '"',
      'bindAddr = "127.0.0.1"',
      "bindPort = " + (Number(w.visitorPort) || 0),
      "transport.useEncryption = true",
      "transport.useCompression = true",
    ];
    if (w.type === "xtcp") {
      lines.push("keepTunnelOpen = " + (w.keepOpen ? "true" : "false"));
      if (w.fallback) lines.push('fallbackTo = "' + name + '-fb-visitor"', "fallbackTimeoutMs = 800");
    }
    return lines.join("\n") + "\n";
  }

  function wizardError(step) {
    const w = wizardState();
    const host = findWizardRemote(w, w.hostKey);
    const vis = findWizardRemote(w, w.visitorKey);
    if (step === 1) {
      if (!P2P_TYPES[w.type]) return "请选择通道类型（XTCP / STCP / SUDP）";
      const name = String(w.baseName || "").trim();
      if (!name) return "请给这条 P2P 通道起一个标识基名";
      if (!/^[A-Za-z0-9_.-]{1,40}$/.test(name)) return "标识基名只能用字母、数字、点、下划线、横线，最长 40 个字符";
      if (!portOk(w.hostPort)) return "本地端口需在 1~65535 之间";
      if (w.hostKey) {
        if (!w.serverId) return "选择被访问端前请先选定协调服务端";
        if (!host) return "被访问端不在当前服务端的已接入列表里，请重新选择";
        if (!ipOk(w.hostIP)) return "被访问端本地目标 IP 格式不正确";
      }
      return "";
    }
    if (w.visitorKey && !host) return "选择访问端时必须同时选择被访问端（P2P 需要两端）";
    if (w.visitorKey && !w.serverId) return "选择访问端前请先选定协调服务端";
    if (w.hostKey && w.visitorKey && w.hostKey === w.visitorKey) return "被访问端与访问端不能是同一个客户端实例";
    if (!portOk(w.visitorPort)) return "对端端口需在 1~65535 之间";
    if (!String(w.secret || "").trim()) return "共享密钥不能为空（可点「随机生成密钥」）";
    if (String(w.secret).trim().length < 8) return "共享密钥至少 8 个字符";
    if (host && host.online === false) return "被访问端当前不在线，无法下发；可以清空被访问端只生成片段";
    if (vis && vis.online === false) return "访问端当前不在线，无法下发；可以清空访问端只生成片段";
    return "";
  }

  function wizardPreviewHTML(w) {
    const step = w.step === 2 ? 2 : 1;
    const code = step === 2 ? visitorSnippet(w) : defaultHostSnippet(w, w.secret);
    return '<div class="p2p-out"><header><span class="dot" aria-hidden="true"></span>' +
      '<b id="p2pPrevTitle">' + (step === 2 ? "访问端片段预览 · visitors" : "被访问端片段预览 · proxies") + '</b>' +
      '<button type="button" data-topo-act="copy-preview">复制</button></header>' +
      '<pre id="p2pPrevCode">' + esc(code) + '</pre></div>';
  }

  function wizardStep1(w) {
    const remotes = wizardRemotes(w);
    const hostOpts = remotes.map((rc) => '<option value="' + esc(itemKey(rc)) + '"' + (w.hostKey === itemKey(rc) ? " selected" : "") + '>' +
      esc(rc.clientName || rc.clientId) + (rc.online ? "" : "（离线）") + '</option>').join("");
    const srvOpts = (A.state.servers || []).map((s) => '<option value="' + esc(s.id) + '"' + (s.id === w.serverId ? " selected" : "") + '>' +
      esc(s.name || s.id) + ' (:' + esc(s.bindPort) + ')</option>').join("");
    return '<label class="field"><span>协调服务端（FRPS）</span><select data-p2p="server" data-w="serverId">' +
      (srvOpts || '<option value="">（暂无服务端实例 · 仅生成片段）</option>') +
      (srvOpts ? '<option value=""' + (w.serverId ? "" : " selected") + '>（不选定 · 仅生成片段）</option>' : "") +
      '</select><em class="hint">两端都通过该服务端的连接下发；不选则只生成片段，由你手工粘贴。</em></label>' +
      '<label class="field"><span>通道类型</span><select data-p2p="type" data-w="type">' +
      Object.keys(P2P_TYPES).map((k) => '<option value="' + k + '"' + (w.type === k ? " selected" : "") + '>' + P2P_TYPES[k].label +
        (k === "xtcp" ? " · 打洞直连" : k === "stcp" ? " · 私密中继" : " · UDP 中继") + '</option>').join("") +
      '</select><em class="hint">' + esc((P2P_TYPES[w.type] || P2P_TYPES.xtcp).desc) + '</em></label>' +
      '<label class="field"><span>隧道标识基名</span><input data-w="baseName" value="' + esc(w.baseName) + '" placeholder="如 home-nas-p2p" />' +
      '<em class="hint">会生成「基名」代理与「基名-visitor」访问端；只允许字母、数字、点、下划线、横线。</em></label>' +
      '<label class="field"><span>被访问端（服务提供方）</span><select data-p2p="host" data-w="hostKey">' +
      '<option value="">（不选定 · 仅生成片段）</option>' + hostOpts + '</select>' +
      '<em class="hint">' + (w.serverId
        ? (remotes.length ? "选一台已把服务跑起来的客户端，例如家里 NAS。" : "该服务端下还没有已接入的客户端，可以先只生成片段。")
        : "先选定服务端才能选择已接入客户端。") + '</em></label>' +
      '<label class="field"><span>被访问端本地目标 IP</span><input data-w="hostIP" value="' + esc(w.hostIP) + '" placeholder="127.0.0.1" /></label>' +
      '<label class="field"><span>本地端口（被访问端服务端口）</span><input data-w="hostPort" type="number" min="1" max="65535" value="' + esc(w.hostPort) + '" placeholder="如 7777" /></label>' +
      (st.wizErr ? '<div class="err-band">' + esc(st.wizErr) + '</div>' : '') +
      '<div class="hero-actions"><button type="button" class="btn btn-primary" data-topo-act="p2p-next">下一步：选择访问端 →</button></div>';
  }

  function summaryRows(w) {
    const srv = srvOf(w.serverId);
    const host = findWizardRemote(w, w.hostKey);
    const vis = findWizardRemote(w, w.visitorKey);
    const rows = [
      ["服务端", srv ? (srv.name || srv.id) : "（未选定 · 仅生成片段）"],
      ["被访问端", host ? (host.clientName || host.clientId) : "（未选定）"],
      ["访问端", vis ? (vis.clientName || vis.clientId) : "（不下发 · 只生成片段）"],
      ["通道类型", (P2P_TYPES[w.type] || P2P_TYPES.xtcp).label],
      ["本地端口", String(w.hostPort || "")],
      ["对端端口", String(w.visitorPort || "")],
      ["共享密钥", w.secret ? String(w.secret).slice(0, 4) + "…（执行后完整显示）" : "（为空将自动生成）"],
    ];
    return rows.map((r) => '<li><span>' + esc(r[0]) + '</span><b>' + esc(r[1]) + '</b></li>').join("");
  }

  function wizardStep2(w) {
    const remotes = wizardRemotes(w);
    const visOpts = remotes.map((rc) => '<option value="' + esc(itemKey(rc)) + '"' + (w.visitorKey === itemKey(rc) ? " selected" : "") + '>' +
      esc(rc.clientName || rc.clientId) + (rc.online ? "" : "（离线）") + '</option>').join("");
    const same = !!(w.hostKey && w.hostKey === w.visitorKey);
    return '<label class="field"><span>访问发起端（谁来连）</span><select data-p2p="visitor" data-w="visitorKey">' +
      '<option value="">（不下发 · 只生成对端片段）</option>' + visOpts + '</select>' +
      '<em class="hint">两端都由本面板远控下发时在这里选对端；否则把右侧片段发给对方自己粘贴。</em></label>' +
      '<label class="field"><span>对端端口（访问端本地监听端口）</span><input data-w="visitorPort" type="number" min="1" max="65535" value="' + esc(w.visitorPort) + '" placeholder="如 17777" /></label>' +
      '<label class="field"><span>共享密钥（secretKey）</span><input data-w="secret" value="' + esc(w.secret) + '" placeholder="至少 8 个字符" />' +
      '<em class="hint">两端必须一致；这是这条通道的唯一凭证，不要公开。</em></label>' +
      '<div class="hero-actions"><button type="button" class="btn btn-tiny btn-ghost" data-topo-act="p2p-gen-secret">随机生成密钥</button></div>' +
      (w.type === "xtcp" ? '<label class="sw-row"><span>保持通道常驻预热（keepTunnelOpen）</span><input type="checkbox" class="sw" data-w="keepOpen"' + (w.keepOpen ? " checked" : "") + '><i class="sw-ui" aria-hidden="true"></i></label>' : "") +
      (w.type === "xtcp" ? '<label class="sw-row"><span>同时配置 STCP 自动回退（严格 NAT 下 800ms 无缝回退）</span><input type="checkbox" class="sw" data-w="fallback"' + (w.fallback ? " checked" : "") + '><i class="sw-ui" aria-hidden="true"></i></label>' : "") +
      '<label class="sw-row"><span>允许覆盖同名已有规则（默认重名时拦截）</span><input type="checkbox" class="sw" data-w="overwrite"' + (w.overwrite ? " checked" : "") + '><i class="sw-ui" aria-hidden="true"></i></label>' +
      '<ul class="wz-sum">' + summaryRows(w) + '</ul>' +
      (same ? '<div class="warn-band"><svg class="i" aria-hidden="true"><use href="#i-warn"/></svg>被访问端与访问端选了同一个客户端实例：P2P 必须两端各一台，请返回上一步或换一个对端。</div>' : "") +
      (st.wizErr ? '<div class="err-band">' + esc(st.wizErr) + '</div>' : "") +
      '<div class="hero-actions">' +
      '<button type="button" class="btn btn-ghost" data-topo-act="p2p-prev">← 上一步</button>' +
      '<button type="button" class="btn btn-primary" data-topo-act="p2p-run"' + (same || st.p2pBusy ? " disabled" : "") + '>' +
      (st.p2pBusy ? "下发中…" : "执行协同下发并生成片段") + '</button></div>';
  }

  function findTomlSection(toml, section, name) {
    const lines = String(toml || "").split("\n");
    const header = "[[" + section + "]]";
    const blocks = [];
    let cur = null;
    const flush = () => { if (cur) { blocks.push(cur); cur = null; } };
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      const t = line.trim();
      if (t === header) { flush(); cur = { head: line, body: [] }; continue; }
      if (cur && (t.indexOf("[[") === 0 || (t.indexOf("[") === 0 && t.indexOf("]") > 0))) { flush(); continue; }
      if (cur) cur.body.push(line);
    }
    flush();
    for (let i = 0; i < blocks.length; i++) {
      const b = blocks[i];
      const joined = b.body.join("\n");
      const m = joined.match(/^\s*name\s*=\s*["']([^"']+)["']/m);
      if (m && m[1] === name) return [b.head].concat(b.body).join("\n").replace(/\s+$/, "") + "\n";
    }
    return "";
  }

  function resultHTML() {
    const r = st.result;
    if (!r) return "";
    const applied = [];
    if (r.hostApplied) applied.push("被访问端");
    if (r.visitorApplied) applied.push("访问端");
    const stateText = applied.length === 2 ? "双端已下发并热重载" : applied.length === 1 ? applied[0] + "已下发，另一端需手工导入" : "未自动下发（仅生成片段）";
    const secret = String(r.secretKey || "");
    return '<section class="sec" id="p2pResult">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>配对结果</h2>' +
      '<span class="pill ok">' + esc(stateText) + '</span><span class="spacer"></span>' +
      '<button type="button" class="btn btn-tiny btn-ghost" data-topo-act="p2p-reset">再配一条</button></header>' +
      '<dl class="kv p-kv">' +
      '<div><dt>隧道标识基名</dt><dd>' + esc(r.tunnelBaseName || "—") + '</dd></div>' +
      '<div><dt>通道类型</dt><dd>' + esc(String(r.p2pType || "").toUpperCase()) + '</dd></div>' +
      '<div><dt>服务端 user</dt><dd>' + esc(r.serverUser || "（未设置）") + '</dd></div>' +
      '<div><dt>生成时间</dt><dd>' + esc(timeText(new Date(r.at || Date.now()).toISOString())) + '</dd></div>' +
      '</dl>' +
      '<div class="cli-rows"><div class="cli-row"><svg class="i" aria-hidden="true"><use href="#i-key"/></svg>' +
      '<span class="nm">共享密钥</span><span class="rt" title="' + esc(secret) + '">' + esc(secret) + '</span>' +
      '<span class="sp"><button type="button" class="btn btn-tiny" data-topo-act="copy-secret">复制</button></span></div></div>' +
      '<div class="p2p">' +
      '<div class="p2p-out"><header><span class="dot" aria-hidden="true"></span><b>被访问端片段 · proxies</b>' +
      '<button type="button" data-topo-act="copy-result" data-which="host">复制</button></header>' +
      '<pre>' + esc(r.hostToml || "") + '</pre></div>' +
      '<div class="p2p-out"><header><span class="dot" aria-hidden="true"></span><b>访问端片段 · visitors</b>' +
      '<button type="button" data-topo-act="copy-result" data-which="visitor">复制</button></header>' +
      '<pre>' + esc(r.visitorTomlSnippet || "") + '</pre></div></div>' +
      '<p class="hint">把片段粘进各自 frpc.toml 的 [[proxies]] / [[visitors]] 段即可复现同一条通道；已自动下发的一端无需重复粘贴。共享密钥是唯一凭证，请只发给对端本人。</p>' +
      '</section>';
  }

  function wizardHTML() {
    const w = wizardState();
    const step = w.step === 2 ? 2 : 1;
    return '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>P2P 协同向导</h2>' +
      '<span class="badge-soft">第 ' + step + ' / 2 步</span><span class="spacer"></span>' +
      '<button type="button" class="btn btn-tiny btn-ghost" data-topo-act="p2p-reset">重置向导</button></header>' +
      '<p class="sec-sub">在两个客户端之间建立 XTCP 打洞 / STCP / SUDP 私密通道：服务端把两端规则一次下发并热重载，同时给出可直接粘贴的 TOML 片段。</p>' +
      '<div class="wz-steps">' +
      '<span class="wz-dot ' + (step === 1 ? "on" : "done") + '"><b>1</b>被访问端与通道</span>' +
      '<span class="wz-dot ' + (step === 2 ? "on" : "") + '"><b>2</b>访问端与密钥</span>' +
      '</div></section>' +
      '<div class="p2p"><div class="topo p2p-form">' + (step === 1 ? wizardStep1(w) : wizardStep2(w)) + '</div>' +
      wizardPreviewHTML(w) + '</div>' + resultHTML();
  }

  /* ---------------- P2P 交互 ---------------- */
  function syncWizard() {
    const pane = A.$("paneTopology");
    if (!pane || !st.wizard) return;
    Array.prototype.forEach.call(pane.querySelectorAll("[data-w]"), (el) => {
      const k = el.dataset.w;
      if (!k) return;
      st.wizard[k] = el.type === "checkbox" ? !!el.checked : el.value;
    });
  }

  function paintPreview() {
    const pane = A.$("paneTopology");
    if (!pane) return;
    const w = wizardState();
    const pre = pane.querySelector("#p2pPrevCode");
    const title = pane.querySelector("#p2pPrevTitle");
    if (pre) pre.textContent = w.step === 2 ? visitorSnippet(w) : defaultHostSnippet(w, w.secret);
    if (title) title.textContent = w.step === 2 ? "访问端片段预览 · visitors" : "被访问端片段预览 · proxies";
    // 右栏摘要跟着输入实时更新，避免「端口显示旧值」的错觉
    if (st.tab === "p2p") A.setSide(sideHTML());
  }

  function nextStep() {
    syncWizard();
    const err = wizardError(1);
    if (err) { st.wizErr = err; render(); A.toast(err, "err"); return; }
    wizardState().step = 2;
    st.wizErr = "";
    render();
  }
  function prevStep() {
    syncWizard();
    wizardState().step = 1;
    st.wizErr = "";
    render();
  }

  function runP2P() {
    syncWizard();
    const w = wizardState();
    const err = wizardError(2);
    if (err) { st.wizErr = err; render(); A.toast(err, "err"); return; }
    const host = findWizardRemote(w, w.hostKey);
    const vis = findWizardRemote(w, w.visitorKey);
    const srv = srvOf(w.serverId);
    const text = "被访问端：" + (host ? host.clientName : "不下发，仅生成片段") +
      " · 本地端口 " + w.hostPort + "；访问端：" + (vis ? vis.clientName : "不下发，仅生成片段") +
      " · 对端端口 " + w.visitorPort + "；通道 " + (P2P_TYPES[w.type] || P2P_TYPES.xtcp).label +
      " · 基名 " + w.baseName + "；服务端：" + (srv ? srv.name : "未选定") +
      "。执行后会在下方给出两端 TOML 片段，已选定的一端会写入并热重载远端 frpc。";
    A.confirmDialog("执行 P2P 协同下发？", text, "下发并生成片段", async () => {
      const payload = {
        serverId: w.serverId,
        tunnelBaseName: String(w.baseName || "").trim(),
        p2pType: w.type,
        secretKey: String(w.secret || "").trim(),
        hostClientId: host ? host.clientId : "",
        hostRunId: host ? (host.runId || "") : "",
        hostLocalIP: String(w.hostIP || "").trim() || "127.0.0.1",
        hostLocalPort: Number(w.hostPort) || 0,
        visitorClientId: vis ? vis.clientId : "",
        visitorRunId: vis ? (vis.runId || "") : "",
        visitorBindIP: "127.0.0.1",
        visitorBindPort: Number(w.visitorPort) || 0,
        keepTunnelOpen: w.type === "xtcp" && !!w.keepOpen,
        enableStcpFallback: w.type === "xtcp" && !!w.fallback,
        overwrite: !!w.overwrite,
      };
      try {
        st.p2pBusy = true;
        st.wizErr = "";
        render();
        const res = await A.api.post(P2P_ENDPOINT, payload) || {};
        let hostToml = defaultHostSnippet(w, res.secretKey || payload.secretKey);
        if (res.hostApplied && host) {
          try {
            const hs = await A.api.get(rcPath(host));
            const sec = findTomlSection(hs && hs.toml, "proxies", res.tunnelBaseName || payload.tunnelBaseName);
            if (sec) hostToml = sec;
          } catch (e2) { /* 读取失败就保留本地按参数生成的片段 */ }
        }
        st.result = {
          ok: true,
          tunnelBaseName: res.tunnelBaseName || payload.tunnelBaseName,
          p2pType: res.p2pType || payload.p2pType,
          secretKey: res.secretKey || payload.secretKey,
          serverUser: res.serverUser || "",
          hostApplied: !!res.hostApplied,
          visitorApplied: !!res.visitorApplied,
          visitorTomlSnippet: res.visitorTomlSnippet || visitorSnippet(w),
          hostToml: hostToml,
          at: Date.now(),
        };
        st.p2pBusy = false;
        wizardState().step = 2;
        A.toast(res.hostApplied || res.visitorApplied ? "P2P 协同已完成下发并生成片段" : "已生成 P2P 配对片段（未自动下发）");
        render();
        setTimeout(() => {
          const pane = A.$("paneTopology");
          const box = pane && pane.querySelector("#p2pResult");
          if (box && box.scrollIntoView) box.scrollIntoView({ behavior: "smooth", block: "start" });
        }, 120);
        try { await A.refresh(true); } catch (e) { /* 忽略状态刷新失败 */ }
      } catch (e) {
        st.p2pBusy = false;
        st.wizErr = (e && e.message) || "P2P 协同失败";
        render();
        A.toast("P2P 协同失败：" + st.wizErr, "err");
      }
    });
  }

  /* ---------------- 右栏 ---------------- */
  function sideHTML() {
    if (st.tab === "p2p") {
      const w = wizardState();
      const srv = srvOf(w.serverId);
      const host = findWizardRemote(w, w.hostKey);
      const vis = findWizardRemote(w, w.visitorKey);
      return '<div class="list-head"><h2>P2P 向导</h2><span class="badge-soft">第 ' + (w.step === 2 ? 2 : 1) + ' / 2 步</span></div>' +
        '<div class="cli-rows">' +
        row("i-server", "协调服务端", srv ? (srv.name || srv.id) : "未选定") +
        row("i-plug", "被访问端", host ? (host.clientName || host.clientId) : "未选定") +
        row("i-node", "访问发起端", vis ? (vis.clientName || vis.clientId) : "不下发") +
        row("i-link", "通道类型", (P2P_TYPES[w.type] || P2P_TYPES.xtcp).label) +
        row("i-clock", "端口", String(w.hostPort || "") + " → " + String(w.visitorPort || "")) +
        '</div>' +
        '<p class="hint">两端都必须已接入同一个服务端；只生成片段时，把片段带到对端本地 WebUI 粘贴即可。</p>' +
        (st.result ? '<div class="warn-band"><svg class="i" aria-hidden="true"><use href="#i-check"/></svg>上次配对已生成两端片段，结果在中间面板下方。</div>' : "");
    }
    if (!st.detail) {
      const n = remoteItems().length;
      return '<div class="list-head"><h2>远控概览</h2><span class="badge-soft">' + n + ' 台</span></div>' +
        '<div class="cli-rows">' +
        row("i-server", "服务端实例", String((A.state.servers || []).length)) +
        row("i-plug", "已接入客户端", String(n)) +
        '</div>' +
        '<p class="hint">客户端通过 frpc 连上服务端后会自动出现在「已接入客户端」，可以在本页直接读取并修改它的配置。</p>';
    }
    const d = st.detail;
    const sum = (d.snap && d.snap.summary) || {};
    const item = findRemote(d);
    const rc = item ? item.rc : null;
    const online = rc ? !!rc.online : sum.online !== false;
    const rtt = d.rtt != null ? d.rtt + " ms" : rttText(st.rtt[detailKey(d)]);
    return '<div class="side-head"><h2>' + esc((d.draft && d.draft.name) || d.clientId) + '</h2>' +
      '<span class="pill ' + (online ? "ok" : "off") + '">' + (online ? "在线" : "离线") + '</span></div>' +
      '<div class="cli-rows">' +
      row("i-server", "服务端", srvName(d.serverId)) +
      row("i-node", "远端主机", sum.hostname || "—") +
      row("i-link", "来源地址", sum.remoteAddr || "—") +
      row("i-clock", "往返延迟", rtt) +
      row("i-wave", "运行状态", (d.snap && d.snap.runtime && d.snap.runtime.state) || "—") +
      row("i-key", "runId", d.runId || "（未上报）") +
      '</div>' +
      '<p class="hint">统计与运行状态为只读；配置修改要在中间面板保存并热重载后才会到远端。</p>' +
      (st.dirty ? '<div class="warn-band"><svg class="i" aria-hidden="true"><use href="#i-warn"/></svg>有未下发的修改，保存前远端保持原样。</div>' : "");
  }

  /* ---------------- 焦点保持（自动刷新时别把光标弄丢） ---------------- */
  function captureFocus(pane) {
    const el = document.activeElement;
    if (!el || !pane.contains(el)) return null;
    let key = null;
    const tunBox = el.closest ? el.closest("[data-tun]") : null;
    if (tunBox && el.dataset && el.dataset.key) key = "tun:" + tunBox.dataset.tun + ":" + el.dataset.key;
    else if (el.dataset && el.dataset.key) key = "g:" + el.dataset.key;
    else if (el.dataset && el.dataset.w) key = "w:" + el.dataset.w;
    else if (el.id) key = "id:" + el.id;
    if (!key) return null;
    let start = null, end = null;
    try { start = el.selectionStart; end = el.selectionEnd; } catch (e) { /* number/checkbox 不支持选区 */ }
    return { key: key, start: start, end: end };
  }
  function restoreFocus(pane, meta) {
    if (!meta) return;
    let el = null;
    if (meta.key.indexOf("id:") === 0) el = pane.querySelector("#" + cssEsc(meta.key.slice(3)));
    else if (meta.key.indexOf("g:") === 0) el = pane.querySelector('[data-key="' + cssEsc(meta.key.slice(2)) + '"]');
    else if (meta.key.indexOf("w:") === 0) el = pane.querySelector('[data-w="' + cssEsc(meta.key.slice(2)) + '"]');
    else if (meta.key.indexOf("tun:") === 0) {
      const parts = meta.key.split(":");
      const box = pane.querySelector('[data-tun="' + cssEsc(parts[1]) + '"]');
      if (box) el = box.querySelector('[data-key="' + cssEsc(parts.slice(2).join(":")) + '"]');
    }
    if (!el || !el.focus) return;
    try {
      el.focus({ preventScroll: true });
      if (meta.start != null && el.setSelectionRange) el.setSelectionRange(meta.start, meta.end);
    } catch (e) { /* 忽略无法聚焦的元素 */ }
  }

  /* ---------------- 事件 ---------------- */
  const boundPanes = new WeakSet();

  function bindPane(pane) {
    if (boundPanes.has(pane)) return;
    boundPanes.add(pane);
    pane.addEventListener("click", onClick);
    pane.addEventListener("change", onChange);
    pane.addEventListener("input", onInput);
    pane.addEventListener("keydown", onKeydown);
  }

  function onClick(e) {
    const hit = e.target.closest ? e.target.closest("[data-topo-act]") : null;
    if (!hit || !hit.dataset) return;
    const act = hit.dataset.topoAct;
    if (act === "tab:clients" || act === "tab:p2p") { switchTab(act === "tab:p2p" ? "p2p" : "clients"); return; }
    if (act === "refresh") { refreshAll(); return; }
    if (act === "goto-frpc") { A.setView("frpc"); return; }
    if (act === "new-srv") { A.createServer(); return; }
    if (act === "p2p-for-server") {
      const w = wizardState();
      w.serverId = hit.dataset.srv || "";
      w.hostKey = "";
      w.visitorKey = "";
      st.tab = "p2p";
      st.wizErr = "";
      st.dirty = false;
      render();
      return;
    }
    if (act === "open") {
      openCard(hit.dataset.srv, hit.dataset.cli, hit.dataset.run || "");
      return;
    }
    if (act === "back") { backToList(); return; }
    if (act === "refresh-snap") { refreshSnapshot(); return; }
    if (act === "reload") { doReload(); return; }
    if (act === "sub:form" || act === "sub:toml" || act === "sub:logs") { switchSub(act.slice(4)); return; }
    if (act === "save") { doSave(); return; }
    if (act === "save-toml") { doSaveToml(); return; }
    if (act === "toml-reset") { resetToml(); return; }
    if (act === "add-tun") { addTunnel(); return; }
    if (act === "del-tun") { delTunnel(Number(hit.dataset.idx)); return; }
    if (act === "p2p-next") { nextStep(); return; }
    if (act === "p2p-prev") { prevStep(); return; }
    if (act === "p2p-run") { runP2P(); return; }
    if (act === "p2p-gen-secret") {
      syncWizard();
      wizardState().secret = rand(16);
      st.wizErr = "";
      render();
      return;
    }
    if (act === "p2p-reset") {
      st.wizard = null;
      st.result = null;
      st.wizErr = "";
      st.p2pBusy = false;
      render();
      return;
    }
    if (act === "copy-preview") {
      syncWizard();
      const w = wizardState();
      copyText(w.step === 2 ? visitorSnippet(w) : defaultHostSnippet(w, w.secret), w.step === 2 ? "访问端片段" : "被访问端片段");
      return;
    }
    if (act === "copy-result") {
      if (!st.result) return;
      copyText(hit.dataset.which === "host" ? st.result.hostToml : st.result.visitorTomlSnippet,
        hit.dataset.which === "host" ? "被访问端片段" : "访问端片段");
      return;
    }
    if (act === "copy-secret") {
      if (st.result) copyText(st.result.secretKey, "共享密钥");
      return;
    }
  }

  function onChange(e) {
    const el = e.target;
    if (!el || !el.dataset) return;
    if (st.tab === "p2p" && (el.dataset.p2p || el.dataset.w)) {
      syncWizard();
      if (el.dataset.p2p === "server") {
        const w = wizardState();
        const keys = wizardRemotes(w).map(itemKey);
        if (w.hostKey && keys.indexOf(w.hostKey) < 0) w.hostKey = "";
        if (w.visitorKey && keys.indexOf(w.visitorKey) < 0) w.visitorKey = "";
      }
      st.wizErr = "";
      if (el.dataset.p2p) { render(); return; }
      paintPreview();
      return;
    }
    if (el.dataset.detail === "allowUpstream" && st.detail) {
      st.detail.allowUpstream = !!el.checked;
      st.dirty = true;
      st.saveErr = "";
    }
  }

  function onInput(e) {
    const el = e.target;
    if (!el || !el.dataset) return;
    if (st.tab === "p2p") {
      if (el.dataset.w) { syncWizard(); st.wizErr = ""; paintPreview(); }
      return;
    }
    if (!st.detail) return;
    if (el.id === "rcTomlText") {
      st.detail.tomlDraft = el.value;
      st.dirty = true;
      const pane = A.$("paneTopology");
      const cnt = pane && pane.querySelector("#rcTomlCnt");
      if (cnt) cnt.textContent = (el.value ? el.value.split("\n").length : 0) + " 行";
      return;
    }
    if (el.dataset.key) {
      st.dirty = true;
      st.saveErr = "";
      collectDetail();
    }
  }

  function onKeydown(e) {
    if (e.key !== "Enter" && e.key !== " " && e.key !== "Spacebar") return;
    const hit = e.target.closest ? e.target.closest('[data-topo-act="open"]') : null;
    if (!hit) return;
    e.preventDefault();
    openCard(hit.dataset.srv, hit.dataset.cli, hit.dataset.run || "");
  }

  /* ---------------- 交互动作 ---------------- */
  function guardDirty(fn) {
    if (!st.dirty) { fn(); return; }
    A.confirmDialog("放弃未保存的修改？",
      "远端配置表单 / TOML 里还有未下发的修改，离开后这些改动会丢失；远端实例本身不受影响。",
      "放弃修改",
      () => { st.dirty = false; st.saveErr = ""; fn(); });
  }

  function switchTab(tab) {
    if (st.tab === tab) return;
    guardDirty(() => {
      st.tab = tab;
      st.wizErr = "";
      if (tab !== "clients") st.detail = null;
      render();
    });
  }

  function openCard(serverId, clientId, runId) {
    if (!serverId || !clientId) return;
    guardDirty(() => {
      st.tab = "clients";
      st.dirty = false;
      st.saveErr = "";
      st.detail = makeDetail(serverId, clientId, runId || "");
      render();
      void fetchSnapshot(false);
    });
  }

  function switchSub(sub) {
    const d = st.detail;
    if (!d) return;
    if (d.sub === sub) return;
    if (d.sub === "form") collectDetail();
    if (d.sub === "toml") {
      const pane = A.$("paneTopology");
      const ta = pane && pane.querySelector("#rcTomlText");
      if (ta) d.tomlDraft = ta.value;
    }
    d.sub = sub === "toml" || sub === "logs" ? sub : "form";
    st.saveErr = "";
    render();
  }

  function backToList() {
    guardDirty(() => {
      st.detail = null;
      st.dirty = false;
      st.saveErr = "";
      render();
    });
  }

  function refreshSnapshot() {
    guardDirty(() => {
      st.dirty = false;
      st.saveErr = "";
      if (st.detail) { st.detail.err = ""; void fetchSnapshot(false); }
    });
  }

  function refreshAll() {
    const done = () => { render(); A.toast("状态已刷新"); };
    const p = A.refresh(true);
    if (p && p.then) p.then(done).catch((e) => A.toast((e && e.message) || "刷新失败", "err"));
    else done();
  }

  function resetToml() {
    guardDirty(() => {
      const d = st.detail;
      if (!d) return;
      d.tomlDraft = String((d.snap && d.snap.toml) || "");
      st.dirty = false;
      st.saveErr = "";
      render();
    });
  }

  function addTunnel() {
    const d = st.detail;
    if (!d || !d.draft) return;
    if (d.sub !== "form") { d.sub = "form"; render(); return; }
    collectDetail();
    const list = Array.isArray(d.draft.tunnels) ? d.draft.tunnels : [];
    const n = list.length + 1;
    list.push({ id: "", name: "tunnel-" + n, mode: "proxy", type: "tcp", enabled: true, localIP: "127.0.0.1", localPort: 0 });
    d.draft.tunnels = list;
    st.dirty = true;
    st.saveErr = "";
    render();
  }

  function delTunnel(idx) {
    const d = st.detail;
    if (!d || !d.draft || !Array.isArray(d.draft.tunnels) || !(idx >= 0) || !d.draft.tunnels[idx]) return;
    const name = d.draft.tunnels[idx].name || "（未命名）";
    A.confirmDialog("删除这条隧道？", "只会从当前草稿里移除，点「保存并热重载」之后远端才会真正生效。", "删除隧道", () => {
      collectDetail();
      d.draft.tunnels.splice(idx, 1);
      st.dirty = true;
      st.saveErr = "";
      render();
    });
  }

  /* ---------------- 注册 ---------------- */
  injectStyle();

  A.register("topology", {
    render: render,
    save: function () {
      if (st.tab === "p2p") { A.toast("P2P 向导没有可保存的草稿，请点「执行协同下发」"); return; }
      if (!st.detail) { A.toast("先选择一个已接入的客户端"); return; }
      if (st.detail.sub === "toml") doSaveToml();
      else doSave();
    },
  });
})();

/* =========================================================================
 * 本面板新增 class（全部 p- 前缀，并在 injectStyle() 里带兜底样式；
 * CSS 代理可把下面规则并入 web/style.css，再删除 injectStyle() 里的同名兜底）
 *   .p-click       可点击卡片/文章：指针 + 焦点环
 *   .p-kv          .kv 补充：长值断行，避免 runId / 密钥撑破 4 列网格
 *   .p-topo-head   .topo-head 补充：窄屏允许换行
 *   .p-tc-foot     卡片底部信息行：可换行的小号等宽信息
 *   .p-tun-head    .add-tunnel h4 标题行：flex 布局，删除按钮靠右
 *   .p-toml-area   .toml-body 内的远端 frpc.toml 文本域：占满剩余宽度 + 等宽
 *   .p2p-form      P2P 向导左侧表单列（复用 .topo 外观，补内边距）
 * 复用既有 d15 样式，无需新增：.subnav/.sbtn/.topo/.topo-head/.topo-node/.topo-arrow/
 *   .tgrid/.tcard/.proto/.pill/.badge-soft/.kv/.cli-rows/.cli-row/.add-tunnel/.row-del/
 *   .p2p/.p2p-out/.toml 系列/.logs/.log/.wz-steps/.wz-dot/.wz-sum/.empty 空态/.load 骨架/.sec 分区
 * ========================================================================= */
