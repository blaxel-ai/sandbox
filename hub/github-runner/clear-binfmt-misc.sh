#!/bin/sh
set -eu

unset IFS

if [ "$#" -eq 0 ]; then
  PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
  export PATH
fi

binfmt_dir=${1:-/proc/sys/fs/binfmt_misc}
mountinfo=${2:-/proc/self/mountinfo}
umount_cmd=${3:-umount}
mount_cmd=${4:-mount}
statfs_cmd=${5:-}

binfmt_dir=${binfmt_dir%/}
if [ -z "$binfmt_dir" ]; then
  echo "clear-binfmt-misc: empty binfmt_misc path" >&2
  exit 1
fi

fs_dir=${binfmt_dir%/*}
sys_dir=${fs_dir%/*}
proc_dir=${sys_dir%/*}
[ -n "$proc_dir" ] || proc_dir=/

fail() {
  printf 'clear-binfmt-misc: %s\n' "$1" >&2
  exit 1
}

fstype_of() {
  if [ -n "$statfs_cmd" ]; then
    "$statfs_cmd" "$1" 2>/dev/null
  else
    stat -f -c %T -- "$1" 2>/dev/null
  fi
}

inspect_mountinfo() {
  TARGET_DIR=$binfmt_dir FS_DIR=$fs_dir SYS_DIR=$sys_dir PROC_DIR=$proc_dir \
    awk '
      function unescape(s,    out, i, n, seq) {
        out = ""
        n = length(s)
        i = 1
        while (i <= n) {
          if (substr(s, i, 1) == "\\" && i + 3 <= n) {
            seq = substr(s, i, 4)
            if (seq == "\\040") { out = out " "; i += 4; continue }
            if (seq == "\\011") { out = out "\t"; i += 4; continue }
            if (seq == "\\012") { out = out "\n"; i += 4; continue }
            if (seq == "\\134") { out = out "\\"; i += 4; continue }
          }
          out = out substr(s, i, 1)
          i++
        }
        return out
      }
      BEGIN {
        target = ENVIRON["TARGET_DIR"]
        target_prefix = target "/"
        fs_dir = ENVIRON["FS_DIR"]
        sys_dir = ENVIRON["SYS_DIR"]
        proc_dir = ENVIRON["PROC_DIR"]
        proc_fstype = ""
        kept_binfmt = 0
        unwanted_count = 0
        last_id = ""
        bad = 0
      }
      {
        if (NF < 8) {
          bad = 1
          exit 2
        }
        sep = 0
        for (i = 7; i <= NF; i++) {
          if ($i == "-") {
            sep = i
            break
          }
        }
        if (sep == 0 || sep + 1 > NF) {
          bad = 1
          exit 2
        }
        id = $1
        parent = $2
        root = $4
        raw_mp = $5
        mp = unescape(raw_mp)
        fstype = $(sep + 1)
        mps[id] = mp
        parents[id] = parent
        if (mp == proc_dir) {
          proc_fstype = fstype
        }
        is_unwanted = 0
        if (parent in unwanted) {
          is_unwanted = 1
        } else if (mp == sys_dir || mp == fs_dir) {
          is_unwanted = 1
        } else if (index(mp, target_prefix) == 1) {
          is_unwanted = 1
        } else if (mp == target) {
          if (fstype == "binfmt_misc" && root == "/" && kept_binfmt == 0) {
            kept_binfmt = 1
          } else {
            is_unwanted = 1
          }
        }
        if (is_unwanted) {
          unwanted[id] = 1
          unwanted_count++
          last_id = id
        }
      }
      END {
        if (bad) {
          print "ERROR:malformed mountinfo"
          exit 0
        }
        if (proc_fstype != "proc") {
          print "ERROR:procfs mount missing or replaced"
          exit 0
        }
        proc_ok = 1
        if (unwanted_count > 0) {
          if (index(mps[last_id], "\n") == 0) {
            print "UNMOUNT:" unwanted_count ":" mps[last_id]
          } else {
            cur = parents[last_id]
            while (cur in mps && index(mps[cur], "\n") > 0) {
              cur = parents[cur]
            }
            if (cur in mps && ((cur in unwanted) || mps[cur] == target) && index(mps[cur], "\n") == 0) {
              print "RECURSIVE:" unwanted_count ":" mps[cur]
            } else {
              print "ERROR:unmountable newline mountpoint"
            }
          }
        } else {
          print "DONE:" kept_binfmt ":" proc_ok
        }
      }
    ' "$mountinfo"
}

[ ! -L "$mountinfo" ] && [ -f "$mountinfo" ] && [ -r "$mountinfo" ] || fail "unreadable mountinfo $mountinfo"
[ "$(fstype_of "$proc_dir")" = "proc" ] || fail "$proc_dir is not procfs"
[ "$(fstype_of "$mountinfo")" = "proc" ] || fail "$mountinfo is not on procfs"

passes=0
prev_unwanted=0
while :; do
  result=$(inspect_mountinfo) || fail "failed to parse $mountinfo"
  action=${result%%:*}
  rest=${result#*:}
  case "$action" in
  DONE)
    binfmt_count=${rest%%:*}
    proc_ok=${rest#*:}
    break
    ;;
  UNMOUNT | RECURSIVE)
    unwanted_count=${rest%%:*}
    target=${rest#*:}
    passes=$((passes + 1))
    if [ "$passes" -gt 64 ]; then
      fail "too many mounts covering $binfmt_dir"
    fi
    if [ "$prev_unwanted" -gt 0 ] && [ "$unwanted_count" -ge "$prev_unwanted" ]; then
      fail "unmount did not clear mount at $target"
    fi
    prev_unwanted=$unwanted_count
    if [ "$action" = "RECURSIVE" ]; then
      "$umount_cmd" -R -- "$target" >/dev/null 2>&1 || fail "failed recursive unmount of $target"
    else
      "$umount_cmd" -- "$target" >/dev/null 2>&1 || fail "failed to unmount $target"
    fi
    ;;
  ERROR)
    fail "$rest"
    ;;
  *)
    fail "unexpected mountinfo inspection result"
    ;;
  esac
done

[ "$proc_ok" = 1 ] || fail "$proc_dir is not mounted as proc in $mountinfo"

if [ "$binfmt_count" = 0 ]; then
  [ ! -L "$binfmt_dir" ] && [ -d "$binfmt_dir" ] || fail "$binfmt_dir is not a directory"
  "$mount_cmd" -t binfmt_misc binfmt_misc "$binfmt_dir" >/dev/null 2>&1 || fail "failed to mount binfmt_misc at $binfmt_dir"
  result=$(inspect_mountinfo) || fail "failed to re-parse $mountinfo after mount"
  case "$result" in
  DONE:1:1) ;;
  *) fail "binfmt_misc mount verification failed after mount ($result)" ;;
  esac
elif [ "$binfmt_count" != 1 ]; then
  fail "expected 1 binfmt_misc mount at $binfmt_dir, found $binfmt_count"
fi

binfmt_status="$binfmt_dir/status"
binfmt_register="$binfmt_dir/register"

[ ! -L "$binfmt_dir" ] && [ -d "$binfmt_dir" ] || fail "$binfmt_dir is not a directory"
[ ! -L "$binfmt_status" ] && [ -f "$binfmt_status" ] || fail "$binfmt_status is not a regular file"
[ ! -L "$binfmt_register" ] && [ -f "$binfmt_register" ] || fail "$binfmt_register is not a regular file"

[ "$(fstype_of "$binfmt_dir")" = "binfmt_misc" ] || fail "$binfmt_dir filesystem type is not binfmt_misc"
[ "$(fstype_of "$binfmt_status")" = "binfmt_misc" ] || fail "$binfmt_status filesystem type is not binfmt_misc"
[ "$(fstype_of "$binfmt_register")" = "binfmt_misc" ] || fail "$binfmt_register filesystem type is not binfmt_misc"

if ! { printf '%s\n' -1 >"$binfmt_status"; } 2>/dev/null; then
  fail "failed to write -1 to $binfmt_status"
fi

seen_register=0
seen_status=0
for entry in "$binfmt_dir"/* "$binfmt_dir"/.*; do
  name=${entry#"$binfmt_dir"/}
  case "$name" in
  '*' | '.*')
    if [ -e "$entry" ] || [ -L "$entry" ]; then
      fail "unexpected entry left in $binfmt_dir: $name"
    fi
    ;;
  '.' | '..')
    ;;
  register)
    [ ! -L "$entry" ] && [ -f "$entry" ] || fail "invalid register entry in $binfmt_dir"
    seen_register=1
    ;;
  status)
    [ ! -L "$entry" ] && [ -f "$entry" ] || fail "invalid status entry in $binfmt_dir"
    seen_status=1
    ;;
  *)
    fail "unexpected entry left in $binfmt_dir: $name"
    ;;
  esac
done

if [ "$seen_register" != 1 ] || [ "$seen_status" != 1 ]; then
  fail "$binfmt_dir is missing register or status"
fi
