"use strict";

const GLYPHS = {
  home: '<rect x="3" y="3" width="7" height="9" rx="1"/><rect x="14" y="3" width="7" height="5" rx="1"/><rect x="14" y="12" width="7" height="9" rx="1"/><rect x="3" y="16" width="7" height="5" rx="1"/>',
  folder: '<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-8l-2-3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>',
  restore: '<path d="M3 4v6h6M3.5 15a9 9 0 1 0 1.9-9.4L3 10"/>',
  update: '<path d="M12 4v11m-5-5 5 5 5-5M5 20h14"/>',
  drive: '<path d="m5.5 5-3.1 7.6A2 2 0 0 0 2 14v4a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-4a2 2 0 0 0-.4-1.4L18.5 5A2 2 0 0 0 16.7 4H7.3a2 2 0 0 0-1.8 1Z"/><path d="M2 14h20M6 17h.01M10 17h.01"/>',
  up: '<path d="m5 12 7-7 7 7M12 19V5"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  x: '<path d="m18 6-12 12M6 6l12 12"/>',
  check: '<path d="m4 12 6 6L20 6"/>',
};
const SCREENS = {
  overview: { title: "Tổng quan", icon: "home" },
  folders: { title: "Thư mục", icon: "folder" },
  restore: { title: "Khôi phục", icon: "restore" },
  update: { title: "Cập nhật", icon: "update" },
};
const POLL = 1500;
const REQUEST_WAIT = 90000;
const RESTORE_CODE = /[A-Za-z2-7]{8}(?:[ -]?[A-Za-z2-7]{8}){3}/;

const app = document.getElementById("app");
const picker = document.getElementById("picker");
let state = null;
let screen = "overview";
let lost = false;
let busy = "";
let failure = "";
let notice = "";
let requestedAt = 0;
let draft = { text: "", roots: null, size: "", code: "", target: "" };
let offer = null;
let shown = "";
let shownVersion = "";

class Raw {
  constructor(text) { this.text = text; }
}
const escapes = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
function markup(value) {
  if (value instanceof Raw) return value.text;
  if (Array.isArray(value)) return value.map(markup).join("");
  if (value === null || value === undefined || value === false) return "";
  return String(value).replace(/[&<>"']/g, (char) => escapes[char]);
}
function html(parts, ...values) {
  return new Raw(parts.reduce((text, part, index) => text + markup(values[index - 1]) + part));
}
const icon = (name) => html`<svg class="icon" viewBox="0 0 24 24" aria-hidden="true">${new Raw(GLYPHS[name])}</svg>`;

function size(bytes) {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let value = bytes || 0;
  let index = 0;
  while (value >= 1024 && index < units.length - 1) {
    value /= 1024;
    index += 1;
  }
  return `${index ? value.toFixed(1).replace(".", ",") : value} ${units[index]}`;
}
const count = (number) => (number || 0).toLocaleString("vi-VN");
function moment(text) {
  const time = new Date(text);
  const clock = time.toLocaleTimeString("vi-VN", { hour: "2-digit", minute: "2-digit", hour12: false });
  if (time.toDateString() === new Date().toDateString()) return `${clock} hôm nay`;
  return `${clock} ngày ${time.toLocaleDateString("vi-VN", { day: "2-digit", month: "2-digit", year: "numeric" })}`;
}

class Refusal extends Error {}
async function call(path, body) {
  const options = body === undefined ? {} : {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
  };
  const response = await fetch(`/api/${path}`, options);
  const answer = await response.json().catch(() => ({ error: "Ứng dụng trả lời không hợp lệ." }));
  if (response.status === 423) {
    await call("unlock", {});
    return call(path, body);
  }
  if (!response.ok) throw new Refusal(answer.error);
  return answer;
}

async function act(name, work) {
  if (busy) return;
  busy = name;
  failure = "";
  notice = "";
  render();
  try {
    await work();
  } catch (error) {
    failure = error instanceof Refusal ? error.message : "Mất kết nối với ứng dụng. Mở lại ứng dụng rồi thử lại.";
  }
  busy = "";
  await refresh();
  render();
}

async function refresh() {
  try {
    state = await call("state");
    lost = false;
  } catch (error) {
    lost = !(error instanceof Refusal);
    if (!lost) failure = error.message;
    return;
  }
  if (shownVersion && state.version !== shownVersion) location.reload();
  shownVersion = state.version;
  const run = lastRun();
  if (requestedAt && (Date.now() - requestedAt > REQUEST_WAIT || (run && (run.state === "running" || Date.parse(run.at) > requestedAt)))) {
    requestedAt = 0;
  }
}

function lastRun() {
  if (state.run) return state.run;
  return state.link && state.link.state ? state.link : null;
}
const refused = () => state.enrolled && state.run && state.run.state === "refused";

function stage() {
  if (!state.installed) return "install";
  if (state.locked) return state.link ? "main" : "locked";
  if (!state.enrolled || refused()) return "connect";
  if (!state.roots.length) return "choose";
  return "main";
}

const button = (action, label, { primary = false, disabled = false, wait = "" } = {}) =>
  html`<button type="button" class="btn${primary ? " btn-primary" : ""}" data-action="${action}"${disabled || busy ? new Raw(" disabled") : ""}>${busy === action && wait ? wait : label}</button>`;
const problem = () => failure && html`<p class="notice is-bad" role="alert">${failure}</p>`;
const message = () => notice && html`<p class="notice" role="status">${notice}</p>`;
const brand = html`<div class="brand"><img src="logo.svg" alt=""><span>Vitastor <small>Backup</small></span></div>`;

function setupScreen(current, title, about, body) {
  const steps = [["connect", "Kết nối"], ["choose", "Chọn thư mục"]];
  if (state.system === "windows") steps.unshift(["install", "Cài đặt"]);
  const place = steps.findIndex(([name]) => name === current);
  return html`<main>
    <div class="setup-brand">${brand}<ol class="steps" aria-label="Các bước thiết lập">${steps.map(([, label], index) =>
      html`<li${index === place ? new Raw(' aria-current="step"') : ""}>${index < place ? icon("check") : `${index + 1}.`} ${label}</li>`)}</ol></div>
    <div class="head"><h1>${title}</h1><p>${about}</p></div>
    ${body}
  </main>`;
}

function installScreen() {
  return setupScreen("install", "Cài agent trên máy này", "Agent backup các thư mục bạn chọn về console Vitastor Backup trong mạng nội bộ.", html`
    ${problem()}
    <section class="panel"><dl>
      <dt>Quyền</dt><dd>Agent chỉ đọc file để backup, không sửa hay xoá file.</dd>
      <dt>Chạy nền</dt><dd>Dịch vụ tự chạy cùng Windows, kể cả khi chưa ai đăng nhập.</dd>
      <dt>Nơi cài</dt><dd class="path">C:\\Program Files\\VitaAgent</dd>
    </dl><div class="panel-foot"><small>Windows sẽ hỏi quyền quản trị.</small>${button("install", "Cài đặt", { primary: true, wait: "Đang cài…" })}</div></section>`);
}

function lockedSetup() {
  return setupScreen("connect", "Tiếp tục thiết lập", "Agent đã cài nhưng chưa bắt đầu backup.", html`
    ${problem()}<div class="actions">${button("unlock", "Tiếp tục", { primary: true, wait: "Đang chờ quyền quản trị…" })}<small>Windows sẽ hỏi quyền quản trị.</small></div>`);
}

function connectScreen() {
  const known = state.knows_console;
  return setupScreen("connect", "Kết nối với console", "Dán chuỗi kết nối do quản trị viên console cấp. Chuỗi dùng một lần và hết hạn sau 30 phút.", html`
    ${refused() && html`<p class="notice is-warn">${state.run.error}</p>`}${problem()}
    <section class="panel"><div class="panel-body">
      <label class="field">${known ? "Chuỗi kết nối hoặc mã ghi danh" : "Chuỗi kết nối"}
        <textarea data-field="text" spellcheck="false" autocomplete="off" placeholder="vitastor-backup://…"></textarea>
        ${known && html`<small>Máy đã biết console ${state.server}, nên chỉ cần mã ghi danh.</small>`}</label>
      <details><summary>Lấy chuỗi này ở đâu?</summary><p>Trên console, Admin mở Máy chủ cài agent, chọn Thêm máy chủ, rồi bấm Sao chép chuỗi. Với máy đã có trong danh sách, chọn Cấp mã ghi danh trong menu ⋮.</p></details>
    </div><div class="panel-foot"><span></span>${button("enroll", "Kết nối", { primary: true, wait: "Đang kết nối…" })}</div></section>`);
}

function folderPanel(label, wait) {
  const roots = draft.roots || [];
  const changed = JSON.stringify(roots) !== JSON.stringify(state.roots);
  return html`<section class="panel">
    <header><h2>${roots.length ? `${roots.length} thư mục` : "Chưa chọn thư mục"}</h2>${button("add", html`${icon("plus")}Thêm thư mục`)}</header>
    ${roots.length ? html`<ul class="rows">${roots.map((root, index) => html`<li>${icon("folder")}<span class="path">${root}</span>
      <button type="button" class="btn btn-icon" data-action="remove" data-index="${index}" aria-label="Bỏ ${root}">${icon("x")}</button></li>`)}</ul>`
    : html`<p class="empty">Thêm ít nhất một thư mục để backup.</p>`}
    <div class="panel-foot"><small>${draft.size ? `Dung lượng ${draft.size}. ` : ""}Agent chỉ đọc các thư mục này.</small>${button("save", label, { primary: true, disabled: !roots.length || !changed, wait })}</div>
  </section>`;
}

function chooseScreen() {
  return setupScreen("choose", "Chọn thư mục cần backup", `Máy đã kết nối với tên ${state.machine}. Lượt backup đầu tiên chạy ngay sau bước này.`, html`
    ${problem()}${folderPanel("Bắt đầu backup", "Đang lưu…")}`);
}

function shell(content) {
  const link = state.link;
  const connection = state.service !== "running" ? "Dịch vụ đang dừng" : link && link.connected ? "Đã kết nối console" : "Chưa kết nối console";
  return html`<aside class="side">${brand}
    <nav aria-label="Các màn hình">${Object.entries(SCREENS).map(([name, { title, icon: glyph }]) =>
      html`<button type="button" data-screen="${name}"${name === screen ? new Raw(' aria-current="page"') : ""}>${icon(glyph)}${title}</button>`)}</nav>
    <footer>${state.machine && html`<strong>${state.machine}</strong>`}<small>${connection}</small><small>Bản ${state.version}</small></footer>
  </aside><main>${content}</main>`;
}

function headline() {
  const { link } = state;
  const run = lastRun();
  const done = run && run.state === "complete";
  const last = done ? `Bản gần nhất lúc ${moment(run.at)}.` : "";
  if (state.service !== "running") return { kind: "bad", title: "Dịch vụ đang dừng", about: "Máy không backup cho đến khi dịch vụ chạy lại.", action: button("service", "Khởi động lại dịch vụ", { primary: true, wait: "Đang khởi động…" }) };
  if (run && run.state === "refused") return { kind: "bad", title: "Console từ chối máy này", about: "Máy đã ngừng backup. Cần ghi danh lại.", action: state.locked && button("unlock", "Ghi danh lại", { primary: true, wait: "Đang chờ quyền quản trị…" }) };
  if (run && run.state === "running") return { kind: "busy", title: "Đang backup", about: `Bắt đầu lúc ${moment(run.at)}.`, progress: run };
  if (link && !link.connected && link.error) return { kind: "bad", title: "Không kết nối được console", about: `Mất kết nối từ ${moment(link.since)}. Agent tự thử lại sau mỗi 30 giây. ${last}`, reason: link.error };
  if (!link || !link.connected) return { kind: "busy", title: "Đang kết nối với console", about: last || "Thường mất vài giây." };
  const action = button("backup", requestedAt ? "Đang chờ console…" : "Backup ngay", { primary: true, disabled: Boolean(requestedAt), wait: "Đang gửi yêu cầu…" });
  if (run && run.state === "failed") return { kind: "bad", title: "Lượt backup gần nhất bị lỗi", about: `Lỗi lúc ${moment(run.at)}.`, reason: run.error, action };
  if (done) return { kind: "ok", title: "Máy đã được backup", about: last, action };
  return { kind: "warn", title: "Chưa có bản backup nào", about: "Console chưa giao lượt backup cho máy này.", action };
}

function overview() {
  const now = headline();
  const run = lastRun();
  const page = state.console && state.machine_id && `${state.console}/machine-history?machine=${state.machine_id}`;
  return shell(html`${problem()}
    <section class="panel"><div class="state is-${now.kind}" aria-live="polite"><div><h1>${now.title}</h1><p>${now.about}</p></div>${now.action}
      ${now.progress && html`<progress aria-label="Đang backup"></progress><div class="count"><span>${count(now.progress.files)} file</span><span>Đã đọc ${size(now.progress.size)}</span></div>`}</div>
      ${now.reason && html`<p class="reason">${now.reason}</p>`}</section>
    ${state.locked ? html`<div class="notice has-action"><p>Thư mục, địa chỉ console và chi tiết lỗi chỉ hiện với quản trị viên của máy.</p>${button("unlock", "Mở khoá", { wait: "Đang chờ…" })}</div>`
    : html`<section class="panel"><dl>
      ${run && run.state === "complete" && html`<dt>Bản gần nhất</dt><dd>${count(run.files)} file, ${size(run.size)}</dd>`}
      <dt>Thư mục</dt><dd>${state.roots.map((root) => html`<div class="path">${root}</div>`)}<button type="button" class="link" data-screen="folders">Đổi thư mục</button></dd>
      <dt>Lịch và số bản giữ</dt><dd>Quản trị viên đặt trên console.</dd>
      <dt>Console</dt><dd><div class="path">${state.server}</div>${page && html`<a class="link" href="${page}" target="_blank" rel="noreferrer" data-external>Xem các bản backup</a>`}</dd>
    </dl></section>`}`);
}

function needsUnlock(title, about) {
  return shell(html`<div class="head"><h1>${title}</h1><p>${about}</p></div>${problem()}
    <div class="notice has-action"><p>Phần này cần quyền quản trị của máy.</p>${button("unlock", "Mở khoá", { primary: true, wait: "Đang chờ…" })}</div>`);
}

function foldersScreen() {
  if (state.locked) return needsUnlock("Thư mục", "Chọn những gì console được backup trên máy này.");
  return shell(html`<div class="head"><h1>Thư mục</h1><p>Console chỉ backup được các thư mục trong danh sách này.</p></div>
    ${problem()}${message()}${folderPanel("Lưu thay đổi", "Đang lưu…")}`);
}

function jobPanel(job, titles, action) {
  const share = job.total_bytes ? job.bytes / job.total_bytes : null;
  const running = job.state === "running";
  return html`<section class="panel"><div class="state is-${running ? "busy" : job.state === "done" ? "ok" : "bad"}" aria-live="polite">
    <div><h1>${titles[job.state]}</h1><p>${running && job.step ? job.step : job.target}</p></div>${action}
    ${running && html`<progress aria-label="${titles.running}"${share === null ? "" : new Raw(` value="${share}"`)}></progress>`}
    ${job.total_files ? html`<div class="count"><span>${count(job.files)}/${count(job.total_files)} file</span><span>${size(job.bytes)}/${size(job.total_bytes)}</span></div>`
    : running && job.total_bytes ? html`<div class="count"><span>${size(job.bytes)}/${size(job.total_bytes)}</span></div>` : ""}
    </div>${job.error && html`<p class="reason">${job.error}</p>`}</section>`;
}

function restoreScreen() {
  const about = "Ghi một thư mục trong bản backup vào một chỗ mới. Không file nào đang có trên máy bị ghi đè.";
  if (state.locked) return needsUnlock("Khôi phục", about);
  const job = state.job && state.job.kind === "restore" ? state.job : null;
  const running = job && job.state === "running";
  const other = state.job && state.job.state === "running" && !running;
  return shell(html`<div class="head"><h1>Khôi phục</h1><p>${about}</p></div>${problem()}
    ${job && jobPanel(job, { running: "Đang khôi phục", done: "Đã khôi phục xong", failed: "Khôi phục chưa xong" }, running && button("stop", "Dừng"))}
    ${!running && html`<section class="panel"><div class="panel-body">
      <label class="field">Lệnh hoặc mã khôi phục<textarea data-field="code" spellcheck="false" autocomplete="off" placeholder="vita-agent restore …"></textarea>
        <small>Trên console, Admin mở bản backup, chọn thư mục, bấm Khôi phục về máy chủ rồi sao chép lệnh.</small></label>
      <div class="field"><label for="target">Ghi vào</label><div class="field-row"><input id="target" class="path" data-field="target" spellcheck="false" autocomplete="off">${button("target", "Chọn…")}</div>
        <small>Thư mục chưa có hoặc đang trống.</small></div>
    </div><div class="panel-foot"><span></span>${button("restore", "Khôi phục", { primary: true, disabled: other, wait: "Đang kiểm tra…" })}</div></section>`}`);
}

function updateScreen() {
  const about = "Máy giữ nguyên danh tính và thư mục. Nếu bản mới không kết nối được console, máy tự quay về bản đang dùng.";
  if (state.locked) return needsUnlock("Cập nhật", about);
  const job = state.job && state.job.kind === "update" ? state.job : null;
  const running = job && job.state === "running";
  const release = offer && offer.release;
  let body;
  if (running) body = "";
  else if (!offer) body = html`<section class="panel"><div class="state"><div><h1>Bản ${state.version}</h1><p>${busy === "check" ? "Đang hỏi console có bản mới không." : "Chưa kiểm tra bản mới."}</p></div>${button("check", "Kiểm tra", { wait: "Đang kiểm tra…" })}</div></section>`;
  else if (!offer.newer) body = html`<section class="panel"><div class="state is-ok"><div><h1>Đang dùng bản mới nhất</h1><p>Bản ${state.version}.</p></div>${button("check", "Kiểm tra lại", { wait: "Đang kiểm tra…" })}</div></section>`;
  else body = html`<section class="panel"><div class="state is-warn"><div><h1>Có bản ${release.version}</h1><p>Máy đang dùng bản ${state.version}.</p></div>${button("update", "Cập nhật", { primary: true, wait: "Đang bắt đầu…" })}</div>
    <dl><dt>File</dt><dd>${release.name}, ${size(release.size)}</dd><dt>SHA-256</dt><dd class="path">${release.sha256}</dd><dt>Nguồn</dt><dd>Console ${state.server}, đúng chứng chỉ đã ghim khi ghi danh.</dd></dl></section>`;
  return shell(html`<div class="head"><h1>Cập nhật</h1><p>${about}</p></div>
    ${problem()}${job && jobPanel(job, { running: `Đang cập nhật lên bản ${job.version}`, done: `Đã cập nhật lên bản ${job.version}`, failed: "Chưa cập nhật được" })}${body}`);
}

function render() {
  if (!state) return;
  const now = stage();
  const views = { install: installScreen, locked: lockedSetup, connect: connectScreen, choose: chooseScreen,
    main: { overview, folders: foldersScreen, restore: restoreScreen, update: updateScreen }[screen] };
  if ((now === "choose" || now === "main" && screen === "folders") && !state.locked && !draft.roots) loadRoots(now);
  let text = views[now]().text;
  if (lost) text = text.replace("<main>", '<main><p class="notice is-bad" role="alert">Mất kết nối với ứng dụng. Mở lại ứng dụng để tiếp tục.</p>');
  if (text === shown) {
    fillFields();
    return;
  }
  shown = text;
  const active = document.activeElement;
  const field = active && active.dataset ? active.dataset.field : "";
  const action = active && active.dataset ? active.dataset.action || active.dataset.screen : "";
  const range = field ? [active.selectionStart, active.selectionEnd] : null;
  app.classList.toggle("is-setup", now !== "main");
  app.innerHTML = text;
  fillFields();
  if (field) {
    const input = app.querySelector(`[data-field="${field}"]`);
    if (input) {
      input.focus();
      input.setSelectionRange(...range);
    }
  } else if (action) {
    const again = app.querySelector(`[data-action="${action}"], [data-screen="${action}"]`);
    if (again) again.focus();
  }
  document.title = now === "main" ? `${SCREENS[screen].title} - Vitastor Backup Agent` : "Vitastor Backup Agent";
}

function fillFields() {
  for (const input of app.querySelectorAll("[data-field]")) {
    if (input.value !== draft[input.dataset.field]) input.value = draft[input.dataset.field];
  }
}

async function loadRoots(now) {
  draft.roots = [...state.roots];
  try {
    const found = await call("estimate", { roots: now === "choose" ? [] : state.roots });
    draft.roots = found.roots;
    draft.size = found.size;
  } catch (error) {
    failure = error.message;
  }
  render();
}

async function changeRoots(roots) {
  if (!roots.length) {
    draft.roots = [];
    draft.size = "";
    return;
  }
  const found = await call("estimate", { roots });
  draft.roots = found.roots;
  draft.size = found.size;
}

let picked = null;
let chosen = null;
async function pick(title, path) {
  picker.innerHTML = html`<form method="dialog"><header><h2 id="picker-title">${title}</h2>
    <div class="field-row"><input class="path" aria-label="Đường dẫn" spellcheck="false" autocomplete="off"><button type="button" class="btn" data-up aria-label="Lên thư mục cha">${icon("up")}</button></div>
    <p class="error" role="alert" hidden></p></header><ul></ul>
    <footer><button type="button" class="btn" data-close>Huỷ</button><button type="button" class="btn btn-primary" data-choose>Chọn thư mục này</button></footer></form>`.text;
  picker.showModal();
  await open(path);
  return new Promise((resolve) => { chosen = resolve; });
}
async function open(path) {
  const warning = picker.querySelector(".error");
  try {
    picked = await call("browse", { path });
  } catch (error) {
    warning.textContent = error.message;
    warning.hidden = false;
    if (!picked) await open("");
    return;
  }
  warning.hidden = true;
  picker.querySelector("input").value = picked.path;
  picker.querySelector("[data-choose]").disabled = !picked.path;
  picker.querySelector("[data-up]").disabled = !picked.path;
  const list = picker.querySelector("ul");
  list.innerHTML = markup(picked.folders.length ? picked.folders.map((item) =>
    html`<li><button type="button" data-path="${item.path}">${icon(picked.path ? "folder" : "drive")}${item.name}</button></li>`)
    : html`<li class="empty">Không có thư mục con.</li>`);
  if (picked.more) list.insertAdjacentHTML("beforeend", '<li class="empty">Còn thư mục khác. Nhập đường dẫn ở trên.</li>');
  list.scrollTop = 0;
}
function closePicker(path) {
  picker.close();
  picked = null;
  if (chosen) chosen(path);
  chosen = null;
}
picker.addEventListener("click", async (event) => {
  const target = event.target.closest("button");
  if (!target) return;
  if (target.dataset.path) await open(target.dataset.path);
  else if ("up" in target.dataset) await open(picked.parent);
  else if ("close" in target.dataset) closePicker("");
  else if ("choose" in target.dataset) {
    const typed = picker.querySelector("input").value.trim();
    if (typed !== picked.path) await open(typed);
    if (picker.querySelector(".error").hidden) closePicker(picked.path);
  }
});
picker.addEventListener("cancel", () => closePicker(""));
picker.addEventListener("submit", (event) => {
  event.preventDefault();
  open(picker.querySelector("input").value.trim());
});

const ACTIONS = {
  unlock: () => call("unlock", {}),
  install: () => call("install", {}),
  service: () => call("service", {}),
  enroll: async () => {
    await call("enroll", { text: draft.text });
    draft.text = "";
    draft.roots = null;
  },
  save: async () => {
    const first = !state.roots.length;
    await call("folders", { roots: draft.roots });
    draft.roots = null;
    if (!first) notice = "Đã lưu. Lượt backup sau dùng danh sách này. Nếu console đang đặt thư mục riêng cho máy, sửa thêm trên console.";
    else screen = "overview";
  },
  backup: async () => {
    const asked = Date.now();
    await call("backup", {});
    requestedAt = asked;
  },
  restore: () => call("restore", { code: draft.code, target: draft.target }),
  stop: () => call("restore/stop", {}),
  check: async () => {
    offer = null;
    offer = await call("release", {});
  },
  update: async () => {
    await call("update", { version: offer.release.version });
    offer = null;
  },
};

app.addEventListener("click", async (event) => {
  const target = event.target.closest("[data-action], [data-screen], [data-external]");
  if (!target) return;
  if ("external" in target.dataset) {
    if (state.system !== "windows") return;
    event.preventDefault();
    await act("open", () => call("open", { address: target.href }));
    return;
  }
  if (target.dataset.screen) {
    show(target.dataset.screen);
    return;
  }
  const action = target.dataset.action;
  if (action === "add") {
    const path = await pick("Thêm thư mục", "");
    if (path) await act("add", () => changeRoots([...draft.roots, path]));
  } else if (action === "remove") {
    await act("remove", () => changeRoots(draft.roots.filter((_, index) => index !== Number(target.dataset.index))));
  } else if (action === "target") {
    const path = await pick("Ghi dữ liệu khôi phục vào", "");
    if (path) {
      const separator = state.system === "windows" ? "\\" : "/";
      draft.target = `${path.endsWith(separator) ? path : path + separator}khoi-phuc-${new Date().toISOString().slice(0, 10)}`;
      render();
    }
  } else {
    await act(action, ACTIONS[action]);
    if (action === "unlock") lookForUpdate();
    await finishUpdate();
  }
});

app.addEventListener("input", (event) => {
  const field = event.target.dataset.field;
  if (!field) return;
  draft[field] = event.target.value;
  if (field !== "code") return;
  const found = RESTORE_CODE.exec(draft.code);
  const target = found && draft.code.slice(found.index + found[0].length).trim().replace(/^["']|["']$/g, "");
  if (target && target !== draft.target) {
    draft.target = target;
    fillFields();
  }
});

function show(name) {
  screen = name;
  failure = "";
  notice = "";
  if (name === "folders") draft.roots = null;
  history.replaceState(null, "", `#${name}`);
  render();
  lookForUpdate();
}

function lookForUpdate() {
  if (screen === "update" && !state.locked && !offer && !(state.job && state.job.state === "running")) act("check", ACTIONS.check);
}

let restarting = false;
async function finishUpdate() {
  if (restarting || state.system !== "windows" || !state.job || state.job.kind !== "update" || state.job.state !== "done") return;
  restarting = true;
  await call("restart", {});
}

async function tick() {
  if (!busy) {
    await refresh();
    render();
    if (state) await finishUpdate().catch(() => {});
  }
  setTimeout(tick, POLL);
}

(async () => {
  const wanted = location.hash.slice(1);
  await refresh();
  if (state && wanted in SCREENS) show(wanted);
  if (!state) app.innerHTML = '<main><p class="notice is-bad" role="alert">Không đọc được trạng thái của agent. Mở lại ứng dụng.</p></main>';
  render();
  setTimeout(tick, POLL);
})();
