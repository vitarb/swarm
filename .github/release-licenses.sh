#!/usr/bin/env bash
# Run with the same GOOS, GOARCH and CGO_ENABLED as the release build.
set -euo pipefail
export LC_ALL=C

goroot=$(go env GOROOT)
go_license="$goroot/LICENSE"
# Some Linux distributions package the toolchain license separately.
if [[ ! -f "$go_license" ]]; then
  go_license=/usr/share/licenses/go/LICENSE
fi
printf 'Go standard library (%s)\n\n' "$(go env GOVERSION)"
cat "$go_license"
if [[ -f "$goroot/PATENTS" ]]; then
  printf '\nPATENTS\n\n'
  cat "$goroot/PATENTS"
fi

# Limit notices to modules used by the selected target, excluding test tools.
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/swarm |
  sort -u |
  while read -r module dir; do
    printf '\n%s\n' "$module"
    found=false
    for file in "$dir"/{LICENSE,COPYING,NOTICE,PATENTS}*; do
      [[ -f "$file" ]] || continue
      printf '\n%s\n\n' "${file##*/}"
      cat "$file"
      case "${file##*/}" in LICENSE*|COPYING*) found=true ;; esac
    done
    if [[ "$found" == false ]]; then
      echo "No license found for $module in $dir" >&2
      exit 1
    fi
  done
