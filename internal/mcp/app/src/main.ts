import {
  App,
  applyDocumentTheme,
  applyHostStyleVariables,
} from "@modelcontextprotocol/ext-apps";

type Decision = {
  target_node?: string;
  source?: string;
  confidence?: number;
  reason?: string;
  needs_sync?: boolean;
  needs_env?: boolean;
  needs_host_selection?: boolean;
  candidates?: Array<{
    name: string;
    os?: string;
    arch?: string;
    local?: boolean;
    transport?: string;
    gpus?: string[];
    tags?: string[];
  }>;
};

type ExecResult = {
  node_name?: string;
  exit_code?: number;
  stdout?: string;
  stderr?: string;
  duration_ms?: number;
};

type JobInfo = {
  id: string;
  node_name: string;
  command?: string;
  remote_cwd?: string;
  status: string;
  detached?: boolean;
  exit_code?: number;
  error?: string;
  duration_ms?: number;
  stdout?: string;
  stderr?: string;
  stdout_bytes?: number;
  stderr_bytes?: number;
};

type RunPayload = {
  kind: "run";
  command?: string;
  remote_cwd?: string;
  decision?: Decision;
  pushed_files?: string[];
  pulled_files?: string[];
  exec_result?: ExecResult;
  job?: JobInfo;
  truncated?: boolean;
};

type FanOutEntry = {
  node_name: string;
  result?: {
    decision?: Decision;
    exec_result?: ExecResult;
    job?: JobInfo;
    pushed_files?: string[];
    pulled_files?: string[];
  };
  error?: string;
};

type FanOutPayload = {
  kind: "fanout";
  command?: string;
  remote_cwd?: string;
  results: FanOutEntry[];
  truncated?: boolean;
};

type JobPayload = {
  kind: "job";
  action?: string;
  job: JobInfo;
  truncated?: boolean;
};

type JobsListPayload = {
  kind: "jobs_list";
  jobs: JobInfo[];
};

type StructuredPayload = RunPayload | FanOutPayload | JobPayload | JobsListPayload;

interface ViewState {
  loading: boolean;
  cancelled: boolean;
  inputArgs: Record<string, unknown> | null;
  payload: StructuredPayload | null;
  fallbackText: string | null;
  isError: boolean;
  streamTab: "auto" | "stdout" | "stderr" | "combined";
  fanoutTab: string; // "all" or node_name
  wrap: boolean;
  filter: string;
  showFilter: boolean;
  cmdExpanded: boolean;
  copied: boolean;
  busyAction: string | null;
  actionErr: string | null;
}

const state: ViewState = {
  loading: true,
  cancelled: false,
  inputArgs: null,
  payload: null,
  fallbackText: null,
  isError: false,
  streamTab: "auto",
  fanoutTab: "all",
  wrap: true,
  filter: "",
  showFilter: false,
  cmdExpanded: false,
  copied: false,
  busyAction: null,
  actionErr: null,
};

const app = new App({ name: "fleet-terminal", version: "1.0.0" }, {});
let canCallTools = false;

function esc(s: string): string {
  return s
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;");
}

function fmtDur(ms?: number): string {
  if (ms == null || ms < 0) return "";
  if (ms < 1000) return `${ms}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`;
  const m = Math.floor(ms / 60_000);
  const s = Math.floor((ms % 60_000) / 1000);
  return `${m}m${s}s`;
}

// Parse basic ANSI SGR color/style sequences into safe escaped HTML spans.
const ANSI_RE = /\x1b\[([0-9;]*)m/g;

function renderAnsiLine(line: string, filterLower: string): string {
  let out = "";
  let last = 0;
  const active = new Set<string>();

  const emitText = (seg: string) => {
    if (!seg) return;
    let html = esc(seg);
    if (filterLower) {
      const lower = seg.toLowerCase();
      let idx = 0;
      let built = "";
      let pos = lower.indexOf(filterLower, idx);
      while (pos !== -1) {
        built += esc(seg.slice(idx, pos));
        built += `<mark>${esc(seg.slice(pos, pos + filterLower.length))}</mark>`;
        idx = pos + filterLower.length;
        pos = lower.indexOf(filterLower, idx);
      }
      built += esc(seg.slice(idx));
      html = built;
    }
    if (active.size > 0) {
      out += `<span class="${Array.from(active).join(" ")}">${html}</span>`;
    } else {
      out += html;
    }
  };

  ANSI_RE.lastIndex = 0;
  let m: RegExpExecArray | null;
  while ((m = ANSI_RE.exec(line)) !== null) {
    emitText(line.slice(last, m.index));
    const codes = (m[1] || "0").split(";").map((c) => parseInt(c || "0", 10));
    for (const code of codes) {
      if (code === 0) {
        active.clear();
      } else if (code === 1) {
        active.add("a-b");
      } else if (code === 2) {
        active.add("a-d");
      } else if (code === 3) {
        active.add("a-i");
      } else if (code === 4) {
        active.add("a-u");
      } else if (code === 22) {
        active.delete("a-b");
        active.delete("a-d");
      } else if ((code >= 30 && code <= 37) || (code >= 90 && code <= 97)) {
        for (const c of Array.from(active)) {
          if (c.startsWith("a-3") || c.startsWith("a-9")) active.delete(c);
        }
        active.add(`a-${code}`);
      } else if (code === 39) {
        for (const c of Array.from(active)) {
          if (c.startsWith("a-3") || c.startsWith("a-9")) active.delete(c);
        }
      }
    }
    last = m.index + m[0].length;
  }
  emitText(line.slice(last));
  return out || " ";
}

function splitLines(text: string): string[] {
  if (!text) return [];
  const trimmed = text.endsWith("\n") ? text.slice(0, -1) : text;
  if (!trimmed) return [];
  return trimmed.split("\n");
}

function countLines(text?: string): number {
  return splitLines(text || "").length;
}

function renderTerminalBlock(stdout: string, stderr: string): string {
  const hasOut = stdout.length > 0;
  const hasErr = stderr.length > 0;
  if (!hasOut && !hasErr) {
    return `<div class="empty-out">(no output)</div>`;
  }

  let mode = state.streamTab;
  if (mode === "auto") {
    if (hasOut && !hasErr) mode = "stdout";
    else if (!hasOut && hasErr) mode = "stderr";
    else mode = "combined";
  }

  const filterLower = state.filter.trim().toLowerCase();
  const buildLines = (text: string, isErr: boolean): { html: string; matched: number; total: number } => {
    const lines = splitLines(text);
    let matched = 0;
    const rows: string[] = [];
    for (let i = 0; i < lines.length; i++) {
      const plain = lines[i].replace(ANSI_RE, "");
      if (filterLower && !plain.toLowerCase().includes(filterLower)) {
        continue;
      }
      matched++;
      rows.push(
        `<div class="term-line${isErr ? " is-stderr" : ""}"><span class="ln">${i + 1}</span><span class="lc">${renderAnsiLine(lines[i], filterLower)}</span></div>`
      );
    }
    return { html: rows.join(""), matched, total: lines.length };
  };

  let bodyHtml = "";
  let totalMatched = 0;
  let totalLines = 0;

  if (mode === "stdout" || mode === "combined") {
    if (hasOut) {
      const r = buildLines(stdout, false);
      totalMatched += r.matched;
      totalLines += r.total;
      if (r.html) bodyHtml += `<div class="term-lines">${r.html}</div>`;
    }
  }
  if (mode === "stderr" || mode === "combined") {
    if (hasErr) {
      const r = buildLines(stderr, true);
      totalMatched += r.matched;
      totalLines += r.total;
      if (mode === "combined" && hasOut && r.html) {
        bodyHtml += `<div class="stream-sep">stderr (${r.total} line${r.total === 1 ? "" : "s"})</div>`;
      }
      if (r.html) bodyHtml += `<div class="term-lines">${r.html}</div>`;
    }
  }

  if (!bodyHtml) {
    bodyHtml = `<div class="empty-out">No lines matching "${esc(state.filter)}" (${totalLines} total lines)</div>`;
  }

  const showSubbar = (hasOut && hasErr) || totalLines > 12 || state.showFilter || filterLower.length > 0;
  let subbar = "";
  if (showSubbar) {
    const outN = countLines(stdout);
    const errN = countLines(stderr);
    let tabs = "";
    if (hasOut && hasErr) {
      tabs = `
        <div class="tabs">
          <button class="tab${mode === "combined" ? " active" : ""}" data-stream="combined">All <span class="count">${outN + errN}</span></button>
          <button class="tab${mode === "stdout" ? " active" : ""}" data-stream="stdout">stdout <span class="count">${outN}</span></button>
          <button class="tab${mode === "stderr" ? " active" : ""}" data-stream="stderr">stderr <span class="count">${errN}</span></button>
        </div>`;
    } else {
      const label = hasErr ? "stderr" : "stdout";
      tabs = `<div class="tabs"><span class="pill pill-muted">${label} · ${totalLines} line${totalLines === 1 ? "" : "s"}</span></div>`;
    }
    const stat = filterLower ? `<span class="filter-stat">${totalMatched}/${totalLines}</span>` : "";
    subbar = `
      <div class="subbar">
        ${tabs}
        <div class="filter-wrap">
          ${stat}
          <input class="filter-input" id="filter-input" type="search" placeholder="Filter lines..." value="${esc(state.filter)}" />
        </div>
      </div>`;
  }

  return `${subbar}<div class="term${state.wrap ? " wrap" : ""}">${bodyHtml}</div>`;
}

function getCopyableOutput(): string {
  const p = state.payload;
  if (!p) return state.fallbackText || "";
  if (p.kind === "run") {
    const out = p.job?.status === "running" ? p.job.stdout || "" : p.exec_result?.stdout || "";
    const err = p.job?.status === "running" ? p.job.stderr || "" : p.exec_result?.stderr || "";
    return [out, err].filter(Boolean).join("\n");
  }
  if (p.kind === "job") {
    return [p.job.stdout || "", p.job.stderr || ""].filter(Boolean).join("\n");
  }
  if (p.kind === "fanout") {
    const entries = state.fanoutTab === "all" ? p.results : p.results.filter((r) => r.node_name === state.fanoutTab);
    return entries
      .map((r) => {
        if (r.error) return `=== ${r.node_name} (error) ===\n${r.error}`;
        const out = r.result?.exec_result?.stdout || r.result?.job?.stdout || "";
        const err = r.result?.exec_result?.stderr || r.result?.job?.stderr || "";
        return `=== ${r.node_name} ===\n${[out, err].filter(Boolean).join("\n")}`;
      })
      .join("\n\n");
  }
  return state.fallbackText || "";
}

function renderStatusPill(status: string, exitCode?: number): string {
  if (status === "running") {
    return `<span class="pill pill-run"><span class="dot dot-pulse"></span>running</span>`;
  }
  if (status === "cancelled") {
    return `<span class="pill pill-warn"><span class="dot"></span>cancelled</span>`;
  }
  if (status === "failed" || (exitCode != null && exitCode !== 0)) {
    return `<span class="pill pill-err"><span class="dot"></span>exit ${exitCode ?? 1}</span>`;
  }
  return `<span class="pill pill-ok"><span class="dot"></span>exit ${exitCode ?? 0}</span>`;
}

function renderCmdBar(command?: string, cwd?: string): string {
  if (!command) return "";
  const cwdBadge = cwd ? `<span class="pill pill-muted mono" title="Remote CWD">${esc(cwd)}</span>` : "";
  return `
    <div class="cmdbar">
      <span class="prompt">$</span>
      <pre class="cmdtext${state.cmdExpanded ? " expanded" : ""}" id="cmd-toggle" title="Click to expand/collapse">${esc(command)}</pre>
      ${cwdBadge}
    </div>`;
}

function renderLoading(): string {
  const args = state.inputArgs || {};
  const host =
    (typeof args.host === "string" && args.host) ||
    (Array.isArray(args.hosts) && args.hosts.join(", ")) ||
    (Array.isArray(args.tags) && `tags:${args.tags.join(",")}`) ||
    "auto";
  const cmd = typeof args.command === "string" ? args.command : "";
  const cwd = typeof args.remote_cwd === "string" ? args.remote_cwd : "";
  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="pill pill-host">${esc(host)}</span>
          <span class="pill pill-run"><span class="dot dot-pulse"></span>${state.cancelled ? "cancelled" : "running…"}</span>
        </div>
      </div>
      ${renderCmdBar(cmd, cwd)}
      <div class="empty-out">${state.cancelled ? "Command cancelled." : "Executing on fleet host…"}</div>
    </div>`;
}

function renderRun(p: RunPayload): string {
  if (p.decision?.needs_host_selection) {
    const cands = (p.decision.candidates || [])
      .map(
        (c) => `
        <div class="cand-card">
          <div>
            <span class="pill pill-host">${esc(c.name)}</span>
            <span class="pill pill-muted">${esc([c.os, c.arch].filter(Boolean).join("/"))}</span>
            ${c.local ? `<span class="pill pill-ok">local</span>` : c.transport ? `<span class="pill pill-muted">${esc(c.transport)}</span>` : ""}
          </div>
          <div class="meta-row">
            ${(c.gpus || []).map((g) => `<span class="pill pill-info">${esc(g)}</span>`).join("")}
            ${(c.tags || []).map((t) => `<span class="pill pill-muted">#${esc(t)}</span>`).join("")}
          </div>
        </div>`
      )
      .join("");
    return `
      <div class="card">
        <div class="topbar">
          <div class="meta-row">
            <span class="pill pill-warn">Host selection needed</span>
            ${p.decision.reason ? `<span class="pill pill-muted">${esc(p.decision.reason)}</span>` : ""}
          </div>
        </div>
        ${renderCmdBar(p.command, p.remote_cwd)}
        <div class="candidates">${cands || `<div class="empty-out">No online hosts available.</div>`}</div>
      </div>`;
  }

  const isDetached = p.job?.status === "running";
  const host = (isDetached ? p.job?.node_name : p.exec_result?.node_name) || p.decision?.target_node || "fleet";
  const dur = isDetached ? p.job?.duration_ms : p.exec_result?.duration_ms;
  const stdout = isDetached ? p.job?.stdout || "" : p.exec_result?.stdout || "";
  const stderr = isDetached ? p.job?.stderr || "" : p.exec_result?.stderr || "";
  const statusPill = isDetached
    ? renderStatusPill("running")
    : renderStatusPill(p.exec_result?.exit_code === 0 ? "completed" : "failed", p.exec_result?.exit_code ?? 0);

  let routerChip = "";
  if (p.decision?.source && p.decision.source !== "explicit") {
    const pct = p.decision.confidence ? ` · ${Math.round(p.decision.confidence * 100)}%` : "";
    routerChip = `<span class="pill pill-muted" title="${esc(p.decision.reason || "")}">${esc(p.decision.source)}${pct}</span>`;
  }
  const syncParts: string[] = [];
  if (p.pushed_files?.length) syncParts.push(`↑${p.pushed_files.length}`);
  if (p.pulled_files?.length) syncParts.push(`↓${p.pulled_files.length}`);
  const syncChip = syncParts.length ? `<span class="pill pill-muted mono">${syncParts.join(" ")}</span>` : "";
  const jobChip = isDetached && p.job ? `<span class="pill pill-muted mono">${esc(p.job.id)}</span>` : "";

  const jobBtns =
    isDetached && p.job && canCallTools
      ? `
        <button class="btn" data-job-action="status" data-host="${esc(host)}" data-job-id="${esc(p.job.id)}" ${state.busyAction ? "disabled" : ""}>${state.busyAction === "status" ? "Refreshing…" : "Refresh"}</button>
        <button class="btn" data-job-action="wait" data-host="${esc(host)}" data-job-id="${esc(p.job.id)}" ${state.busyAction ? "disabled" : ""}>${state.busyAction === "wait" ? "Waiting…" : "Wait"}</button>
        <button class="btn btn-danger" data-job-action="cancel" data-host="${esc(host)}" data-job-id="${esc(p.job.id)}" ${state.busyAction ? "disabled" : ""}>Cancel</button>`
      : "";

  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="pill pill-host">${esc(host)}</span>
          ${statusPill}
          ${dur != null ? `<span class="pill pill-muted mono">${fmtDur(dur)}</span>` : ""}
          ${jobChip}
          ${routerChip}
          ${syncChip}
        </div>
        <div class="actions-row">
          ${jobBtns}
          <button class="btn${state.wrap ? " active" : ""}" id="btn-wrap">Wrap</button>
          <button class="btn" id="btn-copy">${state.copied ? "Copied" : "Copy"}</button>
        </div>
      </div>
      ${state.actionErr ? `<div class="notice notice-err">${esc(state.actionErr)}</div>` : ""}
      ${p.truncated ? `<div class="notice">Output capped for UI display; see full logs on host or with tail_lines.</div>` : ""}
      ${renderCmdBar(p.command, p.remote_cwd)}
      ${renderTerminalBlock(stdout, stderr)}
    </div>`;
}

function renderJob(p: JobPayload): string {
  const j = p.job;
  const isRunning = j.status === "running";
  const jobBtns =
    canCallTools
      ? `
        <button class="btn" data-job-action="status" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>${state.busyAction === "status" ? "Refreshing…" : "Refresh"}</button>
        ${isRunning ? `<button class="btn" data-job-action="wait" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>${state.busyAction === "wait" ? "Waiting…" : "Wait"}</button>` : ""}
        ${isRunning ? `<button class="btn btn-danger" data-job-action="cancel" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>Cancel</button>` : ""}`
      : "";

  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="pill pill-host">${esc(j.node_name)}</span>
          ${renderStatusPill(j.status, j.exit_code)}
          <span class="pill pill-muted mono">${esc(j.id)}</span>
          ${j.duration_ms != null ? `<span class="pill pill-muted mono">${fmtDur(j.duration_ms)}</span>` : ""}
        </div>
        <div class="actions-row">
          ${jobBtns}
          <button class="btn${state.wrap ? " active" : ""}" id="btn-wrap">Wrap</button>
          <button class="btn" id="btn-copy">${state.copied ? "Copied" : "Copy"}</button>
        </div>
      </div>
      ${state.actionErr ? `<div class="notice notice-err">${esc(state.actionErr)}</div>` : ""}
      ${j.error ? `<div class="notice notice-err">${esc(j.error)}</div>` : ""}
      ${p.truncated ? `<div class="notice">Output capped for UI display.</div>` : ""}
      ${renderCmdBar(j.command, j.remote_cwd)}
      ${renderTerminalBlock(j.stdout || "", j.stderr || "")}
    </div>`;
}

function renderFanOut(p: FanOutPayload): string {
  const results = p.results || [];
  let okN = 0;
  let errN = 0;
  let runN = 0;
  for (const r of results) {
    if (r.error) errN++;
    else if (r.result?.job?.status === "running") runN++;
    else if ((r.result?.exec_result?.exit_code ?? 0) !== 0) errN++;
    else okN++;
  }

  const hostTabs = results
    .map((r) => {
      const cls = r.error || (r.result?.exec_result?.exit_code ?? 0) !== 0 ? "pill-err" : r.result?.job?.status === "running" ? "pill-run" : "pill-ok";
      const code = r.error ? "err" : r.result?.job?.status === "running" ? "run" : `${r.result?.exec_result?.exit_code ?? 0}`;
      return `<button class="tab${state.fanoutTab === r.node_name ? " active" : ""}" data-fanout="${esc(r.node_name)}"><span class="pill ${cls}" style="padding:1px 6px;font-size:10px;">${code}</span> ${esc(r.node_name)}</button>`;
    })
    .join("");

  const visible = state.fanoutTab === "all" ? results : results.filter((r) => r.node_name === state.fanoutTab);
  const body = visible
    .map((r) => {
      if (r.error) {
        return `<div class="stream-sep">${esc(r.node_name)} · ERROR</div><div class="notice notice-err">${esc(r.error)}</div>`;
      }
      const isRun = r.result?.job?.status === "running";
      const out = isRun ? r.result?.job?.stdout || "" : r.result?.exec_result?.stdout || "";
      const err = isRun ? r.result?.job?.stderr || "" : r.result?.exec_result?.stderr || "";
      const dur = isRun ? r.result?.job?.duration_ms : r.result?.exec_result?.duration_ms;
      const head =
        state.fanoutTab === "all"
          ? `<div class="subbar"><div class="meta-row"><span class="pill pill-host">${esc(r.node_name)}</span>${renderStatusPill(isRun ? "running" : (r.result?.exec_result?.exit_code ?? 0) === 0 ? "completed" : "failed", r.result?.exec_result?.exit_code)}${dur != null ? `<span class="pill pill-muted mono">${fmtDur(dur)}</span>` : ""}</div></div>`
          : "";
      return `${head}${renderTerminalBlock(out, err)}`;
    })
    .join("");

  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="pill pill-host">fan-out · ${results.length} hosts</span>
          ${okN > 0 ? `<span class="pill pill-ok">${okN} ok</span>` : ""}
          ${errN > 0 ? `<span class="pill pill-err">${errN} failed</span>` : ""}
          ${runN > 0 ? `<span class="pill pill-run">${runN} running</span>` : ""}
        </div>
        <div class="actions-row">
          <button class="btn${state.wrap ? " active" : ""}" id="btn-wrap">Wrap</button>
          <button class="btn" id="btn-copy">${state.copied ? "Copied" : "Copy"}</button>
        </div>
      </div>
      ${renderCmdBar(p.command, p.remote_cwd)}
      <div class="subbar">
        <div class="tabs">
          <button class="tab${state.fanoutTab === "all" ? " active" : ""}" data-fanout="all">All (${results.length})</button>
          ${hostTabs}
        </div>
      </div>
      ${body}
    </div>`;
}

function renderJobsList(p: JobsListPayload): string {
  const jobs = p.jobs || [];
  const rows = jobs
    .map((j) => {
      const actions = canCallTools
        ? `
          <button class="btn" data-job-action="status" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>Inspect</button>
          ${j.status === "running" ? `<button class="btn" data-job-action="wait" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>Wait</button>` : ""}
          ${j.status === "running" ? `<button class="btn btn-danger" data-job-action="cancel" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>Cancel</button>` : ""}`
        : "";
      return `
        <tr>
          <td><span class="pill pill-host">${esc(j.node_name)}</span></td>
          <td class="mono">${esc(j.id)}</td>
          <td>${renderStatusPill(j.status, j.exit_code)}</td>
          <td class="mono">${fmtDur(j.duration_ms)}</td>
          <td class="mono cmd-cell" title="${esc(j.command || "")}">${esc(j.command || "")}</td>
          <td><div class="actions-row">${actions}</div></td>
        </tr>`;
    })
    .join("");

  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="pill pill-host">fleet jobs</span>
          <span class="pill pill-muted">${jobs.length} tracked</span>
        </div>
        <div class="actions-row">
          ${canCallTools ? `<button class="btn" data-job-action="list" data-host="all" data-job-id="" ${state.busyAction ? "disabled" : ""}>${state.busyAction === "list" ? "Refreshing…" : "Refresh"}</button>` : ""}
        </div>
      </div>
      ${state.actionErr ? `<div class="notice notice-err">${esc(state.actionErr)}</div>` : ""}
      ${
        jobs.length === 0
          ? `<div class="empty-out">No background jobs found.</div>`
          : `<table class="jobs-table">
              <thead><tr><th>Host</th><th>Job ID</th><th>Status</th><th>Duration</th><th>Command</th><th></th></tr></thead>
              <tbody>${rows}</tbody>
            </table>`
      }
    </div>`;
}

function renderFallback(): string {
  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="pill ${state.isError ? "pill-err" : "pill-host"}">${state.isError ? "error" : "fleet"}</span>
        </div>
        <div class="actions-row">
          <button class="btn${state.wrap ? " active" : ""}" id="btn-wrap">Wrap</button>
          <button class="btn" id="btn-copy">${state.copied ? "Copied" : "Copy"}</button>
        </div>
      </div>
      ${renderTerminalBlock(state.isError ? "" : state.fallbackText || "", state.isError ? state.fallbackText || "" : "")}
    </div>`;
}

function render() {
  const root = document.getElementById("root");
  if (!root) return;

  const focusEl = document.activeElement as HTMLInputElement | null;
  const wasFilterFocused = focusEl?.id === "filter-input";
  const selStart = wasFilterFocused ? focusEl.selectionStart : null;

  let html = "";
  if (state.loading) {
    html = renderLoading();
  } else if (state.payload) {
    switch (state.payload.kind) {
      case "run":
        html = renderRun(state.payload);
        break;
      case "fanout":
        html = renderFanOut(state.payload);
        break;
      case "job":
        html = renderJob(state.payload);
        break;
      case "jobs_list":
        html = renderJobsList(state.payload);
        break;
    }
  } else {
    html = renderFallback();
  }

  root.innerHTML = html;
  bindEvents();

  if (wasFilterFocused) {
    const inp = document.getElementById("filter-input") as HTMLInputElement | null;
    if (inp) {
      inp.focus();
      if (selStart != null) inp.setSelectionRange(selStart, selStart);
    }
  }
}

async function runJobAction(action: string, host: string, jobId: string) {
  if (!canCallTools || state.busyAction) return;
  state.busyAction = action;
  state.actionErr = null;
  render();
  try {
    const args: Record<string, unknown> = { action, host };
    if (jobId) args.job_id = jobId;
    if (action === "wait") args.wait_sec = 30;
    const res = await app.callServerTool({ name: "manage_jobs", arguments: args });
    applyToolResult(res as { content?: Array<{ type?: string; text?: string }>; structuredContent?: unknown; isError?: boolean });
  } catch (err) {
    state.actionErr = err instanceof Error ? err.message : String(err);
  } finally {
    state.busyAction = null;
    render();
  }
}

function bindEvents() {
  const wrapBtn = document.getElementById("btn-wrap");
  if (wrapBtn) {
    wrapBtn.addEventListener("click", () => {
      state.wrap = !state.wrap;
      render();
    });
  }
  const copyBtn = document.getElementById("btn-copy");
  if (copyBtn) {
    copyBtn.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(getCopyableOutput());
        state.copied = true;
        render();
        setTimeout(() => {
          state.copied = false;
          render();
        }, 1200);
      } catch {
        // Ignore clipboard denial in restricted iframes.
      }
    });
  }
  const cmdToggle = document.getElementById("cmd-toggle");
  if (cmdToggle) {
    cmdToggle.addEventListener("click", () => {
      state.cmdExpanded = !state.cmdExpanded;
      render();
    });
  }
  const filterInput = document.getElementById("filter-input") as HTMLInputElement | null;
  if (filterInput) {
    filterInput.addEventListener("input", () => {
      state.filter = filterInput.value;
      state.showFilter = true;
      render();
    });
  }
  document.querySelectorAll<HTMLButtonElement>("[data-stream]").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.streamTab = (btn.dataset.stream as ViewState["streamTab"]) || "auto";
      render();
    });
  });
  document.querySelectorAll<HTMLButtonElement>("[data-fanout]").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.fanoutTab = btn.dataset.fanout || "all";
      state.streamTab = "auto";
      render();
    });
  });
  document.querySelectorAll<HTMLButtonElement>("[data-job-action]").forEach((btn) => {
    btn.addEventListener("click", () => {
      void runJobAction(btn.dataset.jobAction || "status", btn.dataset.host || "", btn.dataset.jobId || "");
    });
  });
}

function applyToolResult(result: {
  content?: Array<{ type?: string; text?: string }>;
  structuredContent?: unknown;
  isError?: boolean;
}) {
  state.loading = false;
  state.isError = Boolean(result.isError);
  state.actionErr = null;
  const sc = result.structuredContent as StructuredPayload | undefined;
  if (sc && typeof sc === "object" && "kind" in sc) {
    state.payload = sc;
    state.fallbackText = result.content?.[0]?.text || null;
  } else {
    state.payload = null;
    state.fallbackText = result.content?.map((c) => c.text || "").join("\n") || "(empty response)";
  }
  state.streamTab = "auto";
  if (state.payload?.kind === "fanout" && state.payload.results.length === 1) {
    state.fanoutTab = state.payload.results[0].node_name;
  } else {
    state.fanoutTab = "all";
  }
}

// Register handlers BEFORE connecting so no notification is missed.
app.ontoolinput = ({ arguments: args }) => {
  state.loading = true;
  state.cancelled = false;
  state.inputArgs = (args as Record<string, unknown>) || null;
  render();
};

app.ontoolresult = (result) => {
  applyToolResult(result);
  render();
};

app.ontoolcancelled = () => {
  state.cancelled = true;
  render();
};

app.onhostcontextchanged = (ctx) => {
  if (ctx.theme) applyDocumentTheme(ctx.theme);
  if (ctx.styles?.variables) applyHostStyleVariables(ctx.styles.variables);
};

async function init() {
  render();
  await app.connect();
  canCallTools = Boolean(app.getHostCapabilities()?.serverTools);
  const ctx = app.getHostContext();
  if (ctx?.theme) applyDocumentTheme(ctx.theme);
  if (ctx?.styles?.variables) applyHostStyleVariables(ctx.styles.variables);
  render();
}

void init();
