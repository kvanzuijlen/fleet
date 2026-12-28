ARG BUILD_FROM
FROM ${BUILD_FROM}

ARG BUILD_ARCH
ARG FLEET_REPO="kvanzuijlen/fleet"

RUN apk add --no-cache \
    bash \
    ca-certificates \
    curl \
    git \
    jq \
    openssh-client \
    python3 \
    sqlite

COPY config.yaml /tmp/fleet-config.yaml
COPY bin/ /tmp/fleet-bins/

RUN set -euo pipefail; \
    case "${BUILD_ARCH}" in \
      amd64)   GOARCH="amd64" ;; \
      aarch64) GOARCH="arm64" ;; \
      *) echo "Unsupported BUILD_ARCH: ${BUILD_ARCH}" >&2; exit 1 ;; \
    esac; \
    ASSET="fleet-linux-${GOARCH}"; \
    if [ -f "/tmp/fleet-bins/${ASSET}" ]; then \
      echo "[fleet-app] Installing locally staged ${ASSET}..."; \
      cp "/tmp/fleet-bins/${ASSET}" /usr/local/bin/fleet; \
    else \
      VER="$(sed -n 's/^version:[[:space:]]*"\?\([^"]*\)"\?/\1/p' /tmp/fleet-config.yaml | head -n1)"; \
      TAG="v${VER#v}"; \
      BASE="https://github.com/${FLEET_REPO}/releases/download/${TAG}"; \
      echo "[fleet-app] Downloading ${ASSET} (${TAG}) from ${BASE}..."; \
      curl -fsSL "${BASE}/${ASSET}" -o "/tmp/${ASSET}"; \
      curl -fsSL "${BASE}/checksums.txt" -o /tmp/checksums.txt; \
      (cd /tmp && grep " ${ASSET}\$" checksums.txt | sha256sum -c -); \
      mv "/tmp/${ASSET}" /usr/local/bin/fleet; \
      rm -f /tmp/checksums.txt; \
    fi; \
    chmod 0755 /usr/local/bin/fleet; \
    rm -rf /tmp/fleet-bins /tmp/fleet-config.yaml

COPY run.sh /opt/run.sh
RUN chmod 0755 /opt/run.sh

WORKDIR /data

CMD ["/opt/run.sh"]
