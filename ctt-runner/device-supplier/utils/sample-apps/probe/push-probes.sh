#!/usr/bin/env bash
# Pushes the CTT probe workloads to an OCI registry the device under test can
# pull from, as Margo Compose components (rc.3 application-registry,
# Publishing Workflow). Then start the mock WFM with CTT_PROBE_REGISTRY set to
# the printed value.
#
# Usage: push-probes.sh <registry>/<project> <ctt-host>
#   e.g. push-probes.sh harbor.machine:8443/library 10.0.0.7
# Environment: REGISTRY_USER, REGISTRY_PASS (oras login), REGISTRY_CA_FILE
# (CA of the registry's TLS certificate; default: /etc/docker/certs.d/<registry>/ca.crt).
set -euo pipefail

[[ $# -eq 2 ]] || { sed -n '2,11p' "$0"; exit 1; }
TARGET=${1%/}
CTT_HOST=$2
REGISTRY=${TARGET%%/*}
HERE=$(cd "$(dirname "$0")" && pwd)
CA=${REGISTRY_CA_FILE:-/etc/docker/certs.d/$REGISTRY/ca.crt}
TLS=(--ca-file "$CA")
[[ -f "$CA" ]] || { echo "No CA file at $CA: set REGISTRY_CA_FILE" >&2; exit 1; }

if [[ -n "${REGISTRY_USER:-}" ]]; then
  printf '%s' "${REGISTRY_PASS:-}" | oras login "$REGISTRY" -u "$REGISTRY_USER" --password-stdin "${TLS[@]}" >/dev/null
fi

WORK=$(mktemp -d)
trap 'rm -rf -- "$WORK"' EXIT
python3 "$HERE/build_archives.py" "https://$CTT_HOST:3001/v1alpha2/margo/ctt/probe" "$WORK" |
while read -r name file; do
  base=$(basename "$file")
  # The REQUIRED keys go on the layer; oras takes a layer's image.title as its
  # file name, so the descriptive keys go on the manifest.
  cat > "$WORK/$name.annotations.json" <<JSON
{
  "$base": {
    "org.margo.component.type": "compose",
    "org.margo.component.version": "1.0.0"
  },
  "\$manifest": {
    "org.opencontainers.image.title": "$name",
    "org.opencontainers.image.version": "1.0.0",
    "org.opencontainers.image.authors": "Margo CTT",
    "org.opencontainers.image.description": "CTT probe workload"
  }
}
JSON
  (cd "$WORK" && oras push "$TARGET/$name:1.0.0" "${TLS[@]}" \
    --artifact-type application/vnd.org.margo.component.compose+json \
    --annotation-file "$name.annotations.json" \
    "$base:application/vnd.org.margo.component.compose.tar+gzip" >/dev/null)
  echo "pushed oci://$TARGET/$name:1.0.0"
done
echo "export CTT_PROBE_REGISTRY=oci://$TARGET"
