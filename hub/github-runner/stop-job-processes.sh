#!/bin/sh
set -eu

unset IFS

if [ "$#" -eq 0 ]; then
  PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
  export PATH
fi

proc_root=${1:-/proc}
run_dir=${2:-/var/run}
kill_cmd=${3:-kill}
max_passes=${4:-30}
sleep_sec=${5:-0.1}
self_pid=${6:-$$}
statfs_cmd=${7:-}
dockerd_bin=${8:-}
containerd_bin=${9:-}
sh_bin=${10:-}

fail() {
  printf 'stop-job-processes: %s\n' "$1" >&2
  exit 1
}

is_pid() {
  case "${1:-}" in
  '' | 0* | *[!0-9]*) return 1 ;;
  *) return 0 ;;
  esac
}

fstype_of() {
  if [ -n "$statfs_cmd" ]; then
    "$statfs_cmd" "$1" 2>/dev/null
  else
    stat -f -c %T -- "$1" 2>/dev/null
  fi
}

proc_root=${proc_root%/}
[ -n "$proc_root" ] || fail "empty proc path"
[ ! -L "$proc_root" ] && [ -d "$proc_root" ] || fail "$proc_root is not a directory"
[ "$(fstype_of "$proc_root")" = "proc" ] || fail "$proc_root is not procfs"
is_pid "$max_passes" || fail "invalid max_passes $max_passes"
is_pid "$self_pid" || fail "invalid self_pid $self_pid"
is_pid "$(readlink "$proc_root/self" 2>/dev/null)" || fail "$proc_root/self is not a valid pid link"
[ ! -L "$proc_root/$self_pid/status" ] && [ -f "$proc_root/$self_pid/status" ] || fail "unreadable $proc_root/$self_pid/status"
[ "$(fstype_of "$proc_root/$self_pid/status")" = "proc" ] || fail "$proc_root/$self_pid/status is not on procfs"
[ "$(TARGET_PID=$self_pid awk '/^Pid:[ \t]/ { print $2; exit }' "$proc_root/$self_pid/status" 2>/dev/null || true)" = "$self_pid" ] || fail "$proc_root/$self_pid/status pid mismatch"

if [ -z "$dockerd_bin" ]; then
  if resolved=$(command -v dockerd 2>/dev/null); then
    dockerd_bin=$(readlink -f "$resolved" 2>/dev/null || true)
  fi
fi
if [ -z "$containerd_bin" ]; then
  if resolved=$(command -v containerd 2>/dev/null); then
    containerd_bin=$(readlink -f "$resolved" 2>/dev/null || true)
  fi
fi
if [ -z "$sh_bin" ]; then
  sh_bin=$(readlink -f /bin/sh 2>/dev/null || true)
fi

parent_of() {
  is_pid "$1" || return 0
  status_path="$proc_root/$1/status"
  [ ! -L "$status_path" ] && [ -f "$status_path" ] || return 0
  [ "$(fstype_of "$status_path")" = "proc" ] || return 0
  TARGET_PID=$1 awk '
    /^Pid:[ \t]/ { pid = $2 }
    /^PPid:[ \t]/ { ppid = $2 }
    END {
      if (pid == ENVIRON["TARGET_PID"] && ppid ~ /^[0-9]+$/) {
        print ppid
      }
    }
  ' "$status_path" 2>/dev/null || true
}

started_by() {
  [ ! -L "$1" ] && [ -f "$1" ] || return 1
  [ -n "$3" ] || return 1
  found=$(cat "$1" 2>/dev/null) || return 1
  is_pid "$found" || return 1
  [ "$(parent_of "$found")" = "$2" ] || return 1
  [ "$(readlink "$proc_root/$found/exe" 2>/dev/null)" = "$3" ] || return 1
  printf '%s\n' "$found"
}

kept_processes() {
  keep=" 1 "
  pid=$self_pid
  while is_pid "$pid" && [ "$pid" != 1 ]; do
    case "$keep" in
    *" $pid "*) break ;;
    esac
    keep="$keep$pid "
    pid=$(parent_of "$pid")
  done
  if [ ! -L "$run_dir/dockerd-loop.pid" ] && [ -f "$run_dir/dockerd-loop.pid" ] &&
    loop=$(cat "$run_dir/dockerd-loop.pid" 2>/dev/null) &&
    is_pid "$loop" &&
    [ "$(parent_of "$loop")" = 1 ] &&
    [ ! -L "$proc_root/$loop/cmdline" ] && [ -f "$proc_root/$loop/cmdline" ] &&
    [ "$(fstype_of "$proc_root/$loop/cmdline")" = "proc" ] &&
    [ "$(tr '\0' ' ' <"$proc_root/$loop/cmdline" 2>/dev/null)" = "/bin/sh /entrypoint.sh " ] &&
    [ -n "$sh_bin" ] &&
    [ "$(readlink "$proc_root/$loop/exe" 2>/dev/null)" = "$sh_bin" ]; then
    keep="$keep$loop "
    if daemon=$(started_by "$run_dir/docker.pid" "$loop" "$dockerd_bin"); then
      keep="$keep$daemon "
      if containerd=$(started_by "$run_dir/docker/containerd/containerd.pid" "$daemon" "$containerd_bin"); then
        keep="$keep$containerd "
      fi
    fi
  fi
  printf '%s\n' "$keep"
}

classify_pid() {
  pid=$1
  proc_dir="$proc_root/$pid"
  status_file="$proc_dir/status"
  if [ ! -e "$proc_dir" ] && [ ! -L "$proc_dir" ]; then
    printf '%s\n' gone
    return 0
  fi
  if [ -L "$status_file" ] || [ ! -f "$status_file" ] || [ "$(fstype_of "$status_file")" != "proc" ]; then
    if [ ! -d "$proc_dir" ]; then
      printf '%s\n' gone
    else
      printf '%s\n' live
    fi
    return 0
  fi

  info=$(TARGET_PID=$pid awk '
    /^Pid:[ \t]/ { pid = $2 }
    /^PPid:[ \t]/ { ppid = $2 }
    /^Kthread:[ \t]/ { kthread = $2 }
    /^State:[ \t]/ { state = substr($2, 1, 1) }
    /^Threads:[ \t]/ { threads = $2 }
    END {
      if (pid != ENVIRON["TARGET_PID"]) {
        print "spoofed"
      } else if (pid == "2" || ppid == "2" || kthread == "1") {
        print "kthread"
      } else if (state == "Z" || state == "X") {
        if (threads != "" && (threads !~ /^[0-9]+$/ || (threads + 0) > 1)) {
          print "live"
        } else {
          print "maybe_zombie"
        }
      } else {
        print "live"
      }
    }
  ' "$status_file" 2>/dev/null || true)

  case "$info" in
  kthread)
    printf '%s\n' kthread
    return 0
    ;;
  maybe_zombie)
    task_dir="$proc_dir/task"
    if [ -L "$task_dir" ] || [ ! -d "$task_dir" ] || [ "$(fstype_of "$task_dir")" != "proc" ]; then
      if [ ! -d "$proc_dir" ]; then
        printf '%s\n' gone
      else
        printf '%s\n' live
      fi
      return 0
    fi
    seen_task=0
    for task_path in "$task_dir"/[0-9]*; do
      tid=${task_path#"$task_dir"/}
      is_pid "$tid" || continue
      seen_task=1
      tstatus="$task_path/status"
      if [ -L "$tstatus" ] || [ ! -f "$tstatus" ] || [ "$(fstype_of "$tstatus")" != "proc" ]; then
        if [ -d "$task_path" ]; then
          printf '%s\n' live
          return 0
        fi
        continue
      fi
      tstate=$(TARGET_TID=$tid TARGET_PID=$pid awk '
        /^Pid:[ \t]/ { pid = $2 }
        /^Tgid:[ \t]/ { tgid = $2 }
        /^State:[ \t]/ { state = substr($2, 1, 1) }
        END {
          if (pid == ENVIRON["TARGET_TID"] && tgid == ENVIRON["TARGET_PID"] && (state == "Z" || state == "X")) {
            print "dead"
          } else {
            print "live"
          }
        }
      ' "$tstatus" 2>/dev/null || true)
      if [ "$tstate" != "dead" ]; then
        if [ -d "$task_path" ]; then
          printf '%s\n' live
          return 0
        fi
      fi
    done
    if [ "$seen_task" = 1 ]; then
      printf '%s\n' zombie
    elif [ ! -d "$proc_dir" ]; then
      printf '%s\n' gone
    else
      printf '%s\n' live
    fi
    return 0
    ;;
  '')
    if [ ! -d "$proc_dir" ]; then
      printf '%s\n' gone
    else
      printf '%s\n' live
    fi
    return 0
    ;;
  *)
    printf '%s\n' live
    return 0
    ;;
  esac
}

pause_between_passes() {
  case "$sleep_sec" in
  0 | '' | 0.0) return 0 ;;
  esac
  sleep "$sleep_sec" 2>/dev/null || sleep 1
}

passes=0
while [ "$passes" -lt "$max_passes" ]; do
  passes=$((passes + 1))
  keep=$(kept_processes)
  survivors=0
  signaled=0
  for proc in "$proc_root"/[0-9]*; do
    pid=${proc#"$proc_root"/}
    is_pid "$pid" || continue
    case "$keep" in
    *" $pid "*) continue ;;
    esac
    kind=$(classify_pid "$pid")
    case "$kind" in
    kthread | zombie)
      continue
      ;;
    gone)
      survivors=1
      ;;
    *)
      survivors=1
      "$kill_cmd" -9 "$pid" >/dev/null 2>&1 || true
      signaled=1
      ;;
    esac
  done
  if [ "$survivors" = 0 ]; then
    exit 0
  fi
  if [ "$passes" -lt "$max_passes" ] && [ "$signaled" = 1 ]; then
    pause_between_passes
  fi
done

fail "leftover processes survived after $max_passes passes"
