#!/usr/bin/env bash
# Render the release installer from the exact archives about to be published.
set -euo pipefail
export LC_ALL=C

tag=${1:?usage: render-installer.sh TAG DIST_DIR}
dist=${2:?usage: render-installer.sh TAG DIST_DIR}
if [[ ! $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$ ]]; then
  echo "Invalid Swarm release tag: $tag" >&2
  exit 1
fi
template="$(dirname "$0")/install.sh.in"
(
  cd "$dist"
  for pkg in "swarm_${tag}_linux_"{amd64,arm64}; do
    tar -tzf "$pkg.tar.gz" "$pkg/swarm" > /dev/null
    sha256sum "$pkg.tar.gz"
  done
) > "$dist/SHA256SUMS.txt"
mapfile -t sums < "$dist/SHA256SUMS.txt"
sed -e "s/@TAG@/$tag/g" \
  -e "s/@AMD64@/${sums[0]%% *}/g" \
  -e "s/@ARM64@/${sums[1]%% *}/g" \
  "$template" > "$dist/install.sh"
chmod 755 "$dist/install.sh"
