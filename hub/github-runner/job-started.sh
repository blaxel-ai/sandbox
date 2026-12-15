#!/bin/sh
set -eu

refusal=
runner=

present() {
  [ -e "$1" ] || [ -L "$1" ]
}

valid_repo_id() {
  case "${1:-}" in
  '' | 0 | *[!0-9]*) return 1 ;;
  *) return 0 ;;
  esac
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
  /runner | /tmp/runner) rm -rf "$runner/.trusted" ;;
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

# Best effort: start-runner already ran both helpers before the runner took a
# job, so a failure here must not refuse the job.
if ! /usr/local/bin/stop-job-processes; then
  echo "Could not stop leftover processes before this job: continuing." >&2
fi
if ! /usr/local/bin/clear-binfmt-misc; then
  echo "Could not reset binfmt_misc before this job: continuing." >&2
fi
go_build_cache=$runner/cache/go-build
go_build_cache_limit_kb=$((30 * 1024 * 1024))

trim_go_build_cache() {
  [ -d "$go_build_cache" ] || return 0
  used_kb=$(df -Pk "$runner" 2>/dev/null | awk 'NR == 2 { print $3 }')
  [ "${used_kb:-0}" -gt "$go_build_cache_limit_kb" ] || return 0
  echo "$runner has more than 30 GB in use: clearing the Go build cache"
  rm -rf "$go_build_cache"
}

# trusted_run matches the control plane's TrustedRun: runs of the repository
# itself share the sandboxes of their workflow, whatever their branch. Fork
# runs are refused below. pull_request_target and workflow_run run on behalf
# of a pull request, and Dependabot runs third-party package code nobody
# reviewed: they never keep or reuse a warm sandbox.
trusted_run() {
  case "${GITHUB_EVENT_NAME:-}" in
  push | pull_request | merge_group | schedule | workflow_dispatch) ;;
  *) return 1 ;;
  esac
  case "${GITHUB_ACTOR:-}:${GITHUB_TRIGGERING_ACTOR:-}" in
  'dependabot[bot]':* | *:'dependabot[bot]') return 1 ;;
  esac
  case "${GITHUB_HEAD_REF:-${GITHUB_REF_NAME:-}}" in
  dependabot/*) return 1 ;;
  esac
  return 0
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
  if ! valid_repo_id "$head" || ! valid_repo_id "$base" || [ "$head" != "$base" ]; then
    from=$(jq -r "$head_repo.full_name // \"a deleted repository\"" "$GITHUB_EVENT_PATH")
    refusal="Blaxel runners do not run jobs from forks: this one comes from $from."
    exit 1
  fi
fi

if present "$runner/.trusted"; then
  if ! trusted_run; then
    refusal="This job cannot use a sandbox its workflow keeps warm (it comes from pull_request_target, workflow_run or Dependabot), but it landed on one: it is refused before any step runs. Re-run it to get a fresh sandbox."
    exit 1
  fi
else
  if [ "$reused" != false ]; then
    clear_reused
  fi
  if trusted_run; then
    : >"$runner/.trusted"
  fi
fi
link_tools
trim_go_build_cache
mkdir -p "${TMPDIR:-/tmp}" "${GOTMPDIR:-/tmp}"
