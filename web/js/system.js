/* KurumiFrp · 应用与画廊（SYSTEM）
 * 左栏分区：方案 / 更新 / 素材 / 画廊 / 端口与账户 / 关于。
 * 全部渲染进 #paneSystem，不触碰其他文件；App.register("system") 注册。
 */
(function () {
  "use strict";

  const A = window.App;
  const S = A.state;
  const esc = A.esc;

  /* ==================== 常量 ==================== */

  const TABS = [
    { k: "schemes", t: "方案", full: "配置方案" },
    { k: "updates", t: "更新", full: "核心与本体更新" },
    { k: "assets", t: "素材", full: "HD 素材档位" },
    { k: "gallery", t: "画廊", full: "插画与动图画廊" },
    { k: "security", t: "端口与账户", full: "端口、账户与退出" },
    { k: "about", t: "关于", full: "关于 KurumiFrp" },
  ];
  const TAB_ALIAS = {
    schemes: "schemes", scheme: "schemes", config: "schemes", configs: "schemes", plan: "schemes", plans: "schemes",
    updates: "updates", update: "updates", core: "updates",
    assets: "assets", asset: "assets", hd: "assets", material: "assets",
    gallery: "gallery", gal: "gallery", image: "gallery", images: "gallery",
    security: "security", account: "security", panel: "security", port: "security",
    about: "about",
  };

  const TAB_LS = "kfrp.system.tab";
  const GAL_LS = "kfrp.gallery.cat";
  const GAL_PAGE = 12;

  /* 素材目录（宽度/高度与动图标记取自 assets/*.webp 实际文件头）。 */
  const ART_GROUPS = [
    ["landscape", "横向", [
      ["k_02 k_03 k_06 k_07 k_08 k_09 k_10 k_12 k_13 k_15 k_16", 1280, 720],
      ["k_41 k_43 k_44 k_45 k_46", 800, 600],
      ["s_01 s_02 s_03 s_04 s_05 s_06 s_07 s_08 s_09 s_10 s_11 s_12 s_13 s_14 s_15 s_16", 1360, 765],
    ]],
    ["portrait", "竖向", [
      ["k_17", 480, 640],
      ["k_23 k_25 k_26 k_27 k_30 k_33 k_34 k_35 k_36 k_37", 540, 720],
      ["s_17 s_18 s_19 s_20 s_21 s_22 s_23 s_24 s_25 s_26 s_27", 660, 880],
    ]],
    ["square", "方形", [
      ["k_47 k_51", 400, 400],
      ["k_53 k_54 k_55 k_56 k_58 k_59", 360, 360],
      ["s_28 s_29 s_30 s_31 s_32 s_33", 512, 512],
    ]],
    ["anim", "动图", [
      ["s_34 s_35", 480, 274],
      ["s_36 s_37 s_38 s_39", 300, 300],
    ]],
  ];
  const CAT_LABEL = { landscape: "横向", portrait: "竖向", square: "方形", anim: "动图" };
  /* 与 core.js 首页轮播同名的几张，给出可读标题；其余用素材编号。 */
  const ART_TITLE = {
    s_01: "古典藏书阁斜阳", s_02: "放学空教室夕照", s_03: "红丝绒歌剧包厢",
    s_09: "水晶吊灯舞厅", s_13: "黄昏天台远眺", s_16: "晴空海岸公路",
    s_36: "印章徽记", s_34: "雨窗微光", s_35: "夜灯低语",
  };

  const ART = (function () {
    const all = [];
    ART_GROUPS.forEach(function (g) {
      g[2].forEach(function (chunk) {
        chunk[0].split(" ").forEach(function (key) {
          all.push({ key: key, w: chunk[1], h: chunk[2], cat: g[0], src: "assets/" + key + ".webp" });
        });
      });
    });
    return all;
  })();
  const ART_COUNT = { all: ART.length };
  ["landscape", "portrait", "square", "anim"].forEach(function (c) {
    ART_COUNT[c] = ART.filter(function (x) { return x.cat === c; }).length;
  });

  /* ==================== 模块状态 ==================== */

  let tab = normTab(localStorage.getItem(TAB_LS)) || "schemes";
  let lastSig = "";          // 上一次整栏渲染的状态签名
  let renderedTab = "";      // 上一次整栏渲染的分区，用于判断是否需要强制重绘
  let renderSeq = 0;         // 渲染序号：动作期间重绘过就按新状态重绘恢复按钮
  let check = null;          // 最近一次 /api/update/check 结果
  let checkBusy = false;
  let busyAct = "";          // 正在执行的按钮动作
  let note = null;           // { kind, text } 顶部提示
  let quitted = false;
  let hdTimer = null;
  let restartTimer = null;
  let galCat = localStorage.getItem(GAL_LS) || "all";
  let galLimit = GAL_PAGE;
  let lbState = null;        // 灯箱 { list, idx, el }
  let pendingJson = null;    // 已读入待确认的 JSON 配置

  /* ==================== 小工具 ==================== */

  function normTab(name) {
    if (!name) return "";
    return TAB_ALIAS[String(name).toLowerCase().trim()] || "";
  }
  function tabMeta(k) {
    for (let i = 0; i < TABS.length; i++) if (TABS[i].k === k) return TABS[i];
    return TABS[0];
  }
  function ic(id, cls) {
    return '<svg class="i' + (cls ? " " + cls : "") + '"><use href="#' + id + '"/></svg>';
  }
  function fmtTime(iso) {
    if (!iso) return "—";
    const d = new Date(iso);
    if (isNaN(d.getTime())) return String(iso);
    return d.getFullYear() + "-" + A.pad2(d.getMonth() + 1) + "-" + A.pad2(d.getDate()) + " " + A.pad2(d.getHours()) + ":" + A.pad2(d.getMinutes());
  }
  function dash(v) {
    return v === 0 || v === "" || v == null ? "—" : esc(v);
  }
  function num(v) { return Number(v) || 0; }
  function setNote(kind, text) { note = text ? { kind: kind, text: text } : null; }
  function totalFiles() { return Array.isArray(S.files) ? S.files.length : 0; }
  function panel() { return S.panel || {}; }
  function hd() { return S.hd || {}; }
  function core() { return S.core || {}; }
  function hdTierLabel(t) {
    return t === "hd" ? "HD 原画" : "内置压缩";
  }
  function slugify(name) {
    let s = String(name || "").trim();
    s = s.replace(/\.json$/i, "");
    s = s.replace(/[^0-9A-Za-z_\-\u4e00-\u9fa5]/g, "-").replace(/-+/g, "-").replace(/^-|-$/g, "");
    return s.slice(0, 64);
  }
  function validSlug(name) {
    return /^[0-9A-Za-z_\-\u4e00-\u9fa5]{1,64}$/.test(String(name || ""));
  }
  function pwScore(pw) {
    if (!pw) return 0;
    let s = 0;
    if (pw.length >= 8) s++;
    if (pw.length >= 12) s++;
    if (/[a-z]/.test(pw) && /[A-Z]/.test(pw)) s++;
    if (/\d/.test(pw)) s++;
    if (/[^0-9A-Za-z]/.test(pw)) s++;
    return Math.min(4, s);
  }
  const PW_LABEL = ["未填写", "很弱", "偏弱", "中等", "很强"];

  /* 执行一个异步动作：禁用同动作按钮、错误落到 note + toast。 */
  function actEls(act) {
    const list = Array.prototype.slice.call(document.querySelectorAll('[data-p-act="' + act + '"]'));
    return list;
  }
  async function run(act, el, fn, okMsg) {
    if (busyAct) { A.toast("上一个操作还在进行中，请稍候", "err"); return; }
    busyAct = act;
    setNote(null);
    const seq0 = renderSeq;
    const targets = actEls(act);
    if (el && targets.indexOf(el) < 0) targets.push(el);
    targets.forEach(function (b) { b.disabled = true; b.setAttribute("aria-busy", "true"); });
    try {
      await fn();
      if (okMsg) A.toast(okMsg);
    } catch (e) {
      const msg = (e && e.message) || "操作失败";
      setNote("err", msg);
      A.toast(msg, "err");
      paintNote();
    } finally {
      busyAct = "";
      if (renderSeq === seq0) {
        targets.forEach(function (b) { b.disabled = false; b.removeAttribute("aria-busy"); });
      } else {
        // 动作期间重绘过：旧节点已脱离文档，按最新状态再渲染一次恢复按钮可用性
        lastSig = "";
        render();
      }
    }
  }

  /* ==================== 外壳 ==================== */

  function navHTML() {
    return '<div class="subnav" id="sysNav" role="tablist" aria-label="应用与画廊分区">' +
      TABS.map(function (t) {
        return '<button type="button" class="sbtn' + (t.k === tab ? " on" : "") + '" role="tab" data-p-tab="' + t.k +
          '" aria-selected="' + (t.k === tab) + '" title="' + esc(t.full) + '">' + esc(t.t) + "</button>";
      }).join("") + "</div>";
  }

  function sigOf() {
    try {
      if (tab === "schemes") return "schemes|" + JSON.stringify([S.files, S.activeFile]);
      if (tab === "updates") return "updates|" + JSON.stringify([S.version, S.updateProxy, S.sysProxy, core(), check && check.app, check && check.frp, checkBusy]);
      if (tab === "assets") return "assets|" + JSON.stringify(hd());
      if (tab === "security") return "security|" + JSON.stringify([panel(), S.user, !!S.needsSetup, quitted]);
      if (tab === "about") return "about|" + JSON.stringify([S.version, core(), panel(), S.user, S.activeFile, totalFiles()]);
      return tab; // gallery：纯静态，不随 5s 刷新重绘（避免灯箱/加载更多被打断）
    } catch (e) { return tab + "|" + Date.now(); }
  }

  function render() {
    const pane = A.$("paneSystem");
    if (!pane) return;
    clearHdPoll();
    const sig = sigOf();
    if (renderedTab === tab && lastSig === sig && pane.dataset.mounted === "1") {
      paintNote();
      paintSide();
      return;
    }
    renderedTab = tab;
    lastSig = sig;
    renderSeq++;
    if (lbState) closeLightbox();
    pane.innerHTML = navHTML() + '<div class="subpane" id="sysBody">' + bodyHTML() + "</div>";
    pane.dataset.mounted = "1";
    bindPane(pane);
    paintNote();
    paintSide();
    if (tab === "assets" && hd().downloading) startHdPoll();
  }

  function bodyHTML() {
    if (quitted) return quitShellHTML();
    if (tab === "schemes") return schemesHTML();
    if (tab === "updates") return updatesHTML();
    if (tab === "assets") return assetsHTML();
    if (tab === "gallery") return galleryHTML();
    if (tab === "security") return securityHTML();
    return aboutHTML();
  }

  function secHead(title, extra, sub) {
    return '<header class="sec-head"><span class="ribbon-mark"></span><h2>' + esc(title) + "</h2>" +
      (extra || "") + '<span class="spacer"></span>' + (sub ? '<span class="sec-sub">' + sub + "</span>" : "") + "</header>";
  }
  function noteHTML() {
    if (!note) return '<p class="err" id="sysNote" hidden></p>';
    return '<p class="' + (note.kind === "err" ? "err" : (note.kind === "ok" ? "warn-band p-ok" : "warn-band")) + '" id="sysNote" role="status">' + esc(note.text) + "</p>";
  }
  function paintNote() {
    const el = A.$("sysNote");
    if (!el) return;
    if (!note) { el.hidden = true; el.textContent = ""; el.className = "err"; return; }
    el.hidden = false;
    el.textContent = note.text;
    el.className = note.kind === "err" ? "err" : (note.kind === "ok" ? "warn-band p-ok" : "warn-band");
    el.setAttribute("role", "status");
  }
  function actBtn(act, label, cls, iconId, attrs) {
    return '<button type="button" class="btn ' + (cls || "btn-ghost") + '" data-p-act="' + act + '"' +
      (attrs || "") + ">" + (iconId ? ic(iconId) : "") + esc(label) + "</button>";
  }

  /* ==================== 1. 配置方案 ==================== */

  function schemesHTML() {
    const files = Array.isArray(S.files) ? S.files : [];
    let h = '<section class="sec">' + secHead("配置方案",
      '<span class="badge-soft">' + files.length + " 套</span>",
      "data/configs/*.json · 当前：" + esc((S.activeFile || "default.json"))) +
      noteHTML() +
      '<div class="panel-card sys-card">' +
      '<div class="hero-actions">' +
      actBtn("scheme-new", "新建方案", "btn-primary", "i-plus") +
      actBtn("scheme-import-json", "导入 JSON", "btn-ghost", "i-download") +
      actBtn("scheme-import-toml", "导入 TOML", "btn-ghost", "i-folder") +
      actBtn("scheme-export-active", "导出当前方案", "btn-ghost", "i-save") +
      "</div>" +
      '<p class="hint">导入 JSON 会先按文件名落盘，可勾选覆盖同名方案与设为当前方案；导入 TOML 会把 frps/frpc 片段解析成一个新实例并入当前方案。</p>' +
      "</div></section>";

    if (!files.length) {
      h += '<section class="sec"><div class="panel-card sys-card"><div class="empty">' +
        '<img class="sticker" src="assets/s_11.webp" alt="" loading="lazy" />' +
        '<p class="empty-t">还没有配置方案</p>' +
        '<p class="empty-s">配置方案是服务端与客户端的集合。新建一套，或者从已有 JSON / TOML 导入。</p>' +
        '<div class="hero-actions">' + actBtn("scheme-new", "新建方案", "btn-primary", "i-plus") + "</div>" +
        "</div></div></section>";
    } else {
      h += '<section class="sec">' + secHead("方案列表", '<span class="badge-soft">' + files.length + " 个文件</span>") +
        '<div class="panel-card sys-card"><div class="tbl-scroll" style="max-height:360px">' +
        '<table class="tbl"><thead><tr><th>方案</th><th class="num-col">服务端</th><th class="num-col">客户端</th><th>更新时间</th><th class="num-col">大小</th><th>操作</th></tr></thead><tbody>' +
        files.map(function (f) {
          const active = !!f.active;
          return "<tr>" +
            '<td><span class="nm">' + esc(f.displayName || f.fileName) + "</span>" +
            (active ? ' <span class="pill ok">当前</span>' : "") +
            '<br><small class="hint">' + esc(f.fileName) + "</small></td>" +
            '<td class="num-col">' + num(f.serverCount) + "</td>" +
            '<td class="num-col">' + num(f.clientCount) + "</td>" +
            "<td>" + esc(fmtTime(f.updated)) + "</td>" +
            '<td class="num-col">' + esc(A.fmtBytes(f.sizeBytes)) + "</td>" +
            '<td><div class="p-acts">' +
            (active
              ? '<button type="button" class="btn btn-tiny" disabled title="已是当前方案">切换</button> '
              : '<button type="button" class="btn btn-tiny" data-p-act="scheme-select" data-file="' + esc(f.fileName) + '">切换</button> ') +
            '<button type="button" class="btn btn-tiny" data-p-act="scheme-export" data-file="' + esc(f.fileName) + '">导出</button> ' +
            '<button type="button" class="btn btn-tiny" data-p-act="scheme-del" data-file="' + esc(f.fileName) + '"' +
            (active ? ' disabled title="当前方案不能删除，请先切换到其他方案"' : "") + ">删除</button>" +
            "</div></td></tr>";
        }).join("") +
        "</tbody></table></div>" +
        '<p class="hint">切换方案会重置所有运行中的实例状态并重新执行各自的开机自启设置。</p></div></section>';
    }
    h += '<input type="file" id="pFileJson" accept=".json,application/json" hidden />';
    return h;
  }

  function openNewScheme() {
    A.openModal({
      title: "新建配置方案",
      body: '<label class="field"><span>文件名（不含 .json）</span><input class="input" id="pNewFile" placeholder="例如 work / home-2026" value="plan-' + (totalFiles() + 1) + '" /></label>' +
        '<label class="field"><span>显示名称</span><input class="input" id="pNewName" placeholder="例如 家里 / 学校" /></label>' +
        '<p class="hint" id="pNewErr">仅允许字母、数字、中文、下划线与连字符；同名方案会直接切换过去。</p>',
      foot: '<button type="button" class="btn btn-ghost" data-close>取消</button><span class="spacer"></span>' +
        '<button type="button" class="btn btn-primary" id="pNewOk">' + ic("i-plus") + "创建并切换</button>",
    });
    const ok = A.$("pNewOk");
    ok.onclick = async function () {
      const raw = (A.$("pNewFile").value || "").trim();
      const name = (A.$("pNewName").value || "").trim();
      const err = A.$("pNewErr");
      if (!validSlug(raw)) { err.className = "err"; err.textContent = "文件名不合法：仅允许 1~64 位字母、数字、中文、下划线与连字符"; return; }
      const fileName = raw.replace(/\.json$/i, "") + ".json";
      const exists = (S.files || []).some(function (f) { return String(f.fileName).toLowerCase() === fileName.toLowerCase(); });
      A.closeModal();
      const doCreate = function () {
        return run("scheme-new", null, async function () {
          await A.api.post("/api/configs/select", { fileName: fileName, displayName: name || raw.replace(/\.json$/i, "") });
          await A.refresh(true);
          lastSig = "";
          render();
        }, exists ? "已切换到方案 " + fileName : "已创建并切换到 " + fileName);
      };
      if (exists) {
        A.confirmDialog("方案已存在", "已存在同名方案 " + fileName + "，继续将直接切换到它（不会清空内容）。", "切换过去", doCreate);
      } else { await doCreate(); }
    };
  }

  async function switchScheme(fileName) {
    await run("scheme-select", null, async function () {
      await A.api.post("/api/configs/select", { fileName: fileName, displayName: "" });
      await A.refresh(true);
      lastSig = "";
      render();
    }, "已切换到 " + fileName);
  }

  function exportScheme(fileName) {
    const go = function () {
      const a = document.createElement("a");
      a.href = "/api/configs/export-json";
      a.download = fileName || S.activeFile || "kfrp-config.json";
      document.body.appendChild(a);
      a.click();
      a.remove();
      A.toast("已开始下载 " + (fileName || S.activeFile));
      setNote("ok", "导出接口始终导出「当前方案」，文件已开始下载。");
      paintNote();
    };
    if (!fileName || fileName === S.activeFile) { go(); return; }
    A.confirmDialog("先切换再导出？",
      "导出接口始终导出当前方案。要导出 " + fileName + " 需要先切换到它；切换会重置所有运行中的实例状态。",
      "切换并导出", async function () {
        await A.api.post("/api/configs/select", { fileName: fileName, displayName: "" });
        await A.refresh(true);
        lastSig = "";
        go();
        render();
      });
  }

  function deleteScheme(fileName) {
    A.confirmDialog("删除方案", "确定要删除配置文件 " + fileName + " 吗？文件会从 data/configs/ 移除，此操作不可撤销。", "删除", async function () {
      await A.api.post("/api/configs/delete", { fileName: fileName });
      await A.refresh(true);
      lastSig = "";
      render();
      A.toast("已删除 " + fileName);
    });
  }

  function pickJsonFile() {
    const input = A.$("pFileJson");
    if (!input) return;
    input.value = "";
    input.onchange = function () {
      const f = input.files && input.files[0];
      if (!f) return;
      const reader = new FileReader();
      reader.onload = function () {
        let doc = null;
        try { doc = JSON.parse(String(reader.result || "")); } catch (e) {
          setNote("err", "不是合法的 JSON 文件：" + e.message);
          paintNote();
          A.toast("JSON 解析失败", "err");
          return;
        }
        if (!doc || typeof doc !== "object" || (!Array.isArray(doc.servers) && !Array.isArray(doc.clients))) {
          setNote("err", "JSON 结构不像 KurumiFrp 方案：至少需要 servers 或 clients 数组。");
          paintNote();
          return;
        }
        pendingJson = { doc: doc, fileName: slugify(f.name) || "imported", displayName: String(doc.name || "").trim() };
        openImportJsonModal();
      };
      reader.readAsText(f, "utf-8");
    };
    input.click();
  }

  function openImportJsonModal() {
    const p = pendingJson;
    A.openModal({
      title: "导入 JSON 方案",
      body: '<label class="field"><span>目标文件名（不含 .json）</span><input class="input" id="pImpFile" value="' + esc(p.fileName) + '" /></label>' +
        '<label class="field"><span>显示名称</span><input class="input" id="pImpName" value="' + esc(p.displayName || p.fileName) + '" /></label>' +
        '<label class="sw-row"><span class="t">导入后设为当前方案</span><input type="checkbox" id="pImpActivate" checked /></label>' +
        '<p class="hint" id="pImpErr">内容摘要：服务端 ' + ((p.doc.servers || []).length) + " 个，客户端 " + ((p.doc.clients || []).length) + " 个。同名方案需要确认覆盖。</p>",
      foot: '<button type="button" class="btn btn-ghost" data-close>取消</button><span class="spacer"></span>' +
        '<button type="button" class="btn btn-primary" id="pImpOk">' + ic("i-download") + "导入</button>",
    });
    const ok = A.$("pImpOk");
    ok.onclick = async function () {
      const err = A.$("pImpErr");
      const raw = (A.$("pImpFile").value || "").trim();
      if (!validSlug(raw)) { err.className = "err"; err.textContent = "文件名不合法：仅允许 1~64 位字母、数字、中文、下划线与连字符"; return; }
      const fileName = raw.replace(/\.json$/i, "") + ".json";
      const activate = A.$("pImpActivate").checked;
      const displayName = (A.$("pImpName") && A.$("pImpName").value || "").trim();
      const doc = Object.assign({}, p.doc);
      if (displayName) doc.name = displayName;
      A.closeModal();
      pendingJson = null;
      await importJson(fileName, doc, activate, false);
    };
  }

  async function importJson(fileName, doc, activate, overwrite) {
    try {
      await A.api.post("/api/configs/import-json", { fileName: fileName, content: doc, activate: activate, overwrite: overwrite });
      await A.refresh(true);
      lastSig = "";
      render();
      A.toast("已导入 " + fileName);
      setNote("ok", "已导入 " + fileName + (activate ? "，并设为当前方案。" : "。"));
      paintNote();
    } catch (e) {
      const msg = (e && e.message) || "导入失败";
      // 409 冲突：优先用 HTTP 状态码，老后端只给文案时再退回文字匹配。
      if (!overwrite && (e.status === 409 || /已存在|冲突/.test(msg))) {
        A.confirmDialog("覆盖同名方案？",
          "已存在 " + fileName + "。覆盖前旧方案会在 data/configs/backup/ 留一份备份，但仍建议先导出。继续覆盖？",
          "覆盖导入", async function () { await importJson(fileName, doc, activate, true); });
        return;
      }
      setNote("err", msg);
      paintNote();
      A.toast(msg, "err");
    }
  }

  function openImportToml() {
    A.openModal({
      title: "导入 TOML 片段",
      body: '<label class="field"><span>实例名称</span><input class="input" id="pTomlName" placeholder="留空则由 TOML 内容决定" /></label>' +
        '<label class="field"><span>类型</span><select class="input" id="pTomlKind"><option value="">自动识别</option><option value="frps">frps / 服务端</option><option value="frpc">frpc / 客户端</option></select></label>' +
        '<label class="field field-wide"><span>TOML 内容</span><textarea class="input" id="pTomlText" rows="12" placeholder="[common]\nserver_addr = &quot;1.2.3.4&quot;\nserver_port = 7000"></textarea></label>' +
        '<p class="hint" id="pTomlErr">自动识别会看 bind_port / vhost_http_port 判定 frps，看 server_addr / server_port 判定 frpc；识别不准时手动选类型。</p>',
      foot: '<button type="button" class="btn btn-ghost" data-close>取消</button><span class="spacer"></span>' +
        '<button type="button" class="btn btn-primary" id="pTomlOk">' + ic("i-folder") + "解析并导入</button>",
      width: "660px",
    });
    const ok = A.$("pTomlOk");
    ok.onclick = async function () {
      const err = A.$("pTomlErr");
      const toml = A.$("pTomlText").value || "";
      if (!toml.trim()) { err.className = "err"; err.textContent = "TOML 内容不能为空"; return; }
      ok.disabled = true;
      const picked = A.$("pTomlKind").value;
      try {
        const res = await A.api.post("/api/configs/import-toml", {
          name: (A.$("pTomlName").value || "").trim(),
          kind: picked || guessTomlKind(toml),
          toml: toml,
        });
        A.closeModal();
        await A.refresh(true);
        lastSig = "";
        render();
        A.toast("已导入 " + (res.kind === "frps" ? "服务端" : "客户端") + "实例");
      } catch (e) {
        err.className = "err";
        err.textContent = (e && e.message) || "TOML 解析失败";
      } finally { ok.disabled = false; }
    };
  }

  /* 官方 TOML 用 snake_case（bind_port / server_addr），后端自动识别只认 camelCase，
     这里前端补一层判断，避免服务端片段被当成客户端导入。 */
  function guessTomlKind(toml) {
    const t = String(toml || "");
    const server = /(^|\n)\s*bind[_-]?port\s*=/i.test(t) || /(^|\n)\s*vhost[_-]?http[_-]?port\s*=/i.test(t);
    const client = /(^|\n)\s*server[_-]?addr\s*=/i.test(t) || /(^|\n)\s*server[_-]?port\s*=/i.test(t);
    if (server && !client) return "frps";
    return "frpc";
  }

  /* ==================== 2. 更新 ==================== */

  function versionRow(label, cur, info) {
    const st = info || {};
    let pill = '<span class="pill off">未检查</span>';
    if (st.error) pill = '<span class="pill err">检查失败</span>';
    else if (st.hasUpdate) pill = '<span class="pill warn">可更新</span>';
    else if (st.latest) pill = '<span class="pill ok">已是最新</span>';
    return '<div class="mini-row">' + ic("i-download") +
      '<span class="nm">' + esc(label) + "</span>" +
      '<span class="rt">当前 ' + esc(cur || "—") + " · 最新 " + esc(st.latest || "—") + "</span>" + pill + "</div>";
  }

  function updatesHTML() {
    const c = core();
    const appSt = (check && check.app) || {};
    const frpSt = (check && check.frp) || {};
    let h = '<section class="sec">' + secHead("核心与本体更新",
      '<span class="badge-soft">v' + esc(S.version || "0.10.0") + "</span>", "官方 fatedier/frp 原版核心") +
      noteHTML() +
      '<div class="panel-card sys-card">' +
      '<div class="hero-actions">' +
      actBtn("check-update", checkBusy ? "检查中…" : "检查更新", "btn-primary", "i-reload", checkBusy ? " disabled" : "") +
      actBtn("apply-frp", "应用 FRP 核心", "btn-ghost", "i-plug") +
      actBtn("apply-app", "应用本体更新", "btn-ghost", "i-download") +
      '<a class="btn btn-ghost" href="' + esc(appSt.releaseURL || "https://github.com/Presikid/KurumiFrp/releases") + '" target="_blank" rel="noreferrer noopener">发布页</a>' +
      "</div>" +
      '<div class="duo2">' +
      '<div class="mini-list panel-card">' + secHead("版本状态") +
      versionRow("应用本体", S.version, appSt) +
      versionRow("FRP 核心", (c.frpsVersion || c.frpcVersion || ""), frpSt) +
      '<p class="hint">frps ' + dash(c.frpsVersion) + " · frpc " + dash(c.frpcVersion) +
      (c.coreSource ? " · 核心来源 " + esc(c.coreSource) : "") +
      (check ? (appSt.canAutoUpdate ? " · 本体支持自动更新" : " · 本体需手动/安装器更新") : " · 尚未检查更新") + "</p>" +
      (c.bundledDir ? '<p class="hint">核心目录：<code>' + esc(c.bundledDir) + "</code></p>" : "") +
      "</div>" +
      '<div class="mini-list panel-card">' + secHead("代理设置") +
      '<label class="field"><span>更新代理（HTTP / SOCKS5，可留空 = 直连）</span>' +
      '<input class="input" id="pProxy" value="' + esc(S.updateProxy || "") + '" placeholder="http://127.0.0.1:7890 或 socks5://127.0.0.1:1080" />' +
      '<em class="hint">' + (S.sysProxy ? "检测到系统代理：" + esc(S.sysProxy) : "未检测到系统代理；GitHub 不通时再填这里。") + "</em></label>" +
      '<div class="hero-actions">' + actBtn("save-proxy", "保存代理", "btn-ghost", "i-save") + "</div>" +
      '<p class="hint">代理只用于检查更新与下载更新包，不影响 FRP 隧道本身。</p>' +
      "</div></div>" +
      "</div></section>";

    h += '<section class="sec">' + secHead("检查结果",
      check ? '<span class="badge-soft">' + esc(fmtTime(check.at)) + "</span>" : "") +
      '<div class="panel-card sys-card">';
    if (!check) {
      h += '<div class="empty">' + '<img class="sticker" src="assets/s_06.webp" alt="" loading="lazy" />' +
        '<p class="empty-t">还没有检查过更新</p>' +
        '<p class="empty-s">检查会同时查询 KurumiFrp 本体与官方 frp 核心的最新发布版本。</p>' +
        '<div class="hero-actions">' + actBtn("check-update", "立即检查", "btn-primary", "i-reload") + "</div></div>";
    } else {
      h += '<div class="tbl-scroll"><table class="tbl"><thead><tr><th>组件</th><th>当前</th><th>最新</th><th>状态</th><th>更新方式</th><th>更新包</th><th>说明</th></tr></thead><tbody>' +
        [["应用本体", appSt, "i-download"], ["FRP 核心", frpSt, "i-plug"]].map(function (row) {
          const st = row[1] || {};
          const state = st.error ? '<span class="pill err">失败</span>' : st.hasUpdate ? '<span class="pill warn">可更新</span>' : (st.latest ? '<span class="pill ok">最新</span>' : '<span class="pill off">未知</span>');
          return "<tr><td><span class=\"nm\">" + esc(row[0]) + "</span></td>" +
            "<td>" + dash(st.current) + "</td><td>" + dash(st.latest) + "</td><td>" + state + "</td>" +
            "<td>" + (st.canAutoUpdate ? "自动" : (st.updateMode ? esc(st.updateMode) : "手动")) + "</td>" +
            "<td>" + (st.assetName ? esc(st.assetName) + (st.assetSize ? " · " + esc(A.fmtBytes(st.assetSize)) : "") : "—") + "</td>" +
            "<td>" + esc(st.error || st.manualHint || "—") + "</td></tr>";
        }).join("") + "</tbody></table></div>" +
        (check.proxyURL ? '<p class="hint">本次检查使用代理：' + esc(check.proxyURL) + "</p>" : '<p class="hint">本次检查为直连。</p>');
    }
    h += "</div></section>";
    return h;
  }

  async function doCheckUpdate() {
    checkBusy = true;
    lastSig = "";
    render();
    try {
      const res = await A.api.get("/api/update/check");
      check = {
        app: res.app, frp: res.frp, proxyURL: res.proxyURL,
        at: new Date().toISOString(),
      };
      const upd = [];
      if (res.app && res.app.hasUpdate) upd.push("本体 " + res.app.latest);
      if (res.frp && res.frp.hasUpdate) upd.push("核心 " + res.frp.latest);
      setNote(upd.length ? "warn" : "ok", upd.length ? "发现新版本：" + upd.join(" / ") : "本体与核心都是最新版本。");
      A.toast(upd.length ? "发现更新：" + upd.join(" / ") : "已是最新版本");
    } catch (e) {
      setNote("err", (e && e.message) || "检查更新失败");
      A.toast("检查更新失败", "err");
    } finally {
      checkBusy = false;
      lastSig = "";
      render();
    }
  }

  async function saveProxy() {
    const el = A.$("pProxy");
    const url = el ? el.value.trim() : "";
    await run("save-proxy", null, async function () {
      const res = await A.api.post("/api/update/settings", { proxyURL: url });
      S.updateProxy = res.proxyURL || "";
      lastSig = "";
      render();
    }, url ? "代理已保存" : "已清空代理（直连）");
  }

  function applyFrp() {
    A.confirmDialog("应用 FRP 核心更新",
      "将从 GitHub 下载并替换随包内置的官方 frpc/frps 二进制；正在运行的实例会被重启以换用新核心。继续？",
      "下载并替换", async function () {
        await run("apply-frp", null, async function () {
          const res = await A.api.post("/api/update/apply-frp", {});
          await A.refresh(true);
          lastSig = "";
          render();
          if (res.upToDate) setNote("ok", "FRP 核心已是最新版本，无需替换。");
          else setNote("ok", "核心已更新到 " + ((res.core && res.core.frpsVersion) || "最新") + (res.restarted ? "，已重启 " + res.restarted + " 个实例。" : "。"));
          paintNote();
        }, "FRP 核心已更新");
      });
  }

  function applyApp() {
    A.confirmDialog("应用本体更新",
      "将下载新的 KurumiFrp 本体并自动重启程序：当前页面的连接会短暂中断，重启后需要重新登录。确定继续？",
      "下载并重启", async function () {
        await run("apply-app", null, async function () {
          const res = await A.api.post("/api/update/apply-app", {});
          if (res.upToDate) { setNote("ok", "本体已是最新版本（" + (res.targetVersion || S.version) + "）。"); paintNote(); return; }
          setNote("warn", "本体已下载，正在重启到 " + (res.targetVersion || "新版本") + "；页面会在服务恢复后自动重载。");
          paintNote();
          waitRestart();
        });
      });
  }

  function waitRestart() {
    if (restartTimer) clearInterval(restartTimer);
    let n = 0;
    restartTimer = setInterval(async function () {
      n++;
      if (n > 90) { clearInterval(restartTimer); restartTimer = null; return; }
      try {
        const ses = await A.api.get("/api/session");
        if (ses && (ses.authenticated || ses.version)) {
          clearInterval(restartTimer);
          restartTimer = null;
          location.reload();
        }
      } catch (e) { /* 重启窗口内接口不可达，继续等 */ }
    }, 2000);
  }

  /* ==================== 3. 素材 ==================== */

  function hdPercent() {
    const s = hd();
    if (num(s.expectedBytes) > 0) return Math.min(100, Math.round(num(s.progressBytes) * 100 / num(s.expectedBytes)));
    if (num(s.progressTotal) > 0) return Math.min(100, Math.round(num(s.progressFiles) * 100 / num(s.progressTotal)));
    return 0;
  }

  function assetsHTML() {
    const s = hd();
    const downloading = !!s.downloading;
    let h = '<section class="sec">' + secHead("HD 素材档位",
      '<span class="pill ' + (s.activeTier === "hd" ? "ok" : "off") + '">' + hdTierLabel(s.activeTier) + "</span>",
      "原画素材按需从 GitHub 拉取，不进安装包") +
      noteHTML() +
      '<div class="panel-card sys-card">' +
      '<div class="kv">' +
      "<div><dt>当前档位</dt><dd>" + hdTierLabel(s.activeTier) + "</dd></div>" +
      "<div><dt>素材包版本</dt><dd>" + dash(s.packVersion) + "</dd></div>" +
      "<div><dt>已装 / 应有</dt><dd>" + num(s.installedCount) + " / " + (num(s.expectedCount) || ART.length) + "</dd></div>" +
      "<div><dt>HD 体积</dt><dd>" + (num(s.installedBytes) ? esc(A.fmtBytes(s.installedBytes)) : "—") + "</dd></div>" +
      "</div>" +
      '<div class="sw-row"><span class="t">优先使用 HD 原画（需先拉取素材包；未安装时会自动回落到内置素材）</span>' +
      '<button type="button" class="switch" role="switch" aria-checked="' + (!!s.preferHD) + '" data-p-act="hd-toggle" aria-label="切换 HD 原画优先"><span class="knob"></span></button></div>' +
      '<p class="hint">内置素材 ' + esc(A.fmtBytes(s.embeddedBytes || 0)) + "；" +
      (s.installedAt ? "上次安装 " + esc(fmtTime(s.installedAt)) : "尚未安装过 HD 素材包") +
      (s.sourceRepo ? "；来源 " + esc(s.sourceRepo) + (s.sourceRef ? "@" + esc(s.sourceRef) : "") : "") + "。</p>" +
      '<label class="field" style="max-width:320px"><span>素材包</span><select class="input" id="pPackSel"' + (downloading ? " disabled" : "") + ">" +
      [["sunburst_dal", "精选原画包 sunburst_dal（39 张）"], ["webui_v094", "经典 WebUI 原画包 webui_v094（35 张）"]].map(function (it) {
        return '<option value="' + it[0] + '"' + ((s.packId || "sunburst_dal") === it[0] ? " selected" : "") + ">" + esc(it[1]) + "</option>";
      }).join("") + "</select></label>" +
      '<div class="hero-actions">' +
      actBtn("hd-pull", downloading ? "正在拉取…" : (s.installed ? "重新拉取" : "拉取 HD 素材包"), "btn-primary", "i-download", downloading ? " disabled" : "") +
      '<button type="button" class="btn btn-ghost" data-p-act="hd-cancel"' + (downloading ? "" : " disabled") + ">" + ic("i-x") + "取消</button>" +
      actBtn("hd-purge", "清理已下载素材", "btn-danger", "i-trash", s.installed || num(s.installedBytes) ? "" : " disabled") +
      "</div></div></section>";

    h += '<section class="sec">' + secHead("拉取进度",
      downloading ? '<span class="pill warn">进行中</span>' : '<span class="pill off">空闲</span>') +
      '<div class="panel-card sys-card" id="pProgBox">' + progressHTML() + "</div>" +
      (s.lastError ? '<p class="err" id="pProgErr">' + esc(s.lastError) + "</p>" : '<p class="err" id="pProgErr" hidden></p>') +
      "</section>";
    return h;
  }

  function progressHTML() {
    const s = hd();
    if (!s.downloading && !num(s.progressTotal) && !s.lastError) {
      return '<div class="empty">' + '<img class="sticker" src="assets/s_21.webp" alt="" loading="lazy" />' +
        '<p class="empty-t">当前没有拉取任务</p>' +
        '<p class="empty-s">点击「拉取 HD 素材包」后，这里会显示文件数与字节进度；拉取可随时取消，已下载部分会保留断点。</p></div>';
    }
    const pct = hdPercent();
    return '<div class="load">' +
      '<div class="load-row"><b>文件</b><span class="load-bar"><i id="pBarFiles" style="width:' + pct + '%"></i></span><span id="pPctFiles">' + pct + "%</span></div>" +
      '<div class="load-row"><b>字节</b><span class="load-bar"><i class="gold" id="pBarBytes" style="width:' + (num(s.expectedBytes) > 0 ? Math.min(100, Math.round(num(s.progressBytes) * 100 / num(s.expectedBytes))) : 0) + '%"></i></span><span id="pPctBytes">' + esc(A.fmtBytes(num(s.progressBytes))) + " / " + esc(A.fmtBytes(num(s.expectedBytes))) + "</span></div>" +
      '<p class="hint" id="pTierNow">已下载 ' + num(s.progressFiles) + " / " + (num(s.progressTotal) || "?") + " 个文件" +
      (s.currentAsset ? "，当前：" + esc(s.currentAsset) : "") + (s.downloading ? "（正在下载）"
        : (s.installed && num(s.progressTotal) > 0 && num(s.progressFiles) >= num(s.progressTotal) ? "（已完成）" : "（已停止）")) + "。</p>" +
      "</div>";
  }

  // 后端每次拉取/切档都会换 cacheToken：同步给 core 并让页面上的图片立刻带新版本参数。
  function syncAssetToken(st) {
    if (st && st.cacheToken) {
      A.state.assetToken = st.cacheToken;
      A.hydrateAssets(document);
    }
  }
  function clearHdPoll() {
    if (hdTimer) { clearInterval(hdTimer); hdTimer = null; }
  }
  function startHdPoll() {
    clearHdPoll();
    hdTimer = setInterval(async function () {
      if (document.hidden || tab !== "assets") return;
      try {
        const st = await A.api.get("/api/assets/hd/status");
        const wasDownloading = !!S.hd.downloading;
        S.hd = st || {};
        syncAssetToken(st);
        if (st && st.downloading) {
          patchProgress();
        } else {
          clearHdPoll();
          lastSig = "";
          render();
          if (wasDownloading) {
            if (st && st.lastError) { setNote("err", st.lastError); A.toast("素材拉取失败", "err"); }
            else { setNote("ok", "素材拉取完成：" + num(st.installedCount) + " 个文件，" + A.fmtBytes(num(st.installedBytes)) + "。"); A.toast("HD 素材包已就绪"); }
            paintNote();
          }
          A.refresh(true);
        }
      } catch (e) { /* 单次失败不打断轮询 */ }
    }, 1200);
  }
  function patchProgress() {
    const s = hd();
    const box = A.$("pProgBox");
    if (!box) return;
    const pct = hdPercent();
    const bf = A.$("pBarFiles"), bb = A.$("pBarBytes");
    if (bf) bf.style.width = pct + "%";
    if (bb) bb.style.width = (num(s.expectedBytes) > 0 ? Math.min(100, Math.round(num(s.progressBytes) * 100 / num(s.expectedBytes))) : 0) + "%";
    const pf = A.$("pPctFiles");
    if (pf) pf.textContent = pct + "%";
    const pb = A.$("pPctBytes");
    if (pb) pb.textContent = A.fmtBytes(num(s.progressBytes)) + " / " + A.fmtBytes(num(s.expectedBytes));
    const tn = A.$("pTierNow");
    if (tn) tn.textContent = "已下载 " + num(s.progressFiles) + " / " + (num(s.progressTotal) || "?") + " 个文件" +
      (s.currentAsset ? "，当前：" + s.currentAsset : "") + "（正在下载）";
  }

  async function hdToggle(el) {
    const next = !hd().preferHD;
    await run("hd-toggle", el, async function () {
      const st = await A.api.post("/api/assets/hd/mode", { preferHD: next });
      S.hd = st || {};
      syncAssetToken(st);
      lastSig = "";
      render();
    }, next ? "已切换为优先 HD 原画" : "已切回内置素材");
  }
  async function hdPull() {
    await run("hd-pull", null, async function () {
      const sel = A.$("pPackSel");
      const packId = sel ? sel.value : "";
      const st = await A.api.post("/api/assets/hd/pull", packId ? { packId: packId } : {});
      S.hd = st || {};
      syncAssetToken(st);
      lastSig = "";
      render();
      if (S.hd.downloading) startHdPoll();
    }, "已开始拉取 HD 素材包");
  }
  async function hdCancel() {
    await run("hd-cancel", null, async function () {
      const st = await A.api.post("/api/assets/hd/cancel", {});
      S.hd = st || {};
      clearHdPoll();
      lastSig = "";
      render();
    }, "已请求取消拉取");
  }
  function hdPurge() {
    A.confirmDialog("清理 HD 素材",
      "会删除 data/ 下已下载的 HD 原画文件（内置压缩素材不受影响）。清理后画廊与首页会回落到内置素材，需要时可重新拉取。确定清理？",
      "清理", async function () {
        await run("hd-purge", null, async function () {
          const st = await A.api.post("/api/assets/hd/purge", {});
          S.hd = st || {};
          lastSig = "";
          render();
        }, "HD 素材已清理");
      });
  }

  /* ==================== 4. 画廊 ==================== */

  function galList() {
    return galCat === "all" ? ART : ART.filter(function (x) { return x.cat === galCat; });
  }
  function galTitle(a, i) {
    return ART_TITLE[a.key] || (a.cat === "anim" ? "动图 " + a.key : "插画 " + a.key);
  }

  function galleryHTML() {
    const cats = [["all", "全部"], ["landscape", "横向"], ["portrait", "竖向"], ["square", "方形"], ["anim", "动图"]];
    const list = galList();
    const shown = list.slice(0, galLimit);
    let h = '<section class="sec">' + secHead("插画与动图",
      '<span class="badge-soft">' + list.length + " 张</span>", "点开大图后可用 ← → 切换、Esc 关闭") + noteHTML() +
      '<div class="subnav" id="sysGalNav" role="tablist" aria-label="画廊分类">' +
      cats.map(function (c) {
        return '<button type="button" class="sbtn' + (galCat === c[0] ? " on" : "") + '" role="tab" data-p-act="gal-filter" data-cat="' + c[0] +
          '" aria-selected="' + (galCat === c[0]) + '">' + c[1] + " " + ART_COUNT[c[0]] + "</button>";
      }).join("") + "</div>";
    if (!list.length) {
      h += '<div class="panel-card sys-card"><div class="empty"><p class="empty-t">这个分类还没有素材</p><p class="empty-s">换一个分类看看。</p></div></div>';
      return h + "</section>";
    }
    h += '<div class="cards" id="sysGalGrid">' + shown.map(function (a) {
      const idx = list.indexOf(a);
      return '<article class="card" role="button" tabindex="0" data-p-act="gal-open" data-idx="' + idx + '" aria-label="放大查看 ' + esc(galTitle(a, idx)) + '">' +
        '<div class="thumb-wrap"><img class="thumb" src="' + esc(a.src) + '" alt="' + esc(galTitle(a, idx)) + '" loading="lazy" decoding="async" /></div>' +
        '<div class="card-veil"></div>' +
        '<span class="card-chip">' + esc(CAT_LABEL[a.cat]) + "</span>" +
        '<div class="card-meta"><p class="card-no">No.' + A.pad2(idx + 1) + "</p><h3>" + esc(galTitle(a, idx)) + "</h3>" +
        "<p>" + a.w + " × " + a.h + "</p></div>" +
        '<div class="card-lace"></div></article>';
    }).join("") + "</div>";
    if (list.length > shown.length) {
      h += '<div class="hero-actions" style="margin-top:12px">' +
        '<button type="button" class="btn btn-ghost btn-block" data-p-act="gal-more">' + ic("i-chevron") +
        "载入更多（已显示 " + shown.length + " / " + list.length + "）</button></div>";
    }
    return h + "</section>";
  }

  function openLightbox(idx) {
    closeLightbox();
    const list = galList();
    const el = document.createElement("div");
    el.className = "lb";
    el.id = "sysLb";
    el.setAttribute("role", "dialog");
    el.setAttribute("aria-modal", "true");
    el.innerHTML =
      '<button type="button" class="lb-btn prev" data-lb="prev" aria-label="上一张">‹</button>' +
      '<figure class="lb-fig"><img class="lb-img" id="sysLbImg" src="" alt="" />' +
      '<figcaption class="lb-cap"><h4 id="sysLbTitle"></h4><p id="sysLbSub"></p></figcaption></figure>' +
      '<button type="button" class="lb-btn next" data-lb="next" aria-label="下一张">›</button>' +
      '<button type="button" class="lb-close" data-lb="close" aria-label="关闭">✕</button>';
    document.body.appendChild(el);
    lbState = { list: list, idx: idx, el: el };
    paintLightbox();
    el.addEventListener("click", function (e) {
      const t = e.target.closest("[data-lb]");
      if (t) {
        const act = t.dataset.lb;
        if (act === "close") closeLightbox();
        else if (act === "prev") stepLightbox(-1);
        else if (act === "next") stepLightbox(1);
        return;
      }
      if (e.target === el) closeLightbox();
    });
    document.addEventListener("keydown", lbKey, true);
    const first = el.querySelector("[data-lb]");
    if (first) setTimeout(function () { first.focus(); }, 30);
  }
  function stepLightbox(d) {
    if (!lbState) return;
    const n = lbState.list.length;
    if (!n) return;
    lbState.idx = (lbState.idx + d + n) % n;
    paintLightbox();
  }
  function paintLightbox() {
    if (!lbState) return;
    const a = lbState.list[lbState.idx];
    if (!a) return;
    const img = A.$("sysLbImg");
    if (img) { img.src = a.src; img.alt = galTitle(a, lbState.idx); }
    const t = A.$("sysLbTitle");
    if (t) t.textContent = galTitle(a, lbState.idx);
    const s = A.$("sysLbSub");
    if (s) s.textContent = CAT_LABEL[a.cat] + " · " + a.w + " × " + a.h + " · " + a.key + " · " + (lbState.idx + 1) + " / " + lbState.list.length;
  }
  function closeLightbox() {
    document.removeEventListener("keydown", lbKey, true);
    if (lbState && lbState.el) lbState.el.remove();
    lbState = null;
  }
  function lbKey(e) {
    if (!lbState) return;
    if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); closeLightbox(); }
    else if (e.key === "ArrowLeft") { e.preventDefault(); e.stopPropagation(); stepLightbox(-1); }
    else if (e.key === "ArrowRight") { e.preventDefault(); e.stopPropagation(); stepLightbox(1); }
  }

  /* ==================== 5. 端口与账户 ==================== */

  function securityHTML() {
    const p = panel();
    let h = '<section class="sec">' + secHead("面板端口与绑定地址",
      '<span class="badge-soft">' + esc(p.listenAddr || (p.currentHost || "127.0.0.1") + ":" + (p.currentPort || "")) + "</span>",
      p.canHotSwap ? "支持热切换，FRP 隧道不中断" : "保存后需重启程序生效") +
      noteHTML() +
      '<div class="panel-card sys-card">' +
      '<p class="hint">当前监听 <code>' + esc(p.listenAddr || "—") + "</code>" +
      (p.customized ? "，已自定义（保存值 " + esc((p.bindHost || "") + ":" + (p.savedPort || "")) + "）" : "，使用命令行/默认配置") + "。</p>" +
      '<div class="field-row">' +
      '<label class="field"><span>面板端口</span><input class="input" id="pPort" type="number" min="1" max="65535" value="' + esc(p.currentPort || "") + '" /></label>' +
      '<label class="field"><span>绑定地址</span><input class="input" id="pBind" value="' + esc(p.bindHost || p.currentHost || "") + '" placeholder="127.0.0.1 或 0.0.0.0" /></label>' +
      "</div>" +
      '<p class="err" id="pPanelErr" hidden></p>' +
      '<div class="hero-actions">' + actBtn("panel-save", "保存并热切换", "btn-primary", "i-save") + "</div>" +
      '<p class="hint">端口不能与当前方案里 FRPS 实例的监听端口冲突；改成 0.0.0.0 会允许局域网访问，注意面板只有单管理员口令一道防线。</p>' +
      "</div></section>";

    h += '<section class="sec">' + secHead("管理员账户",
      '<span class="badge-soft">' + esc(S.user || "admin") + "</span>", "四项改密 · 全局唯一管理员") +
      '<div class="panel-card sys-card">' +
      (S.needsSetup ? '<div class="warn-band">' + ic("i-warn") + "当前仍是首次运行的空白密码，请立即设置新密码。</div>" : "") +
      '<div class="field-row">' +
      '<label class="field"><span>原密码' + (S.needsSetup ? "（当前为空，可留空）" : "") + "</span>" +
      '<span class="pwd-wrap"><input class="input" id="pCurPass" type="password" autocomplete="current-password" data-eye-for="pCurPass" />' +
      '<button type="button" class="pwd-eye" data-p-eye="pCurPass" aria-label="显示密码">' + ic("i-eye") + "</button></span></label>" +
      '<label class="field"><span>新用户名</span><input class="input" id="pNewUser" autocomplete="username" value="' + esc(S.user || "admin") + '" /></label>' +
      "</div>" +
      '<div class="field-row">' +
      '<label class="field"><span>新密码（至少 8 位，含大小写/数字/符号中至少两类）</span>' +
      '<span class="pwd-wrap"><input class="input" id="pNewPass" type="password" autocomplete="new-password" />' +
      '<button type="button" class="pwd-eye" data-p-eye="pNewPass" aria-label="显示密码">' + ic("i-eye") + "</button></span></label>" +
      '<label class="field"><span>确认新密码</span>' +
      '<span class="pwd-wrap"><input class="input" id="pConfPass" type="password" autocomplete="new-password" />' +
      '<button type="button" class="pwd-eye" data-p-eye="pConfPass" aria-label="显示密码">' + ic("i-eye") + "</button></span></label>" +
      "</div>" +
      '<div class="strength" id="pPwdMeter"><i></i><i></i><i></i><i></i><b>未填写</b></div>' +
      '<p class="err" id="pAcctErr" hidden></p>' +
      '<div class="hero-actions">' + actBtn("account-save", "保存账户", "btn-primary", "i-key") + "</div>" +
      '<p class="hint">改完会立即注销所有已登录会话，需要用新用户名与密码重新登录。</p>' +
      "</div></section>";

    h += '<section class="sec">' + secHead("运行状态") +
      '<div class="panel-card sys-card">' +
      '<div class="kv">' +
      "<div><dt>应用版本</dt><dd>v" + esc(S.version || "0.10.0") + "</dd></div>" +
      "<div><dt>当前方案</dt><dd>" + esc(S.activeFile || "default.json") + "</dd></div>" +
      "<div><dt>实例</dt><dd>" + (S.servers || []).length + " 服务端 / " + (S.clients || []).length + " 客户端</dd></div>" +
      "<div><dt>管理员</dt><dd>" + esc(S.user || "admin") + "</dd></div>" +
      "</div>" +
      '<div class="hero-actions">' + actBtn("quit", "退出程序", "btn-danger", "i-logout") + "</div>" +
      '<p class="hint">退出会结束 KurumiFrp 进程：所有由它托管的 frps / frpc 实例随之停止，需要重新启动程序才能再打开面板。</p>' +
      "</div></section>";
    return h;
  }

  function paintMeter() {
    const el = A.$("pNewPass");
    const meter = A.$("pPwdMeter");
    if (!el || !meter) return;
    const raw = el.value || "";
    // 非空但很弱也要显示"很弱"，不能回落到"未填写"
    const s = raw ? Math.max(1, pwScore(raw)) : 0;
    const bars = meter.querySelectorAll("i");
    for (let i = 0; i < bars.length; i++) bars[i].className = i < s ? "s" + s : "";
    const b = meter.querySelector("b");
    if (b) b.textContent = PW_LABEL[s];
  }

  async function savePanel(el) {
    const err = A.$("pPanelErr");
    const portRaw = (A.$("pPort").value || "").trim();
    const bind = (A.$("pBind").value || "").trim();
    const port = Number(portRaw);
    if (!/^\d+$/.test(portRaw) || !(port >= 1 && port <= 65535)) {
      if (err) { err.hidden = false; err.textContent = "面板端口需是 1 ~ 65535 之间的整数"; }
      return;
    }
    if (bind && !/^[0-9a-fA-F:.]+$/.test(bind)) {
      if (err) { err.hidden = false; err.textContent = "绑定地址需是有效的 IPv4/IPv6，例如 127.0.0.1 或 0.0.0.0"; }
      return;
    }
    if (err) { err.hidden = true; err.textContent = ""; }
    await run("panel-save", el, async function () {
      const res = await A.api.post("/api/panel/settings", { port: port, bindHost: bind });
      const st = res.panel || {};
      S.panel = st;
      lastSig = "";
      render();
      if (res.changed) {
        let host = st.currentHost && st.currentHost !== "0.0.0.0" && st.currentHost !== "::" ? st.currentHost : location.hostname;
        if (host.indexOf(":") >= 0 && host.charAt(0) !== "[") host = "[" + host + "]";
        const url = location.protocol + "//" + host + ":" + (st.currentPort || port) + "/";
        setNote("warn", "面板已热切换到 " + (st.listenAddr || host + ":" + port) + "，本页将在 2 秒后跳转到新地址。");
        paintNote();
        A.toast("面板已切换到 " + (st.listenAddr || host + ":" + port));
        setTimeout(function () { location.href = url; }, 2000);
      } else {
        setNote("ok", "面板监听地址未变化（" + (st.listenAddr || "") + "）。");
        paintNote();
        A.toast("面板设置已保存");
      }
    });
  }

  async function saveAccount(el) {
    const err = A.$("pAcctErr");
    const cur = A.$("pCurPass").value;
    const user = (A.$("pNewUser").value || "").trim();
    const pw = A.$("pNewPass").value;
    const conf = A.$("pConfPass").value;
    const fail = function (msg) { if (err) { err.hidden = false; err.textContent = msg; } A.toast(msg, "err"); return false; };
    if (err) { err.hidden = true; }
    if (!user) return fail("新用户名不能为空");
    if (user.length > 64 || /\s/.test(user)) return fail("用户名需 1~64 个字符且不能包含空白字符");
    if (!pw) return fail("新密码不能为空");
    if (pw !== conf) return fail("两次输入的新密码不一致，请重新核对");
    if (pw.length < 8 || pwScore(pw) < 2) return fail("新密码太弱：至少 8 位，且包含大小写字母、数字、符号中的至少两类");
    if (!S.needsSetup && !cur) return fail("请输入原密码以验证管理员身份");
    await run("account-save", el, async function () {
      const res = await A.api.post("/api/account", {
        currentPassword: cur, newUsername: user, newPassword: pw, confirmPassword: conf,
      });
      S.user = (res && res.username) || user;
      setNote("ok", "账户已更新，所有会话已注销；正在返回登录页…");
      paintNote();
      A.toast("账户已更新，请用新凭据重新登录");
      setTimeout(function () { location.reload(); }, 1500);
    });
  }

  function quitApp() {
    A.confirmDialog("退出 KurumiFrp",
      "这会结束程序进程：所有由 KurumiFrp 托管的 frps / frpc 实例都会停止，面板也会立即下线。确定退出？",
      "退出程序", async function () {
        await A.api.post("/api/quit", {});
        quitted = true;
        clearHdPoll();
        if (restartTimer) { clearInterval(restartTimer); restartTimer = null; }
        lastSig = "";
        render();
        A.toast("程序已退出");
      });
  }

  function quitShellHTML() {
    return '<section class="sec">' + secHead("程序已退出", '<span class="pill err">离线</span>') +
      '<div class="panel-card sys-card"><div class="empty">' +
      '<img class="sticker" src="assets/s_39.webp" alt="" loading="lazy" />' +
      '<p class="empty-t">KurumiFrp 已退出</p>' +
      '<p class="empty-s">WebUI 与所有 FRP 实例都已停止。需要重新启动程序后刷新本页，才能再次登录。</p>' +
      '<div class="hero-actions"><button type="button" class="btn btn-ghost" data-p-act="reload-page">' + ic("i-reload") + "重新连接</button></div>" +
      "</div></div></section>";
  }

  /* ==================== 6. 关于 ==================== */

  function aboutHTML() {
    const c = core();
    const p = panel();
    const found = c.frpsFound || c.frpcFound;
    let h = '<section class="sec">' + secHead("关于 KurumiFrp", '<span class="badge-soft">v' + esc(S.version || "0.10.0") + "</span>") +
      '<div class="about">' +
      '<div class="about-img"><img src="assets/s_02.webp" alt="KurumiFrp 界面插画" loading="lazy" decoding="async" /></div>' +
      '<div class="about-txt"><h3>时崎狂三主题的 FRP 管理器</h3>' +
      '<p>纯 WebUI、单管理员、随包内置官方 fatedier/frp 核心。服务端与客户端分开管理，表单与 TOML 双向同步；应用控制区负责方案切换、核心更新、素材档位与账户安全。</p>' +
      '<p class="tiny">版本 v' + esc(S.version || "0.10.0") + " · 管理员 " + esc(S.user || "admin") + " · 当前方案 " + esc(S.activeFile || "default.json") + "</p>" +
      '<div class="about-stats"><span>' + esc((S.servers || []).length + " 服务端") + "</span><span>" + esc((S.clients || []).length + " 客户端") +
      "</span><span>" + esc(totalFiles() + " 套方案") + "</span><span>" + esc(hdTierLabel(hd().activeTier)) + "</span></div>" +
      "</div></div></section>";

    const rows = [];
    rows.push(["应用版本", "v" + (S.version || "0.10.0")]);
    if (c.frpsVersion) rows.push(["frps 核心版本", c.frpsVersion]);
    if (c.frpcVersion) rows.push(["frpc 核心版本", c.frpcVersion]);
    if (c.coreSource) rows.push(["核心来源", c.coreSource === "data-bin" ? "data/bin（热更新过的核心）" : c.coreSource]);
    if (p.listenAddr) rows.push(["面板监听", p.listenAddr]);
    if (p.bindHost) rows.push(["绑定配置", p.bindHost + ":" + (p.savedPort || "")]);
    if (c.bundledDir) rows.push(["核心目录", c.bundledDir]);
    if (c.frpsPath) rows.push(["frps 路径", c.frpsPath]);
    if (c.frpcPath) rows.push(["frpc 路径", c.frpcPath]);
    rows.push(["当前方案文件", S.activeFile || "default.json"]);

    h += '<section class="sec">' + secHead("运行信息", "", "取自 /api/state 的版本与核心字段") +
      '<div class="panel-card sys-card"><div class="tbl-scroll" style="max-height:none"><table class="tbl"><tbody>' +
      rows.map(function (r) {
        return "<tr><td>" + esc(r[0]) + '</td><td><span class="nm">' + esc(r[1]) + "</span></td></tr>";
      }).join("") + "</tbody></table></div>";
    if (!found) {
      h += '<div class="warn-band" style="margin-top:10px">' + ic("i-warn") +
        "未在 data/bin 或 bundled 目录找到官方 frpc / frps；启动实例前请先补齐核心二进制（或用「核心与本体更新」重新拉取）。</div>";
    }
    h += '<p class="hint">数据都保存在程序自己的数据目录：配置方案在 <code>data/configs/*.json</code>，热更新核心在 <code>data/bin</code>，HD 素材在 <code>data/</code> 下。升级本体不会覆盖 <code>data/</code>。</p>' +
      "</div></section>";
    return h;
  }

  /* ==================== 右栏 ==================== */

  function sideRow(iconId, label, value) {
    return '<div class="mini-row">' + ic(iconId) + '<span class="nm">' + esc(label) +
      '</span><span class="dv">' + esc(value) + "</span></div>";
  }
  function paintSide() {
    const t = tabMeta(tab);
    let rows = "", hint = "";
    if (tab === "schemes") {
      rows = sideRow("i-folder", "当前方案", S.activeFile || "default.json") +
        sideRow("i-save", "方案数", totalFiles() + " 套") +
        sideRow("i-clock", "更新时间", fmtTime((S.files || []).filter(function (f) { return f.active; }).map(function (f) { return f.updated; })[0]));
      hint = "方案之间完全隔离：每个 JSON 各自持有一套服务端、客户端与隧道。";
    } else if (tab === "updates") {
      rows = sideRow("i-download", "本体", "v" + (S.version || "0.10.0")) +
        sideRow("i-plug", "核心", core().frpsVersion || "—") +
        sideRow("i-shield", "代理", S.updateProxy || "直连");
      hint = "本体自更新会重启程序；FRP 核心更新只替换二进制并重启实例。";
    } else if (tab === "assets") {
      rows = sideRow("i-image", "档位", hdTierLabel(hd().activeTier)) +
        sideRow("i-save", "已装素材", num(hd().installedCount) + " 个") +
        sideRow("i-folder", "占用", A.fmtBytes(num(hd().installedBytes)));
      hint = "HD 素材只在本地使用，不会上传；清理后会立即回落到内置压缩素材。";
    } else if (tab === "gallery") {
      rows = sideRow("i-lily", "总数", ART.length + " 张") +
        sideRow("i-image", "横向", ART_COUNT.landscape + " 张") +
        sideRow("i-image", "竖向", ART_COUNT.portrait + " 张") +
        sideRow("i-play", "动图", ART_COUNT.anim + " 张");
      hint = "← → 切换，Esc 关闭。图片按需懒加载。";
    } else if (tab === "security") {
      rows = sideRow("i-server", "监听端口", String(panel().currentPort || "—")) +
        sideRow("i-user", "管理员", S.user || "admin") +
        sideRow("i-shield", "热切换", panel().canHotSwap ? "支持" : "不支持");
      hint = "改端口支持热切换；改账户会注销全部会话。";
    } else {
      rows = sideRow("i-shell", "版本", "v" + (S.version || "0.10.0")) +
        sideRow("i-plug", "核心", core().frpsVersion || "—") +
        sideRow("i-folder", "方案文件", S.activeFile || "default.json");
      hint = "官方 fatedier/frp 原版核心，全参数 TOML 兼容。";
    }
    A.setSide('<div class="list-head"><h2>' + esc(t.full) + "</h2></div>" +
      '<div class="mini-list">' + rows + "</div>" + '<p class="hint">' + esc(hint) + "</p>");
  }

  /* ==================== 事件 ==================== */

  function bindPane(pane) {
    pane.onclick = function (e) {
      const tabBtn = e.target.closest("[data-p-tab]");
      if (tabBtn) { setTab(tabBtn.dataset.pTab); return; }
      const eye = e.target.closest("[data-p-eye]");
      if (eye) {
        const el = A.$(eye.dataset.pEye);
        if (el) el.type = el.type === "password" ? "text" : "password";
        return;
      }
      const card = e.target.closest('article.card[data-p-act="gal-open"]');
      if (card) { openLightbox(Number(card.dataset.idx)); return; }
      const el = e.target.closest("[data-p-act]");
      if (!el) return;
      const act = el.dataset.pAct;
      if (act === "scheme-new") openNewScheme();
      else if (act === "scheme-import-json") pickJsonFile();
      else if (act === "scheme-import-toml") openImportToml();
      else if (act === "scheme-export-active") exportScheme(S.activeFile);
      else if (act === "scheme-select") switchScheme(el.dataset.file);
      else if (act === "scheme-export") exportScheme(el.dataset.file);
      else if (act === "scheme-del") deleteScheme(el.dataset.file);
      else if (act === "check-update") doCheckUpdate();
      else if (act === "save-proxy") saveProxy();
      else if (act === "apply-frp") applyFrp();
      else if (act === "apply-app") applyApp();
      else if (act === "hd-toggle") hdToggle(el);
      else if (act === "hd-pull") hdPull();
      else if (act === "hd-cancel") hdCancel();
      else if (act === "hd-purge") hdPurge();
      else if (act === "gal-filter") {
        galCat = el.dataset.cat;
        galLimit = GAL_PAGE;
        localStorage.setItem(GAL_LS, galCat);
        lastSig = "";
        render();
      } else if (act === "gal-more") {
        galLimit += GAL_PAGE;
        lastSig = "";
        render();
      } else if (act === "panel-save") savePanel(el);
      else if (act === "account-save") saveAccount(el);
      else if (act === "quit") quitApp();
      else if (act === "reload-page") location.reload();
    };
    pane.onkeydown = function (e) {
      if (e.key !== "Enter" && e.key !== " ") return;
      const card = e.target.closest && e.target.closest('article.card[data-p-act="gal-open"]');
      if (!card) return;
      e.preventDefault();
      openLightbox(Number(card.dataset.idx));
    };
    pane.oninput = function (e) {
      const id = e.target && e.target.id;
      if (id === "pNewPass") paintMeter();
      if (id === "pNewPass" || id === "pConfPass" || id === "pCurPass" || id === "pNewUser") {
        const box = A.$("pAcctErr");
        if (box && !box.hidden) { box.hidden = true; box.textContent = ""; }
      }
      if (id === "pPort" || id === "pBind" || id === "pProxy") {
        const box = A.$("pPanelErr");
        if (box && !box.hidden) { box.hidden = true; box.textContent = ""; }
      }
    };
  }

  /* ==================== 分区切换 ==================== */

  function setTab(name) {
    const k = normTab(name);
    if (!k) return;
    if (k === tab) { lastSig = ""; renderedTab = ""; render(); return; }
    tab = k;
    localStorage.setItem(TAB_LS, tab);
    renderedTab = "";
    lastSig = "";
    if (A.$("paneSystem")) render();
  }

  /* ==================== 注册 ==================== */

  A.register("system", {
    render: render,
    setTab: setTab,
    save: function () {
      // Ctrl/Cmd+S 只保存当前分区里真正可保存的表单，不做导出等意外动作
      if (tab === "security") { const b = A.$$('[data-p-act="panel-save"]')[0]; savePanel(b); }
      else if (tab === "updates") saveProxy();
    },
  });

})();
