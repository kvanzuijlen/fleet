const ICON_UPGRADE = '<svg class="btn-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M16 18v2H8v-2h8zM11 7.99V16h2V7.99h3L12 4 8 7.99h3z"/></svg>';
const ICON_OFFLINE = '<svg class="btn-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 2C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm1 15h-2v-2h2v2zm0-4h-2V7h2v6z"/></svg>';
const ICON_UPDATE_NOTE = '<svg class="update-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 2C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm0 15c-.55 0-1-.45-1-1v-4c0-.55.45-1 1-1s1 .45 1 1v4c0 .55-.45 1-1 1zm1-8h-2V7h2v2z"/></svg>';

function statusBadge(cls, label) {
  return '<span class="status ' + cls + '"><span class="status-dot" aria-hidden="true"></span><span>' + esc(label) + '</span></span>';
}

/* Material 3 tactile pointer ripple */
document.addEventListener("pointerdown", e => {
  const btn = e.target.closest("button");
  if (!btn || btn.disabled) return;
  if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;
  const rect = btn.getBoundingClientRect();
  const size = Math.max(rect.width, rect.height);
  const rip = document.createElement("span");
  rip.className = "md-ripple";
  rip.style.width = rip.style.height = size + "px";
  rip.style.left = (e.clientX - rect.left - size / 2) + "px";
  rip.style.top = (e.clientY - rect.top - size / 2) + "px";
  btn.appendChild(rip);
  rip.addEventListener("animationend", () => rip.remove());
});

function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
}

function isReleaseVer(v) {
  v = String(v || "").trim();
  return v !== "" && v !== "dev" && !v.endsWith("-dev") && v !== "unknown";
}

function parseSemver(v) {
  const s = String(v || "").trim().replace(/^v/, "").split("-")[0];
  const parts = s.split(".").map(n => parseInt(n, 10));
  if (parts.length < 3 || parts.some(isNaN)) return null;
  return parts;
}

function isNewerSemver(latest, current) {
  const a = parseSemver(latest);
  const b = parseSemver(current);
  if (!a || !b) return false;
  for (let i = 0; i < 3; i++) {
    if (a[i] !== b[i]) return a[i] > b[i];
  }
  return false;
}

function fmtVersion(ver, commit, buildDate) {
  ver = String(ver || "").trim();
  if (!ver) return "unknown";
  if (isReleaseVer(ver)) {
    return ver.startsWith("v") ? ver : ("v" + ver);
  }
  if (commit) return ver + " (" + commit + ")";
  if (buildDate) {
    const d = new Date(buildDate);
    if (!isNaN(d.getTime())) {
      const pad = n => String(n).padStart(2, "0");
      return ver + " (" + d.getUTCFullYear() + "-" + pad(d.getUTCMonth() + 1) + "-" + pad(d.getUTCDate())
        + " " + pad(d.getUTCHours()) + ":" + pad(d.getUTCMinutes()) + "Z)";
    }
  }
  return ver;
}

// Returns { outdated: bool, targetVersion: string } for both local and remote nodes.
function checkNodeOutdated(m, hub, isLocal) {
  const pVer = String(m.version || "").trim();
  const hVer = String(hub.version || "").trim();
  const ghVer = String(hub.latest_version || "").trim();

  // Compare release builds against latest GitHub release (works for both local and remote nodes).
  if (isReleaseVer(pVer) && isReleaseVer(ghVer) && isNewerSemver(ghVer, pVer)) {
    return { outdated: true, targetVersion: ghVer.startsWith("v") ? ghVer : ("v" + ghVer) };
  }
  if (isLocal) {
    return { outdated: false, targetVersion: "" };
  }
  if (!pVer || pVer === "unknown") return { outdated: true, targetVersion: "" };
  if (isReleaseVer(pVer) && isReleaseVer(hVer)) {
    if (isNewerSemver(hVer, pVer)) {
      return { outdated: true, targetVersion: hVer.startsWith("v") ? hVer : ("v" + hVer) };
    }
    return { outdated: false, targetVersion: "" };
  }
  if (!isReleaseVer(pVer) && !isReleaseVer(hVer)) {
    const pTs = m.build_date ? Date.parse(m.build_date) : NaN;
    const hTs = hub.build_date ? Date.parse(hub.build_date) : NaN;
    if (!isNaN(pTs) && !isNaN(hTs)) return { outdated: (hTs - pTs) > 60000, targetVersion: "" };
    if (!isNaN(hTs) && isNaN(pTs)) return { outdated: true, targetVersion: "" };
    if (hub.commit && m.commit && hub.commit !== m.commit) return { outdated: true, targetVersion: "" };
  }
  return { outdated: false, targetVersion: "" };
}

function fmtDur(ms) {
  if (ms == null || ms < 0) return "-";
  if (ms < 1000) return ms + "ms";
  if (ms < 60000) return (ms / 1000).toFixed(1) + "s";
  return Math.floor(ms / 60000) + "m" + Math.floor((ms % 60000) / 1000) + "s";
}

let selectedJobKey = "";
let inspectedCommandText = "";

function renderJobs(jobs) {
  const summary = document.getElementById("jobsSummary");
  const body = document.getElementById("jobsBody");
  const list = jobs || [];
  const running = list.filter(j => j.status === "running").length;
  summary.textContent = list.length === 0
    ? "0 tracked"
    : (running > 0 ? (running + " running · " + list.length + " total") : (list.length + " recent"));
  if (list.length === 0) {
    body.innerHTML = '<div class="empty">No background jobs currently tracked across online peers.</div>';
    return;
  }
  let rows = "";
  for (const j of list) {
    const cls = j.status === "running" ? "run" : (j.status === "completed" ? "ok" : (j.status === "cancelled" ? "warn" : "off"));
    const cmd = String(j.command || "").replace(/\s+/g, " ").trim();
    const shortCmd = cmd.length > 72 ? (cmd.slice(0, 69) + "...") : cmd;
    const key = j.node_name + "\x00" + j.id;
    const selectedCls = selectedJobKey === key ? " is-selected" : "";
    rows += '<tr class="job-row' + selectedCls + '" data-host="' + esc(j.node_name) + '" data-id="' + esc(j.id) + '" onclick="inspectJob(this.dataset.host, this.dataset.id)">'
      + '<td class="nowrap"><code>' + esc(j.node_name) + '</code></td>'
      + '<td class="nowrap"><code>' + esc(j.id) + '</code></td>'
      + '<td class="nowrap">' + statusBadge(cls, j.status) + '</td>'
      + '<td class="num"><code>' + (j.exit_code ?? 0) + '</code></td>'
      + '<td class="num"><code>' + esc(fmtDur(j.duration_ms)) + '</code></td>'
      + '<td class="job-cmd-cell" title="' + esc(cmd) + '"><code>' + esc(shortCmd) + '</code></td>'
      + '<td class="nowrap">'
      + '<button class="tonal btn-xs" data-host="' + esc(j.node_name) + '" data-id="' + esc(j.id) + '" onclick="event.stopPropagation(); inspectJob(this.dataset.host, this.dataset.id)">Logs</button> '
      + (j.status === "running"
        ? '<button class="danger btn-xs" data-host="' + esc(j.node_name) + '" data-id="' + esc(j.id) + '" onclick="event.stopPropagation(); cancelJob(this.dataset.host, this.dataset.id)">Cancel</button>'
        : '')
      + '</td>'
      + '</tr>';
  }
  body.innerHTML = '<div class="table-wrap"><table><thead><tr><th class="nowrap">Host</th><th class="nowrap">Job ID</th><th class="nowrap">Status</th><th class="num">Exit</th><th class="num">Duration</th><th>Command</th><th></th></tr></thead><tbody>' + rows + '</tbody></table></div>';
}

function closeJobPanel() {
  selectedJobKey = "";
  inspectedCommandText = "";
  const panel = document.getElementById("jobLogPanel");
  if (panel) panel.style.display = "none";
  document.querySelectorAll("tr.job-row.is-selected").forEach(tr => tr.classList.remove("is-selected"));
}

async function copyInspectedCommand(btn) {
  if (!inspectedCommandText) return;
  try {
    await navigator.clipboard.writeText(inspectedCommandText);
    const prev = btn.textContent;
    btn.textContent = "Copied";
    setTimeout(() => { btn.textContent = prev; }, 1200);
  } catch {
    // Ignore clipboard denial in restricted contexts.
  }
}

function toggleInspectedCommand(btn) {
  const pre = document.getElementById("jobCmdPre");
  if (!pre) return;
  const expanded = pre.classList.toggle("expanded");
  const lines = Number(btn.dataset.lines || 0);
  btn.textContent = expanded ? "Collapse" : (lines > 1 ? ("Expand (" + lines + " lines)") : "Expand");
}

async function inspectJob(host, id) {
  selectedJobKey = host + "\x00" + id;
  document.querySelectorAll("tr.job-row").forEach(tr => {
    tr.classList.toggle("is-selected", tr.dataset.host === host && tr.dataset.id === id);
  });
  const panel = document.getElementById("jobLogPanel");
  panel.style.display = "block";
  panel.innerHTML = '<div class="empty">Loading logs for <code>' + esc(id) + '</code> on <code>' + esc(host) + '</code>...</div>';
  try {
    const resp = await fetch("./api/jobs/log?host=" + encodeURIComponent(host) + "&id=" + encodeURIComponent(id), { credentials: "same-origin" });
    if (!resp.ok) throw new Error(await resp.text());
    const j = await resp.json();
    const cls = j.status === "running" ? "run" : (j.status === "completed" ? "ok" : (j.status === "cancelled" ? "warn" : "off"));
    const combined = [
      j.stdout ? j.stdout : "",
      j.stderr ? ("--- stderr ---\n" + j.stderr) : ""
    ].filter(Boolean).join("\n") || "(no output)";

    inspectedCommandText = String(j.command || "");
    let cmdHtml = "";
    if (inspectedCommandText) {
      const lineCount = inspectedCommandText.split(/\r?\n/).length;
      const isLong = lineCount > 5 || inspectedCommandText.length > 320;
      const metaLabel = lineCount > 1 ? ("Command · " + lineCount + " lines") : "Command";
      const expandBtn = isLong
        ? '<button class="outlined btn-xs" data-lines="' + lineCount + '" onclick="toggleInspectedCommand(this)">' + (lineCount > 1 ? ("Expand (" + lineCount + " lines)") : "Expand") + '</button>'
        : '';
      cmdHtml = '<div class="job-cmd-box">'
        + '<div class="job-cmd-head">'
        + '<span class="job-cmd-label"><span class="job-cmd-prompt">$</span> ' + esc(metaLabel)
        + (j.remote_cwd ? ' · <code>' + esc(j.remote_cwd) + '</code>' : '') + '</span>'
        + '<span class="job-cmd-actions">'
        + expandBtn
        + '<button class="tonal btn-xs" onclick="copyInspectedCommand(this)">Copy</button>'
        + '</span>'
        + '</div>'
        + '<pre id="jobCmdPre" class="job-cmd-pre' + (isLong ? ' is-long' : '') + '">' + esc(inspectedCommandText) + '</pre>'
        + '</div>';
    }

    const durPart = j.duration_ms != null ? (' · ' + esc(fmtDur(j.duration_ms))) : '';
    panel.innerHTML = '<div class="row job-panel-head">'
      + '<span class="job-panel-meta"><code>' + esc(j.id) + '</code> on <code>' + esc(j.node_name) + '</code> · '
      + statusBadge(cls, j.status) + ' · exit <code>' + (j.exit_code ?? 0) + '</code>' + durPart + '</span>'
      + '<button class="tonal btn-xs" onclick="closeJobPanel()">Close</button>'
      + '</div>'
      + cmdHtml
      + '<div class="log-box">' + esc(combined) + '</div>';
  } catch (e) {
    panel.innerHTML = '<div class="empty">Failed to load logs: ' + esc(e) + '</div>';
  }
}

async function cancelJob(host, id) {
  try {
    const resp = await fetch("./api/jobs/cancel", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ host, job_id: id })
    });
    if (!resp.ok) throw new Error(await resp.text());
    await loadStatus(false);
  } catch (e) {
    alert("Cancel failed: " + e);
  }
}

function showUpgradeBanner(kind, message) {
  const el = document.getElementById("upgradeBanner");
  el.className = "banner " + (kind || "");
  el.style.display = "flex";
  el.innerHTML = '<span>' + esc(message) + '</span>'
    + '<button class="outlined btn-xs" onclick="document.getElementById(\'upgradeBanner\').style.display=\'none\'">Dismiss</button>';
}

const upgradingHosts = new Set();

async function upgradePeer(host) {
  if (!host || upgradingHosts.has(host)) return;
  upgradingHosts.add(host);
  const btn = document.querySelector('button.upgrade-btn[data-host="' + CSS.escape(host) + '"]');
  if (btn) {
    btn.disabled = true;
    btn.textContent = "Upgrading...";
  }
  try {
    const resp = await fetch("./api/upgrade", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ host })
    });
    if (!resp.ok) throw new Error((await resp.text()).trim() || ("HTTP " + resp.status));
    const res = await resp.json();
    const method = res.method ? (" via " + res.method) : "";
    const detail = res.detail ? (" (" + res.detail + ")") : "";
    const kind = (res.status === "upgraded" || res.status === "up-to-date") ? "ok" : "";
    showUpgradeBanner(kind, res.node_name + ": " + res.status + method + detail);
  } catch (e) {
    showUpgradeBanner("err", "Upgrade " + host + " failed: " + e.message);
  } finally {
    upgradingHosts.delete(host);
    await loadStatus(true);
  }
}

function renderSync(peers, dryRun) {
  const body = document.getElementById("syncBody");
  if (!peers || peers.length === 0) {
    body.innerHTML = '<div class="empty">No online remote peers available for transcript sync.</div>';
    return;
  }
  const pLbl = dryRun ? "Would Push" : "Pushed";
  const rLbl = dryRun ? "Would Pull" : "Pulled";
  let rows = "";
  for (const pr of peers) {
    for (const sr of (pr.sources || [])) {
      const st = sr.error
        ? (statusBadge("off", "Error") + '<span class="status-detail" title="' + esc(sr.error) + '">' + esc(sr.error) + '</span>')
        : ((sr.pushed?.length || 0) === 0 && (sr.pulled?.length || 0) === 0)
          ? statusBadge("ok", "In sync")
          : statusBadge("warn", dryRun ? "Pending" : "Synced");
      rows += '<tr>'
        + '<td class="nowrap"><code>' + esc(pr.peer_name) + '</code></td>'
        + '<td class="nowrap"><code>' + esc(sr.source_id) + '</code></td>'
        + '<td class="num">' + (sr.local_files ?? 0) + '</td>'
        + '<td class="num">' + (sr.remote_files ?? 0) + '</td>'
        + '<td class="num">' + (sr.pushed?.length ?? 0) + '</td>'
        + '<td class="num">' + (sr.pulled?.length ?? 0) + '</td>'
        + '<td class="status-col">' + st + '</td>'
        + '</tr>';
    }
  }
  body.innerHTML = '<div class="table-wrap"><table><thead><tr><th class="nowrap">Peer</th><th class="nowrap">Source</th><th class="num">Local</th><th class="num">Remote</th><th class="num">' + pLbl + '</th><th class="num">' + rLbl + '</th><th>Status</th></tr></thead><tbody>' + rows + '</tbody></table></div>';
}

function fmtLoad(m) {
  if (m.load_1m == null && m.load_5m == null && m.load_15m == null) return "";
  const f = v => Number(v || 0).toFixed(2);
  const cores = m.cpu_cores || 0;
  let cls = "";
  if (cores > 0 && m.load_1m != null) {
    if (m.load_1m >= cores) cls = "load-high";
    else if (m.load_1m >= cores * 0.75) cls = "load-warn";
  }
  const vals = (m.load_5m != null || m.load_15m != null)
    ? (f(m.load_1m) + " / " + f(m.load_5m) + " / " + f(m.load_15m))
    : f(m.load_1m);
  return '<br/>Load (1/5/15m): <code class="' + cls + '">' + esc(vals) + '</code>';
}

let autoRefresh = true;
let statusInFlight = false;
let hubReachable = true;
let lastStatusBase = "";
let lastUpdatedStr = "";
let lastStatusData = null;

function updateAutoButtonUI() {
  const btn = document.getElementById("autoBtn");
  const lbl = document.getElementById("autoLabel");
  btn.setAttribute("aria-pressed", String(autoRefresh));
  btn.classList.toggle("auto-offline", !hubReachable);
  btn.classList.toggle("auto-on", autoRefresh && hubReachable);
  if (!hubReachable) {
    lbl.textContent = autoRefresh ? "Reconnecting · 5s" : "Disconnected";
  } else {
    lbl.textContent = autoRefresh ? "Auto: 5s" : "Auto: off";
  }
}

function setHubOffline(reason) {
  hubReachable = false;
  updateAutoButtonUI();

  const banner = document.getElementById("connectionBanner");
  const retryNote = autoRefresh ? "Showing last known status; retrying every 5s…" : "Showing last known status; auto-refresh is off.";
  const detail = reason ? (" (" + reason + ")") : "";
  banner.style.display = "flex";
  banner.innerHTML = '<span class="banner-lead">' + ICON_OFFLINE
    + '<span><strong>Connection lost</strong> — unable to reach Fleet Hub' + esc(detail) + '. ' + retryNote + '</span></span>'
    + '<button class="outlined btn-xs" onclick="loadStatus(false)">Retry now</button>';

  const sub = document.getElementById("subtitle");
  if (lastStatusBase) {
    sub.textContent = lastStatusBase + " · disconnected (last updated " + lastUpdatedStr + ")";
  } else {
    sub.textContent = "Unable to reach Fleet Hub — waiting for connection...";
  }

  const main = document.querySelector("main");
  if (main) {
    main.classList.add("stale");
    main.querySelectorAll("section button").forEach(b => { b.disabled = true; });
  }
  // Disable mutating header actions while the dashboard server is unreachable.
  document.getElementById("dryRunBtn").disabled = true;
  document.getElementById("syncBtn").disabled = true;
}

function setHubOnline() {
  const wasOffline = !hubReachable;
  hubReachable = true;
  updateAutoButtonUI();
  document.getElementById("connectionBanner").style.display = "none";
  const main = document.querySelector("main");
  if (main) {
    main.classList.remove("stale");
  }
  if (wasOffline) {
    document.getElementById("dryRunBtn").disabled = false;
    document.getElementById("syncBtn").disabled = false;
  }
}

function toggleAutoRefresh() {
  autoRefresh = !autoRefresh;
  updateAutoButtonUI();
  if (!hubReachable) {
    setHubOffline("");
  }
  if (autoRefresh) {
    loadStatus(true);
  }
}

function fetchWithTimeout(url, opts, timeoutMs) {
  const controller = new AbortController();
  const id = setTimeout(() => controller.abort(), timeoutMs);
  return fetch(url, { ...opts, signal: controller.signal }).finally(() => clearTimeout(id));
}

async function loadStatus(silent) {
  if (statusInFlight) return;
  statusInFlight = true;
  const btn = document.getElementById("refreshBtn");
  const ico = document.getElementById("refreshIcon");
  if (!silent) {
    btn.disabled = true;
    ico.classList.add("spinning");
  }
  try {
    const resp = await fetchWithTimeout("./api/status", { credentials: "same-origin", cache: "no-store" }, 10000);
    if (!resp.ok) {
      throw new Error("HTTP " + resp.status);
    }
    const data = await resp.json();
    lastStatusData = data;
    setHubOnline();

    document.getElementById("title").textContent = "Fleet Hub — " + (data.node_name || "fleet");
    const tsInfo = data.tsnet && data.tsnet.enabled
      ? ("tsnet: " + (data.tsnet.tailscale_ip || data.tsnet.backend_state || "starting"))
      : "tsnet: off";
    const autoSync = data.auto_sync_interval ? (" · auto-sync: " + data.auto_sync_interval) : "";
    lastStatusBase = fmtVersion(data.version, data.commit, data.build_date) + " · " + tsInfo + autoSync + " · MCP /mcp";
    lastUpdatedStr = new Date().toLocaleTimeString();
    document.getElementById("subtitle").textContent = lastStatusBase + " · updated " + lastUpdatedStr;

    const banner = document.getElementById("tsnetBanner");
    if (data.tsnet && data.tsnet.auth_url) {
      banner.style.display = "flex";
      banner.innerHTML = '<span>Embedded Tailscale needs one-time login for <code>' + esc(data.tsnet.hostname || data.node_name) + '</code>: '
        + '<a href="' + esc(data.tsnet.auth_url) + '" target="_blank" rel="noopener">Authorize on Tailscale</a></span>';
    } else {
      banner.style.display = "none";
    }

    const grid = document.getElementById("devicesGrid");
    grid.innerHTML = (data.devices || []).map(d => {
      const m = d.manifest || {};
      const statusHtml = d.online
        ? statusBadge("ok", "Online")
        : statusBadge("off", "Offline");
      const roleBadges = [];
      if (d.local) roleBadges.push('<span class="role-tag">local</span>');
      if (m.role === 'hub') roleBadges.push('<span class="role-tag">hub</span>');
      if (m.managed_runtime) roleBadges.push('<span class="role-tag">' + esc(m.managed_runtime) + '</span>');

      const gpus = (m.gpus || []).map(g => g.model).join(", ");
      const tags = (m.tags || []).map(t => '<span class="tag">' + esc(t) + '</span>').join("");
      const tools = (m.tools || []).join(", ");
      const fb = d.fallback_transport ? (' · fallback: ' + d.fallback_transport) : '';
      let verRow = '';
      let cardFooter = '';
      if (d.online) {
        const verText = fmtVersion(m.version, m.commit, m.build_date);
        const upd = checkNodeOutdated(m, data, d.local);
        verRow = '<div class="ver-row"><span>Fleet <code>' + esc(verText) + '</code></span></div>';
        if (upd.outdated) {
          const verLabel = upd.targetVersion ? ('Update ' + esc(upd.targetVersion) + ' available') : 'Update available';
          const verNode = (upd.targetVersion && data.release_url)
            ? '<a class="update-link" href="' + esc(data.release_url) + '" target="_blank" rel="noopener">' + verLabel + '</a>'
            : '<span>' + verLabel + '</span>';
          if (!m.managed_runtime && d.transport !== 'ssh') {
            const busy = upgradingHosts.has(d.name);
            cardFooter = '<div class="card-footer">'
              + '<span class="update-note">' + ICON_UPDATE_NOTE + verNode + '</span>'
              + '<button class="tonal btn-xs has-icon upgrade-btn" data-host="' + esc(d.name) + '"'
              + (busy ? ' disabled' : '')
              + ' onclick="upgradePeer(this.dataset.host)">' + (busy ? 'Upgrading...' : (ICON_UPGRADE + '<span>Upgrade</span>')) + '</button>'
              + '</div>';
          } else if (m.managed_runtime) {
            cardFooter = '<div class="card-footer">'
              + '<span class="update-note">' + ICON_UPDATE_NOTE + verNode + '<span> via ' + esc(m.managed_runtime) + '</span></span>'
              + '</div>';
          }
        }
      }
      const platform = (m.os && m.arch) ? (m.os + '/' + m.arch) : (m.os || m.arch || '');
      const metaParts = [];
      if (platform) metaParts.push(esc(platform));
      metaParts.push(esc(d.transport) + esc(fb));
      if (m.cpu_cores) metaParts.push(m.cpu_cores + ' cores');
      if (m.memory_mb) metaParts.push(Math.round(m.memory_mb / 1024) + ' GB');

      return '<article class="card card-filled" data-local="' + (d.local ? 'true' : 'false') + '">'
        + '<div class="card-body">'
        + '<div class="row"><span class="device-title"><span class="device-name">' + esc(d.name) + '</span>' + roleBadges.join("") + '</span>' + statusHtml + '</div>'
        + verRow
        + '<div class="meta">' + metaParts.join(' · ')
        + (gpus ? ('<br/>GPU: ' + esc(gpus)) : '')
        + (d.online ? fmtLoad(m) : '')
        + '</div>'
        + (tags ? '<div class="tags">' + tags + '</div>' : '')
        + (tools ? '<div class="tools">Tools: ' + esc(tools) + '</div>' : '')
        + '</div>'
        + cardFooter
        + '</article>';
    }).join("");

    renderJobs(data.jobs);

    if (data.last_sync_at) {
      document.getElementById("lastSyncLabel").textContent = "Last sync: " + new Date(data.last_sync_at).toLocaleString();
      renderSync(data.last_sync_results, false);
    }
  } catch (e) {
    const reason = (e && e.name === "AbortError")
      ? "request timed out"
      : (e && e.message && !/failed to fetch|load failed|networkerror/i.test(e.message) ? e.message : "");
    setHubOffline(reason);
  } finally {
    statusInFlight = false;
    btn.disabled = false;
    ico.classList.remove("spinning");
  }
}

async function syncTranscripts(dryRun) {
  const sBtn = document.getElementById("syncBtn");
  const dBtn = document.getElementById("dryRunBtn");
  sBtn.disabled = true; dBtn.disabled = true;
  document.getElementById("syncBody").innerHTML = '<div class="empty">' + (dryRun ? 'Checking' : 'Syncing') + ' transcripts across peers...</div>';
  try {
    const resp = await fetch("./api/sync-transcripts", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ dry_run: dryRun })
    });
    if (!resp.ok) throw new Error((await resp.text()).trim() || ("HTTP " + resp.status));
    const data = await resp.json();
    renderSync(data.peers, dryRun);
    if (!dryRun) {
      document.getElementById("lastSyncLabel").textContent = "Last sync: " + new Date().toLocaleString();
    }
  } catch (e) {
    document.getElementById("syncBody").innerHTML = '<div class="empty">Error: ' + esc(e.message || e) + '</div>';
  } finally {
    if (hubReachable) {
      sBtn.disabled = false;
      dBtn.disabled = false;
    }
  }
}

window.addEventListener("scroll", () => {
  const bar = document.getElementById("topAppBar");
  if (bar) bar.classList.toggle("scrolled", window.scrollY > 4);
}, { passive: true });

loadStatus(false);
setInterval(() => {
  if (autoRefresh && !document.hidden) {
    loadStatus(true);
  }
}, 5000);
document.addEventListener("visibilitychange", () => {
  if (autoRefresh && !document.hidden) {
    loadStatus(true);
  }
});
