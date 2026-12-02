#!/bin/sh
set -eu

IFS=' ' read -r runner reused </var/run/blaxel-runner
case "$runner" in
/runner | /tmp/runner) ;;
*)
  echo "The runner state names an unknown base: $runner" >&2
  exit 1
  ;;
esac
go_build_cache=$runner/cache/go-build
go_build_cache_limit_kb=$((30 * 1024 * 1024))

trim_go_build_cache() {
  [ -d "$go_build_cache" ] || return 0
  used_kb=$(df -Pk "$runner" 2>/dev/null | awk 'NR == 2 { print $3 }')
  [ "${used_kb:-0}" -gt "$go_build_cache_limit_kb" ] || return 0
  echo "$runner has more than 30 GB in use: clearing the Go build cache"
  rm -rf "$go_build_cache"
}

trusted_run() {
  case "${GITHUB_EVENT_NAME:-}" in
  schedule) return 0 ;;
  push | workflow_dispatch) ;;
  *) return 1 ;;
  esac
  default=$(jq -r '.repository.default_branch // ""' "$GITHUB_EVENT_PATH" 2>/dev/null || true)
  [ -n "$default" ] && [ "${GITHUB_REF:-}" = "refs/heads/$default" ]
}

clear_reused() {
  echo "This sandbox ran an earlier job: clearing its work tree, caches and Docker state before this job runs."
  docker ps -aq 2>/dev/null | xargs -r docker rm -fv >/dev/null 2>&1 || true
  docker system prune -af --volumes >/dev/null 2>&1 || true
  find "$runner/work" -mindepth 1 -maxdepth 1 ! -name _actions ! -name _temp ! -name _PipelineMapping -exec rm -rf {} + 2>/dev/null || true
  rm -rf "$runner/cache" "$runner/toolcache"
  mkdir -p "$runner/cache/xdg" "$runner/toolcache" "${GITHUB_WORKSPACE:-$runner/work}"
}

link_tools() {
  for version_dir in /opt/toolcache/*/*; do
    [ -d "$version_dir" ] || continue
    tool_dir="$runner/toolcache/${version_dir#/opt/toolcache/}"
    [ -e "$tool_dir" ] || [ -L "$tool_dir" ] && continue
    mkdir -p "${tool_dir%/*}"
    ln -s "$version_dir" "$tool_dir"
  done
}

head_repo=
case "${GITHUB_EVENT_NAME:-}" in
pull_request | pull_request_target | pull_request_review | pull_request_review_comment)
  head_repo=.pull_request.head.repo
  ;;
workflow_run)
  head_repo=.workflow_run.head_repository
  ;;
esac

if [ -n "$head_repo" ]; then
  head=$(jq -r "$head_repo.id // \"none\"" "$GITHUB_EVENT_PATH")
  base=$(jq -r '.repository.id // "unknown"' "$GITHUB_EVENT_PATH")
  if [ "$head" != "$base" ]; then
    from=$(jq -r "$head_repo.full_name // \"a deleted repository\"" "$GITHUB_EVENT_PATH")
    echo "Blaxel runners do not run jobs from forks: this one comes from $from." >&2
    exit 1
  fi
fi

if [ -e "$runner/.trusted" ]; then
  if ! trusted_run; then
    echo "This job does not come from the default branch, but it landed on a sandbox kept for default-branch jobs: it is refused before any step runs. Re-run it to get a fresh sandbox." >&2
    exit 1
  fi
else
  if [ "$reused" != false ]; then
    clear_reused
  fi
  if trusted_run; then
    [ "$reused" = false ] || rm -rf /opt/toolcache
    : >"$runner/.trusted"
  fi
fi
link_tools
trim_go_build_cache
mkdir -p "${TMPDIR:-/tmp}" "${GOTMPDIR:-/tmp}"
