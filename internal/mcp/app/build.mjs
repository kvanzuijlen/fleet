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
:root {
  color-scheme: light dark;
  --bg-1: var(--color-background-primary, #ffffff);
  --bg-2: var(--color-background-secondary, #f6f7f9);
  --bg-3: var(--color-background-tertiary, #eceef2);
  --fg-1: var(--color-text-primary, #17191c);
  --fg-2: var(--color-text-secondary, #525866);
  --fg-3: var(--color-text-tertiary, #7d8595);
  --bd-1: var(--color-border-primary, #d7dce3);
  --bd-2: var(--color-border-secondary, #e6e9ef);
  --ok-fg: var(--color-text-success, #16794a);
  --ok-bg: var(--color-background-success, rgba(22, 121, 74, 0.12));
  --err-fg: var(--color-text-danger, #c62828);
  --err-bg: var(--color-background-danger, rgba(198, 40, 40, 0.12));
  --warn-fg: var(--color-text-warning, #9a6700);
  --warn-bg: var(--color-background-warning, rgba(154, 103, 0, 0.14));
  --info-fg: var(--color-text-info, #1d5fd1);
  --info-bg: var(--color-background-info, rgba(29, 95, 209, 0.12));
  --font-ui: var(--font-sans, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif);
  --font-mono: ui-monospace, "SF Mono", Menlo, Monaco, Consolas, "Liberation Mono", monospace;
}

@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) {
    --bg-1: var(--color-background-primary, #14161a);
    --bg-2: var(--color-background-secondary, #1b1e24);
    --bg-3: var(--color-background-tertiary, #232730);
    --fg-1: var(--color-text-primary, #e8ecf2);
    --fg-2: var(--color-text-secondary, #a2aab8);
    --fg-3: var(--color-text-tertiary, #747d8c);
    --bd-1: var(--color-border-primary, #2e3440);
    --bd-2: var(--color-border-secondary, #242933);
    --ok-fg: var(--color-text-success, #4ade80);
    --ok-bg: var(--color-background-success, rgba(74, 222, 128, 0.14));
    --err-fg: var(--color-text-danger, #f87171);
    --err-bg: var(--color-background-danger, rgba(248, 113, 113, 0.14));
    --warn-fg: var(--color-text-warning, #fbbf24);
    --warn-bg: var(--color-background-warning, rgba(251, 191, 36, 0.14));
    --info-fg: var(--color-text-info, #60a5fa);
    --info-bg: var(--color-background-info, rgba(96, 165, 250, 0.14));
  }
}

* { box-sizing: border-box; }
html, body {
  margin: 0;
  padding: 0;
  background: transparent;
  color: var(--fg-1);
  font-family: var(--font-ui);
  font-size: 12.5px;
  line-height: 1.45;
}

.card {
  background: var(--bg-1);
  border: 1px solid var(--bd-1);
  border-radius: 10px;
  overflow: hidden;
}

.topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
  padding: 8px 11px;
  background: var(--bg-2);
  border-bottom: 1px solid var(--bd-2);
}

.meta-row {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  min-width: 0;
}

.actions-row {
  display: flex;
  align-items: center;
  gap: 5px;
  flex-shrink: 0;
}

.pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
  letter-spacing: 0.01em;
  white-space: nowrap;
  border: 1px solid transparent;
}

.pill-host {
  background: var(--bg-3);
  color: var(--fg-1);
  border-color: var(--bd-1);
  font-family: var(--font-mono);
  font-size: 11px;
}

.pill-ok { background: var(--ok-bg); color: var(--ok-fg); }
.pill-err { background: var(--err-bg); color: var(--err-fg); }
.pill-run { background: var(--info-bg); color: var(--info-fg); }
.pill-warn { background: var(--warn-bg); color: var(--warn-fg); }
.pill-muted {
  background: transparent;
  color: var(--fg-2);
  border-color: var(--bd-2);
  font-weight: 500;
}

.dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
  flex-shrink: 0;
}
.dot-pulse { animation: pulse 1.3s ease-in-out infinite; }
@keyframes pulse {
  0%, 100% { opacity: 1; transform: scale(1); }
  50% { opacity: 0.35; transform: scale(0.8); }
}

.btn {
  appearance: none;
  background: var(--bg-1);
  color: var(--fg-2);
  border: 1px solid var(--bd-1);
  border-radius: 6px;
  padding: 3px 8px;
  font-size: 11px;
  font-weight: 500;
  font-family: var(--font-ui);
  cursor: pointer;
  transition: background 0.12s ease, color 0.12s ease, border-color 0.12s ease;
}
.btn:hover:not(:disabled) { background: var(--bg-3); color: var(--fg-1); }
.btn.active { background: var(--info-bg); color: var(--info-fg); border-color: transparent; }
.btn-danger:hover:not(:disabled) { background: var(--err-bg); color: var(--err-fg); border-color: transparent; }
.btn:disabled { opacity: 0.5; cursor: default; }

.cmdbar {
  display: flex;
  align-items: flex-start;
  gap: 7px;
  padding: 6px 11px;
  background: var(--bg-1);
  border-bottom: 1px solid var(--bd-2);
  font-family: var(--font-mono);
  font-size: 11.5px;
  color: var(--fg-2);
}
.cmdbar .prompt { color: var(--fg-3); user-select: none; flex-shrink: 0; }
.cmdbar .cmdtext {
  margin: 0;
  white-space: pre-wrap;
  word-break: break-word;
  flex: 1;
  min-width: 0;
  color: var(--fg-1);
  max-height: 2.9em;
  overflow: hidden;
  cursor: pointer;
}
.cmdbar .cmdtext.expanded { max-height: none; }

.subbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
  padding: 5px 11px;
  background: var(--bg-2);
  border-bottom: 1px solid var(--bd-2);
}

.tabs {
  display: flex;
  align-items: center;
  gap: 4px;
  flex-wrap: wrap;
}

.tab {
  appearance: none;
  background: transparent;
  color: var(--fg-2);
  border: 1px solid transparent;
  border-radius: 6px;
  padding: 3px 8px;
  font-size: 11.5px;
  font-weight: 500;
  font-family: var(--font-ui);
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 5px;
}
.tab:hover { background: var(--bg-3); color: var(--fg-1); }
.tab.active {
  background: var(--bg-1);
  color: var(--fg-1);
  border-color: var(--bd-1);
  font-weight: 600;
}
.tab .count {
  font-family: var(--font-mono);
  font-size: 10.5px;
  color: var(--fg-3);
}

.filter-wrap {
  display: flex;
  align-items: center;
  gap: 6px;
}
.filter-input {
  background: var(--bg-1);
  color: var(--fg-1);
  border: 1px solid var(--bd-1);
  border-radius: 6px;
  padding: 3px 8px;
  font-size: 11.5px;
  font-family: var(--font-mono);
  width: 170px;
  outline: none;
}
.filter-input:focus { border-color: var(--info-fg); }
.filter-stat { font-size: 11px; color: var(--fg-3); font-family: var(--font-mono); }

.term {
  max-height: 520px;
  overflow: auto;
  background: var(--bg-1);
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.5;
  padding: 8px 0;
}
.term-lines {
  display: table;
  width: 100%;
  border-collapse: collapse;
}
.term-line {
  display: table-row;
}
.term-line:hover {
  background: var(--bg-2);
}
.term-line.is-stderr {
  background: rgba(248, 113, 113, 0.06);
}
.ln {
  display: table-cell;
  width: 1%;
  min-width: 36px;
  padding: 0 10px 0 11px;
  text-align: right;
  color: var(--fg-3);
  user-select: none;
  vertical-align: top;
  font-size: 11px;
}
.lc {
  display: table-cell;
  padding: 0 12px 0 4px;
  white-space: pre;
  vertical-align: top;
}
.term.wrap .lc {
  white-space: pre-wrap;
  word-break: break-word;
}

.stream-sep {
  padding: 4px 12px;
  font-size: 10.5px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  color: var(--err-fg);
  background: var(--err-bg);
  border-top: 1px solid var(--bd-2);
  border-bottom: 1px solid var(--bd-2);
  margin: 4px 0;
}

.empty-out {
  padding: 16px 14px;
  color: var(--fg-3);
  font-style: italic;
}

.notice {
  padding: 7px 12px;
  font-size: 11.5px;
  background: var(--warn-bg);
  color: var(--warn-fg);
  border-bottom: 1px solid var(--bd-2);
}
.notice-err {
  background: var(--err-bg);
  color: var(--err-fg);
}

.jobs-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 12px;
}
.jobs-table th {
  text-align: left;
  font-size: 10.5px;
  text-transform: uppercase;
  letter-spacing: 0.05em;
  color: var(--fg-3);
  padding: 7px 10px;
  border-bottom: 1px solid var(--bd-2);
  background: var(--bg-2);
}
.jobs-table td {
  padding: 7px 10px;
  border-bottom: 1px solid var(--bd-2);
  vertical-align: middle;
}
.jobs-table tr:last-child td { border-bottom: none; }
.jobs-table tr:hover td { background: var(--bg-2); }
.mono { font-family: var(--font-mono); font-size: 11.5px; }
.cmd-cell {
  max-width: 280px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.candidates {
  padding: 10px 12px;
  display: grid;
  gap: 8px;
}
.cand-card {
  padding: 8px 10px;
  border: 1px solid var(--bd-2);
  border-radius: 8px;
  background: var(--bg-2);
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

mark {
  background: var(--warn-bg);
  color: var(--fg-1);
  border-radius: 2px;
  padding: 0 1px;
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
.a-37 { color: var(--fg-2); }
.a-90 { color: #7d8595; }
.a-91 { color: #f87171; }
.a-92 { color: #4ade80; }
.a-93 { color: #fbbf24; }
.a-94 { color: #60a5fa; }
.a-95 { color: #c084fc; }
.a-96 { color: #22d3ee; }
.a-97 { color: var(--fg-1); }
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
