#!/usr/bin/env bash
set -euo pipefail

FLEET="${FLEET:-fleet}"
REMOTE_HOST="${REMOTE_HOST:-linux-box}"

echo "=== 1. Fleet version & live device inventory ==="
"$FLEET" version
"$FLEET" devices

echo ""
echo "=== 2. Verify local System One server health (optional) ==="
curl -fsS http://127.0.0.1:8000/health || curl -fsS http://127.0.0.1:8000/ping || echo "(no local System One server running)"
echo ""

echo ""
echo "=== 3. Stage 1 Deterministic Rules + Stage 2 Routing ==="
declare -a TESTS=(
  "xcodebuild -scheme MyApp test||macOS Xcode build (Stage 1 rules)"
  "systemctl status docker||Linux systemd check (Stage 1 rules)"
  "python3 scrape.py|Run a long-running background Linux web scraper daemon for 2 hours on the low-power Linux home server|Ambiguous -> System One should pick Linux peer"
  "swift run|Build and run a Metal GPU shader benchmark on Apple Silicon|Ambiguous -> System One should pick macOS host"
  "python3 process.py|Run a headless Debian Linux packaging and cron test on x86_64|Ambiguous -> System One should pick Linux peer"
  "go test ./...|Run quick local Go unit tests with fastest CPU cores and zero sync overhead|Ambiguous -> System One should pick local host"
)

for entry in "${TESTS[@]}"; do
  IFS='|' read -r cmd task label <<< "$entry"
  echo "--- Case: $label ---"
  if [ -n "$task" ]; then
    "$FLEET" route --task "$task" -- "$cmd"
  else
    "$FLEET" route -- "$cmd"
  fi
done

echo ""
echo "=== 4. Live End-to-End Workspace Sync + Remote Linux Exec + Live Streaming + Artifact Pull-Back ==="
TMP_WS=$(mktemp -d /tmp/fleet-live-e2e-XXXXXX)
trap 'rm -rf "$TMP_WS"' EXIT

cat > "$TMP_WS/hello.txt" <<'EOF'
sent-from-local-host
EOF
cat > "$TMP_WS/.env" <<'EOF'
FLEET_EPHEMERAL_SECRET="top-secret-in-memory-only"
EOF

# Intentional single quotes: expressions must expand on the remote host, not locally.
# shellcheck disable=SC2016
"$FLEET" run --host "$REMOTE_HOST" --dir "$TMP_WS" --env-file "$TMP_WS/.env" -- '
echo "Running on $(uname -s)/$(uname -m) host=$(hostname)"
echo "Input file: $(cat hello.txt)"
echo "Ephemeral env var present: ${FLEET_EPHEMERAL_SECRET:-MISSING}"
if [ -f .env ]; then echo "ERROR: .env should NOT be synced to disk!"; exit 1; else echo "Verified: .env was NOT persisted to remote disk"; fi
for i in 1 2 3; do echo "stream-tick-$i"; sleep 0.2; done
echo "produced-on-$(uname -s)-$(uname -m)" > result_from_linux.txt
'

echo ""
echo "=== 5. Verify pulled-back artifact locally ==="
if [ -f "$TMP_WS/result_from_linux.txt" ]; then
  echo "SUCCESS! Pulled back result_from_linux.txt:"
  cat "$TMP_WS/result_from_linux.txt"
else
  echo "FAILURE: result_from_linux.txt was not pulled back!"
  exit 1
fi

echo ""
echo "=== ALL LIVE INTEGRATION TESTS PASSED ==="
