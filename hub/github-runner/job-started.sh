#!/bin/sh
set -eu

go_build_cache=/runner/cache/go-build
go_build_cache_limit_kb=$((30 * 1024 * 1024))

trim_go_build_cache() {
  [ -d "$go_build_cache" ] || return 0
  used_kb=$(df -Pk /runner 2>/dev/null | awk 'NR == 2 { print $3 }')
  [ "${used_kb:-0}" -gt "$go_build_cache_limit_kb" ] || return 0
  echo "/runner has more than 30 GB in use: clearing the Go build cache"
  rm -rf "$go_build_cache"
}

trim_go_build_cache
mkdir -p "${TMPDIR:-/tmp}" "${GOTMPDIR:-/tmp}"

case "${GITHUB_EVENT_NAME:-}" in
pull_request | pull_request_target | pull_request_review | pull_request_review_comment)
  head_repo=.pull_request.head.repo
  ;;
workflow_run)
  head_repo=.workflow_run.head_repository
  ;;
*) exit 0 ;;
esac

head=$(jq -r "$head_repo.id // \"none\"" "$GITHUB_EVENT_PATH")
base=$(jq -r '.repository.id // "unknown"' "$GITHUB_EVENT_PATH")
if [ "$head" != "$base" ]; then
  from=$(jq -r "$head_repo.full_name // \"a deleted repository\"" "$GITHUB_EVENT_PATH")
  echo "Blaxel runners do not run jobs from forks: this one comes from $from." >&2
  exit 1
fi
