#!/usr/bin/env bash
set -euo pipefail

OPTIONS="/data/options.json"
FLEET_DIR="/data/fleet"
HOME_DIR="/data/home"

# Persist transcripts (~/.claude, ~/.gemini/antigravity, ~/.codex), tsnet state,
# and workspace caches inside Home Assistant's persistent /data volume (included in HA backups).
export HOME="${HOME_DIR}"
mkdir -p "${FLEET_DIR}" "${HOME_DIR}/.config/fleet" "${HOME_DIR}/.cache/fleet/workspaces"

NODE_NAME="$(jq -r '.node_name // "hassio"' "${OPTIONS}")"
AUTH_TOKEN="$(jq -r '.auth_token // ""' "${OPTIONS}")"
TAGS_CSV="$(jq -r '.tags // "linux,homelab,homeassistant"' "${OPTIONS}")"
TSNET_ENABLED="$(jq -r '.tsnet_enabled // false' "${OPTIONS}")"
TSNET_HOSTNAME="$(jq -r '.tsnet_hostname // "hassio-fleet"' "${OPTIONS}")"
TS_AUTHKEY_VAL="$(jq -r '.ts_authkey // ""' "${OPTIONS}")"
SYNC_INTERVAL="$(jq -r '.sync_transcripts_interval // "5m"' "${OPTIONS}")"
SYNC_SOURCES_CSV="$(jq -r '.transcript_sources // "claude,antigravity,codex"' "${OPTIONS}")"

# Auto-generate and persist a fleet bearer token if not supplied in App options.
if [ -z "${AUTH_TOKEN}" ]; then
  if [ -f "${FLEET_DIR}/token" ]; then
    AUTH_TOKEN="$(cat "${FLEET_DIR}/token")"
  else
    AUTH_TOKEN="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
    umask 077
    printf '%s' "${AUTH_TOKEN}" > "${FLEET_DIR}/token"
    echo "[fleet-app] Generated new fleet bearer token (saved at ${FLEET_DIR}/token)."
  fi
fi

if [ -n "${TS_AUTHKEY_VAL}" ]; then
  export TS_AUTHKEY="${TS_AUTHKEY_VAL}"
fi

# Render /data/fleet/config.json from Home Assistant App options.
jq -n \
  --arg node_name "${NODE_NAME}" \
  --arg token "${AUTH_TOKEN}" \
  --arg tags_csv "${TAGS_CSV}" \
  --argjson tsnet_enabled "${TSNET_ENABLED}" \
  --arg tsnet_hostname "${TSNET_HOSTNAME}" \
  --arg sync_interval "${SYNC_INTERVAL}" \
  --arg sync_sources_csv "${SYNC_SOURCES_CSV}" \
  --slurpfile opts "${OPTIONS}" \
  '
  def split_csv: split(",") | map(gsub("^\\s+|\\s+$"; "")) | map(select(length > 0));
  {
    node_name: $node_name,
    tags: ($tags_csv | split_csv),
    daemon: {
      listen_addr: "0.0.0.0:7420",
      token: $token,
      lan_discovery: true,
      lan_port: 7421,
      work_root: "/data/home/.cache/fleet/workspaces",
      ingress: true,
      role: "hub",
      tsnet: {
        enabled: $tsnet_enabled,
        hostname: $tsnet_hostname,
        state_dir: "/data/fleet/tsnet",
        auth_key_env: "TS_AUTHKEY",
        port: 7420
      }
    },
    router: {
      mode: "auto",
      min_confidence: 0.55
    },
    sync: {
      auto_env_ensure: true,
      pull_back: true,
      max_file_size_mb: 50
    },
    transcripts: {
      enabled: ($sync_interval != ""),
      sources: ($sync_sources_csv | split_csv),
      auto_sync_interval: $sync_interval
    },
    peers: (($opts[0].peers // []) | map({
      name: .name,
      transport: .transport,
      address: .address,
      fallback_transport: (.fallback_transport // ""),
      fallback_address: (.fallback_address // ""),
      token: (if (.token // "") == "" then $token else .token end),
      tags: ((.tags // "") | split_csv)
    }))
  }
  ' > "${FLEET_DIR}/config.json"
chmod 0600 "${FLEET_DIR}/config.json"

echo "[fleet-app] Starting Fleet Hub (${NODE_NAME}) on :7420 (role=hub, ingress=true, tsnet=${TSNET_ENABLED}, sync=${SYNC_INTERVAL})..."
exec /usr/local/bin/fleet daemon --config "${FLEET_DIR}/config.json" --ingress --role hub
