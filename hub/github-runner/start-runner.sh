#!/bin/sh
set -eu

jit_config=
IFS= read -r jit_config || true
if [ -z "$jit_config" ]; then
  echo "The runner configuration is required on stdin" >&2
  exit 1
fi

base=/runner
[ -d "$base" ] || base=/tmp/runner
home=/root

parent_of() {
  awk '/^PPid:/ { print $2; exit }' "/proc/$1/status" 2>/dev/null || true
}

kept_processes() {
  keep=" 1 "
  pid=$$
  while [ "${pid:-1}" -gt 1 ]; do
    keep="$keep$pid "
    pid=$(parent_of "$pid")
  done
  if loop=$(cat /var/run/dockerd-loop.pid 2>/dev/null) && [ -n "$loop" ] && [ "$(parent_of "$loop")" = 1 ] &&
    [ "$(tr '\0' ' ' <"/proc/$loop/cmdline" 2>/dev/null)" = "/bin/sh /entrypoint.sh " ]; then
    keep="$keep$loop "
  fi
  if daemon=$(cat /var/run/docker.pid 2>/dev/null) && [ -n "$daemon" ]; then
    keep="$keep$daemon "
  fi
  if containerd=$(cat /var/run/docker/containerd/containerd.pid 2>/dev/null) && [ -n "$containerd" ]; then
    keep="$keep$containerd "
  fi
  echo "$keep"
}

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
  keep=$(kept_processes)
  passes=0
  while [ "$passes" -lt 5 ]; do
    passes=$((passes + 1))
    stopped=0
    for proc in /proc/[0-9]*; do
      pid=${proc#/proc/}
      case "$keep" in *" $pid "*) continue ;; esac
      readlink "$proc/exe" >/dev/null 2>&1 || continue
      kill -9 "$pid" 2>/dev/null && stopped=1
    done
    [ "$stopped" = 1 ] || break
  done
}

clear_docker() {
  docker info >/dev/null 2>&1 || return 0
  docker ps -aq | xargs -r docker rm -fv >/dev/null || true
  docker network prune -f >/dev/null || true
  docker volume prune -af >/dev/null || true
}

keep_git_config() {
  awk '
    function trim(s) { sub(/^[ \t]+/, "", s); sub(/[ \t\r]+$/, "", s); return s }
    /^[ \t]*\[/ {
      header = trim($0)
      section = ""
      if (header == "[core]") section = "core"
      else if (header ~ /^\[remote "[A-Za-z0-9._-]+"\]$/) section = "remote"
      else if (header ~ /^\[branch "[A-Za-z0-9._\/-]+"\]$/) section = "branch"
      else if (tolower(header) ~ /^\[[ \t]*extensions/) exit 3
      printed = 0
      next
    }
    {
      eq = index($0, "=")
      if (section == "" || eq == 0) next
      key = tolower(trim(substr($0, 1, eq - 1)))
      value = trim(substr($0, eq + 1))
      ok = 0
      if (section == "core") ok = key ~ /^(repositoryformatversion|filemode|bare|logallrefupdates|ignorecase|precomposeunicode|symlinks)$/ && value ~ /^[a-z0-9]+$/
      if (section == "remote") ok = (key == "url" && value ~ /^https:\/\/[A-Za-z0-9.-]+(:[0-9]+)?\/[A-Za-z0-9._\/-]*$/) || (key == "fetch" && value ~ /^\+?refs\/[A-Za-z0-9._\/*-]+:refs\/[A-Za-z0-9._\/*-]+$/)
      if (section == "branch") ok = (key == "remote" && value ~ /^[A-Za-z0-9._-]+$/) || (key == "merge" && value ~ /^refs\/[A-Za-z0-9._\/-]+$/)
      if (!ok) next
      if (!printed) { print header; printed = 1 }
      print "\t" key " = " value
    }
  ' "$1/config" >"$1/config.kept" && mv -f "$1/config.kept" "$1/config"
}

present() {
  [ -e "$1" ] || [ -L "$1" ]
}

clear_checkouts() {
  [ ! -L "$base/work" ] || rm -f "$base/work"
  [ -d "$base/work" ] || return 0
  find "$base/work" -mindepth 1 -maxdepth 8 \( -name node_modules -o -name _temp -o -name _actions -o -name _tool \) -prune -o \
    -type l -exec rm -f {} + 2>/dev/null || true
  find "$base/work" -maxdepth 8 \( -name node_modules -o -name _temp -o -name _actions -o -name _tool \) -prune -o \
    -name .git \( -type d -o -type f -o -type l \) -prune -print 2>/dev/null |
    while IFS= read -r git_dir; do
      case "$git_dir" in
        */../* | */./*) continue ;;
        "$base/work/"*/.git) ;;
        *) continue ;;
      esac
      if [ -d "$git_dir" ] && [ ! -L "$git_dir" ] && [ -f "$git_dir/config" ] && [ ! -L "$git_dir/config" ] &&
        ! present "$git_dir/modules" && ! present "$git_dir/worktrees" && ! present "$git_dir/config.worktree" &&
        ! present "$git_dir/commondir"; then
        rm -rf "$git_dir/hooks" "$git_dir/info" "$git_dir/config.kept"
        keep_git_config "$git_dir" && continue
      fi
      rm -rf "${git_dir%/.git}"
    done
}

clear_files() {
  find /tmp /var/tmp /dev/shm -mindepth 1 -maxdepth 1 \
    ! -path /tmp/runner ! -path /tmp/multipart-uploads ! -name 'sandbox-api-*' \
    -exec rm -rf {} + 2>/dev/null || true
  rm -rf "$base/tmp" "$base/work/_temp" "$base/work/_actions" /actions-runner/_diag /etc/gitconfig "$home"
  mkdir -m 700 "$home"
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
git lfs install --system --skip-repo >/dev/null || echo "git lfs install failed" >&2
mkdir -p "$base/work" "$base/toolcache" "$base/cache/xdg" "$base/cache/go-prog" "$base/tmp"
reused=false
if present "$base/.used"; then
  reused=true
  rm -rf "$base/.used"
fi
: >"$base/.used"
rm -rf /var/run/blaxel-runner
printf '%s %s\n' "$base" "$reused" >/var/run/blaxel-runner
if [ "$(readlink "$home/.cache" 2>/dev/null)" != "$base/cache/xdg" ]; then
  rm -rf "$home/.cache"
  ln -s "$base/cache/xdg" "$home/.cache"
fi
link_tools

cd /actions-runner
if [ ! -L _work ] || [ "$(readlink _work)" != "$base/work" ]; then
  rm -rf _work
  ln -s "$base/work" _work
fi

set --
for name in LC_ALL TZ; do
  if value=$(printenv "$name"); then
    set -- "$@" "$name=$value"
  fi
done
if [ -n "${BLAXEL_CACHE_URL:-}" ]; then
  set -- "$@" BLAXEL_CACHE_URL="$BLAXEL_CACHE_URL" \
    BLAXEL_CACHE_PROXY="${HTTPS_PROXY:-${https_proxy:-}}" BLAXEL_CACHE_CA="${SSL_CERT_FILE:-}"
fi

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
