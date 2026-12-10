#!/bin/sh
set -eu

refusal=
runner=

present() {
  [ -e "$1" ] || [ -L "$1" ]
}

parent_of() {
  awk '/^PPid:/ { print $2; exit }' "/proc/$1/status" 2>/dev/null || true
}

job_worker() {
  pid=$$
  while [ "${pid:-1}" -gt 1 ]; do
    case "$(readlink "/proc/$pid/exe" 2>/dev/null)" in
    /actions-runner/*/Runner.Worker)
      echo "$pid"
      return 0
      ;;
    esac
    pid=$(parent_of "$pid")
  done
  return 1
}

runner_processes() {
  for exe in /proc/[0-9]*/exe; do
    case "$(readlink "$exe" 2>/dev/null)" in
    /actions-runner/*/Runner.Worker | /actions-runner/*/Runner.Listener)
      pid=${exe%/exe}
      echo "${pid#/proc/}"
      ;;
    esac
  done
}

stop_job() {
  [ "$1" -ne 0 ] || return 0
  trap - EXIT
  set +e
  message=${refusal:-"The job-started hook failed with exit status $1, so the job was stopped before any step ran."}
  echo "::error::$message"
  case "$runner" in
  /runner | /tmp/runner)
    if ! present "$runner/.branch"; then
      rm -rf "$runner/.trusted"
    fi
    ;;
  esac
  sleep 1
  if worker=$(job_worker); then
    printf '%s\n' "$message" >"/proc/$worker/fd/2" 2>/dev/null
    kill -KILL "$worker"
  else
    runner_processes | xargs -r kill -KILL
  fi
  exit "$1"
}

trap 'stop_job $?' EXIT

IFS=' ' read -r runner reused </var/run/blaxel-runner
case "$runner" in
/runner | /tmp/runner) ;;
*)
  refusal="The runner state names an unknown base: $runner"
  runner=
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

clear_reused() {
  echo "This sandbox ran an earlier job: clearing its work tree, caches and Docker state before this job runs."
  docker ps -aq 2>/dev/null | xargs -r docker rm -fv >/dev/null 2>&1 || true
  docker system prune -af --volumes >/dev/null 2>&1 || true
  find "$runner/work" -mindepth 1 -maxdepth 1 ! -name _actions ! -name _temp ! -name _PipelineMapping -exec rm -rf {} + 2>/dev/null || true
  rm -rf "$runner/cache" "$runner/toolcache" /opt/toolcache
  mkdir -p "$runner/cache/xdg" "$runner/toolcache" "${GITHUB_WORKSPACE:-$runner/work}"
}

link_tools() {
  for version_dir in /opt/toolcache/*/*; do
    [ -d "$version_dir" ] || continue
    tool_dir="$runner/toolcache/${version_dir#/opt/toolcache/}"
    present "$tool_dir" && continue
    mkdir -p "${tool_dir%/*}"
    ln -s "$version_dir" "$tool_dir"
  done
}

if [ -z "${GITHUB_EVENT_NAME:-}" ]; then
  refusal="The runner environment does not name the GitHub event, so this job cannot be classified safely."
  exit 1
fi

head_repo=
case "$GITHUB_EVENT_NAME" in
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
  if [ -z "$head" ] || [ "$head" = 0 ] || [ "$head" != "$base" ]; then
    from=$(jq -r "$head_repo.full_name // \"a deleted repository\"" "$GITHUB_EVENT_PATH")
    refusal="Blaxel runners do not run jobs from forks: this one comes from $from."
    exit 1
  fi
fi

run_kind=other
case "$GITHUB_EVENT_NAME" in
schedule)
  run_kind=trusted
  ;;
push | workflow_dispatch)
  default=$(jq -r '.repository.default_branch // ""' "${GITHUB_EVENT_PATH:-}" 2>/dev/null || true)
  if [ -z "$default" ]; then
    refusal="The event payload does not name the repository's default branch, so this job cannot be classified safely."
    exit 1
  fi
  if [ "${GITHUB_REF:-}" = "refs/heads/$default" ]; then
    run_kind=trusted
  else
    case "${GITHUB_REF:-}" in
    refs/heads/?*) run_kind=branch ;;
    esac
  fi
  ;;
pull_request)
  run_kind=branch
  ;;
esac

if present "$runner/.trusted" && present "$runner/.branch"; then
  refusal="This sandbox has conflicting trust markers: it is refused before any step runs. Re-run the job to get a fresh sandbox."
  exit 1
fi

if present "$runner/.trusted"; then
  if [ "$run_kind" != trusted ]; then
    refusal="This job does not come from the default branch, but it landed on a sandbox kept for default-branch jobs: it is refused before any step runs. Re-run it to get a fresh sandbox."
    exit 1
  fi
elif present "$runner/.branch"; then
  if [ "$run_kind" != branch ]; then
    refusal="This job cannot run on a sandbox kept for non-default branch jobs: it is refused before any step runs. Re-run it to get a fresh sandbox."
    exit 1
  fi
else
  if [ "$reused" != false ]; then
    clear_reused
  fi
  case "$run_kind" in
  trusted) : >"$runner/.trusted" ;;
  branch) : >"$runner/.branch" ;;
  esac
fi

link_tools
trim_go_build_cache
mkdir -p "${TMPDIR:-/tmp}" "${GOTMPDIR:-/tmp}"
