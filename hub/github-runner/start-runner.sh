#!/bin/sh
set -eu

jit_config=${JIT_CONFIG:?JIT_CONFIG is required}
unset JIT_CONFIG

base=/runner
[ -d "$base" ] || base=/tmp/runner
home=${HOME:-/root}

stop_cache_push() {
  for proc in /proc/[0-9]*; do
    command_line=$({ tr '\0' ' ' <"$proc/cmdline"; } 2>/dev/null) || continue
    case "$command_line" in
    "/usr/local/bin/blaxel-gocache push" | "/usr/local/bin/blaxel-gocache push "*)
      kill -9 "${proc#/proc/}" 2>/dev/null || true
      ;;
    esac
  done
}

stop_job_processes() {
  for proc in /proc/[0-9]*; do
    pid=${proc#/proc/}
    if [ "$pid" != "$$" ] &&
      { tr '\0' '\n' <"$proc/environ"; } 2>/dev/null | grep -q -e '^RUNNER_TRACKING_ID=.' -e '^GITHUB_ACTIONS='; then
      kill -9 "$pid" 2>/dev/null || true
    fi
  done
}

clear_docker() {
  docker info >/dev/null 2>&1 || return 0
  docker ps -aq | xargs -r docker rm -fv >/dev/null || true
  docker network prune -f >/dev/null || true
  docker volume prune -af >/dev/null || true
}

clear_checkouts() {
  [ -d "$base/work" ] || return 0
  find "$base/work" -maxdepth 8 \( -name node_modules -o -name _temp -o -name _actions -o -name _tool \) -prune -o \
    -name .git \( -type d -o -type f \) -prune -print 2>/dev/null |
    while read -r git_path; do
      tree=${git_path%/.git}
      git_dir=$(git -c safe.directory='*' -C "$tree" rev-parse --absolute-git-dir 2>/dev/null) &&
        rm -rf "$git_dir/hooks"
      git -c safe.directory='*' -C "$tree" config --local --get-regexp '^(http\..*\.extraheader|core\.hookspath|core\.fsmonitor)$' 2>/dev/null |
        while read -r key _; do
          git -c safe.directory='*' -C "$tree" config --local --unset-all "$key" || true
        done
    done
}

clear_files() {
  find /tmp /var/tmp /dev/shm -mindepth 1 -maxdepth 1 \
    ! -path /tmp/runner ! -path /tmp/multipart-uploads ! -name 'sandbox-api-*' \
    -exec rm -rf {} + 2>/dev/null || true
  rm -rf "$base/tmp" "$base/work/_temp" "$base/work/_actions" /actions-runner/_diag \
    "$home/.docker/config.json" "$home/.git-credentials" "$home/.gitconfig" "$home/.netrc" \
    "$home/.npmrc" "$home/.yarnrc.yml" "$home/.pypirc" "$home/.aws" "$home/.azure" \
    "$home/.config/gcloud" "$home/.config/gh" "$home/.kube" "$home/.ssh" \
    "$home/.cargo/credentials" "$home/.cargo/credentials.toml" "$home/.terraform.d/credentials.tfrc.json"
}

link_tools() {
  for version_dir in /opt/toolcache/*/*; do
    [ -d "$version_dir" ] || continue
    tool_dir="$base/toolcache/${version_dir#/opt/toolcache/}"
    [ -e "$tool_dir" ] || [ -L "$tool_dir" ] && continue
    mkdir -p "${tool_dir%/*}"
    ln -s "$version_dir" "$tool_dir"
  done
}

tries=0
until docker info >/dev/null 2>&1; do
  tries=$((tries + 1))
  if [ "$tries" -ge 30 ]; then
    echo "Docker is not running, see /var/log/dockerd.log" >&2
    break
  fi
  sleep 1
done

stop_cache_push
stop_job_processes
clear_docker
clear_checkouts
clear_files
mkdir -p "$base/work" "$base/toolcache" "$base/cache/xdg" "$base/cache/go-prog" "$base/tmp"
if [ "$(readlink "$home/.cache" 2>/dev/null)" != "$base/cache/xdg" ]; then
  rm -rf "$home/.cache"
  ln -s "$base/cache/xdg" "$home/.cache"
fi
link_tools

cd /actions-runner
if [ ! -L _work ]; then
  rm -rf _work
  ln -s "$base/work" _work
fi

set --
for name in LC_ALL TZ HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy \
  BLAXEL_CACHE_BUCKET BLAXEL_CACHE_REGION BLAXEL_CACHE_PREFIX BLAXEL_CACHE_ACCESS_KEY_ID \
  BLAXEL_CACHE_SECRET_ACCESS_KEY BLAXEL_CACHE_SESSION_TOKEN BLAXEL_CACHE_ENDPOINT; do
  if value=$(printenv "$name"); then
    set -- "$@" "$name=$value"
  fi
done

exec env -i "$@" \
  HOME="$home" \
  LANG="${LANG:-C.UTF-8}" \
  PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  DEBIAN_FRONTEND=noninteractive \
  RUNNER_ALLOW_RUNASROOT=1 \
  ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/bin/job-started.sh \
  RUNNER_TOOL_CACHE="$base/toolcache" AGENT_TOOLSDIRECTORY="$base/toolcache" \
  GOCACHE="$base/cache/go-build" GOMODCACHE="$base/cache/go-mod" \
  GOCACHEPROG=/usr/local/bin/blaxel-gocache BLAXEL_GOCACHE_DIR="$base/cache/go-prog" \
  TMPDIR="$base/tmp" GOTMPDIR="$base/tmp" \
  npm_config_cache="$base/cache/npm" PIP_CACHE_DIR="$base/cache/pip" \
  ACTIONS_RUNNER_INPUT_JITCONFIG="$jit_config" \
  ./run.sh
