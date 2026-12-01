/* KurumiFrp 客户端面板（FRPC）
 * 注册到 #paneFrpc：详情卡 / 隧道规则 / 全局参数 / frpc.toml 双向编辑 / 实时日志。
 * 仅依赖 core.js 暴露的 App；新增 class 一律 p- 前缀（见文件末尾注释）。
 */
(function () {
  "use strict";

  const A = window.App;
  const S = A.state;
  const $ = A.$;
  const $$ = A.$$;
  const esc = A.esc;

  const SUB_KEY = "kfrp.frpc.sub";
  const SORT_KEY = "kfrp.frpc.sort";
  const MAX_LOGS = 500;
  const SUBS = [
    ["tunnels", "隧道"],
    ["global", "全局参数"],
    ["toml", "TOML"],
    ["logs", "日志"],
  ];

  let sub = readSub();
  let sortKey = "name";
  let sortDir = 1;
  try {
    const o = JSON.parse(localStorage.getItem(SORT_KEY) || "{}");
    if (o && typeof o.key === "string") sortKey = o.key;
    if (o && (o.dir === 1 || o.dir === -1)) sortDir = o.dir;
  } catch (e) { /* ignore */ }

  let lastId = "";
  let lastSig = "";
  let formDirty = false;
  let tomlSyncTimer = 0;
  // 切到 TOML 时 #frpcGlobalForm 会被销毁，这里存一份内存草稿，保证顶栏保存/切回全局参数都不丢改动。
  let formDraft = null;
  let tomlDirty = false;

  const logs = {
    id: "",
    es: null,
    lines: [],
    paused: false,
    seq: 0,
    everOpened: false,
    box: null,
  };

  /* 样式兜底：只针对本文件新增的 p- 类；正式规则由 CSS 代理写进 style.css。
   * .form-grid / .form-group / .pill.err 一份最小实现，避免 CSS 补齐前表单挤成一列。 */
  const FALLBACK_CSS = `
.form-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:0 14px;align-items:start}
.form-grid>.form-group{grid-column:1/-1;margin:12px 2px 3px;font:500 10.5px/1.3 var(--mono);letter-spacing:.14em;text-transform:uppercase;color:var(--ink-3)}
.form-grid>.form-group:first-child{margin-top:0}
.form-grid>.field.field-wide{grid-column:1/-1}
.pill.err,.pill.p-pill-err{color:#a52c40;background:rgba(252,224,228,.9);border:1px solid rgba(191,58,79,.32)}
.p-cli-actions{margin-top:12px;flex-wrap:wrap}
.p-dirty{color:var(--crimson);border-color:rgba(191,58,79,.3);background:rgba(252,236,239,.9)}
.p-tun-scroll{max-height:420px}
.p-tun-name{font-weight:600;color:var(--ink)}
.p-tun-note{display:block;margin-top:1px;font:400 9.5px/1.4 var(--mono);color:var(--ink-3);font-style:normal;white-space:normal;max-width:220px}
.p-tun-tag{display:inline-block;margin-left:5px;padding:1px 5px;border-radius:5px;font:500 9px/1.5 var(--mono);color:#8a6a2c;background:rgba(248,238,216,.9);border:1px solid rgba(198,160,82,.32)}
.p-route{max-width:360px;overflow:hidden;text-overflow:ellipsis;font-family:var(--mono);font-size:10.5px;color:var(--ink-3)}
.p-row-act{display:flex;align-items:center;gap:6px}
.p-row-act .row-del{width:24px;height:24px}
.p-row-act .row-del .i{width:13px;height:13px}
.p-sw{display:inline-flex;align-items:center;gap:7px;cursor:pointer}
.p-sw-t{font:500 10px/1 var(--mono);color:var(--ink-3);white-space:nowrap}
.p-tun-hint{margin:0 0 10px;padding:7px 10px;border-radius:9px;background:rgba(233,247,246,.7);border:1px solid var(--line-2);color:var(--ink-2)}
.p-toml-edit{flex:1;min-width:0}
.p-log-empty{padding:26px 12px;text-align:center;font-size:11px;color:var(--ink-3)}
.p-logbox{max-height:420px}
.p-empty{padding:14px 12px 18px}
.p-empty .sticker{width:170px;margin-bottom:-2px}
.p-empty-actions{justify-content:center;margin-top:2px}
.p-file{width:100%;font:11px/1.4 var(--sans);color:var(--ink-2)}
@media (max-width:768px){.form-grid{grid-template-columns:minmax(0,1fr)}.p-route{max-width:220px}}
`;
  (function injectFallbackCss() {
    if (document.getElementById("p-frpc-style")) return;
    const el = document.createElement("style");
    el.id = "p-frpc-style";
    el.textContent = FALLBACK_CSS;
    document.head.appendChild(el);
  })();

  /* ================= 基础 ================= */
  function readSub() {
    try {
      const v = localStorage.getItem(SUB_KEY);
      if (SUBS.some((x) => x[0] === v)) return v;
    } catch (e) { /* ignore */ }
    return "tunnels";
  }
  function saveSub() {
    try { localStorage.setItem(SUB_KEY, sub); } catch (e) { /* ignore */ }
  }
  function saveSort() {
    try { localStorage.setItem(SORT_KEY, JSON.stringify({ key: sortKey, dir: sortDir })); } catch (e) { /* ignore */ }
  }
  function selected() {
    let c = S.clients.find((x) => x.id === S.selectedCli);
    if (!c && S.clients[0]) { S.selectedCli = S.clients[0].id; c = S.clients[0]; }
    return c || null;
  }
  function runtimeOf(c) { return A.runtime(c.id); }
  function num(v) { const n = Number(v); return isFinite(n) ? n : 0; }
  function trim(v) { return String(v == null ? "" : v).trim(); }
  function splitList(v) {
    return String(v == null ? "" : v).split(/[,，\s]+/).map((s) => s.trim()).filter(Boolean);
  }
  function isRange(v) {
    return /^\d+(-\d+)?(,\d+(-\d+)?)*$/.test(String(v || "").replace(/\s+/g, ""));
  }
  function clone(o) { return JSON.parse(JSON.stringify(o == null ? {} : o)); }
  function statusPill(c) {
    const st = A.statusOf(c);
    return '<span class="pill ' + st.c + (st.c === "err" ? " p-pill-err" : "") + '">' + esc(st.t) + "</span>";
  }
  function textStatus(rt) {
    if (rt && rt.running) return "运行中" + (rt.pid ? " · PID " + rt.pid : "");
    if (rt && rt.state === "error") return "异常退出";
    return "未启动";
  }
  function copyText(text, okMsg) {
    const ok = () => A.toast(okMsg || "已复制");
    const fallback = () => {
      try {
        const ta = document.createElement("textarea");
        ta.value = text;
        ta.style.position = "fixed";
        ta.style.left = "-9999px";
        ta.style.opacity = "0";
        document.body.appendChild(ta);
        ta.select();
        document.execCommand("copy");
        ta.remove();
        ok();
      } catch (e) {
        A.toast("复制失败，请手动选择文本", "err");
      }
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(ok).catch(fallback);
    } else fallback();
  }
  function busyBtn(btn, fn) {
    // 锁在按钮自己身上：上一个操作的 Promise 还没收尾时，不让别的按钮被静默吞掉
    if (btn && btn.disabled) return Promise.resolve();
    if (btn) { btn.disabled = true; btn.setAttribute("aria-busy", "true"); }
    return Promise.resolve()
      .then(fn)
      .catch((e) => { if (!(e && e.silent)) A.toast((e && e.message) || String(e), "err"); })
      .finally(() => {
        if (btn) { btn.disabled = false; btn.removeAttribute("aria-busy"); }
      });
  }
  function askDiscard(text) {
    return new Promise((resolve) => {
      let done = false;
      const finish = (v) => { if (done) return; done = true; resolve(v); };
      A.openModal({
        title: "放弃未保存的修改？",
        body: '<p class="confirm-text">' + esc(text || "当前标签页有未保存的修改，切换后将丢失。") + "</p>",
        foot: '<button type="button" class="btn btn-ghost" data-close id="pAskNo">取消</button><span class="spacer"></span><button type="button" class="btn btn-danger" id="pAskYes">放弃修改</button>',
        onClose: () => finish(false),
      });
      $("pAskNo").onclick = () => { finish(false); A.closeModal(); };
      $("pAskYes").onclick = () => { finish(true); A.closeModal(); };
    }).then((ok) => { if (!ok) A.toast("已取消，修改仍在编辑中"); return ok; });
  }

  /* ================= 入口渲染 ================= */
  function render() {
    const pane = $("paneFrpc");
    if (!pane) return;
    const c = selected();
    if (!c) { renderEmpty(pane); return; }
    // 换实例必须连内存草稿一起清：否则上一台客户端的未保存字段会串到下一台的表单里。
    if (lastId !== c.id) { formDirty = false; tomlDirty = false; formDraft = null; }
    const sig = JSON.stringify(c);
    // 同一实例 + 配置未变：只刷新状态，绝不重建表单/TOML/日志 DOM
    if (lastId === c.id && lastSig === sig && !formDirty && !tomlDirty) { updateDynamic(c); return; }
    // 有未保存草稿时，即使远端配置变了也先保住用户的输入
    if (lastId === c.id && (formDirty || tomlDirty)) { updateDynamic(c); return; }

    stopLogs();
    lastId = c.id;
    lastSig = sig;
    pane.dataset.mode = "detail";
    pane.dataset.cliId = c.id;
    pane.innerHTML = detailHTML(c) + subnavHTML(c) + '<div class="subpane" id="frpcSub"></div>';
    wireDetail(c);
    wireSubnav();
    paintSub(c);
    renderSide(c);
    updateDirtyUI();
  }

  function renderEmpty(pane) {
    if (pane.dataset.mode === "empty") return;
    stopLogs();
    lastId = "";
    lastSig = "";
    formDirty = false;
    tomlDirty = false;
    formDraft = null;
    pane.dataset.mode = "empty";
    pane.dataset.cliId = "";
    const has = S.clients.length > 0;
    pane.innerHTML =
      '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>客户端</h2>' +
      '<span class="badge-soft">' + S.clients.length + " 个实例</span></header>" +
      '<div class="panel-card"><div class="panel-body"><div class="empty p-empty">' +
      '<img class="sticker" src="assets/s_38.webp" alt="" loading="lazy" />' +
      '<p class="empty-t">' + (has ? "尚未选择客户端实例" : "还没有客户端实例") + "</p>" +
      '<p class="empty-s">' + (has
        ? "在左侧实例目录里点一个客户端，或在总览里新建一个。"
        : "没有公网 IP 的电脑可以建一个客户端实例，连到已经运行 frps 的服务端，把本机端口或网站转发出去。") + "</p>" +
      (has ? "" :
        '<div class="hero-actions p-empty-actions">' +
        '<button type="button" class="btn btn-primary" id="frpcCreateFirst"><svg class="i" aria-hidden="true"><use href="#i-plus"/></svg>立即创建客户端</button>' +
        '<button type="button" class="btn btn-ghost" id="frpcEmptyImport"><svg class="i" aria-hidden="true"><use href="#i-folder"/></svg>导入 frpc.toml</button>' +
        "</div>") +
      "</div></div></div></section>";
    const btn = $("frpcCreateFirst");
    if (btn) btn.onclick = () => busyBtn(btn, async () => { await A.createClient(); A.refresh(true); });
    const impBtn = $("frpcEmptyImport");
    if (impBtn) impBtn.onclick = () => openImportModal();
  }

  function detailHTML(c) {
    const rt = runtimeOf(c);
    const tuns = c.tunnels || [];
    const on = tuns.filter((t) => t.enabled !== false).length;
    const running = !!rt.running;
    return (
      '<section class="sec" aria-labelledby="frpcTitle">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span>' +
      '<h2 id="frpcTitle">客户端详情</h2><span class="badge-soft">FRPC</span><span class="spacer"></span>' +
      '<span class="sec-sub" id="frpcStatusText">' + esc(textStatus(rt)) + "</span></header>" +
      '<div class="panel-card"><div class="panel-body">' +
      '<div class="d-head"><span class="seal" aria-hidden="true">客</span>' +
      '<div><h3>' + esc(c.name || "(未命名)") + "</h3>" +
      "<p>" + esc((c.serverAddr || "?") + ":" + (c.serverPort || 7000)) + " · " + esc(String(c.protocol || "tcp").toUpperCase()) + " · " + tuns.length + " 条隧道</p></div>" +
      '<span id="frpcStatusPill">' + statusPill(rt) + "</span></div>" +
      '<div class="cli-strip">' +
      '<div><div class="k">目标服务端</div><div class="v" id="frpcMetaServer">' + esc((c.serverAddr || "?") + ":" + (c.serverPort || 7000)) + "</div></div>" +
      '<div><div class="k">连接协议</div><div class="v">' + esc(String(c.protocol || "tcp").toUpperCase()) + (c.tlsEnable ? " · TLS" : "") + "</div></div>" +
      '<div><div class="k">隧道</div><div class="v" id="frpcMetaTunnels">' + tuns.length + " 条 · 启用 " + on + "</div></div>" +
      '<div><div class="k">远控</div><div class="v">' + (c.remoteCtrlEnabled === false ? "仅本机管理" : "允许服务端远控") + "</div></div>" +
      "</div>" +
      '<div class="hero-actions p-cli-actions">' +
      powerBtnHTML(running) +
      '<button type="button" class="btn btn-ghost" id="frpcReloadBtn"><svg class="i" aria-hidden="true"><use href="#i-reload"/></svg>热重载</button>' +
      '<button type="button" class="btn btn-ghost" id="frpcSaveBtn"><svg class="i" aria-hidden="true"><use href="#i-save"/></svg>保存</button>' +
      '<button type="button" class="btn btn-ghost" id="frpcImportBtn"><svg class="i" aria-hidden="true"><use href="#i-folder"/></svg>导入 TOML</button>' +
      '<button type="button" class="btn btn-ghost" id="frpcDupBtn"><svg class="i" aria-hidden="true"><use href="#i-copy"/></svg>复制副本</button>' +
      '<button type="button" class="btn btn-danger" id="frpcDelBtn"><svg class="i" aria-hidden="true"><use href="#i-trash"/></svg>删除</button>' +
      '<span class="badge-soft p-dirty" id="frpcDirtyChip" hidden>有未保存修改</span>' +
      "</div>" +
      '<div class="warn-band" id="frpcErrBand"' + (rt.lastError ? "" : " hidden") + ' style="margin-top:10px">' +
      '<svg class="i" aria-hidden="true" style="width:14px;height:14px"><use href="#i-warn"/></svg>' +
      '<span id="frpcErrText">' + esc(rt.lastError || "") + "</span></div>" +
      "</div></div></section>"
    );
  }
  function powerBtnHTML(running) {
    return '<button type="button" class="btn ' + (running ? "btn-danger" : "btn-primary") + '" id="frpcPowerBtn" data-action="' + (running ? "stop" : "start") + '">' +
      '<svg class="i" aria-hidden="true"><use href="#' + (running ? "i-stop" : "i-play") + '"/></svg>' + (running ? "停止" : "启动") + "</button>";
  }

  function subnavHTML(c) {
    const count = (c.tunnels || []).length;
    return '<div class="subnav" role="tablist" aria-label="客户端子标签">' +
      SUBS.map(([k, label]) =>
        '<button type="button" class="sbtn' + (sub === k ? " on" : "") + '" data-sub="' + k + '" role="tab" aria-selected="' + (sub === k) + '">' +
        esc(label) + (k === "tunnels" ? " · " + count : "") + "</button>"
      ).join("") + "</div>";
  }

  function wireDetail(c) {
    const rt = runtimeOf(c);
    const power = $("frpcPowerBtn");
    if (power) power.onclick = () => busyBtn(power, async () => {
      if (formDirty) await saveForm(c, true);
      const action = power.dataset.action;
      await A.api.post("/api/clients/control", { id: c.id, action: action });
      A.toast(action === "start" ? "客户端已启动" : "客户端已停止");
      await A.refresh(true);
    });
    const reload = $("frpcReloadBtn");
    if (reload) reload.onclick = () => busyBtn(reload, () => reloadClient(c, reload));
    const save = $("frpcSaveBtn");
    if (save) save.onclick = () => busyBtn(save, async () => {
      if (sub === "global") await saveForm(c, false);
      else if (sub === "toml" && tomlDirty) await saveToml(c);
      else if (formDirty) await saveForm(c, false); // TOML 标签页下点保存：提交全局参数草稿而不是旧配置
      else await saveAsIs(c, "客户端配置已保存，并已热重载");
    });
    const imp = $("frpcImportBtn");
    if (imp) imp.onclick = () => openImportModal();
    const dup = $("frpcDupBtn");
    if (dup) dup.onclick = () => busyBtn(dup, async () => {
      const out = await A.api.post("/api/clients/duplicate", { id: c.id });
      A.toast("已复制客户端副本");
      if (out && out.id) S.selectedCli = out.id;
      lastSig = "";
      await A.refresh(true);
    });
    const del = $("frpcDelBtn");
    if (del) del.onclick = () => {
      const n = (c.tunnels || []).length;
      A.confirmDialog("删除客户端实例", "确定删除「" + (c.name || "") + "」及其名下 " + n + " 条隧道规则吗？删除后无法恢复。", "确认删除", async () => {
        await A.api.post("/api/clients/delete", { id: c.id });
        A.toast("已删除客户端实例");
        if (S.selectedCli === c.id) S.selectedCli = "";
        lastId = ""; lastSig = ""; formDirty = false; tomlDirty = false; formDraft = null;
        await A.refresh(true);
      });
    };
    void rt;
  }

  function wireSubnav() {
    $$("#paneFrpc [data-sub]").forEach((b) => {
      b.onclick = () => switchSub(b.dataset.sub);
    });
  }

  async function switchSub(next) {
    if (next === sub || !SUBS.some((x) => x[0] === next)) return;
    // 全局参数 → TOML：把未保存的草稿直接带过去渲染（renderToml 会读表单），不要弹「放弃修改」，
    // 否则用户改完表单切过去看到的仍是旧配置。其它切换仍保留丢弃确认。
    if (sub === "global" && formDirty) {
      const root = $("frpcGlobalForm");
      if (root) formDraft = A.collectFields(root, A.CLIENT_FIELDS);
    }
    // 带着草稿从 TOML 切回「全局参数」是恢复编辑，不是放弃修改：直接回填，不弹丢弃确认。
    const keepDraft = !!formDraft && formDirty && next === "global";
    if (tomlDirty || (formDirty && next !== "toml" && !keepDraft)) {
      const ok = await askDiscard("「" + (formDirty ? "全局参数" : "frpc.toml") + "」有未保存的修改，切换标签后将丢失。");
      if (!ok) return;
      formDirty = false;
      tomlDirty = false;
      formDraft = null;
    }
    if (sub === "logs") stopLogs();
    sub = next;
    saveSub();
    $$("#paneFrpc [data-sub]").forEach((b) => {
      const on = b.dataset.sub === sub;
      b.classList.toggle("on", on);
      b.setAttribute("aria-selected", String(on));
    });
    const c = selected();
    if (c) paintSub(c);
    updateDirtyUI();
  }

  function updateDirtyUI() {
    const dirty = formDirty || tomlDirty;
    const chip = $("frpcDirtyChip");
    if (chip) chip.hidden = !dirty;
    const fb = $("frpcFormDirty");
    if (fb) fb.hidden = !formDirty;
  }

  function paintSub(c) {
    const box = $("frpcSub");
    if (!box) return;
    box.dataset.sub = sub;
    if (sub === "tunnels") renderTunnels(c, box);
    else if (sub === "global") renderGlobal(c, box);
    else if (sub === "toml") renderToml(c, box);
    else renderLogs(c, box);
    updateDirtyUI();
  }

  /* ================= 动态刷新（不破坏 DOM） ================= */
  function updateDynamic(c) {
    const rt = runtimeOf(c);
    const pill = $("frpcStatusPill");
    if (pill) pill.innerHTML = statusPill(rt);
    const stt = $("frpcStatusText");
    if (stt) stt.textContent = textStatus(rt);
    const meta = $("frpcMetaTunnels");
    if (meta) {
      const tuns = c.tunnels || [];
      meta.textContent = tuns.length + " 条 · 启用 " + tuns.filter((t) => t.enabled !== false).length;
    }
    const srv = $("frpcMetaServer");
    if (srv) srv.textContent = (c.serverAddr || "?") + ":" + (c.serverPort || 7000);
    const power = $("frpcPowerBtn");
    if (power) {
      const running = !!rt.running;
      if (power.dataset.action !== (running ? "stop" : "start")) {
        power.dataset.action = running ? "stop" : "start";
        power.className = "btn " + (running ? "btn-danger" : "btn-primary");
        power.innerHTML = '<svg class="i" aria-hidden="true"><use href="#' + (running ? "i-stop" : "i-play") + '"/></svg>' + (running ? "停止" : "启动");
      }
    }
    const band = $("frpcErrBand");
    const bandText = $("frpcErrText");
    if (band && bandText) {
      band.hidden = !rt.lastError;
      bandText.textContent = rt.lastError || "";
    }
    renderSide(c);
    if (sub === "logs") {
      if (rt.running) ensureLogStream(c);
      else { stopStream(); setLogState("实例未运行，仅显示历史日志", false); }
    }
  }

  /* ================= 右栏参数 ================= */
  function renderSide(c) {
    if (!c) return;
    const rt = runtimeOf(c);
    const st = A.statusOf(rt);
    const tuns = c.tunnels || [];
    const rows = [
      ["服务端", (c.serverAddr || "?") + ":" + (c.serverPort || 7000)],
      ["传输协议", String(c.protocol || "tcp").toUpperCase() + (c.tlsEnable ? " · TLS" : "")],
      ["隧道", tuns.length + " 条 · 启用 " + tuns.filter((t) => t.enabled !== false).length],
      ["远控", c.remoteCtrlEnabled === false ? "关闭" : "开启"],
      ["鉴权", c.authMethod || "token"],
      ["自动启动", c.autoStart ? "是" : "否"],
    ];
    A.setSide(
      '<div class="side-head"><span class="seal" aria-hidden="true">客</span>' +
      '<div><h2>参数</h2><p>FRPC · ' + esc(c.name || "") + "</p></div>" +
      '<span class="pill ' + st.c + (st.c === "err" ? " p-pill-err" : "") + '">' + esc(st.t) + "</span></div>" +
      '<div class="military-line" aria-hidden="true"><i></i></div>' +
      '<div class="cli-rows">' + rows.map(([k, v]) =>
        '<div class="cli-row"><span class="nm">' + esc(k) + '</span><span class="rt" title="' + esc(v) + '">' + esc(v) + "</span></div>"
      ).join("") + "</div>" +
      (rt.lastError ? '<div class="warn-band" style="margin-top:10px">' + esc(rt.lastError) + "</div>" : "") +
      '<div class="side-actions" style="margin-top:10px">' +
      '<button type="button" class="btn btn-tiny btn-ghost" id="frpcSideReload">热重载</button>' +
      '<button type="button" class="btn btn-tiny btn-ghost" id="frpcSideGlobal">全部参数</button></div>'
    );
    const rl = $("frpcSideReload");
    if (rl) rl.onclick = () => busyBtn(rl, () => reloadClient(c, rl));
    const gl = $("frpcSideGlobal");
    if (gl) gl.onclick = () => switchSub("global");
  }

  /* ================= 保存 ================= */
  async function reloadClient(c, btn) {
    if (formDirty) { await saveForm(c, true); A.toast("已保存并热重载"); return; }
    if (tomlDirty && sub === "toml") { await saveToml(c, btn); return; }
    await A.api.post("/api/clients/control", { id: c.id, action: "reload" });
    A.toast("已触发热重载");
    await A.refresh(true);
  }

  async function saveAsIs(c, msg) {
    await A.api.post("/api/clients/save", clientPayload(c, c.tunnels || []));
    A.toast(msg || "客户端配置已保存");
    lastSig = "";
    await A.refresh(true);
  }

  function scheduleTomlSync(c) {
    clearTimeout(tomlSyncTimer);
    tomlSyncTimer = setTimeout(function () {
      const root = $("frpcGlobalForm");
      const ta = $("frpcTomlText");
      if (!root || !ta || tomlDirty) return;
      const draft = Object.assign({}, c, A.collectFields(root, A.CLIENT_FIELDS), { tunnels: c.tunnels || [] });
      ta.value = renderClientTOML(draft);
      const gutter = $("frpcTomlGutter");
      if (gutter) {
        let html = "", n = ta.value.split("\n").length;
        for (let i = 1; i <= n; i++) html += "<div>" + i + "</div>";
        gutter.innerHTML = html;
        const cnt = $("frpcTomlCount");
        if (cnt) cnt.textContent = n + " 行";
      }
    }, 160);
  }

  function clientPayload(c, tunnels) {
    // 以服务端返回的完整实例为底：保留 ctrlSecret/agentToken 等未在表单展示的字段
    // （服务端对空 ctrlSecret/agentToken 会沿用旧值，tunnels 显式覆盖）。
    return Object.assign({}, c, { tunnels: tunnels || [] });
  }

  function validateClient(data) {
    if (!trim(data.name)) return { msg: "实例名称不能为空", key: "name" };
    if (!trim(data.serverAddr)) return { msg: "服务端地址不能为空", key: "serverAddr" };
    const port = num(data.serverPort);
    if (port < 1 || port > 65535) return { msg: "服务端端口需在 1~65535 之间", key: "serverPort" };
    return null;
  }

  function showFormError(msg, key) {
    const el = $("frpcFormErr");
    if (el) { el.hidden = !msg; el.textContent = msg || ""; }
    if (msg && key) {
      const input = document.querySelector('#frpcGlobalForm [data-key="' + key + '"]');
      if (input) { input.focus(); input.setAttribute("aria-invalid", "true"); }
    }
  }
  function clearFormError() { showFormError(""); }

  async function saveForm(c, silent) {
    const root = $("frpcGlobalForm");
    if (!root && !formDraft) return saveAsIs(c, silent ? "" : "客户端配置已保存，并已热重载");
    const data = root ? A.collectFields(root, A.CLIENT_FIELDS) : Object.assign({}, formDraft);
    const bad = validateClient(data);
    if (bad) { showFormError(bad.msg, bad.key); const err = new Error(bad.msg); err.silent = true; throw err; }
    clearFormError();
    const payload = Object.assign({}, c, data, { tunnels: c.tunnels || [] });
    await A.api.post("/api/clients/save", payload);
    formDirty = false;
    formDraft = null;
    updateDirtyUI();
    if (!silent) A.toast("客户端配置已保存，并已热重载");
    lastSig = "";
    await A.refresh(true);
  }

  /* ================= 隧道 ================= */
  function tunnelKey(t) { return t.id || t.name || ""; }
  function findTunnel(c, key) { return (c.tunnels || []).find((t) => tunnelKey(t) === key); }
  function routeText(t) {
    const isVis = (t.mode || "proxy") === "visitor";
    const type = String(t.type || "tcp").toLowerCase();
    const ip = t.localIP || "127.0.0.1";
    const lp = t.localPort || "—";
    if (isVis) return ip + ":" + lp + " → 对端 " + (t.serverUser ? t.serverUser + "." : "") + (t.serverName || "?");
    if (t.portRangeLocal && t.portRangeRemote) return ip + ":" + t.portRangeLocal + " → 服务端 :" + t.portRangeRemote;
    if (t.plugin) {
      const back = t.remotePort ? "服务端 :" + t.remotePort : ((t.customDomains || []).join(", ") || t.subDomain || "插件");
      return "插件 " + t.plugin + " → " + back;
    }
    const domains = (t.customDomains || []).filter(Boolean).join(", ");
    if (type === "http" || type === "https") return ip + ":" + lp + " → " + (domains || (t.subDomain ? t.subDomain + ".*" : "域名路由"));
    if (type === "tcpmux") return ip + ":" + lp + " → " + (domains || "域名") + " (" + (t.multiplexer || "httpconnect") + ")";
    if (type === "stcp" || type === "sudp" || type === "xtcp") return ip + ":" + lp + " → 私密 " + (t.name || "?");
    return ip + ":" + lp + " → 服务端 :" + (t.remotePort || "—");
  }
  function sortedTunnels(list) {
    const getters = {
      name: (t) => String(t.name || ""),
      type: (t) => String(t.type || ""),
      route: (t) => routeText(t),
      enabled: (t) => (t.enabled !== false ? 1 : 0),
    };
    const get = getters[sortKey] || getters.name;
    return list.map((t, i) => ({ t: t, i: i })).sort((a, b) => {
      const x = get(a.t), y = get(b.t);
      const r = typeof x === "number" ? x - y : String(x).localeCompare(String(y), "zh-CN");
      return (r || a.i - b.i) * sortDir;
    }).map((x) => x.t);
  }
  function sortTh(key, label) {
    const on = sortKey === key;
    return '<th aria-sort="' + (on ? (sortDir > 0 ? "ascending" : "descending") : "none") + '">' +
      '<button type="button" class="sort" data-sort="' + key + '">' + esc(label) +
      '<span class="arw" aria-hidden="true">' + (on ? (sortDir > 0 ? "↑" : "↓") : "↕") + "</span></button></th>";
  }

  function renderTunnels(c, box) {
    const all = c.tunnels || [];
    const rows = sortedTunnels(all);
    box.innerHTML =
      '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>隧道规则</h2>' +
      '<span class="badge-soft">' + all.length + " 条 · 启用 " + all.filter((t) => t.enabled !== false).length + "</span>" +
      '<span class="spacer"></span><span class="sec-sub">点表头排序 · 改动即时保存</span>' +
      '<button type="button" class="btn btn-primary" id="frpcAddTun"><svg class="i" aria-hidden="true"><use href="#i-plus"/></svg>新增隧道</button>' +
      "</header>" +
      (rows.length
        ? '<div class="tbl-scroll p-tun-scroll"><table class="tbl" id="frpcTunTable"><thead><tr>' +
          sortTh("name", "名称") + sortTh("type", "协议") + sortTh("route", "本地 → 远端") + sortTh("enabled", "启用") +
          "<th>操作</th></tr></thead><tbody>" +
          rows.map((t) => tunnelRow(t)).join("") +
          "</tbody></table></div>"
        : '<div class="panel-card"><div class="panel-body"><div class="empty p-empty">' +
          '<img class="sticker" src="assets/s_39.webp" alt="" loading="lazy" />' +
          '<p class="empty-t">还没有隧道规则</p>' +
          '<p class="empty-s">把本机端口、网站或内置插件服务转发出去；也可以创建 STCP/XTCP 访问端发起 P2P 直连。</p>' +
          '<button type="button" class="btn btn-primary" id="frpcEmptyAddTun"><svg class="i" aria-hidden="true"><use href="#i-plus"/></svg>新增第一条隧道</button>' +
          "</div></div></div>") +
      "</section>";

    ["frpcAddTun", "frpcEmptyAddTun"].forEach((id) => {
      const btn = $(id);
      if (btn) btn.onclick = () => openTunnelModal(c, null);
    });
    $$("#frpcTunTable .sort").forEach((b) => {
      b.onclick = () => {
        const k = b.dataset.sort;
        if (sortKey === k) sortDir = -sortDir;
        else { sortKey = k; sortDir = 1; }
        saveSort();
        renderTunnels(c, box);
      };
    });
    $$("#frpcTunTable [data-tun-edit]").forEach((b) => {
      b.onclick = () => {
        const t = findTunnel(c, b.dataset.tunEdit);
        if (t) openTunnelModal(c, clone(t));
      };
    });
    $$("#frpcTunTable [data-tun-del]").forEach((b) => {
      b.onclick = () => {
        const t = findTunnel(c, b.dataset.tunDel);
        if (!t) return;
        A.confirmDialog("删除隧道规则", "确定删除隧道「" + (t.name || "") + "」吗？删除后无法恢复。", "确认删除", async () => {
          const next = (c.tunnels || []).filter((x) => x !== t);
          await commitTunnels(c, next, "已删除隧道「" + (t.name || "") + "」");
        });
      };
    });
    $$("#frpcTunTable [data-tun-toggle]").forEach((el) => {
      el.onchange = async () => {
        if (el.disabled) { el.checked = !el.checked; return; }
        el.disabled = true;
        const t = findTunnel(c, el.dataset.tunToggle);
        if (!t) { el.disabled = false; return; }
        const backup = c.tunnels;
        const prevEnabled = t.enabled !== false;
        t.enabled = !!el.checked;
        try {
          await A.api.post("/api/clients/save", clientPayload(c, c.tunnels));
          A.toast(t.enabled ? "隧道已启用" : "隧道已停用");
          lastSig = "";
          await A.refresh(true);
        } catch (e) {
          c.tunnels = backup;
          t.enabled = prevEnabled;
          el.checked = prevEnabled;
          el.disabled = false;
          lastSig = "";
          A.rerender();
          A.toast((e && e.message) || "保存隧道开关失败", "err");
        }
      };
    });
  }

  function tunnelRow(t) {
    const key = esc(tunnelKey(t));
    const enabled = t.enabled !== false;
    const isVis = (t.mode || "proxy") === "visitor";
    return '<tr data-tun-row="' + key + '">' +
      '<td class="nm"><span class="p-tun-name">' + esc(t.name || "(未命名)") + "</span>" +
      (isVis ? ' <span class="badge-soft">visitor</span>' : "") +
      (t.note ? '<em class="p-tun-note">' + esc(t.note) + "</em>" : "") + "</td>" +
      '<td><span class="proto">' + esc(String(t.type || "tcp").toUpperCase()) + "</span>" +
      (t.plugin ? '<span class="p-tun-tag">插件 ' + esc(t.plugin) + "</span>" : "") + "</td>" +
      '<td class="p-route" title="' + esc(routeText(t)) + '">' + esc(routeText(t)) + "</td>" +
      '<td><label class="p-sw" title="' + (enabled ? "点击停用" : "点击启用") + '">' +
      '<input type="checkbox" class="sw" data-tun-toggle="' + key + '"' + (enabled ? " checked" : "") + " />" +
      '<i class="sw-ui" aria-hidden="true"></i><span class="p-sw-t">' + (enabled ? "启用" : "停用") + "</span></label></td>" +
      '<td><div class="p-row-act">' +
      '<button type="button" class="btn btn-tiny" data-tun-edit="' + key + '">编辑</button>' +
      '<button type="button" class="row-del" data-tun-del="' + key + '" aria-label="删除隧道 ' + esc(t.name || "") + '" title="删除隧道"><svg class="i" aria-hidden="true"><use href="#i-trash"/></svg></button>' +
      "</div></td></tr>";
  }

  async function commitTunnels(c, next, msg) {
    const prev = c.tunnels;
    c.tunnels = next;
    try {
      await A.api.post("/api/clients/save", clientPayload(c, next));
      if (msg) A.toast(msg);
      lastSig = "";
      await A.refresh(true);
    } catch (e) {
      c.tunnels = prev;
      lastSig = "";
      A.rerender();
      throw e;
    }
  }

  /* ---------- 隧道编辑弹窗 ---------- */
  const PLUGINS = ["", "static_file", "http_proxy", "socks5", "https2http", "https2https", "http2https", "http2http", "tls2raw", "unix_domain_socket", "virtual_net"];
  const PRIVATE_TYPES = ["stcp", "sudp", "xtcp"];
  const DOMAIN_TYPES = ["http", "https", "tcpmux"];

  function tunnelFields() {
    const base = {};
    A.TUNNEL_FIELDS.forEach((f) => { base[f.key] = f; });
    const F = [];
    const add = (f) => F.push(f);
    const fromBase = (key, over) => Object.assign({}, base[key] || { key: key, label: key }, over || {});
    const show = (fn) => fn;

    add({ group: "基本", key: "mode", label: "规则角色", type: "select", options: [
      { v: "proxy", t: "Proxy · 暴露本机/内网服务" },
      { v: "visitor", t: "Visitor · 访问端 / P2P 发起端" },
    ], show: show(() => true) });
    add(fromBase("name", { show: show(() => true) }));
    add(fromBase("type", { show: show(() => true) }));
    add(fromBase("enabled", { show: show(() => true) }));
    add({ key: "note", label: "备注", placeholder: "可选，仅本面板展示", show: show(() => true) });

    add({ group: "本机目标", key: "localIP", label: "本机地址", placeholder: "127.0.0.1", hint: "被访问服务所在的本机地址", show: show((c) => c.isVis || !c.plugin) });
    add({ key: "localPort", label: "本机端口", type: "number", placeholder: "8080", hint: "Visitor 模式为本机监听端口", show: show((c) => c.isVis || !c.plugin) });
    add({ key: "portRangeLocal", label: "端口段（本地）", placeholder: "6000-6010,6012", hint: "填写后忽略单端口，按段批量映射", show: show((c) => !c.isVis && !c.plugin && (c.type === "tcp" || c.type === "udp")) });
    add({ key: "portRangeRemote", label: "端口段（远端）", placeholder: "16000-16010,16012", hint: "与本地端口段一一对应", show: show((c) => !c.isVis && !c.plugin && (c.type === "tcp" || c.type === "udp")) });

    add({ group: "远端与路由", key: "remotePort", label: "服务端端口", type: "number", placeholder: "7001", hint: "TCP/UDP 在服务端监听的端口", show: show((c) => !c.isVis && (c.type === "tcp" || c.type === "udp")) });
    add(fromBase("customDomains", { label: "自定义域名", placeholder: "nas.example.com, frp.example.com", hint: "HTTP/HTTPS/TCPMUX 用，逗号分隔", show: show((c) => !c.isVis && DOMAIN_TYPES.indexOf(c.type) >= 0) }));
    add(fromBase("subdomain", { label: "子域名", placeholder: "nas（服务端配置了 subDomainHost 时可用）", show: show((c) => !c.isVis && DOMAIN_TYPES.indexOf(c.type) >= 0) }));
    add({ key: "multiplexer", label: "多路复用器", type: "select", options: [{ v: "httpconnect", t: "httpconnect" }], hint: "TCPMUX 固定 httpconnect", show: show((c) => !c.isVis && c.type === "tcpmux") });
    add({ key: "loadBalancerGroup", label: "分组 / 负载均衡组", placeholder: "如 group-web", hint: "同组隧道按负载均衡分流；TCPMUX 也用它作为分组标识", show: show((c) => !c.isVis && ["tcp", "udp", "http", "https", "tcpmux"].indexOf(c.type) >= 0) });
    add({ key: "loadBalancerGroupKey", label: "分组密钥", placeholder: "可选", show: show((c) => !c.isVis && ["tcp", "udp", "http", "https", "tcpmux"].indexOf(c.type) >= 0) });

    add({ group: "私密与 P2P", key: "secretKey", label: "共享密钥", type: "password", hint: "STCP/SUDP/XTCP 两端必须一致", show: show((c) => PRIVATE_TYPES.indexOf(c.type) >= 0) });
    add(fromBase("serverName", { label: "对端隧道名", hint: "Visitor 访问的 Proxy 隧道名称", show: show((c) => c.isVis) }));
    add({ key: "serverUser", label: "对端用户名", placeholder: "对端设置了 user 前缀时填写", show: show((c) => c.isVis) });
    add({ key: "visitorProtocol", label: "XTCP 底层协议", type: "select", options: [{ v: "", t: "默认" }, { v: "quic", t: "QUIC" }, { v: "kcp", t: "KCP" }], show: show((c) => c.isVis && c.type === "xtcp") });
    add({ key: "keepTunnelOpen", label: "保持隧道常开", type: "bool", hint: "XTCP 访问端持续尝试打洞", show: show((c) => c.isVis && c.type === "xtcp") });
    add({ key: "fallbackTo", label: "回退隧道名", placeholder: "如 ss-fallback", hint: "XTCP 打洞失败时回退到 STCP 隧道", show: show((c) => c.isVis && c.type === "xtcp") });
    add({ key: "fallbackTimeoutMs", label: "回退超时（毫秒）", type: "number", placeholder: "1000", show: show((c) => c.isVis && c.type === "xtcp") });

    add({ group: "插件", key: "plugin", label: "内置插件", type: "select", options: PLUGINS.map((p) => ({ v: p, t: p ? p : "不使用插件" })), hint: "插件模式由 frpc 直接提供本地服务", show: show((c) => !c.isVis) });
    add({ key: "pluginLocalPath", label: "插件本地路径", placeholder: "/var/www 或 /tmp/app.sock", show: show((c) => !c.isVis && ["static_file", "unix_domain_socket"].indexOf(c.plugin) >= 0) });
    add({ key: "pluginLocalAddr", label: "插件目标地址", placeholder: "127.0.0.1:8080", hint: "virtual_net 时填 destinationIP", show: show((c) => !c.isVis && ["https2http", "https2https", "http2https", "http2http", "tls2raw", "virtual_net"].indexOf(c.plugin) >= 0) });
    add({ key: "pluginHostHeaderRewrite", label: "插件 Host 重写", placeholder: "可选", show: show((c) => !c.isVis && ["https2http", "https2https", "http2https", "http2http"].indexOf(c.plugin) >= 0) });
    add({ key: "pluginCrtPath", label: "插件证书路径", placeholder: "可选", show: show((c) => !c.isVis && ["https2http", "https2https", "tls2raw"].indexOf(c.plugin) >= 0) });
    add({ key: "pluginKeyPath", label: "插件私钥路径", placeholder: "可选", show: show((c) => !c.isVis && ["https2http", "https2https", "tls2raw"].indexOf(c.plugin) >= 0) });
    add({ key: "pluginEnableHTTP2", label: "插件启用 HTTP/2", type: "bool", show: show((c) => !c.isVis && ["https2http", "https2https"].indexOf(c.plugin) >= 0) });
    add({ key: "pluginUser", label: "插件用户名", placeholder: "socks5 / http_proxy 可选", show: show((c) => !c.isVis && ["socks5", "http_proxy"].indexOf(c.plugin) >= 0) });
    add({ key: "pluginPassword", label: "插件密码", type: "password", show: show((c) => !c.isVis && ["socks5", "http_proxy"].indexOf(c.plugin) >= 0) });

    add({ group: "传输与限流", key: "useEncryption", label: "启用加密", type: "bool", show: show(() => true) });
    add({ key: "useCompression", label: "启用压缩", type: "bool", show: show(() => true) });
    add({ key: "bandwidthLimit", label: "带宽限制", placeholder: "如 2MB / 512KB", hint: "留空不限速", show: show(() => true) });
    add({ key: "bandwidthLimitMode", label: "限速方向", type: "select", options: [{ v: "client", t: "client" }, { v: "server", t: "server" }], show: show(() => true) });
    add({ key: "healthCheckType", label: "健康检查", type: "select", options: [{ v: "", t: "不启用" }, { v: "tcp", t: "TCP" }, { v: "http", t: "HTTP" }], show: show((c) => !c.isVis) });
    add({ key: "healthCheckTimeoutSeconds", label: "健康检查超时（秒）", type: "number", placeholder: "3", show: show((c) => !c.isVis && !!c.hc) });
    add({ key: "healthCheckMaxFailed", label: "最大失败次数", type: "number", placeholder: "3", show: show((c) => !c.isVis && !!c.hc) });
    add({ key: "healthCheckIntervalSeconds", label: "检查间隔（秒）", type: "number", placeholder: "10", show: show((c) => !c.isVis && !!c.hc) });
    add({ key: "healthCheckPath", label: "健康检查路径", placeholder: "/healthz", show: show((c) => !c.isVis && c.hc === "http") });

    add({ group: "其他", key: "extraToml", label: "附加 TOML 片段", type: "textarea", rows: 3, placeholder: "未覆盖的官方字段可直接写在这里", show: show(() => true) });
    return F;
  }

  function tunnelCtx(root) {
    const read = (k) => {
      const el = root.querySelector('[data-key="' + k + '"]');
      if (!el) return "";
      return el.type === "checkbox" ? !!el.checked : el.value;
    };
    const isVis = read("mode") === "visitor";
    return {
      isVis: isVis,
      type: String(read("type") || "tcp").toLowerCase(),
      plugin: isVis ? "" : String(read("plugin") || ""),
      hc: String(read("healthCheckType") || ""),
      read: read,
    };
  }

  function syncTunnelForm(root, fields) {
    const ctx = tunnelCtx(root);
    // visitor 只允许 stcp/sudp/xtcp
    const typeSel = root.querySelector('[data-key="type"]');
    if (typeSel) {
      const allowed = ctx.isVis ? ["stcp", "sudp", "xtcp"] : ["tcp", "udp", "http", "https", "tcpmux", "stcp", "sudp", "xtcp"];
      const cur = typeSel.value;
      const rebuilt = allowed.map((v) => '<option value="' + v + '">' + v.toUpperCase() + "</option>").join("");
      if (typeSel.dataset.allowed !== allowed.join(",")) {
        typeSel.innerHTML = rebuilt;
        typeSel.dataset.allowed = allowed.join(",");
      }
      typeSel.value = allowed.indexOf(cur) >= 0 ? cur : allowed[0];
      ctx.type = String(typeSel.value || "tcp").toLowerCase();
    }
    fields.forEach((f) => {
      const el = root.querySelector('[data-key="' + f.key + '"]');
      if (!el) return;
      const label = el.closest("label");
      const visible = f.show ? !!f.show(ctx) : true;
      if (label) label.hidden = !visible;
    });
    // 隐藏整组分隔标题：后面没有任何可见字段时一起隐藏
    $$(".form-group", root).forEach((h) => {
      let el = h.nextElementSibling, any = false;
      while (el && !el.classList.contains("form-group")) {
        const keyEl = el.matches("[data-key]") ? el : el.querySelector("[data-key]");
        if (keyEl && !el.hidden) any = true;
        el = el.nextElementSibling;
      }
      h.hidden = !any;
    });
    const hint = $("frpcTunHint");
    if (hint) hint.textContent = tunnelHint(ctx);
    if (PRIVATE_TYPES.indexOf(ctx.type) >= 0) {
      const sk = root.querySelector('[data-key="secretKey"]');
      if (sk && !trim(sk.value)) sk.value = randomSecret();
    }
  }

  function tunnelHint(c) {
    if (c.isVis) {
      if (c.type === "xtcp") return "XTCP 访问端：serverName 填被访问端隧道名，secretKey 两端一致；可开启 keepTunnelOpen 与 fallbackTo 回退。";
      return "STCP/SUDP 访问端：serverName 填被访问端隧道名，secretKey 必须与对端一致。";
    }
    if (c.plugin) return "插件模式：本机服务由 frpc 内置插件提供，按插件类型填写下方参数；" + c.plugin + " 的远端端口/域名仍按协议类型生效。";
    switch (c.type) {
      case "http": return "HTTP：填写自定义域名（逗号分隔）或子域名，由 frps 的 vhostHTTPPort 路由。";
      case "https": return "HTTPS：域名需解析到服务端，并配置 vhostHTTPSPort；TLS 在服务端终止。";
      case "tcpmux": return "TCPMUX：填写域名，多路复用器默认 httpconnect；分组字段也用于负载均衡/归类。";
      case "stcp":
      case "sudp":
      case "xtcp": return "私密/P2P 隧道：secretKey 必须与访问端一致，不占用服务端监听端口。";
      default: return "TCP/UDP：填写本机端口与服务端端口；端口段留空时按单端口映射。";
    }
  }

  function randomSecret() {
    return Math.random().toString(36).slice(2, 10) + Math.random().toString(36).slice(2, 8);
  }

  function kvText(map) {
    return Object.keys(map || {}).sort().map(function (k) { return k + " = " + map[k]; }).join("\n");
  }
  function kvBlock(key, label, map) {
    return '<label class="field field-wide"><span>' + esc(label) + "</span>" +
      '<textarea class="input" rows="2" data-tun-kv="' + key + '" placeholder="每行一个 k = v" spellcheck="false">' + esc(kvText(map)) + "</textarea></label>";
  }
  function parseKvLines(text) {
    const out = {};
    String(text || "").split("\n").forEach(function (line) {
      const t = line.trim();
      if (!t || t.charAt(0) === "#") return;
      const i = t.indexOf("=");
      if (i <= 0) return;
      const k = t.slice(0, i).trim(), v = t.slice(i + 1).trim();
      if (k) out[k] = v;
    });
    return out;
  }
  function readTunKv(root) {
    const get = function (key) {
      const el = root.querySelector('[data-tun-kv="' + key + '"]');
      return el ? parseKvLines(el.value) : {};
    };
    return { pluginHeaders: get("pluginHeaders"), healthCheckHeaders: get("healthCheckHeaders"), metadatas: get("metadatas"), annotations: get("annotations") };
  }

  function openTunnelModal(c, existing) {
    const isNew = !existing;
    const draft = Object.assign({
      mode: "proxy", name: "proxy-" + ((c.tunnels || []).length + 1), type: "tcp", enabled: true,
      localIP: "127.0.0.1", localPort: "", remotePort: "", customDomains: "", subdomain: "",
      secretKey: "", serverName: "", serverUser: "", note: "",
      plugin: "", extraToml: "",
    }, existing || {});
    if (existing) {
      draft.mode = existing.mode || "proxy";
      draft.customDomains = (existing.customDomains || []).join(", ");
      draft.subdomain = existing.subDomain || "";
      draft.multiplexer = existing.multiplexer || "httpconnect";
    } else {
      draft.multiplexer = "httpconnect";
    }
    const fields = tunnelFields();
    const title = isNew ? "新增隧道规则" : "编辑隧道规则 · " + (existing.name || "");
    A.openModal({
      title: title,
      width: "820px",
      body: '<p class="hint p-tun-hint" id="frpcTunHint"></p>' +
        '<div id="frpcTunForm">' + A.renderFields(fields, draft) + "</div>" +
        '<div class="p-tun-kv">' +
          kvBlock("pluginHeaders", "插件请求头（plugin.requestHeaders.set）", existing && existing.pluginHeaders) +
          kvBlock("healthCheckHeaders", "健康检查请求头（[[proxies.healthCheck.httpHeaders]]）", existing && existing.healthCheckHeaders) +
          kvBlock("metadatas", "元数据（metadatas）", existing && existing.metadatas) +
          kvBlock("annotations", "注解（annotations）", existing && existing.annotations) +
        "</div>" +
        '<p class="err" id="frpcTunErr" hidden></p>',
      foot: '<button type="button" class="btn btn-ghost" data-close>取消</button><span class="spacer"></span>' +
        '<button type="button" class="btn btn-primary" id="frpcTunSave">' + (isNew ? "新增隧道" : "保存修改") + "</button>",
    });
    const root = $("frpcTunForm");
    syncTunnelForm(root, fields);
    const onChange = () => syncTunnelForm(root, fields);
    root.addEventListener("change", (e) => {
      const key = e.target && e.target.dataset ? e.target.dataset.key : "";
      if (key === "mode" || key === "type" || key === "plugin" || key === "healthCheckType") onChange();
    });
    const save = $("frpcTunSave");
    save.onclick = () => busyBtn(save, async () => {
      const raw = A.collectFields(root, fields);
      const err = validateTunnel(raw, c, existing, tunnelCtx(root));
      const errEl = $("frpcTunErr");
      if (err) {
        errEl.hidden = false;
        errEl.textContent = err;
        const e = new Error(err);
        e.silent = true;
        throw e;
      }
      errEl.hidden = true;
      const tun = buildTunnel(raw, existing);
      // KV 编辑器在 #frpcTunForm 之外（与字段表单同级），从弹窗容器读。
      const kv = readTunKv(A.$("modalBody") || root);
      tun.pluginHeaders = kv.pluginHeaders;
      tun.healthCheckHeaders = kv.healthCheckHeaders;
      tun.metadatas = kv.metadatas;
      tun.annotations = kv.annotations;
      const next = (c.tunnels || []).slice();
      if (existing) {
        const idx = next.findIndex((x) => tunnelKey(x) === tunnelKey(existing));
        if (idx >= 0) next[idx] = tun; else next.push(tun);
      } else next.push(tun);
      await commitTunnels(c, next, existing ? "隧道「" + tun.name + "」已更新" : "已新增隧道「" + tun.name + "」");
      A.closeModal();
    });
  }

  function validateTunnel(raw, c, original, ctx) {
    const name = trim(raw.name);
    if (!name) return "隧道名称不能为空";
    if (/\s/.test(name)) return "隧道名称不能包含空格";
    const origKey = original ? tunnelKey(original) : "";
    if ((c.tunnels || []).some((t) => tunnelKey(t) !== origKey && String(t.name) === name)) return "已存在同名隧道：" + name;
    const isVis = ctx.isVis;
    const type = ctx.type;
    const plugin = isVis ? "" : trim(raw.plugin);
    const localPort = num(raw.localPort);
    if ((isVis || !plugin) && (localPort < 1 || localPort > 65535)) return "本机端口需在 1~65535 之间";
    if (isVis) {
      if (PRIVATE_TYPES.indexOf(type) < 0) return "访问端只支持 STCP / SUDP / XTCP";
      if (!trim(raw.serverName)) return "访问端必须填写对端隧道名 serverName";
      if (!trim(raw.secretKey)) return "访问端必须填写共享密钥 secretKey";
      if (num(raw.fallbackTimeoutMs) < 0) return "回退超时不能为负数";
      return "";
    }
    if (type === "tcp" || type === "udp") {
      const rl = trim(raw.portRangeLocal), rr = trim(raw.portRangeRemote);
      if (rl || rr) {
        if (!rl || !rr) return "端口段需要本地与远端同时填写";
        if (!isRange(rl) || !isRange(rr)) return "端口段格式应为 6000-6010,6012";
      } else if (num(raw.remotePort) < 1 || num(raw.remotePort) > 65535) {
        return "服务端端口需在 1~65535 之间";
      }
    }
    if (DOMAIN_TYPES.indexOf(type) >= 0) {
      const domains = splitList(raw.customDomains);
      if (!domains.length && !trim(raw.subdomain)) return "域名类隧道需要填写自定义域名或子域名";
      if (domains.some((d) => !/^[A-Za-z0-9*._-]+$/.test(d))) return "自定义域名格式不正确";
    }
    if (PRIVATE_TYPES.indexOf(type) >= 0 && !trim(raw.secretKey)) return "私密/P2P 隧道必须填写共享密钥";
    if (plugin) {
      if (["static_file", "unix_domain_socket"].indexOf(plugin) >= 0 && !trim(raw.pluginLocalPath)) return "插件 " + plugin + " 需要填写本地路径";
      if (["https2http", "https2https", "http2https", "http2http", "tls2raw", "virtual_net"].indexOf(plugin) >= 0 && !trim(raw.pluginLocalAddr)) return "插件 " + plugin + " 需要填写目标地址";
    }
    if (trim(raw.healthCheckType) === "http" && !trim(raw.healthCheckPath)) return "HTTP 健康检查需要填写路径";
    const hcTimeout = num(raw.healthCheckTimeoutSeconds);
    if (hcTimeout < 0) return "健康检查超时不能为负数";
    return "";
  }

  function buildTunnel(raw, original) {
    const isVis = trim(raw.mode) === "visitor";
    const type = (trim(raw.type) || "tcp").toLowerCase();
    const plugin = isVis ? "" : trim(raw.plugin);
    const t = Object.assign({}, original || {}, {
      id: (original && original.id) || A.uid("tun"),
      name: trim(raw.name),
      mode: isVis ? "visitor" : "proxy",
      type: type,
      enabled: !!raw.enabled,
      note: trim(raw.note),
      localIP: trim(raw.localIP) || "127.0.0.1",
      localPort: num(raw.localPort),
      remotePort: num(raw.remotePort),
      customDomains: splitList(raw.customDomains),
      subDomain: trim(raw.subdomain),
      secretKey: trim(raw.secretKey),
      serverName: trim(raw.serverName),
      serverUser: trim(raw.serverUser),
      visitorProtocol: trim(raw.visitorProtocol),
      keepTunnelOpen: !!raw.keepTunnelOpen,
      fallbackTo: trim(raw.fallbackTo),
      fallbackTimeoutMs: num(raw.fallbackTimeoutMs),
      useEncryption: !!raw.useEncryption,
      useCompression: !!raw.useCompression,
      plugin: plugin,
      pluginLocalPath: trim(raw.pluginLocalPath),
      pluginLocalAddr: trim(raw.pluginLocalAddr),
      pluginHostHeaderRewrite: trim(raw.pluginHostHeaderRewrite),
      pluginCrtPath: trim(raw.pluginCrtPath),
      pluginKeyPath: trim(raw.pluginKeyPath),
      pluginEnableHTTP2: !!raw.pluginEnableHTTP2,
      pluginUser: trim(raw.pluginUser),
      pluginPassword: raw.pluginPassword == null ? "" : String(raw.pluginPassword),
      multiplexer: trim(raw.multiplexer),
      loadBalancerGroup: trim(raw.loadBalancerGroup),
      loadBalancerGroupKey: trim(raw.loadBalancerGroupKey),
      bandwidthLimit: trim(raw.bandwidthLimit),
      bandwidthLimitMode: trim(raw.bandwidthLimitMode) || "client",
      healthCheckType: trim(raw.healthCheckType),
      healthCheckTimeoutSeconds: num(raw.healthCheckTimeoutSeconds),
      healthCheckMaxFailed: num(raw.healthCheckMaxFailed),
      healthCheckIntervalSeconds: num(raw.healthCheckIntervalSeconds),
      healthCheckPath: trim(raw.healthCheckPath),
      portRangeLocal: trim(raw.portRangeLocal),
      portRangeRemote: trim(raw.portRangeRemote),
      extraToml: raw.extraToml == null ? "" : String(raw.extraToml),
    });
    // 清理与当前模式/协议无关的残留字段，避免 TOML 出现旧值
    if (isVis) {
      t.remotePort = 0;
      t.portRangeLocal = "";
      t.portRangeRemote = "";
      t.customDomains = [];
      t.subDomain = "";
      t.multiplexer = "";
      t.plugin = "";
      t.loadBalancerGroup = "";
      t.loadBalancerGroupKey = "";
      t.healthCheckType = "";
      t.healthCheckPath = "";
      t.bandwidthLimit = "";
    } else {
      t.serverName = "";
      t.serverUser = "";
      t.visitorProtocol = "";
      t.keepTunnelOpen = false;
      t.fallbackTo = "";
      t.fallbackTimeoutMs = 0;
    }
    if (type !== "tcp" && type !== "udp") {
      t.remotePort = 0;
      t.portRangeLocal = "";
      t.portRangeRemote = "";
    }
    if (DOMAIN_TYPES.indexOf(type) < 0 || isVis) {
      t.customDomains = [];
      t.subDomain = "";
    }
    if (type !== "tcpmux") t.multiplexer = "";
    if (PRIVATE_TYPES.indexOf(type) < 0) t.secretKey = "";
    if (["tcp", "udp", "http", "https", "tcpmux"].indexOf(type) < 0) {
      t.loadBalancerGroup = "";
      t.loadBalancerGroupKey = "";
    }
    if (!t.plugin) {
      t.pluginLocalPath = "";
      t.pluginLocalAddr = "";
      t.pluginHostHeaderRewrite = "";
      t.pluginCrtPath = "";
      t.pluginKeyPath = "";
      t.pluginEnableHTTP2 = false;
      t.pluginUser = "";
      t.pluginPassword = "";
    }
    if (!t.healthCheckType) {
      t.healthCheckTimeoutSeconds = 0;
      t.healthCheckMaxFailed = 0;
      t.healthCheckIntervalSeconds = 0;
      t.healthCheckPath = "";
    }
    return t;
  }

  /* ================= 全局参数 ================= */
  function renderGlobal(c, box) {
    const display = Object.assign({}, c, formDraft || {});
    if (display.remoteCtrlEnabled === undefined || display.remoteCtrlEnabled === null) display.remoteCtrlEnabled = true;
    A.CLIENT_FIELDS.forEach((f) => {
      if (f.type === "number" && f.key !== "serverPort" && !display[f.key]) display[f.key] = "";
    });
    box.innerHTML =
      '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>全局参数</h2>' +
      '<span class="badge-soft">frpc.toml 全局段</span><span class="spacer"></span>' +
      '<span class="badge-soft" id="frpcFormDirty" hidden>有未保存修改</span>' +
      '<button type="button" class="btn btn-ghost" id="frpcFormReset">重置</button>' +
      '<button type="button" class="btn btn-primary" id="frpcFormSave"><svg class="i" aria-hidden="true"><use href="#i-save"/></svg>保存并热重载</button>' +
      "</header>" +
      '<div class="panel-card"><div class="panel-body">' +
      '<div id="frpcGlobalForm">' + A.renderFields(A.CLIENT_FIELDS, display) + "</div>" +
      '<p class="hint">表单覆盖常用全局参数；OIDC 细节、startProxies、metadatas 等高级字段请到「TOML」标签页编辑。保存时会保留未展示字段与隧道列表。</p>' +
      '<p class="err" id="frpcFormErr" hidden></p>' +
      "</div></div></section>";
    const root = $("frpcGlobalForm");
    const mark = () => {
      if (!formDirty) { formDirty = true; updateDirtyUI(); }
      scheduleTomlSync(c);
      const errEl = $("frpcFormErr");
      if (errEl && !errEl.hidden) { errEl.hidden = true; errEl.textContent = ""; }
      root.querySelectorAll('[aria-invalid="true"]').forEach((el) => el.removeAttribute("aria-invalid"));
    };
    root.addEventListener("input", mark);
    root.addEventListener("change", mark);
    const save = $("frpcFormSave");
    save.onclick = () => busyBtn(save, () => saveForm(c, false));
    const reset = $("frpcFormReset");
    reset.onclick = async () => {
      if (!formDirty) { clearFormError(); return; }
      const ok = await askDiscard("全局参数有未保存的修改，重置为已保存的值？");
      if (!ok) return;
      formDirty = false;
      formDraft = null;
      clearFormError();
      paintSub(c);
      updateDirtyUI();
    };
  }

  /* ================= TOML ================= */
  function renderToml(c, box) {
    if (formDirty && !tomlDirty) {
      // 可能已经在 TOML 页重绘过（表单节点被销毁）：此时从内存草稿恢复，不能退回旧配置。
      const draft = $("frpcGlobalForm") ? A.collectFields($("frpcGlobalForm"), A.CLIENT_FIELDS) : formDraft;
      if (draft) c = Object.assign({}, c, draft, { tunnels: c.tunnels || [] });
    }
    box.innerHTML =
      '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>客户端 TOML</h2>' +
      '<span class="badge-soft">frpc.toml</span><span class="spacer"></span>' +
      '<button type="button" class="btn btn-tiny" id="frpcTomlCopy">复制</button>' +
      '<button type="button" class="btn btn-tiny" id="frpcTomlMode">预览</button>' +
      '<button type="button" class="btn btn-primary" id="frpcTomlSave"><svg class="i" aria-hidden="true"><use href="#i-save"/></svg>保存并应用</button>' +
      "</header>" +
      '<div class="toml"><div class="toml-head"><span class="fd" aria-hidden="true"></span><b>frpc.toml</b>' +
      '<span class="cnt" id="frpcTomlCount">0 行</span><span class="spacer"></span>' +
      '<span id="frpcTomlState">已同步</span></div>' +
      '<div class="toml-body"><div class="gutter" id="frpcTomlGutter" aria-hidden="true"></div>' +
      '<textarea id="frpcTomlText" class="p-toml-edit" spellcheck="false" aria-label="frpc.toml 编辑器" style="flex:1;min-width:0;border:0;outline:none;resize:none;padding:9px 10px;font:400 11px/1.62 var(--mono);color:var(--ink);background:transparent;white-space:pre;overflow:auto;tab-size:2"></textarea>' +
      '<pre class="toml-preview" id="frpcTomlPreview" hidden></pre></div>' +
      '<div class="toml-foot"><span>Ctrl / ⌘ + S 保存</span><span class="spacer"></span>' +
      '<span>保存后官方核心会热重载，已运行实例无需重启</span></div></div>' +
      '<p class="err" id="frpcTomlErr" hidden></p>' +
      "</section>";

    const ta = box.querySelector("#frpcTomlText");
    const gutter = box.querySelector("#frpcTomlGutter");
    const preview = $("frpcTomlPreview");
    const state = $("frpcTomlState");
    const count = $("frpcTomlCount");
    const modeBtn = $("frpcTomlMode");
    ta.value = renderClientTOML(c);
    let previewing = false;

    const paintGutter = () => {
      const n = ta.value.split("\n").length;
      let html = "";
      for (let i = 1; i <= n; i++) html += "<div>" + i + "</div>";
      gutter.innerHTML = html;
      count.textContent = n + " 行";
    };
    const markDirty = () => {
      if (!tomlDirty) { tomlDirty = true; updateDirtyUI(); }
      state.textContent = "有未保存的修改";
      state.className = "";
    };
    const setPreview = (on) => {
      previewing = on;
      ta.hidden = on;
      gutter.hidden = on;
      preview.hidden = !on;
      modeBtn.textContent = on ? "编辑" : "预览";
      if (on) preview.innerHTML = highlightToml(ta.value);
    };
    ta.addEventListener("input", () => {
      markDirty();
      paintGutter();
      if (previewing) preview.innerHTML = highlightToml(ta.value);
    });
    ta.addEventListener("scroll", () => { gutter.scrollTop = ta.scrollTop; });
    modeBtn.onclick = () => setPreview(!previewing);
    const copy = $("frpcTomlCopy");
    copy.onclick = () => copyText(ta.value, "整份 frpc.toml 已复制");
    const save = $("frpcTomlSave");
    save.onclick = () => busyBtn(save, saveTomlImpl);
    paintGutter();

    async function saveTomlImpl() {
      const raw = ta.value;
      const errEl = $("frpcTomlErr");
      if (!trim(raw)) {
        errEl.hidden = false;
        errEl.textContent = "TOML 内容不能为空";
        throw new Error("TOML 内容不能为空");
      }
      errEl.hidden = true;
      const out = await A.api.post("/api/clients/save-toml", { id: c.id, toml: raw });
      tomlDirty = false;
      formDirty = false;
      formDraft = null;
      updateDirtyUI();
      if (out && typeof out.toml === "string") {
        ta.value = out.toml;
        paintGutter();
        if (previewing) preview.innerHTML = highlightToml(out.toml);
      }
      state.textContent = "已保存 · 刚刚";
      state.className = "saved";
      A.toast("frpc.toml 已保存并热重载");
      lastSig = "";
      await A.refresh(true);
    }
    saveTomlHandlers[c.id] = saveTomlImpl;
  }
  const saveTomlHandlers = {};
  function saveToml(c) {
    const fn = saveTomlHandlers[c.id];
    if (typeof fn !== "function") {
      A.toast("请切换到 TOML 标签页后再保存", "err");
      return Promise.resolve();
    }
    return fn();
  }

  const TQ = (s) => JSON.stringify(String(s == null ? "" : s));
  const TA = (arr) => "[" + (arr || []).map((x) => String(x || "").trim()).filter(Boolean).map(TQ).join(", ") + "]";
  const dotKey = (k) => { const s = String(k || "").trim(); return /^[a-zA-Z0-9_-]+$/.test(s) ? s : TQ(s); };

  function highlightToml(line) {
    const l = String(line).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
    if (/^\s*#/.test(line)) return '<span class="cm">' + l + "</span>";
    if (/^\s*\[/.test(line)) return '<span class="sec">' + l + "</span>";
    const parts = l.split(/("[^"]*")/g);
    for (let i = 0; i < parts.length; i++) {
      if (i % 2 === 1) { parts[i] = '<span class="s">' + parts[i] + "</span>"; continue; }
      parts[i] = parts[i]
        .replace(/^(\s*)([A-Za-z0-9_.-]+)(\s*)=/, (m, a, b, cc) => a + '<span class="k">' + b + "</span>" + cc + "=")
        .replace(/(^|[=\s])(\d+)(?=\s|$)/g, (m, a, b) => a + '<span class="n">' + b + "</span>");
    }
    return parts.join("");
  }

  /* ---------- 客户端 TOML 渲染（与官方 frpc v1 对齐，用于双向编辑初值） ---------- */
  function renderClientTOML(cli) {
    if (!cli) return "";
    const lines = ["# Generated by KurumiFrp (Official frpc TOML v1)"];
    lines.push("serverAddr = " + TQ(cli.serverAddr || "127.0.0.1"));
    lines.push("serverPort = " + (Number(cli.serverPort) || 7000));
    lines.push("loginFailExit = " + Boolean(cli.loginFailExit));
    if (cli.user) lines.push("user = " + TQ(trim(cli.user)));
    if (cli.startProxies && cli.startProxies.filter(Boolean).length) lines.push("start = " + TA(cli.startProxies));
    if (cli.includes && cli.includes.filter(Boolean).length) lines.push("includes = " + TA(cli.includes));
    if (cli.dnsServer) lines.push("dnsServer = " + TQ(trim(cli.dnsServer)));
    if (cli.natHoleStunServer) lines.push("natHoleStunServer = " + TQ(trim(cli.natHoleStunServer)));
    if (Number(cli.udpPacketSize) > 0) lines.push("udpPacketSize = " + Number(cli.udpPacketSize));

    let effVNetAddr = trim(cli.virtualNetAddr);
    let hasVNet = Boolean(effVNetAddr);
    (cli.tunnels || []).forEach((t) => {
      if (t && t.plugin === "virtual_net") {
        hasVNet = true;
        if (!effVNetAddr && (t.mode || "proxy") !== "visitor" && t.pluginLocalAddr) effVNetAddr = trim(t.pluginLocalAddr);
      }
    });
    if (hasVNet) {
      if (!String(cli.extraToml || "").includes("featureGates")) lines.push("featureGates = { VirtualNet = true }");
      if (effVNetAddr) lines.push("virtualNet.address = " + TQ(effVNetAddr));
    }

    if (cli.logLevel) lines.push("log.level = " + TQ(cli.logLevel));
    if (Number(cli.logMaxDays) > 0) lines.push("log.maxDays = " + Number(cli.logMaxDays));
    if (cli.disablePrintColor) lines.push("log.disablePrintColor = true");

    const proto = String(cli.protocol || "tcp").toLowerCase().trim();
    if (proto && proto !== "tcp") lines.push("transport.protocol = " + TQ(proto));
    if (Number(cli.poolCount) > 0) lines.push("transport.poolCount = " + Number(cli.poolCount));
    if (Number(cli.dialServerTimeout) > 0) lines.push("transport.dialServerTimeout = " + Number(cli.dialServerTimeout));
    if (cli.dialServerKeepAlive != null && cli.dialServerKeepAlive !== "" && Number(cli.dialServerKeepAlive) !== 0) lines.push("transport.dialServerKeepAlive = " + Number(cli.dialServerKeepAlive));
    if (cli.connectServerLocalIP) lines.push("transport.connectServerLocalIP = " + TQ(trim(cli.connectServerLocalIP)));
    if (cli.proxyURL) lines.push("transport.proxyURL = " + TQ(trim(cli.proxyURL)));
    if (typeof cli.tcpMux === "boolean") lines.push("transport.tcpMux = " + cli.tcpMux);
    if (Number(cli.tcpMuxKeepaliveInterval) > 0) lines.push("transport.tcpMuxKeepaliveInterval = " + Number(cli.tcpMuxKeepaliveInterval));
    if (cli.heartbeatInterval != null && cli.heartbeatInterval !== "" && Number(cli.heartbeatInterval) !== 0) lines.push("transport.heartbeatInterval = " + Number(cli.heartbeatInterval));
    if (cli.heartbeatTimeout != null && cli.heartbeatTimeout !== "" && Number(cli.heartbeatTimeout) !== 0) lines.push("transport.heartbeatTimeout = " + Number(cli.heartbeatTimeout));
    if (Number(cli.quicKeepalivePeriod) > 0) lines.push("transport.quic.keepalivePeriod = " + Number(cli.quicKeepalivePeriod));
    if (Number(cli.quicMaxIdleTimeout) > 0) lines.push("transport.quic.maxIdleTimeout = " + Number(cli.quicMaxIdleTimeout));
    if (Number(cli.quicMaxIncomingStreams) > 0) lines.push("transport.quic.maxIncomingStreams = " + Number(cli.quicMaxIncomingStreams));

    lines.push("transport.tls.enable = " + Boolean(cli.tlsEnable));
    if (cli.tlsEnable || proto === "wss") lines.push("transport.tls.disableCustomTLSFirstByte = " + Boolean(cli.tlsDisableCustomFirstByte));
    if (cli.tlsServerName) lines.push("transport.tls.serverName = " + TQ(trim(cli.tlsServerName)));
    if (cli.tlsCertFile) lines.push("transport.tls.certFile = " + TQ(trim(cli.tlsCertFile)));
    if (cli.tlsKeyFile) lines.push("transport.tls.keyFile = " + TQ(trim(cli.tlsKeyFile)));
    if (cli.tlsTrustedCaFile) lines.push("transport.tls.trustedCaFile = " + TQ(trim(cli.tlsTrustedCaFile)));

    const scopes = (cli.authAdditionalScopes || []).filter(Boolean);
    if (cli.authMethod === "oidc" || (!cli.authMethod && cli.oidcTokenEndpointURL)) {
      lines.push('auth.method = "oidc"');
      if (scopes.length) lines.push("auth.additionalScopes = " + TA(scopes));
      if (cli.oidcClientId) lines.push("auth.oidc.clientID = " + TQ(trim(cli.oidcClientId)));
      if (cli.oidcClientSecret) lines.push("auth.oidc.clientSecret = " + TQ(cli.oidcClientSecret));
      if (cli.oidcAudience) lines.push("auth.oidc.audience = " + TQ(trim(cli.oidcAudience)));
      if (cli.oidcScope) lines.push("auth.oidc.scope = " + TQ(trim(cli.oidcScope)));
      if (cli.oidcTokenEndpointURL) lines.push("auth.oidc.tokenEndpointURL = " + TQ(trim(cli.oidcTokenEndpointURL)));
      Object.keys(cli.oidcAdditionalParams || {}).sort().forEach((k) => {
        if (trim(k)) lines.push("auth.oidc.additionalEndpointParams." + dotKey(k) + " = " + TQ(cli.oidcAdditionalParams[k]));
      });
    } else if (cli.authTokenSourceFile) {
      lines.push('auth.method = "token"');
      if (scopes.length) lines.push("auth.additionalScopes = " + TA(scopes));
      lines.push('auth.tokenSource.type = "file"');
      lines.push("auth.tokenSource.file.path = " + TQ(trim(cli.authTokenSourceFile)));
    } else if (cli.authToken) {
      lines.push('auth.method = "token"');
      if (scopes.length) lines.push("auth.additionalScopes = " + TA(scopes));
      lines.push("auth.token = " + TQ(cli.authToken));
    }

    Object.keys(cli.metadatas || {}).sort().forEach((k) => {
      if (trim(k) && !k.startsWith("kurumi_")) lines.push("metadatas." + dotKey(k) + " = " + TQ(cli.metadatas[k]));
    });
    if (cli.clientId) lines.push("metadatas.client_id = " + TQ(trim(cli.clientId)));
    if (cli.extraToml && trim(cli.extraToml)) lines.push("", "# Custom global full-parameter TOML", trim(cli.extraToml));

    (cli.tunnels || []).forEach((tun) => {
      if (!tun) return;
      const isEnabled = tun.enabled !== false;
      const typ = String(tun.type || "tcp").toLowerCase().trim();
      if ((tun.mode || "proxy") === "visitor") {
        lines.push("", "[[visitors]]");
        lines.push("name = " + TQ(tun.name || ""));
        lines.push("type = " + TQ(typ));
        if (!isEnabled) lines.push("enabled = false");
        lines.push("serverName = " + TQ(tun.serverName || ""));
        if (tun.serverUser) lines.push("serverUser = " + TQ(trim(tun.serverUser)));
        if (tun.secretKey) lines.push("secretKey = " + TQ(tun.secretKey));
        lines.push("bindAddr = " + TQ(tun.localIP || "127.0.0.1"));
        lines.push("bindPort = " + (Number(tun.localPort) || 0));
        if (tun.useEncryption) lines.push("transport.useEncryption = true");
        if (tun.useCompression) lines.push("transport.useCompression = true");
        if (typ === "xtcp") {
          if (tun.visitorProtocol) lines.push("protocol = " + TQ(tun.visitorProtocol));
          if (tun.keepTunnelOpen) lines.push("keepTunnelOpen = true");
          if (Number(tun.maxRetriesAnHour) > 0) lines.push("maxRetriesAnHour = " + Number(tun.maxRetriesAnHour));
          if (Number(tun.minRetryInterval) > 0) lines.push("minRetryInterval = " + Number(tun.minRetryInterval));
          if (tun.fallbackTo) lines.push("fallbackTo = " + TQ(trim(tun.fallbackTo)));
          if (Number(tun.fallbackTimeoutMs) > 0) lines.push("fallbackTimeoutMs = " + Number(tun.fallbackTimeoutMs));
        }
        if (tun.plugin === "virtual_net") {
          lines.push('plugin.type = "virtual_net"');
          if (tun.pluginLocalAddr) lines.push("plugin.destinationIP = " + TQ(trim(tun.pluginLocalAddr)));
        }
        if (tun.extraToml && trim(tun.extraToml)) lines.push(trim(tun.extraToml));
        return;
      }

      if ((typ === "tcp" || typ === "udp") && tun.portRangeLocal && tun.portRangeRemote) {
        lines.push("", "{{- range $_, $v := parseNumberRangePair " + TQ(trim(tun.portRangeLocal)) + " " + TQ(trim(tun.portRangeRemote)) + " }}");
        lines.push("[[proxies]]");
        lines.push("name = " + TQ(String(tun.name || "range").replace(/"/g, '\\"') + "-{{ $v.First }}"));
        lines.push("type = " + TQ(typ));
        if (!isEnabled) lines.push("enabled = false");
        if (!tun.plugin) {
          lines.push("localIP = " + TQ(tun.localIP || "127.0.0.1"));
          lines.push("localPort = {{ $v.First }}");
        }
        lines.push("remotePort = {{ $v.Second }}");
        appendProxyCommonTOML(lines, tun);
        appendProxyPluginAndExtraTOML(lines, tun);
        lines.push("{{- end }}");
        return;
      }

      lines.push("", "[[proxies]]");
      lines.push("name = " + TQ(tun.name || ""));
      lines.push("type = " + TQ(typ));
      if (!isEnabled) lines.push("enabled = false");
      if (!tun.plugin) {
        lines.push("localIP = " + TQ(tun.localIP || "127.0.0.1"));
        if (Number(tun.localPort) > 0) lines.push("localPort = " + Number(tun.localPort));
      }
      if (typ === "tcp" || typ === "udp") {
        if (Number(tun.remotePort) > 0) lines.push("remotePort = " + Number(tun.remotePort));
      } else if (typ === "http" || typ === "https" || typ === "tcpmux") {
        if (typ === "tcpmux") lines.push("multiplexer = " + TQ(tun.multiplexer || "httpconnect"));
        if (tun.customDomains && tun.customDomains.filter(Boolean).length) lines.push("customDomains = " + TA(tun.customDomains));
        if (tun.subDomain) lines.push("subdomain = " + TQ(trim(tun.subDomain)));
        if (typ === "http" || typ === "tcpmux") {
          if (tun.routeByHTTPUser) lines.push("routeByHTTPUser = " + TQ(trim(tun.routeByHTTPUser)));
          if (tun.httpUser) {
            lines.push("httpUser = " + TQ(trim(tun.httpUser)));
            lines.push("httpPassword = " + TQ(tun.httpPassword || ""));
          }
        }
        if (typ === "http") {
          if (tun.locations && tun.locations.filter(Boolean).length) lines.push("locations = " + TA(tun.locations));
          if (tun.hostHeaderRewrite) lines.push("hostHeaderRewrite = " + TQ(trim(tun.hostHeaderRewrite)));
          Object.keys(tun.requestHeaders || {}).sort().forEach((k) => {
            if (trim(k)) lines.push("requestHeaders.set." + dotKey(k) + " = " + TQ(tun.requestHeaders[k]));
          });
          Object.keys(tun.responseHeaders || {}).sort().forEach((k) => {
            if (trim(k)) lines.push("responseHeaders.set." + dotKey(k) + " = " + TQ(tun.responseHeaders[k]));
          });
        }
      } else if (PRIVATE_TYPES.indexOf(typ) >= 0) {
        if (tun.secretKey) lines.push("secretKey = " + TQ(tun.secretKey));
        if (tun.allowUsers && tun.allowUsers.filter(Boolean).length) lines.push("allowUsers = " + TA(tun.allowUsers));
      }
      appendProxyCommonTOML(lines, tun);
      appendProxyPluginAndExtraTOML(lines, tun);
    });

    return lines.join("\n") + "\n";
  }

  function appendProxyPluginAndExtraTOML(lines, tun) {
    if (tun.plugin) {
      const pt = trim(tun.plugin);
      lines.push("plugin.type = " + TQ(pt));
      if (pt === "static_file") {
        lines.push("plugin.localPath = " + TQ(tun.pluginLocalPath || ""));
        if (tun.pluginStripPrefix) lines.push("plugin.stripPrefix = " + TQ(tun.pluginStripPrefix));
        if (tun.pluginUser) {
          lines.push("plugin.httpUser = " + TQ(tun.pluginUser));
          lines.push("plugin.httpPassword = " + TQ(tun.pluginPassword || ""));
        }
      } else if (pt === "socks5") {
        if (tun.pluginUser) {
          lines.push("plugin.username = " + TQ(tun.pluginUser));
          lines.push("plugin.password = " + TQ(tun.pluginPassword || ""));
        }
      } else if (pt === "http_proxy") {
        if (tun.pluginUser) {
          lines.push("plugin.httpUser = " + TQ(tun.pluginUser));
          lines.push("plugin.httpPassword = " + TQ(tun.pluginPassword || ""));
        }
      } else if (pt === "unix_domain_socket") {
        lines.push("plugin.unixPath = " + TQ(tun.pluginLocalPath || ""));
      } else if (pt === "virtual_net") {
        // virtualNet.address 在全局段生成
      } else if (["https2http", "https2https", "http2https", "http2http", "tls2raw"].indexOf(pt) >= 0) {
        lines.push("plugin.localAddr = " + TQ(tun.pluginLocalAddr || ""));
        if (tun.pluginHostHeaderRewrite && pt !== "tls2raw") lines.push("plugin.hostHeaderRewrite = " + TQ(tun.pluginHostHeaderRewrite));
        if ((pt === "https2http" || pt === "https2https" || pt === "tls2raw") && tun.pluginCrtPath) {
          lines.push("plugin.crtPath = " + TQ(tun.pluginCrtPath));
          if (tun.pluginKeyPath) lines.push("plugin.keyPath = " + TQ(tun.pluginKeyPath));
        }
        if ((pt === "https2http" || pt === "https2https") && typeof tun.pluginEnableHTTP2 === "boolean") lines.push("plugin.enableHTTP2 = " + tun.pluginEnableHTTP2);
        Object.keys(tun.pluginHeaders || {}).sort().forEach((k) => {
          if (trim(k)) lines.push("plugin.requestHeaders.set." + dotKey(k) + " = " + TQ(tun.pluginHeaders[k]));
        });
      }
    }
    if (tun.extraToml && trim(tun.extraToml)) lines.push(trim(tun.extraToml));
    if (tun.healthCheckType === "http" && tun.healthCheckHeaders) {
      Object.keys(tun.healthCheckHeaders).sort().forEach((hk) => {
        if (trim(hk)) {
          lines.push("[[proxies.healthCheck.httpHeaders]]");
          lines.push("name = " + TQ(hk));
          lines.push("value = " + TQ(tun.healthCheckHeaders[hk]));
        }
      });
    }
  }

  function appendProxyCommonTOML(lines, tun) {
    const bw = trim(tun.bandwidthLimit) || (Number(tun.bandwidthLimitKB) > 0 ? Number(tun.bandwidthLimitKB) + "KB" : "");
    if (bw) {
      lines.push("transport.bandwidthLimit = " + TQ(bw));
      lines.push("transport.bandwidthLimitMode = " + TQ(tun.bandwidthLimitMode === "server" ? "server" : "client"));
    }
    if (tun.useEncryption) lines.push("transport.useEncryption = true");
    if (tun.useCompression) lines.push("transport.useCompression = true");
    if (tun.proxyProtocolVersion === "v1" || tun.proxyProtocolVersion === "v2") lines.push("transport.proxyProtocolVersion = " + TQ(tun.proxyProtocolVersion));
    if (tun.loadBalancerGroup) {
      lines.push("loadBalancer.group = " + TQ(trim(tun.loadBalancerGroup)));
      if (tun.loadBalancerGroupKey) lines.push("loadBalancer.groupKey = " + TQ(tun.loadBalancerGroupKey));
    }
    if (tun.healthCheckType === "tcp" || tun.healthCheckType === "http") {
      lines.push("healthCheck.type = " + TQ(tun.healthCheckType));
      if (Number(tun.healthCheckTimeoutSeconds) > 0) lines.push("healthCheck.timeoutSeconds = " + Number(tun.healthCheckTimeoutSeconds));
      if (Number(tun.healthCheckMaxFailed) > 0) lines.push("healthCheck.maxFailed = " + Number(tun.healthCheckMaxFailed));
      if (Number(tun.healthCheckIntervalSeconds) > 0) lines.push("healthCheck.intervalSeconds = " + Number(tun.healthCheckIntervalSeconds));
      if (tun.healthCheckType === "http" && tun.healthCheckPath) lines.push("healthCheck.path = " + TQ(tun.healthCheckPath));
    }
    Object.keys(tun.metadatas || {}).sort().forEach((k) => {
      if (trim(k)) lines.push("metadatas." + dotKey(k) + " = " + TQ(tun.metadatas[k]));
    });
    Object.keys(tun.annotations || {}).sort().forEach((k) => {
      if (trim(k)) lines.push("annotations." + dotKey(k) + " = " + TQ(tun.annotations[k]));
    });
  }

  /* ================= 导入 frpc.toml ================= */
  function openImportModal() {
    A.openModal({
      title: "导入 frpc.toml",
      width: "760px",
      body:
        '<label class="field"><span>导入后实例名称</span><input class="input" id="frpcImpName" type="text" value="导入客户端配置" /></label>' +
        '<label class="field"><span>从本地选择 .toml（可选）</span><input class="p-file" id="frpcImpFile" type="file" accept=".toml,.ini,.txt" /></label>' +
        '<label class="field field-wide"><span>粘贴官方 frpc.toml 内容</span><textarea class="input" id="frpcImpToml" rows="12" spellcheck="false" placeholder="# 粘贴官方 frpc.toml 内容…"></textarea></label>' +
        '<p class="hint">导入会创建一个新客户端实例，不影响当前实例；解析失败时不会写入。</p>' +
        '<p class="err" id="frpcImpErr" hidden></p>',
      foot: '<button type="button" class="btn btn-ghost" data-close>取消</button><span class="spacer"></span>' +
        '<button type="button" class="btn btn-primary" id="frpcImpGo">解析并创建</button>',
    });
    const file = $("frpcImpFile");
    file.onchange = () => {
      const f = file.files && file.files[0];
      if (!f) return;
      const reader = new FileReader();
      reader.onload = () => { $("frpcImpToml").value = String(reader.result || ""); };
      reader.readAsText(f);
    };
    const go = $("frpcImpGo");
    const errEl = $("frpcImpErr");
    go.onclick = () => busyBtn(go, async () => {
      const toml = $("frpcImpToml").value;
      if (!trim(toml)) {
        errEl.hidden = false;
        errEl.textContent = "TOML 内容不能为空";
        const e = new Error("TOML 内容不能为空");
        e.silent = true;
        throw e;
      }
      errEl.hidden = true;
      const name = trim($("frpcImpName").value) || "导入客户端配置";
      const res = await A.api.post("/api/configs/import-toml", { name: name, kind: "frpc", toml: toml });
      A.closeModal();
      A.toast("frpc.toml 已解析并导入");
      if (res && res.id) S.selectedCli = res.id;
      lastSig = "";
      await A.refresh(true);
    });
  }

  /* ================= 日志 ================= */
  function renderLogs(c, box) {
    const rt = runtimeOf(c);
    stopStream();
    box.innerHTML =
      '<section class="sec">' +
      '<header class="sec-head"><span class="ribbon-mark" aria-hidden="true"></span><h2>实时日志</h2>' +
      '<span class="badge-soft" id="frpcLogCount">0 行</span><span class="spacer"></span>' +
      '<span class="sec-sub" id="frpcLogState" role="status" aria-live="polite">' + (rt.running ? "正在连接日志流…" : "实例未运行，仅显示历史日志") + "</span></header>" +
      '<div class="panel-card"><div class="panel-body">' +
      '<div class="logs p-logbox" id="frpcLogBox" role="log" aria-live="off" aria-label="客户端实时日志"></div>' +
      '<div class="logs-foot"><span>最多保留 ' + MAX_LOGS + " 行 · 敏感密钥已由核心脱敏</span><span class=\"spacer\"></span>" +
      '<button type="button" class="btn btn-tiny" id="frpcLogPause" aria-pressed="false">暂停</button>' +
      '<button type="button" class="btn btn-tiny" id="frpcLogClear">清空</button>' +
      '<button type="button" class="btn btn-tiny" id="frpcLogCopy">复制</button>' +
      "</div></div></div></section>";
    logs.box = $("frpcLogBox");
    logs.id = c.id;
    logs.lines = [];
    logs.paused = false;
    logs.everOpened = false;
    paintLogs();
    const pause = $("frpcLogPause");
    pause.onclick = () => {
      logs.paused = !logs.paused;
      pause.textContent = logs.paused ? "继续" : "暂停";
      pause.setAttribute("aria-pressed", String(logs.paused));
      if (!logs.paused) { paintLogs(); }
      setLogState(logs.paused ? "已暂停（后台仍在接收）" : (runtimeOf(c).running ? "实时跟随中" : "实例未运行，仅显示历史日志"), logs.paused);
    };
    const clear = $("frpcLogClear");
    clear.onclick = () => {
      logs.lines = [];
      if (logs.box) logs.box.innerHTML = "";
      paintLogs();
      setLogState("已清空本页显示，服务端日志不受影响", false);
    };
    const copy = $("frpcLogCopy");
    copy.onclick = () => {
      if (!logs.lines.length) { A.toast("当前没有日志可复制", "err"); return; }
      copyText(logs.lines.join("\n"), "运行日志已复制");
    };
    loadLogSnapshot(c, rt.running);
  }

  function setLogState(text, paused) {
    const el = $("frpcLogState");
    if (el) el.textContent = text;
    const box = logs.box;
    if (box) box.dataset.paused = paused ? "1" : "0";
  }
  function paintLogs() {
    if (!logs.box) return;
    logs.box.innerHTML = logs.lines.length
      ? logs.lines.map(logRowHTML).join("")
      : '<div class="p-log-empty">暂无日志输出。启动实例后官方核心的输出会实时滚动显示在这里。</div>';
    logs.box.scrollTop = logs.box.scrollHeight;
    const count = $("frpcLogCount");
    if (count) count.textContent = logs.lines.length + " 行";
  }
  function appendLogLine(line) {
    const text = String(line == null ? "" : line);
    logs.lines.push(text);
    if (logs.lines.length > MAX_LOGS) logs.lines = logs.lines.slice(logs.lines.length - MAX_LOGS);
    const count = $("frpcLogCount");
    if (count) count.textContent = logs.lines.length + " 行";
    if (!logs.box || logs.paused) return;
    if (!document.body.contains(logs.box)) return;
    const empty = logs.box.querySelector(".p-log-empty");
    if (empty) empty.remove();
    const pinned = logs.box.scrollHeight - logs.box.scrollTop - logs.box.clientHeight < 48;
    const tpl = document.createElement("template");
    tpl.innerHTML = logRowHTML(text);
    logs.box.appendChild(tpl.content.firstElementChild);
    while (logs.box.children.length > MAX_LOGS) logs.box.removeChild(logs.box.firstElementChild);
    if (pinned) logs.box.scrollTop = logs.box.scrollHeight;
  }
  function logLevelOf(token) {
    const L = String(token || "").toUpperCase();
    if (L.charAt(0) === "E") return "err";
    if (L.charAt(0) === "W") return "warn";
    return "info";
  }
  function logRowHTML(line) {
    const s = String(line == null ? "" : line);
    let time = "", level = "info", text = s;
    let rest = s;
    // 后端 ring buffer 给每行加了「接收时刻 HH:MM:SS」前缀
    const pre = rest.match(/^(\d\d:\d\d:\d\d)\s+(.*)$/);
    if (pre) { time = pre[1]; rest = pre[2]; }
    // frpc 原始行：日期 + 时间 + [级别] + 正文
    const dm = rest.match(/^(\d{4}[/-]\d\d[/-]\d\d)[ T]\d\d:\d\d:\d\d(?:\.\d+)?\s+(?:\[([A-Za-z]+)\]\s*)?(.*)$/);
    if (dm) {
      if (!time) time = (dm[0].match(/\d\d:\d\d:\d\d/) || [""])[0];
      level = logLevelOf(dm[2]);
      text = dm[3] || rest;
    } else {
      const lm = rest.match(/^\[([A-Za-z]+)\]\s*(.*)$/);
      if (lm) { level = logLevelOf(lm[1]); text = lm[2] || rest; }
      else text = rest;
    }
    const lvText = level === "err" ? "ERR" : level === "warn" ? "WARN" : "INFO";
    return '<div class="log ' + level + '"><time>' + esc(time) + '</time><span class="lv">' + lvText + "</span><p>" + esc(text) + "</p></div>";
  }

  async function loadLogSnapshot(c, running) {
    const seq = ++logs.seq;
    if (!running) {
      try {
        const snap = await A.api.get("/api/logs?id=" + encodeURIComponent(c.id));
        if (seq !== logs.seq || logs.id !== c.id) return;
        (snap && snap.lines ? snap.lines : []).forEach((l) => {
          logs.lines.push(String(l == null ? "" : l));
        });
        if (logs.lines.length > MAX_LOGS) logs.lines = logs.lines.slice(logs.lines.length - MAX_LOGS);
        paintLogs();
        if (!logs.lines.length) setLogState("实例未运行，启动后这里会实时滚动日志", false);
      } catch (e) {
        setLogState("读取日志失败：" + e.message, false);
      }
      return;
    }
    openStream(c);
  }

  function openStream(c) {
    if (!logs.box || logs.es) return;
    if (typeof EventSource === "undefined") { setLogState("当前浏览器不支持 SSE，请刷新页面", false); return; }
    const seq = logs.seq;
    let es;
    try {
      es = new EventSource("/api/logs/stream?id=" + encodeURIComponent(c.id));
    } catch (e) {
      setLogState("日志流连接失败：" + e.message, false);
      return;
    }
    logs.es = es;
    logs.everOpened = false;
    es.onopen = () => {
      if (logs.es !== es) return;
      if (logs.everOpened) {
        // EventSource 自动重连会重放整段 ring buffer，先清空避免重复行
        logs.lines = [];
        if (logs.box) logs.box.innerHTML = "";
      }
      logs.everOpened = true;
      setLogState(logs.paused ? "已暂停（后台仍在接收）" : "实时跟随中", logs.paused);
    };
    es.onmessage = (ev) => {
      if (logs.es !== es || seq !== logs.seq || logs.id !== c.id) return;
      appendLogLine(ev.data);
    };
    es.onerror = () => {
      if (logs.es !== es) return;
      if (!runtimeOf(c).running) {
        // 实例已停：关掉流，回退到历史快照
        stopStream();
        setLogState("实例已停止，仅显示历史日志", false);
      } else {
        setLogState("日志流中断，正在自动重连…", false);
      }
    };
  }
  function ensureLogStream(c) {
    if (!logs.box || logs.id !== c.id) { renderLogs(c, $("frpcSub")); return; }
    if (!logs.es) { logs.seq++; openStream(c); }
  }
  function stopStream() {
    if (logs.es) { try { logs.es.close(); } catch (e) { /* ignore */ } logs.es = null; }
  }
  function stopLogs() {
    stopStream();
    logs.seq++;
    logs.id = "";
    logs.lines = [];
    logs.paused = false;
    logs.everOpened = false;
    logs.box = null;
  }

  /* ================= 事件 ================= */
  A.register("frpc", { render: render, closeStream: stopLogs, save: function () {
    const c = selected();
    if (!c) return;
    if (sub === "toml" && tomlDirty) { saveToml(c, $("frpcTomlSave")); return; }
    if (sub === "global") { busyBtn($("frpcFormSave"), () => saveForm(c, false)); return; }
    if (formDirty) { busyBtn(null, () => saveForm(c, false)); return; }
    busyBtn(null, () => saveAsIs(c, "客户端配置已保存，并已热重载"));
  } });

  // 离开客户端视图时关闭 SSE，回来时按需重连
  const paneEl = $("paneFrpc");
  if (paneEl && typeof MutationObserver !== "undefined") {
    new MutationObserver(() => { if (paneEl.hidden) stopLogs(); }).observe(paneEl, { attributes: true, attributeFilter: ["hidden"] });
  }
  // 切换客户端前守卫：core 的 roster 点击在冒泡阶段，这里捕获阶段先拦下，
  // 避免全局参数/TOML 的未保存修改在切换实例时被静默丢弃。
  document.addEventListener("click", (e) => {
    if (!(formDirty || tomlDirty) || S.view !== "frpc") return;
    const item = e.target.closest ? e.target.closest('#rosterPane .roster-item[data-kind="cli"]') : null;
    if (!item || item.dataset.id === S.selectedCli) return;
    e.preventDefault();
    e.stopPropagation();
    askDiscard("切换客户端会丢失当前实例未保存的修改。").then((ok) => {
      if (!ok) return;
      formDirty = false;
      tomlDirty = false;
      S.selectedCli = item.dataset.id;
      A.setView("frpc");
      A.rerender();
    });
  }, true);
  window.addEventListener("beforeunload", (e) => {
    if ((formDirty || tomlDirty) && S.view === "frpc") {
      e.preventDefault();
      e.returnValue = "";
    }
  });
})();

/* 新增 class（需 CSS 代理补样式）：
 * p-pill-err  : 异常状态 pill（`.pill.err` 兼容别名）
 * p-cli-actions: 详情卡操作行（上边距 + 自动换行）
 * p-dirty     : 未保存修改角标
 * p-tun-scroll: 隧道表格滚动区加高
 * p-tun-name  : 隧道名称
 * p-tun-note  : 隧道备注（行内小字）
 * p-tun-tag   : 隧道插件标签
 * p-route     : 本地→远端列（省略号，最大宽度）
 * p-row-act   : 行操作按钮组
 * p-sw        : 表格里的启用开关（内联 label）
 * p-sw-t      : 启用开关文字
 * p-tun-hint  : 隧道弹窗顶部协议提示
 * p-toml-edit : TOML 文本域（与 #tomlText 同规则，供无 id 样式时兜底）
 * p-log-empty : 日志空态文字
 * p-logbox    : 日志滚动区高度
 * p-empty     : 空态卡（缩小的立绘）
 * p-empty-actions: 空态按钮行
 * p-file      : 导入文件选择框
 */
