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

stop_job_processes() {
  /usr/local/bin/stop-job-processes
}

remove_docker_containers() {
  docker info >/dev/null 2>&1 || return 0
  docker ps -aq | xargs -r docker rm -fv >/dev/null || true
}

clear_docker() {
  docker info >/dev/null 2>&1 || return 0
  docker ps -aq | xargs -r docker rm -fv >/dev/null || true
  docker network prune -f >/dev/null || true
  docker volume prune -af >/dev/null || true
}

clear_binfmt_misc() {
  /usr/local/bin/clear-binfmt-misc
}

# The sandbox platform writes its own /etc/nsswitch.conf when it creates the
# sandbox, without the myhostname source the image adds: put it back, so
# localhost and *.localhost names resolve to loopback as on GitHub-hosted
# runners. Best effort: a job that does not rely on it must still run.
localhost_names() {
  if ! /usr/local/bin/localhost-names; then
    echo "Could not add myhostname to /etc/nsswitch.conf: *.localhost names may not resolve" >&2
    return 0
  fi
  getent hosts api.localhost >/dev/null ||
    echo "api.localhost does not resolve: check the hosts line of /etc/nsswitch.conf" >&2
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

tries=0
until docker info >/dev/null 2>&1; do
  tries=$((tries + 1))
  if [ "$tries" -ge 30 ]; then
    echo "Docker is not running, see /var/log/dockerd.log" >&2
    break
  fi
  sleep 1
done

remove_docker_containers
stop_job_processes
clear_binfmt_misc
clear_docker
clear_checkouts
clear_files
localhost_names
git lfs install --system --skip-repo >/dev/null || echo "git lfs install failed" >&2
mkdir -p "$base/work" "$base/toolcache" "$base/cache/xdg" "$base/tmp"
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

/usr/local/bin/mount-work "$base/work" /actions-runner/_work
cd /actions-runner

set --
for name in LC_ALL TZ HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy; do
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
  TMPDIR="$base/tmp" GOTMPDIR="$base/tmp" \
  npm_config_cache="$base/cache/npm" PIP_CACHE_DIR="$base/cache/pip" \
  ACTIONS_RUNNER_INPUT_JITCONFIG="$jit_config" \
  ./run.sh
