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

type GPUInfo = {
  vendor?: string;
  model?: string;
  vram_mb?: number;
  runtime?: string;
};

type CapabilityManifest = {
  name?: string;
  os?: string;
  arch?: string;
  cpu_cores?: number;
  memory_mb?: number;
  load_1m?: number;
  load_5m?: number;
  load_15m?: number;
  gpus?: GPUInfo[];
  tools?: string[];
  tags?: string[];
  version?: string;
  commit?: string;
  build_date?: string;
  role?: string;
  managed_runtime?: string;
};

type FleetNode = {
  name: string;
  transport: string;
  address?: string;
  fallback_transport?: string;
  fallback_address?: string;
  local?: boolean;
  online: boolean;
  last_seen?: string;
  manifest?: CapabilityManifest;
};

type DevicesPayload = {
  kind: "devices";
  devices: FleetNode[];
  active_profile?: string;
  available_profiles?: string[];
  profile_pinned?: boolean;
  context?: string;
  default_host?: string;
  mcp_sampling_used?: boolean;
  auto_refresh?: boolean;
  updated_at?: string;
};

type JobsListPayload = {
  kind: "jobs_list";
  jobs: JobInfo[];
  host_filter?: string;
  profile?: string;
  auto_refresh?: boolean;
  updated_at?: string;
};

type StructuredPayload = RunPayload | FanOutPayload | JobPayload | JobsListPayload | DevicesPayload;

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
  cmdCopied: boolean;
  copied: boolean;
  busyAction: string | null;
  actionErr: string | null;
  // Devices view state
  devStatusFilter: "all" | "online" | "offline";
  devSearch: string;
  expandedTools: Record<string, boolean>;
  attachedHost: string | null;
  devicesAutoRefresh: boolean;
  devicesAutoInitialized: boolean;
  // Jobs list view state
  jobStatusFilter: "all" | "running" | "completed" | "failed" | "cancelled";
  jobHostFilter: string;
  jobSearch: string;
  jobsAutoRefresh: boolean;
  jobsAutoInitialized: boolean;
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
  cmdCopied: false,
  copied: false,
  busyAction: null,
  actionErr: null,
  devStatusFilter: "all",
  devSearch: "",
  expandedTools: {},
  attachedHost: null,
  devicesAutoRefresh: false,
  devicesAutoInitialized: false,
  jobStatusFilter: "all",
  jobHostFilter: "all",
  jobSearch: "",
  jobsAutoRefresh: false,
  jobsAutoInitialized: false,
};

const FLEET_LOGO_SVG = `<svg class="brand-logo" viewBox="0 0 64 64" fill="none" aria-hidden="true"><defs><linearGradient id="fg-top" x1="14" y1="16" x2="54" y2="16" gradientUnits="userSpaceOnUse"><stop offset="0%" stop-color="#EC4899"/><stop offset="100%" stop-color="#06B6D4"/></linearGradient><linearGradient id="fg-mid" x1="14" y1="32" x2="42" y2="32" gradientUnits="userSpaceOnUse"><stop offset="0%" stop-color="#EC4899"/><stop offset="100%" stop-color="#06B6D4"/></linearGradient></defs><rect x="14" y="10" width="11" height="44" rx="5.5" fill="#EC4899"/><rect x="14" y="10" width="38" height="11" rx="5.5" fill="url(#fg-top)"/><rect x="14" y="27" width="28" height="10" rx="5" fill="url(#fg-mid)"/></svg>`;
const ICON_CHECK = `<svg class="btn-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M9 16.17 4.83 12l-1.42 1.41L9 19 21 7l-1.41-1.41z"/></svg>`;
const ICON_REFRESH = `<svg class="btn-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M17.65 6.35A7.958 7.958 0 0 0 12 4c-4.42 0-7.99 3.58-7.99 8s3.57 8 7.99 8c3.73 0 6.84-2.55 7.73-6h-2.08A5.99 5.99 0 0 1 12 18c-3.31 0-6-2.69-6-6s2.69-6 6-6c1.66 0 3.14.69 4.22 1.78L13 11h7V4l-2.35 2.35z"/></svg>`;
const ICON_SEARCH = `<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M15.5 14h-.79l-.28-.27A6.471 6.471 0 0 0 16 9.5 6.5 6.5 0 1 0 9.5 16c1.61 0 3.09-.59 4.23-1.57l.27.28v.79l5 4.99L20.49 19l-4.99-5zm-6 0C7.01 14 5 11.99 5 9.5S7.01 5 9.5 5 14 7.01 14 9.5 11.99 14 9.5 14z"/></svg>`;
const ICON_CLOSE = `<svg class="btn-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M19 6.41 17.59 5 12 10.59 6.41 5 5 6.41 10.59 12 5 17.59 6.41 19 12 13.41 17.59 19 19 17.59 13.41 12z"/></svg>`;

document.addEventListener("pointerdown", (e) => {
  const btn = (e.target as HTMLElement | null)?.closest("button");
  if (!btn || btn.disabled) return;
  if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;
  const rect = btn.getBoundingClientRect();
  const size = Math.max(rect.width, rect.height);
  const rip = document.createElement("span");
  rip.className = "md-ripple";
  rip.style.width = rip.style.height = `${size}px`;
  rip.style.left = `${e.clientX - rect.left - size / 2}px`;
  rip.style.top = `${e.clientY - rect.top - size / 2}px`;
  btn.appendChild(rip);
  rip.addEventListener("animationend", () => rip.remove());
});

const app = new App({ name: "fleet", version: "1.0.0" }, {});
let canCallTools = false;
let canUpdateContext = false;
let jobsAutoTimer: ReturnType<typeof setInterval> | null = null;
let devicesAutoTimer: ReturnType<typeof setInterval> | null = null;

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

function getCurrentCommand(): string {
  const p = state.payload;
  if (!p) return "";
  if (p.kind === "run") return p.command || p.job?.command || "";
  if (p.kind === "fanout") return p.command || "";
  if (p.kind === "job") return p.job.command || "";
  return "";
}

function renderCmdBar(command?: string, cwd?: string): string {
  if (!command) return "";
  const lines = command.split(/\r?\n/);
  const isLong = lines.length > 4 || command.length > 260;
  const cwdBadge = cwd ? `<span class="pill pill-muted mono" title="Remote CWD">${esc(cwd)}</span>` : "";
  const toggleBtn = isLong
    ? `<button class="cmd-action" id="cmd-toggle">${state.cmdExpanded ? "Collapse" : lines.length > 1 ? `Show all (${lines.length} lines)` : "Show all"}</button>`
    : "";
  const copyBtn = `<button class="cmd-action" id="btn-copy-cmd">${state.cmdCopied ? "Copied" : "Copy cmd"}</button>`;
  return `
    <div class="cmdbar">
      <span class="prompt">$</span>
      <pre class="cmdtext${isLong ? " is-long" : ""}${state.cmdExpanded ? " expanded" : ""}">${esc(command)}</pre>
      <div class="cmd-controls">${cwdBadge}${toggleBtn}${copyBtn}</div>
    </div>`;
}

function renderLoading(): string {
  const args = state.inputArgs || {};
  const host =
    (typeof args.host === "string" && args.host) ||
    (Array.isArray(args.hosts) && args.hosts.join(", ")) ||
    (Array.isArray(args.tags) && `tags:${args.tags.join(",")}`) ||
    "auto";
  const cmd =
    typeof args.command === "string" && args.command
      ? args.command
      : Array.isArray(args.commands)
        ? args.commands.filter((c): c is string => typeof c === "string" && c.trim() !== "").join("\n")
        : "";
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
        <button class="btn" data-job-action="list" data-host="all" data-job-id="" ${state.busyAction ? "disabled" : ""}>← All Jobs</button>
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

function fmtNodeVersion(m?: CapabilityManifest): string {
  const v = (m?.version || "").trim();
  if (!v) return "";
  if (v !== "dev" && !v.endsWith("-dev") && v !== "unknown") {
    return v.startsWith("v") ? v : `v${v}`;
  }
  if (m?.commit) return `${v} (${m.commit})`;
  return v;
}

function fmtUpdatedTime(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

function renderDevices(p: DevicesPayload): string {
  const all = p.devices || [];
  const onlineCount = all.filter((d) => d.online).length;
  const offlineCount = all.length - onlineCount;
  const q = state.devSearch.trim().toLowerCase();

  const filtered = all.filter((d) => {
    if (state.devStatusFilter === "online" && !d.online) return false;
    if (state.devStatusFilter === "offline" && d.online) return false;
    if (!q) return true;
    const m = d.manifest || {};
    const hay = [
      d.name,
      d.transport,
      d.fallback_transport,
      m.os,
      m.arch,
      m.role,
      m.managed_runtime,
      m.version,
      ...(m.tags || []),
      ...(m.tools || []),
      ...(m.gpus || []).map((g) => `${g.vendor || ""} ${g.model || ""} ${g.runtime || ""}`),
    ]
      .filter(Boolean)
      .join(" ")
      .toLowerCase();
    return hay.includes(q);
  });

  const profiles = p.available_profiles || [];
  const profileControls =
    profiles.length > 0 && canCallTools && !p.profile_pinned
      ? `<div class="profile-bar" role="group" aria-label="Profile filter">
          <span class="profile-label">Profile</span>
          <button class="m3-chip${!p.active_profile ? " active" : ""}" data-dev-profile="" ${state.busyAction ? "disabled" : ""}>${!p.active_profile ? ICON_CHECK : ""}<span>All</span></button>
          ${profiles.map((pr) => `<button class="m3-chip${p.active_profile === pr ? " active" : ""}" data-dev-profile="${esc(pr)}" ${state.busyAction ? "disabled" : ""}>${p.active_profile === pr ? ICON_CHECK : ""}<span>${esc(pr)}</span></button>`).join("")}
        </div>`
      : p.active_profile
        ? `<span class="pill pill-muted">profile: ${esc(p.active_profile)}${p.profile_pinned ? " (pinned)" : ""}</span>`
        : "";

  const cards = filtered
    .map((d) => {
      const m = d.manifest || {};
      const roles: string[] = [];
      if (d.local) roles.push("local");
      if (m.role === "hub") roles.push("hub");
      if (m.managed_runtime) roles.push(m.managed_runtime);
      const roleHtml = roles.map((r) => `<span class="role-chip">${esc(r)}</span>`).join("");

      const statusPill = d.online
        ? `<span class="status-calm is-ok"><span class="dot"></span>Online</span>`
        : `<span class="status-calm is-off"><span class="dot"></span>Offline</span>`;

      const platform = m.os && m.arch ? `${m.os}/${m.arch}` : m.os || m.arch || "";
      const transportStr = d.fallback_transport ? `${d.transport} → ${d.fallback_transport}` : d.transport;
      const specs: string[] = [];
      if (platform) specs.push(`<code>${esc(platform)}</code>`);
      if (transportStr) specs.push(esc(transportStr));
      if (m.cpu_cores) specs.push(`${m.cpu_cores}&nbsp;cores`);
      if (m.memory_mb) specs.push(`${Math.round(m.memory_mb / 1024)}&nbsp;GB`);

      let loadHtml = "";
      if (d.online && (m.load_1m || m.load_5m || m.load_15m)) {
        const l1 = m.load_1m ?? 0;
        const l5 = m.load_5m ?? 0;
        const l15 = m.load_15m ?? 0;
        const cores = Math.max(m.cpu_cores || 1, 1);
        const pct = Math.min(100, Math.round((l1 / cores) * 100));
        const fillCls = pct >= 85 ? "high" : pct >= 55 ? "mid" : "";
        loadHtml = `
          <div class="load-row" title="1m / 5m / 15m load average (${pct}% of ${cores} cores)">
            <span class="mono">load ${l1.toFixed(2)} ${l5.toFixed(2)} ${l15.toFixed(2)}</span>
            <div class="load-bar"><div class="load-fill ${fillCls}" style="width:${pct}%"></div></div>
          </div>`;
      }

      const gpus = (m.gpus || []).filter((g) => g.model);
      const gpuHtml = gpus.length
        ? `<div class="gpu-row">${gpus
            .map((g) => {
              const vram = g.vram_mb ? ` · ${Math.round(g.vram_mb / 1024)}GB` : "";
              return `<span class="gpu-chip">${esc(g.model || "")}${vram}</span>`;
            })
            .join("")}</div>`
        : "";

      const tags = m.tags || [];
      const tagsHtml = tags.length
        ? `<div class="chips-row">${tags.map((t) => `<button class="tag-chip" data-dev-tag="${esc(t)}" title="Filter by tag '${esc(t)}'">${esc(t)}</button>`).join("")}</div>`
        : "";

      const tools = m.tools || [];
      const expanded = Boolean(state.expandedTools[d.name]);
      const visibleTools = expanded ? tools : tools.slice(0, 7);
      const hiddenCount = tools.length - visibleTools.length;
      const toolsHtml = tools.length
        ? `<div class="chips-row">${visibleTools.map((t) => `<span class="tool-chip">${esc(t)}</span>`).join("")}${
            hiddenCount > 0
              ? `<button class="tool-more" data-toggle-tools="${esc(d.name)}">+${hiddenCount} more</button>`
              : expanded && tools.length > 7
                ? `<button class="tool-more" data-toggle-tools="${esc(d.name)}">less</button>`
                : ""
          }</div>`
        : "";

      const ver = fmtNodeVersion(m);
      const isAttached = state.attachedHost === d.name;
      const footerActions = `
        <div class="actions-row">
          ${
            canCallTools && d.online
              ? `<button class="btn btn-sm btn-subtle" data-job-action="list" data-host="${esc(d.name)}" data-job-id="" ${state.busyAction ? "disabled" : ""}>Jobs</button>`
              : ""
          }
          ${
            canUpdateContext && d.online && m.role !== "hub"
              ? `<button class="btn btn-sm${isAttached ? " active" : ""}" data-attach-host="${esc(d.name)}" title="${isAttached ? "Click to remove host pill from next chat message" : "Attach host pill to next chat message"}">${isAttached ? `${ICON_CHECK}<span>Attached</span>${ICON_CLOSE}` : "Use in chat"}</button>`
              : ""
          }
        </div>`;

      return `
        <article class="dev-card${d.online ? "" : " is-offline"}">
          <div class="dev-head">
            <div class="dev-name-wrap">
              <span class="dev-name">${esc(d.name)}</span>
              ${roleHtml}
            </div>
            ${statusPill}
          </div>
          <div class="dev-meta">${specs.join(" · ")}</div>
          ${loadHtml}
          ${gpuHtml}
          ${tagsHtml}
          ${toolsHtml}
          <div class="dev-footer">
            <span class="dev-ver">${ver ? `fleet ${esc(ver)}` : "&nbsp;"}</span>
            ${footerActions}
          </div>
        </article>`;
    })
    .join("");

  const updated = fmtUpdatedTime(p.updated_at);
  const ctxFooter =
    p.context || p.default_host || updated
      ? `<div class="ctx-bar">
          <span>${p.default_host ? `Default host: <code class="mono">${esc(p.default_host)}</code>` : ""}${p.default_host && p.context ? " · " : ""}${p.context ? esc(p.context) : ""}</span>
          <span class="mono">${p.mcp_sampling_used ? "sampling: on · " : ""}${updated ? `updated ${esc(updated)}` : ""}</span>
        </div>`
      : "";

  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="brand-title">${FLEET_LOGO_SVG}<span>Fleet Devices</span></span>
          <span class="pill ${onlineCount > 0 ? "pill-ok" : "pill-muted"}">${onlineCount} / ${all.length} online</span>
          ${profileControls}
        </div>
        <div class="actions-row">
          ${canCallTools ? `<button class="btn btn-subtle" data-job-action="list" data-host="all" data-job-id="" ${state.busyAction ? "disabled" : ""}>Jobs</button>` : ""}
          ${
            canCallTools
              ? `<div class="btn-group" role="group" aria-label="Refresh controls">
                  <button class="btn${state.devicesAutoRefresh ? " active" : ""}" id="btn-dev-auto">Auto: 5s</button>
                  <button class="btn" id="btn-dev-refresh" ${state.busyAction ? "disabled" : ""}>${ICON_REFRESH}<span>${state.busyAction === "devices" ? "Refreshing…" : "Refresh"}</span></button>
                </div>`
              : ""
          }
        </div>
      </div>
      ${state.actionErr ? `<div class="notice notice-err">${esc(state.actionErr)}</div>` : ""}
      <div class="subbar">
        <div class="tabs">
          <button class="tab${state.devStatusFilter === "all" ? " active" : ""}" data-dev-status="all">${state.devStatusFilter === "all" ? ICON_CHECK : ""}All <span class="count">${all.length}</span></button>
          <button class="tab${state.devStatusFilter === "online" ? " active" : ""}" data-dev-status="online">${state.devStatusFilter === "online" ? ICON_CHECK : ""}Online <span class="count">${onlineCount}</span></button>
          <button class="tab${state.devStatusFilter === "offline" ? " active" : ""}" data-dev-status="offline">${state.devStatusFilter === "offline" ? ICON_CHECK : ""}Offline <span class="count">${offlineCount}</span></button>
        </div>
        <div class="filter-wrap">
          <label class="search-box">${ICON_SEARCH}<input class="filter-input" id="dev-search" type="search" placeholder="Filter devices…" value="${esc(state.devSearch)}" /></label>
        </div>
      </div>
      ${
        filtered.length === 0
          ? `<div class="empty-out">${all.length === 0 ? "No fleet devices configured yet." : "No devices match the active filter."}</div>`
          : `<div class="devices-grid">${cards}</div>`
      }
      ${ctxFooter}
    </div>`;
}

function renderJobsList(p: JobsListPayload): string {
  const all = p.jobs || [];
  let runN = 0;
  let okN = 0;
  let failN = 0;
  let cancelN = 0;
  const hostsSet = new Set<string>();
  for (const j of all) {
    hostsSet.add(j.node_name);
    if (j.status === "running") runN++;
    else if (j.status === "completed") okN++;
    else if (j.status === "cancelled") cancelN++;
    else failN++;
  }
  const hosts = Array.from(hostsSet).sort();
  if (state.jobHostFilter !== "all" && !hostsSet.has(state.jobHostFilter)) {
    state.jobHostFilter = "all";
  }

  const q = state.jobSearch.trim().toLowerCase();
  const filtered = all.filter((j) => {
    if (state.jobStatusFilter !== "all" && j.status !== state.jobStatusFilter) return false;
    if (state.jobHostFilter !== "all" && j.node_name !== state.jobHostFilter) return false;
    if (!q) return true;
    const hay = `${j.node_name} ${j.id} ${j.command || ""} ${j.remote_cwd || ""} ${j.status}`.toLowerCase();
    return hay.includes(q);
  });

  const hostFilterHtml =
    hosts.length > 1
      ? `<select class="select" id="job-host-filter" aria-label="Filter by host">
          <option value="all"${state.jobHostFilter === "all" ? " selected" : ""}>All hosts (${hosts.length})</option>
          ${hosts.map((h) => `<option value="${esc(h)}"${state.jobHostFilter === h ? " selected" : ""}>${esc(h)}</option>`).join("")}
        </select>`
      : "";

  const rows = filtered
    .map((j) => {
      const isRun = j.status === "running";
      const actions = canCallTools
        ? `
          <button class="btn btn-sm" data-job-action="status" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>Logs</button>
          ${isRun ? `<button class="btn btn-sm btn-subtle" data-job-action="wait" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>Wait</button>` : ""}
          ${isRun ? `<button class="btn btn-sm btn-danger" data-job-action="cancel" data-host="${esc(j.node_name)}" data-job-id="${esc(j.id)}" ${state.busyAction ? "disabled" : ""}>Cancel</button>` : ""}`
        : "";
      const compactCmd = (j.command || "").replace(/\s+/g, " ").trim();
      return `
        <div class="job-item${canCallTools ? " clickable" : ""}"${canCallTools ? ` data-open-job-host="${esc(j.node_name)}" data-open-job-id="${esc(j.id)}"` : ""}>
          <div class="job-item-top">
            <div class="meta-row">
              <span class="pill pill-host">${esc(j.node_name)}</span>
              ${renderStatusPill(j.status, j.exit_code)}
              <span class="pill pill-muted mono">${esc(j.id)}</span>
              ${j.duration_ms != null ? `<span class="pill pill-muted mono">${fmtDur(j.duration_ms)}</span>` : ""}
            </div>
            <div class="actions-row">${actions}</div>
          </div>
          ${compactCmd ? `<div class="job-item-cmd" title="${esc(j.command || "")}"><span class="prompt">$</span><span class="job-item-cmd-text">${esc(compactCmd)}</span></div>` : ""}
          ${j.remote_cwd ? `<div class="job-item-cwd">cwd: ${esc(j.remote_cwd)}</div>` : ""}
          ${j.error ? `<div class="notice notice-err" style="border-radius:6px;border:none;padding:4px 8px;">${esc(j.error)}</div>` : ""}
        </div>`;
    })
    .join("");

  const updated = fmtUpdatedTime(p.updated_at);

  return `
    <div class="card">
      <div class="topbar">
        <div class="meta-row">
          <span class="brand-title">${FLEET_LOGO_SVG}<span>Fleet Jobs</span></span>
          ${p.host_filter && p.host_filter !== "all" ? `<span class="pill pill-host">${esc(p.host_filter)}</span>` : ""}
          ${runN > 0 ? `<span class="pill pill-run"><span class="dot dot-pulse"></span>${runN} running</span>` : `<span class="pill pill-muted">${all.length} tracked</span>`}
          ${failN > 0 ? `<span class="pill pill-err">${failN} failed</span>` : ""}
        </div>
        <div class="actions-row">
          ${canCallTools ? `<button class="btn btn-subtle" id="btn-nav-devices" ${state.busyAction ? "disabled" : ""}>Devices</button>` : ""}
          ${
            canCallTools
              ? `<div class="btn-group" role="group" aria-label="Refresh controls">
                  <button class="btn${state.jobsAutoRefresh ? " active" : ""}" id="btn-jobs-auto">Auto: 5s</button>
                  <button class="btn" data-job-action="list" data-host="${esc(p.host_filter || "all")}" data-job-id="" ${state.busyAction ? "disabled" : ""}>${ICON_REFRESH}<span>${state.busyAction === "list" ? "Refreshing…" : "Refresh"}</span></button>
                </div>`
              : ""
          }
        </div>
      </div>
      ${state.actionErr ? `<div class="notice notice-err">${esc(state.actionErr)}</div>` : ""}
      <div class="subbar">
        <div class="tabs">
          <button class="tab${state.jobStatusFilter === "all" ? " active" : ""}" data-job-status="all">${state.jobStatusFilter === "all" ? ICON_CHECK : ""}All <span class="count">${all.length}</span></button>
          <button class="tab${state.jobStatusFilter === "running" ? " active" : ""}" data-job-status="running">${state.jobStatusFilter === "running" ? ICON_CHECK : ""}Running <span class="count">${runN}</span></button>
          <button class="tab${state.jobStatusFilter === "completed" ? " active" : ""}" data-job-status="completed">${state.jobStatusFilter === "completed" ? ICON_CHECK : ""}Done <span class="count">${okN}</span></button>
          ${failN > 0 ? `<button class="tab${state.jobStatusFilter === "failed" ? " active" : ""}" data-job-status="failed">${state.jobStatusFilter === "failed" ? ICON_CHECK : ""}Failed <span class="count">${failN}</span></button>` : ""}
          ${cancelN > 0 ? `<button class="tab${state.jobStatusFilter === "cancelled" ? " active" : ""}" data-job-status="cancelled">${state.jobStatusFilter === "cancelled" ? ICON_CHECK : ""}Cancelled <span class="count">${cancelN}</span></button>` : ""}
        </div>
        <div class="filter-wrap">
          ${hostFilterHtml}
          <label class="search-box">${ICON_SEARCH}<input class="filter-input" id="job-search" type="search" placeholder="Filter jobs…" value="${esc(state.jobSearch)}" /></label>
        </div>
      </div>
      ${
        filtered.length === 0
          ? `<div class="empty-out">${all.length === 0 ? "No background jobs currently tracked." : "No jobs match the active filter."}</div>`
          : `<div class="jobs-list">${rows}</div>`
      }
      ${
        updated || p.profile
          ? `<div class="ctx-bar"><span>${p.profile ? `profile: ${esc(p.profile)}` : "&nbsp;"}</span><span class="mono">${updated ? `updated ${esc(updated)}` : ""}</span></div>`
          : ""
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
  const focusedId = focusEl?.id || "";
  const restoreFocusIds = new Set(["filter-input", "dev-search", "job-search"]);
  const selStart = restoreFocusIds.has(focusedId) ? focusEl?.selectionStart ?? null : null;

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
      case "devices":
        html = renderDevices(state.payload);
        break;
    }
  } else {
    html = renderFallback();
  }

  root.innerHTML = html;
  bindEvents();

  if (restoreFocusIds.has(focusedId)) {
    const inp = document.getElementById(focusedId) as HTMLInputElement | null;
    if (inp) {
      inp.focus();
      if (selStart != null) inp.setSelectionRange(selStart, selStart);
    }
  }
}

function stopAutoRefreshTimers() {
  if (jobsAutoTimer !== null) {
    clearInterval(jobsAutoTimer);
    jobsAutoTimer = null;
  }
  if (devicesAutoTimer !== null) {
    clearInterval(devicesAutoTimer);
    devicesAutoTimer = null;
  }
}

function syncAutoRefreshTimers() {
  stopAutoRefreshTimers();
  if (!canCallTools) return;
  if (state.payload?.kind === "jobs_list" && state.jobsAutoRefresh) {
    jobsAutoTimer = setInterval(() => {
      if (document.hidden || state.payload?.kind !== "jobs_list" || state.busyAction) return;
      const hostFilter = state.payload.host_filter || "all";
      void runJobAction("list", hostFilter, "", true);
    }, 5000);
  } else if (state.payload?.kind === "devices" && state.devicesAutoRefresh) {
    devicesAutoTimer = setInterval(() => {
      if (document.hidden || state.payload?.kind !== "devices" || state.busyAction) return;
      const profile = state.payload.active_profile || undefined;
      void runDevicesRefresh(profile, true);
    }, 5000);
  }
}

async function runDevicesRefresh(profile?: string, silent = false) {
  if (!canCallTools || state.busyAction) return;
  state.busyAction = silent ? "devices-silent" : "devices";
  if (!silent) {
    state.actionErr = null;
    render();
  }
  try {
    const args: Record<string, unknown> = {};
    if (profile) args.profile = profile;
    const res = await app.callServerTool({ name: "list_devices", arguments: args });
    applyToolResult(res as { content?: Array<{ type?: string; text?: string }>; structuredContent?: unknown; isError?: boolean });
  } catch (err) {
    state.actionErr = err instanceof Error ? err.message : String(err);
  } finally {
    state.busyAction = null;
    syncAutoRefreshTimers();
    render();
  }
}

async function attachHostContext(hostName: string) {
  if (!canUpdateContext || state.payload?.kind !== "devices") return;
  // Clicking the already-attached host toggles it off by sending empty content to clear pending model context.
  if (state.attachedHost === hostName) {
    try {
      await app.updateModelContext({ content: [] });
      state.attachedHost = null;
      state.actionErr = null;
      render();
    } catch (err) {
      state.actionErr = err instanceof Error ? err.message : String(err);
      render();
    }
    return;
  }
  const node = state.payload.devices.find((d) => d.name === hostName);
  if (!node) return;
  const m = node.manifest || {};
  const summary = `Target fleet host "${node.name}" (${m.os || "?"}/${m.arch || "?"}, transport=${node.transport}, tags=[${(m.tags || []).join(", ")}]). Prefer running fleet commands on host="${node.name}".`;
  try {
    await app.updateModelContext({
      content: [
        {
          type: "text",
          text: summary,
          // @ts-expect-error Antigravity UI label extension on model context blocks
          _meta: {
            "com.google.antigravity/ui": {
              label: `Host: ${node.name}`,
              description: `${m.os || "?"}/${m.arch || "?"} · ${node.transport}`,
            },
          },
        },
      ],
    });
    state.attachedHost = node.name;
    state.actionErr = null;
    render();
  } catch (err) {
    state.actionErr = err instanceof Error ? err.message : String(err);
    render();
  }
}

async function runJobAction(action: string, host: string, jobId: string, silent = false) {
  if (!canCallTools || state.busyAction) return;
  state.busyAction = silent ? `${action}-silent` : action;
  if (!silent) {
    state.actionErr = null;
    render();
  }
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
    syncAutoRefreshTimers();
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
  const copyCmdBtn = document.getElementById("btn-copy-cmd");
  if (copyCmdBtn) {
    copyCmdBtn.addEventListener("click", async () => {
      const cmd = getCurrentCommand();
      if (!cmd) return;
      try {
        await navigator.clipboard.writeText(cmd);
        state.cmdCopied = true;
        render();
        setTimeout(() => {
          state.cmdCopied = false;
          render();
        }, 1200);
      } catch {
        // Ignore clipboard denial in restricted iframes.
      }
    });
  }
  document.querySelectorAll<HTMLElement>("[data-open-job-id]").forEach((card) => {
    card.addEventListener("click", (e) => {
      if ((e.target as HTMLElement | null)?.closest("button")) return;
      if (state.busyAction) return;
      void runJobAction("status", card.dataset.openJobHost || "", card.dataset.openJobId || "");
    });
  });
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
  state.cmdExpanded = false;
  state.cmdCopied = false;
      render();
    });
  });
  document.querySelectorAll<HTMLButtonElement>("[data-job-action]").forEach((btn) => {
    btn.addEventListener("click", () => {
      void runJobAction(btn.dataset.jobAction || "status", btn.dataset.host || "", btn.dataset.jobId || "");
    });
  });

  // Devices view bindings
  const devAutoBtn = document.getElementById("btn-dev-auto");
  if (devAutoBtn) {
    devAutoBtn.addEventListener("click", () => {
      state.devicesAutoRefresh = !state.devicesAutoRefresh;
      state.devicesAutoInitialized = true;
      syncAutoRefreshTimers();
      render();
    });
  }
  const devRefresh = document.getElementById("btn-dev-refresh");
  if (devRefresh) {
    devRefresh.addEventListener("click", () => {
      const profile = state.payload?.kind === "devices" ? state.payload.active_profile : undefined;
      void runDevicesRefresh(profile);
    });
  }
  const navDevices = document.getElementById("btn-nav-devices");
  if (navDevices) {
    navDevices.addEventListener("click", () => {
      void runDevicesRefresh();
    });
  }
  document.querySelectorAll<HTMLButtonElement>("[data-dev-profile]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const next = btn.dataset.devProfile || undefined;
      void runDevicesRefresh(next);
    });
  });
  const devSearch = document.getElementById("dev-search") as HTMLInputElement | null;
  if (devSearch) {
    devSearch.addEventListener("input", () => {
      state.devSearch = devSearch.value;
      render();
    });
  }
  document.querySelectorAll<HTMLButtonElement>("[data-dev-status]").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.devStatusFilter = (btn.dataset.devStatus as ViewState["devStatusFilter"]) || "all";
      render();
    });
  });
  document.querySelectorAll<HTMLButtonElement>("[data-dev-tag]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const tag = btn.dataset.devTag || "";
      state.devSearch = state.devSearch.toLowerCase() === tag.toLowerCase() ? "" : tag;
      render();
    });
  });
  document.querySelectorAll<HTMLButtonElement>("[data-toggle-tools]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const name = btn.dataset.toggleTools || "";
      state.expandedTools[name] = !state.expandedTools[name];
      render();
    });
  });
  document.querySelectorAll<HTMLButtonElement>("[data-attach-host]").forEach((btn) => {
    btn.addEventListener("click", () => {
      void attachHostContext(btn.dataset.attachHost || "");
    });
  });

  // Jobs list view bindings
  const jobsAutoBtn = document.getElementById("btn-jobs-auto");
  if (jobsAutoBtn) {
    jobsAutoBtn.addEventListener("click", () => {
      state.jobsAutoRefresh = !state.jobsAutoRefresh;
      state.jobsAutoInitialized = true;
      syncAutoRefreshTimers();
      render();
    });
  }
  const jobHostSelect = document.getElementById("job-host-filter") as HTMLSelectElement | null;
  if (jobHostSelect) {
    jobHostSelect.addEventListener("change", () => {
      state.jobHostFilter = jobHostSelect.value || "all";
      render();
    });
  }
  const jobSearch = document.getElementById("job-search") as HTMLInputElement | null;
  if (jobSearch) {
    jobSearch.addEventListener("input", () => {
      state.jobSearch = jobSearch.value;
      render();
    });
  }
  document.querySelectorAll<HTMLButtonElement>("[data-job-status]").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.jobStatusFilter = (btn.dataset.jobStatus as ViewState["jobStatusFilter"]) || "all";
      render();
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
  state.cmdExpanded = false;
  state.cmdCopied = false;
  if (state.payload?.kind === "devices" && !state.devicesAutoInitialized) {
    state.devicesAutoInitialized = true;
    if (state.payload.auto_refresh) {
      state.devicesAutoRefresh = true;
    }
  }
  if (state.payload?.kind === "jobs_list" && !state.jobsAutoInitialized) {
    state.jobsAutoInitialized = true;
    if (state.payload.auto_refresh) {
      state.jobsAutoRefresh = true;
    }
  }
  if (state.payload?.kind !== "jobs_list" && state.payload?.kind !== "devices") {
    stopAutoRefreshTimers();
  }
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
  syncAutoRefreshTimers();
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
  const caps = app.getHostCapabilities();
  canCallTools = Boolean(caps?.serverTools);
  canUpdateContext = Boolean(caps?.updateModelContext);
  const ctx = app.getHostContext();
  if (ctx?.theme) applyDocumentTheme(ctx.theme);
  if (ctx?.styles?.variables) applyHostStyleVariables(ctx.styles.variables);
  syncAutoRefreshTimers();
  render();
}

void init();
