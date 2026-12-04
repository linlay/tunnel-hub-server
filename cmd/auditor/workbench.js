"use strict";

const groupNames = {
  tunnel: "隧道转发",
  desktop: "Desktop 连接",
  webapp: "WebApp 转发",
  attachment: "附件传输",
  share: "分享",
};
const statusNames = {
  idle: "待运行",
  queued: "等待执行",
  running: "运行中",
  passed: "通过",
  failed: "失败",
  skipped: "跳过",
  not_run: "未运行",
  insufficient_evidence: "证据不足",
};

const groups = document.getElementById("groups");
const all = document.getElementById("run-all");
const download = document.getElementById("download");
const statusText = document.getElementById("run-status");
const meta = document.getElementById("run-meta");
const progress = document.getElementById("run-progress");
const notice = document.getElementById("error");
const rows = new Map();
const buttons = [all];
let state = { running: false };
let ready = false;
let submitting = false;
let generation = 0;
let connectionError = "";
let submissionError = "";

function element(tag, text = "", className = "") {
  const node = document.createElement(tag);
  node.textContent = text;
  node.className = className;
  return node;
}

function runButton(label, selector, description) {
  const button = element("button", label);
  button.dataset.run = selector;
  button.setAttribute("aria-label", description);
  button.addEventListener("click", () => startRun(selector));
  buttons.push(button);
  return button;
}

function renderCatalog(cases) {
  const grouped = new Map();
  for (const auditCase of cases) {
    if (!grouped.has(auditCase.group)) grouped.set(auditCase.group, []);
    grouped.get(auditCase.group).push(auditCase);
  }
  for (const [group, entries] of grouped) {
    const name = groupNames[group] || group;
    const section = element("section", "", "group");
    section.id = `group-${group}`;
    const header = element("header");
    const title = element("div");
    title.append(element("h2", name), element("span", `${entries.length} 项`, "group-count"));
    header.append(title, runButton("运行分组", group, `运行${name}分组`));
    const list = element("ul", "", "cases");
    for (const auditCase of entries) {
      const row = element("li", "", "case");
      row.id = `case-${auditCase.id}`;
      const desc = element("div", "", "case-desc");
      const details = element("details");
      details.hidden = true;
      const evidence = element("dl", "", "evidence");
      const diagnostic = element("pre", "", "diagnostic");
      details.append(element("summary", "查看证据"), evidence, diagnostic);
      desc.append(element("p", auditCase.expected), details);
      const duration = element("span", "—", "duration");
      const status = element("span", "待运行", "state");
      row.append(element("code", auditCase.id, "case-id"), desc, duration, status,
        runButton("运行", auditCase.id, `运行 ${auditCase.id}`));
      rows.set(auditCase.id, { row, duration, status, details, evidence, diagnostic, resultKey: "" });
      list.append(row);
    }
    section.append(header, list);
    groups.append(section);
  }
}

function renderEvidence(parts, result) {
  const key = JSON.stringify(result || null);
  if (parts.resultKey === key) return;
  parts.resultKey = key;
  parts.details.hidden = !result;
  if (!result) {
    parts.details.open = false;
    return;
  }
  const observed = result.evidence || {};
  const fields = [
    ["Go 测试", result.test],
    ["源码", result.source],
    ["测试终态", observed.testAction],
    ["包终态", observed.packageAction],
    ["退出码", observed.exitCode],
    ["测试文件 SHA-256", result.sourceSHA256, "wide"],
  ];
  parts.evidence.replaceChildren(...fields.map(([label, value, className]) => {
    const field = element("div", "", className);
    const description = element("dd");
    description.append(element("code", String(value ?? "—")));
    field.append(element("dt", label), description);
    return field;
  }));
  parts.diagnostic.textContent = result.diagnostic || "";
  parts.diagnostic.hidden = !result.diagnostic;
}

function renderState() {
  const selected = new Set(state.selected || []);
  const results = state.report?.results || state.results || [];
  const byID = new Map(results.map(result => [result.id, result]));
  for (const [id, parts] of rows) {
    const result = byID.get(id);
    const active = state.current === id;
    const status = result?.status || (active ? "running" : state.running && selected.has(id) ? "queued" : "idle");
    parts.row.classList.toggle("is-current", active);
    parts.status.dataset.status = status;
    parts.status.textContent = statusNames[status] || status;
    parts.duration.textContent = result && result.status !== "not_run" ? `${(result.elapsedMs / 1000).toFixed(2)} 秒` : "—";
    renderEvidence(parts, result);
  }

  const completed = results.length;
  const passed = results.filter(result => result.status === "passed").length;
  let message = `${rows.size} 个用例可运行`;
  if (state.running) {
    message = state.current ? `正在运行 ${state.current} · 已完成 ${completed}/${selected.size}` : `正在准备 ${selected.size} 个用例`;
  } else if (state.report) {
    message = `本轮完成 · ${passed}/${completed} 通过`;
  } else if (state.error) {
    message = "本轮未生成报告";
  } else if (submitting) {
    message = "正在启动测试…";
  } else if (!ready) {
    message = "正在连接本机工作台…";
  }
  if (statusText.textContent !== message) statusText.textContent = message;
  const report = state.report;
  const seconds = report ? ((Date.parse(report.finishedAt) - Date.parse(report.startedAt)) / 1000).toFixed(2) : "";
  meta.textContent = report ? `耗时 ${seconds} 秒 · 基线 ${report.revision.slice(0, 7)}${report.dirty ? " · 工作区含未提交改动" : ""}` : "";
  progress.hidden = !state.running;
  progress.max = selected.size || 1;
  progress.value = completed;
  const error = connectionError || submissionError || state.error || "";
  notice.hidden = !error;
  if (notice.textContent !== error) notice.textContent = error;
  download.hidden = !report || submitting;
  for (const button of buttons) button.disabled = !ready || submitting || state.running;
}

async function requestJSON(path, options) {
  const response = await fetch(path, { ...options, signal: AbortSignal.timeout(5000) });
  if (!response.ok) throw new Error((await response.text()).trim() || `HTTP ${response.status}`);
  return response.json();
}

async function refresh() {
  const call = generation;
  try {
    if (!rows.size) renderCatalog(await requestJSON("/api/cases"));
    if (!submitting) {
      const next = await requestJSON("/api/state");
      if (call === generation) {
        state = next;
        ready = true;
        connectionError = "";
        renderState();
      }
    }
  } catch (error) {
    if (call === generation) {
      ready = false;
      connectionError = `无法读取工作台状态 · ${error.message}`;
      renderState();
    }
  } finally {
    setTimeout(refresh, 650);
  }
}

async function startRun(only) {
  if (!ready || submitting || state.running) return;
  submitting = true;
  generation++;
  submissionError = "";
  renderState();
  try {
    state = await requestJSON("/api/run", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ only }),
    });
  } catch (error) {
    submissionError = `启动测试失败 · ${error.message}`;
  } finally {
    submitting = false;
    renderState();
  }
}

all.addEventListener("click", () => startRun(""));
download.addEventListener("click", () => {
  const report = state.report;
  if (!report) return;
  const file = new Blob([`${JSON.stringify(report, null, 2)}\n`], { type: "application/json" });
  const url = URL.createObjectURL(file);
  const link = document.createElement("a");
  link.href = url;
  link.download = `tunnel-audit-${report.startedAt.replace(/[:.]/g, "-")}.json`;
  link.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
});
refresh();
