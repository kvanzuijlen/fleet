import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const dir = path.dirname(fileURLToPath(import.meta.url));
const entry = path.join(dir, "src", "main.ts");
const outJs = path.join(dir, ".bundle.js");
const outHtml = path.join(dir, "terminal.html");

execFileSync(
  "bun",
  ["build", entry, "--bundle", "--target=browser", "--format=esm", "--minify", "--outfile", outJs],
  { stdio: "inherit" }
);

const js = fs.readFileSync(outJs, "utf8").replaceAll("</script>", "<\\/script>");
fs.unlinkSync(outJs);

const css = `
/*
 * Material Design 3 (Material You) Design System Tokens for Fleet MCP Apps
 * Harmonized with Fleet Hub (Ocean Cyan #0284c7 seed) — tonal surface hierarchy,
 * borderless Filled Cards, Tonal Pill Buttons, M3 Filter Chips (8dp), 8%/10% state layers,
 * and automatic Dark/Light switching via Antigravity's applyDocumentTheme.
 */
:root {
  color-scheme: dark light;
  --md-surface: #0f1418;
  --md-surface-lowest: #0a0f13;
  --md-surface-low: #171c20;
  --md-surface-container: #1b2025;
  --md-surface-high: #252b30;
  --md-surface-highest: #30363b;

  --md-on-surface: #e0e3e8;
  --md-on-surface-variant: #c0c7cf;
  --md-outline: #8a9299;
  --md-outline-variant: #40484f;

  --md-primary: #89cef5;
  --md-on-primary: #00344c;
  --md-primary-container: #004c6d;
  --md-on-primary-container: #c7e7ff;

  --md-secondary-container: #334a58;
  --md-on-secondary-container: #cfe5f4;

  --md-ok: #7edb9b;
  --md-ok-container: #114326;
  --md-on-ok-container: #a8f5be;

  --md-warn: #f4c24e;
  --md-warn-container: #493407;
  --md-on-warn-container: #ffe09a;

  --md-error: #ffb4ab;
  --md-error-container: #690005;
  --md-on-error-container: #ffdad6;

  --md-shape-xs: 4px;
  --md-shape-sm: 8px;
  --md-shape-md: 12px;
  --md-shape-lg: 16px;
  --md-shape-full: 9999px;

  --md-motion: cubic-bezier(0.2, 0, 0, 1);
  --font-ui: var(--font-sans, "Roboto", -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif);
  --font-mono: ui-monospace, "SF Mono", Menlo, Monaco, Consolas, "Liberation Mono", monospace;
}

@media (prefers-color-scheme: light) {
  :root:not([data-theme="dark"]) {
    --md-surface: #f7f9fc;
    --md-surface-lowest: #ffffff;
    --md-surface-low: #f1f4f8;
    --md-surface-container: #ebeff4;
    --md-surface-high: #e5e9ee;
    --md-surface-highest: #dfe3e8;

    --md-on-surface: #181c20;
    --md-on-surface-variant: #41484e;
    --md-outline: #71787f;
    --md-outline-variant: #c1c7ce;

    --md-primary: #0a658e;
    --md-on-primary: #ffffff;
    --md-primary-container: #c7e7ff;
    --md-on-primary-container: #001e2e;

    --md-secondary-container: #d2e5f5;
    --md-on-secondary-container: #112d3d;

    --md-ok: #136d37;
    --md-ok-container: #c2f5cf;
    --md-on-ok-container: #043819;

    --md-warn: #865600;
    --md-warn-container: #ffdfa0;
    --md-on-warn-container: #382200;

    --md-error: #ba1a1a;
    --md-error-container: #ffdad6;
    --md-on-error-container: #410002;
  }
}

:root[data-theme="light"] {
  --md-surface: #f7f9fc;
  --md-surface-lowest: #ffffff;
  --md-surface-low: #f1f4f8;
  --md-surface-container: #ebeff4;
  --md-surface-high: #e5e9ee;
  --md-surface-highest: #dfe3e8;

  --md-on-surface: #181c20;
  --md-on-surface-variant: #41484e;
  --md-outline: #71787f;
  --md-outline-variant: #c1c7ce;

  --md-primary: #0a658e;
  --md-on-primary: #ffffff;
  --md-primary-container: #c7e7ff;
  --md-on-primary-container: #001e2e;

  --md-secondary-container: #d2e5f5;
  --md-on-secondary-container: #112d3d;

  --md-ok: #136d37;
  --md-ok-container: #c2f5cf;
  --md-on-ok-container: #043819;

  --md-warn: #865600;
  --md-warn-container: #ffdfa0;
  --md-on-warn-container: #382200;

  --md-error: #ba1a1a;
  --md-error-container: #ffdad6;
  --md-on-error-container: #410002;
}

* { box-sizing: border-box; }
html, body {
  margin: 0;
  padding: 0;
  background: transparent;
  color: var(--md-on-surface);
  font-family: var(--font-ui);
  font-size: 13px;
  line-height: 1.45;
  -webkit-font-smoothing: antialiased;
}

/* M3 Outer Container — borderless tonal elevation */
.card {
  background: var(--md-surface-low);
  border: 0;
  border-radius: var(--md-shape-lg);
  overflow: hidden;
}

.topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px 12px;
  flex-wrap: wrap;
  padding: 12px 16px;
  background: var(--md-surface-container);
}

.meta-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  min-width: 0;
}

.actions-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-shrink: 0;
}

.brand-title {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-weight: 500;
  font-size: 15px;
  line-height: 20px;
  color: var(--md-on-surface);
  letter-spacing: 0;
}
.brand-logo {
  width: 22px;
  height: 22px;
  flex-shrink: 0;
  display: block;
}

/* M3 Badges & Calm Status Indicators */
.pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 3px 10px;
  border-radius: var(--md-shape-full);
  font-size: 11.5px;
  font-weight: 500;
  letter-spacing: 0.02em;
  white-space: nowrap;
  border: 0;
}
.pill-host {
  background: var(--md-surface-highest);
  color: var(--md-on-surface);
  font-family: var(--font-mono);
  font-size: 11px;
}
.pill-ok { background: var(--md-ok-container); color: var(--md-on-ok-container); }
.pill-err { background: var(--md-error-container); color: var(--md-on-error-container); }
.pill-run { background: var(--md-primary-container); color: var(--md-on-primary-container); }
.pill-warn { background: var(--md-warn-container); color: var(--md-on-warn-container); }
.pill-muted {
  background: var(--md-surface-high);
  color: var(--md-on-surface-variant);
}

/* Calm dot+text status indicator (matches Fleet Hub cards) */
.status-calm {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  font-weight: 500;
  letter-spacing: 0.02em;
  white-space: nowrap;
}
.status-calm.is-ok { color: var(--md-ok); }
.status-calm.is-off { color: var(--md-outline); }

.dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: currentColor;
  flex-shrink: 0;
}
.dot-pulse { animation: pulse 1.3s ease-in-out infinite; }
@keyframes pulse {
  0%, 100% { opacity: 1; transform: scale(1); }
  50% { opacity: 0.35; transform: scale(0.8); }
}

/* M3 Buttons — Tonal Pill (32dp compact height, 9999px pill, 0 border, 8%/10% state layers) */
.btn {
  position: relative;
  overflow: hidden;
  appearance: none;
  background: var(--md-secondary-container);
  color: var(--md-on-secondary-container);
  border: 0;
  border-radius: var(--md-shape-full);
  height: 32px;
  padding: 0 14px;
  font-size: 12px;
  font-weight: 500;
  letter-spacing: 0.01em;
  font-family: var(--font-ui);
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  user-select: none;
  transition: background-color 150ms var(--md-motion), color 150ms var(--md-motion);
}
.btn::before {
  content: "";
  position: absolute;
  inset: 0;
  background: currentColor;
  opacity: 0;
  pointer-events: none;
  transition: opacity 150ms var(--md-motion);
}
.btn:hover:not(:disabled)::before { opacity: 0.08; }
.btn:active:not(:disabled)::before { opacity: 0.10; }
.btn:focus-visible { outline: 2px solid var(--md-primary); outline-offset: 2px; }
.btn.btn-sm { height: 28px; padding: 0 12px; font-size: 11.5px; }
.btn.btn-subtle {
  background: var(--md-surface-highest);
  color: var(--md-on-surface-variant);
}
.btn.active {
  background: var(--md-primary-container);
  color: var(--md-on-primary-container);
}
.btn-danger {
  background: var(--md-error-container);
  color: var(--md-on-error-container);
}
.btn:disabled { opacity: 0.45; cursor: default; }

.btn-ico {
  width: 15px;
  height: 15px;
  fill: currentColor;
  flex-shrink: 0;
  display: block;
}

/* M3 Tactile Pointer Ripple */
.md-ripple {
  position: absolute;
  border-radius: 50%;
  background: currentColor;
  opacity: 0.16;
  transform: scale(0);
  pointer-events: none;
  animation: md-ripple-anim 420ms var(--md-motion) forwards;
}
@keyframes md-ripple-anim {
  to { transform: scale(2.4); opacity: 0; }
}
@media (prefers-reduced-motion: reduce) {
  .md-ripple { display: none; }
}

/* M3 Connected Button Group (matches Fleet Hub Auto: 5s | Refresh) */
.btn-group {
  display: inline-flex;
  align-items: stretch;
  gap: 2px;
}
.btn-group .btn {
  border-radius: var(--md-shape-sm);
}
.btn-group .btn:first-child {
  border-top-left-radius: var(--md-shape-full);
  border-bottom-left-radius: var(--md-shape-full);
}
.btn-group .btn:last-child {
  border-top-right-radius: var(--md-shape-full);
  border-bottom-right-radius: var(--md-shape-full);
}
.btn-group .btn.active:first-child {
  border-top-right-radius: var(--md-shape-sm);
  border-bottom-right-radius: var(--md-shape-sm);
}

/* M3 Filter Chips (8dp radius, outlined when unselected, borderless tonal + checkmark when selected) */
.profile-bar {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}
.profile-label {
  font-size: 11px;
  font-weight: 500;
  color: var(--md-on-surface-variant);
  margin-right: 2px;
}
.m3-chip {
  position: relative;
  overflow: hidden;
  appearance: none;
  height: 28px;
  padding: 0 11px;
  border-radius: var(--md-shape-sm);
  border: 1px solid var(--md-outline-variant);
  background: transparent;
  color: var(--md-on-surface-variant);
  font-size: 11.5px;
  font-weight: 500;
  font-family: var(--font-ui);
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 5px;
  user-select: none;
  transition: background-color 150ms var(--md-motion), color 150ms var(--md-motion), border-color 150ms var(--md-motion);
}
.m3-chip::before {
  content: "";
  position: absolute;
  inset: 0;
  background: currentColor;
  opacity: 0;
  pointer-events: none;
  transition: opacity 150ms var(--md-motion);
}
.m3-chip:hover:not(:disabled)::before { opacity: 0.08; }
.m3-chip.active {
  background: var(--md-secondary-container);
  color: var(--md-on-secondary-container);
  border-color: transparent;
}
.m3-chip:disabled { opacity: 0.45; cursor: default; }
.m3-chip .count {
  font-family: var(--font-mono);
  font-size: 10.5px;
  opacity: 0.78;
}

.cmdbar {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  padding: 8px 16px;
  background: var(--md-surface-lowest);
  border-bottom: 1px solid color-mix(in srgb, var(--md-outline-variant) 40%, transparent);
  font-family: var(--font-mono);
  font-size: 11.5px;
  line-height: 1.5;
  color: var(--md-on-surface-variant);
}
.cmdbar .prompt { color: var(--md-primary); user-select: none; flex-shrink: 0; font-weight: 600; }
.cmdbar .cmdtext {
  margin: 0;
  white-space: pre-wrap;
  word-break: break-word;
  flex: 1;
  min-width: 0;
  color: var(--md-on-surface);
  overflow: auto;
}
.cmdbar .cmdtext.is-long { max-height: 7.5em; }
.cmdbar .cmdtext.is-long.expanded { max-height: 360px; }
.cmd-controls {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex-shrink: 0;
  flex-wrap: wrap;
}
.cmd-action {
  appearance: none;
  border: 1px solid var(--md-outline-variant);
  background: transparent;
  color: var(--md-on-surface-variant);
  border-radius: var(--md-shape-sm);
  height: 22px;
  padding: 0 8px;
  font-family: var(--font-ui);
  font-size: 11px;
  font-weight: 500;
  cursor: pointer;
  white-space: nowrap;
}
.cmd-action:hover {
  color: var(--md-on-surface);
  border-color: var(--md-primary);
}

.subbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 10px 16px;
  background: var(--md-surface-low);
}

.tabs {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.tab {
  position: relative;
  overflow: hidden;
  appearance: none;
  height: 28px;
  padding: 0 11px;
  border-radius: var(--md-shape-sm);
  border: 1px solid var(--md-outline-variant);
  background: transparent;
  color: var(--md-on-surface-variant);
  font-size: 11.5px;
  font-weight: 500;
  font-family: var(--font-ui);
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 5px;
  transition: background-color 150ms var(--md-motion), color 150ms var(--md-motion), border-color 150ms var(--md-motion);
}
.tab::before {
  content: "";
  position: absolute;
  inset: 0;
  background: currentColor;
  opacity: 0;
  pointer-events: none;
  transition: opacity 150ms var(--md-motion);
}
.tab:hover::before { opacity: 0.08; }
.tab.active {
  background: var(--md-secondary-container);
  color: var(--md-on-secondary-container);
  border-color: transparent;
}
.tab .count {
  font-family: var(--font-mono);
  font-size: 10.5px;
  opacity: 0.78;
}

/* M3 Filled Search Pill (borderless surface-container-highest) */
.filter-wrap {
  display: flex;
  align-items: center;
  gap: 8px;
}
.search-box {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  background: var(--md-surface-highest);
  border-radius: var(--md-shape-full);
  height: 32px;
  padding: 0 12px;
  color: var(--md-on-surface-variant);
}
.search-box:focus-within {
  outline: 2px solid var(--md-primary);
  outline-offset: -2px;
}
.search-box svg {
  width: 15px;
  height: 15px;
  fill: currentColor;
  flex-shrink: 0;
  opacity: 0.8;
}
.filter-input {
  background: transparent;
  color: var(--md-on-surface);
  border: 0;
  padding: 0;
  font-size: 12px;
  font-family: var(--font-ui);
  width: 152px;
  outline: none;
}
.filter-input::placeholder { color: var(--md-outline); }
.filter-stat { font-size: 11px; color: var(--md-outline); font-family: var(--font-mono); }

.select {
  background: var(--md-surface-highest);
  color: var(--md-on-surface);
  border: 0;
  border-radius: var(--md-shape-full);
  height: 32px;
  padding: 0 12px;
  font-size: 12px;
  font-family: var(--font-ui);
  cursor: pointer;
  outline: none;
}
.select:focus-visible { outline: 2px solid var(--md-primary); outline-offset: -2px; }

/* M3 Filled Device Cards — tonal elevation, zero wireframe border */
.devices-grid {
  padding: 4px 16px 16px;
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(248px, 1fr));
  gap: 12px;
}

.dev-card {
  background: var(--md-surface-high);
  border: 0;
  border-radius: var(--md-shape-lg);
  padding: 14px 16px;
  display: flex;
  flex-direction: column;
  gap: 10px;
  transition: background-color 150ms var(--md-motion);
}
.dev-card:hover { background: var(--md-surface-highest); }
.dev-card.is-offline { opacity: 0.72; }

.dev-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px;
}
.dev-name-wrap {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  min-width: 0;
}
.dev-name {
  font-weight: 500;
  font-size: 15px;
  line-height: 20px;
  color: var(--md-on-surface);
  letter-spacing: 0.01em;
}
.role-chip {
  font-size: 10.5px;
  font-weight: 500;
  color: var(--md-on-surface-variant);
  background: var(--md-surface-container);
  padding: 2px 8px;
  border-radius: var(--md-shape-full);
}

.dev-meta {
  display: block;
  line-height: 1.5;
  font-size: 12px;
  color: var(--md-on-surface-variant);
}
.dev-meta code {
  font-family: var(--font-mono);
  font-size: 11.5px;
  color: var(--md-on-surface);
}

/* M3 Linear Progress Indicator for 1/5/15m Load */
.load-row {
  display: flex;
  align-items: center;
  gap: 10px;
  font-size: 11.5px;
  color: var(--md-on-surface-variant);
  font-variant-numeric: tabular-nums;
}
.load-bar {
  flex: 1;
  height: 4px;
  background: var(--md-surface-container);
  border-radius: var(--md-shape-full);
  overflow: hidden;
  min-width: 44px;
}
.load-fill {
  height: 100%;
  border-radius: var(--md-shape-full);
  background: var(--md-primary);
  transition: width 220ms var(--md-motion);
}
.load-fill.mid { background: var(--md-warn); }
.load-fill.high { background: var(--md-error); }

.gpu-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.gpu-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  font-size: 11.5px;
  font-weight: 500;
  padding: 3px 10px;
  border-radius: var(--md-shape-sm);
  background: var(--md-primary-container);
  color: var(--md-on-primary-container);
}

.chips-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
/* M3 Outlined Assist Chip for tags (matches Fleet Hub) */
.tag-chip {
  position: relative;
  overflow: hidden;
  appearance: none;
  background: transparent;
  color: var(--md-on-surface-variant);
  border: 1px solid var(--md-outline-variant);
  border-radius: var(--md-shape-sm);
  padding: 2px 8px;
  font-size: 11px;
  font-weight: 500;
  font-family: var(--font-ui);
  cursor: pointer;
}
.tag-chip:hover { color: var(--md-on-surface); border-color: var(--md-primary); }
.tool-chip {
  background: var(--md-surface-container);
  color: var(--md-on-surface-variant);
  border-radius: 6px;
  padding: 2px 7px;
  font-family: var(--font-mono);
  font-size: 10.5px;
}
.tool-more {
  appearance: none;
  border: 0;
  background: transparent;
  color: var(--md-primary);
  font-size: 11px;
  font-weight: 500;
  cursor: pointer;
  padding: 2px 4px;
}
.tool-more:hover { text-decoration: underline; }

.dev-footer {
  margin-top: auto;
  padding-top: 10px;
  border-top: 1px solid color-mix(in srgb, var(--md-outline-variant) 45%, transparent);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}
.dev-ver {
  font-family: var(--font-mono);
  font-size: 11px;
  color: var(--md-outline);
}

/* M3 Filled Job Cards inside list */
.jobs-list {
  padding: 4px 16px 16px;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.job-item {
  background: var(--md-surface-high);
  border-radius: var(--md-shape-lg);
  padding: 12px 16px;
  display: flex;
  flex-direction: column;
  gap: 7px;
  transition: background-color 150ms var(--md-motion);
}
.job-item.clickable { cursor: pointer; }
.job-item:hover { background: var(--md-surface-highest); }
.job-item-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}
.job-item-cmd {
  display: flex;
  align-items: baseline;
  gap: 7px;
  font-family: var(--font-mono);
  font-size: 12px;
  color: var(--md-on-surface);
  min-width: 0;
}
.job-item-cmd-text {
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
  word-break: break-word;
  min-width: 0;
}
.job-item-cmd .prompt { color: var(--md-primary); font-weight: 600; user-select: none; }
.job-item-cwd {
  font-family: var(--font-mono);
  font-size: 11px;
  color: var(--md-outline);
}

.ctx-bar {
  padding: 10px 16px;
  background: var(--md-surface-container);
  font-size: 11.5px;
  color: var(--md-on-surface-variant);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}

.term {
  max-height: 520px;
  overflow: auto;
  background: var(--md-surface-lowest);
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.5;
  padding: 10px 0;
}
.term-lines { display: table; width: 100%; border-collapse: collapse; }
.term-line { display: table-row; }
.term-line:hover { background: var(--md-surface-low); }
.term-line.is-stderr { background: color-mix(in srgb, var(--md-error-container) 28%, transparent); }
.ln {
  display: table-cell;
  width: 1%;
  min-width: 38px;
  padding: 0 10px 0 12px;
  text-align: right;
  color: var(--md-outline);
  user-select: none;
  vertical-align: top;
  font-size: 11px;
}
.lc {
  display: table-cell;
  padding: 0 14px 0 4px;
  white-space: pre;
  vertical-align: top;
}
.term.wrap .lc { white-space: pre-wrap; word-break: break-word; }

.stream-sep {
  padding: 5px 14px;
  font-size: 10.5px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  color: var(--md-on-error-container);
  background: var(--md-error-container);
  margin: 4px 0;
}

.empty-out {
  padding: 20px 16px;
  color: var(--md-on-surface-variant);
  font-style: italic;
}

.notice {
  padding: 9px 16px;
  font-size: 12px;
  background: var(--md-warn-container);
  color: var(--md-on-warn-container);
}
.notice-err {
  background: var(--md-error-container);
  color: var(--md-on-error-container);
}

.mono { font-family: var(--font-mono); font-size: 11.5px; }

.candidates {
  padding: 12px 16px;
  display: grid;
  gap: 10px;
}
.cand-card {
  padding: 10px 14px;
  border-radius: var(--md-shape-md);
  background: var(--md-surface-high);
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

mark {
  background: var(--md-warn-container);
  color: var(--md-on-warn-container);
  border-radius: 3px;
  padding: 0 2px;
}

/* ANSI standard colors */
.a-b { font-weight: 700; }
.a-d { opacity: 0.65; }
.a-i { font-style: italic; }
.a-u { text-decoration: underline; }
.a-30 { color: #64748b; }
.a-31 { color: #e5484d; }
.a-32 { color: #2f9e44; }
.a-33 { color: #c78b00; }
.a-34 { color: #3b82f6; }
.a-35 { color: #a855f7; }
.a-36 { color: #0891b2; }
.a-37 { color: var(--md-on-surface-variant); }
.a-90 { color: #7d8595; }
.a-91 { color: #f87171; }
.a-92 { color: #4ade80; }
.a-93 { color: #fbbf24; }
.a-94 { color: #60a5fa; }
.a-95 { color: #c084fc; }
.a-96 { color: #22d3ee; }
.a-97 { color: var(--md-on-surface); }
`;

const html = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>fleet</title>
<style>${css}</style>
</head>
<body>
<div id="root"></div>
<script type="module">${js}</script>
</body>
</html>
`;

fs.writeFileSync(outHtml, html, "utf8");
const kb = (Buffer.byteLength(html, "utf8") / 1024).toFixed(1);
console.log(`Built ${outHtml} (${kb} KiB)`);
