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

if [ "$proc_dir" = "/" ] || [ "$fs_dir" = "$binfmt_dir" ] || [ "$sys_dir" = "$fs_dir" ] || [ "$proc_dir" = "$sys_dir" ]; then
  echo "clear-binfmt-misc: invalid binfmt_misc path $binfmt_dir" >&2
  exit 1
fi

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

check_mountinfo() {
  [ ! -L "$mountinfo" ] && [ -f "$mountinfo" ] && [ -r "$mountinfo" ] || fail "unreadable mountinfo $mountinfo"
  [ "$(fstype_of "$mountinfo")" = "proc" ] || fail "$mountinfo is not on procfs"
}

inspect_mountinfo() {
  TARGET_DIR=$binfmt_dir FS_DIR=$fs_dir SYS_DIR=$sys_dir PROC_DIR=$proc_dir MOUNTINFO_PATH=$mountinfo \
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
      function is_prefix(p, q) {
        return (p == "/" && substr(q, 1, 1) == "/") || index(q, p "/") == 1
      }
      function is_ancestor(anc, node,    cur, steps) {
        cur = node
        steps = 0
        while ((cur in mps) && steps <= nrec) {
          if (cur == anc) return 1
          if (cur == parents[cur]) break
          cur = parents[cur]
          steps++
        }
        return 0
      }
      function is_covered(node,    a, steps, j, id_j) {
        a = node
        steps = 0
        while ((a in mps) && steps <= nrec) {
          for (j = pos[a] + 1; j <= nrec; j++) {
            id_j = ids[j]
            if (!(id_j in unwanted)) continue
            if (is_ancestor(id_j, node)) continue
            if (mps[id_j] == mps[a] || is_prefix(mps[id_j], mps[a])) {
              return 1
            }
          }
          if (a == parents[a]) break
          a = parents[a]
          steps++
        }
        return 0
      }
      function propagate_unwanted(    i, id, cur, steps) {
        for (i = 1; i <= nrec; i++) {
          id = ids[i]
          if (id in unwanted) continue
          cur = parents[id]
          steps = 0
          while ((cur in mps) && steps <= nrec) {
            if (cur in unwanted) {
              unwanted[id] = 1
              break
            }
            if (cur == parents[cur]) break
            cur = parents[cur]
            steps++
          }
        }
      }
      BEGIN {
        target = ENVIRON["TARGET_DIR"]
        target_prefix = target "/"
        fs_dir = ENVIRON["FS_DIR"]
        sys_dir = ENVIRON["SYS_DIR"]
        proc_dir = ENVIRON["PROC_DIR"]
        mountinfo_path = ENVIRON["MOUNTINFO_PATH"]
        nrec = 0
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
        mp = unescape($5)
        fstype = $(sep + 1)
        if (id in mps) {
          bad = 1
          exit 2
        }
        nrec++
        ids[nrec] = id
        pos[id] = nrec
        parents[id] = parent
        roots[id] = root
        mps[id] = mp
        fstypes[id] = fstype
      }
      END {
        if (bad) {
          print "ERROR:malformed mountinfo"
          exit 0
        }

        # Mounts on proc_dir form a stack through their parent links: a mount
        # placed on proc_dir has the mount it covers there as its parent, in
        # whatever order mountinfo lists them. The one no other proc_dir mount
        # sits on is the top. A sandbox mounts its own procfs over the one of
        # the VM init, so the procfs processes see is the topmost full procfs
        # of that stack, not the first one listed: unmounting it would leave
        # every process with a /proc that does not list it.
        for (i = 1; i <= nrec; i++) {
          if (mps[ids[i]] == proc_dir) {
            at[ids[i]] = 1
          }
        }
        for (id in at) {
          if (parents[id] in at) {
            under[parents[id]] = 1
          }
        }
        top = ""
        tops = 0
        for (id in at) {
          if (!(id in under)) {
            top = id
            tops++
          }
        }
        if (tops != 1) {
          print "ERROR:procfs mount missing or replaced"
          exit 0
        }
        # Walk down from the top to the first full procfs: mounts above it
        # are removed; mounts below it, and everything under them, are
        # covered and out of reach, so they are left out.
        base_proc_id = ""
        cur = top
        steps = 0
        while ((cur in at) && steps <= nrec) {
          if (fstypes[cur] == "proc" && roots[cur] == "/") {
            base_proc_id = cur
            break
          }
          above[cur] = 1
          cur = parents[cur]
          steps++
        }
        if (base_proc_id == "") {
          print "ERROR:procfs mount missing or replaced"
          exit 0
        }
        for (id in at) {
          if (id != base_proc_id && !(id in above)) {
            hidden[id] = 1
          }
        }
        # A mount is hidden when its parent is, except the stack from the
        # base procfs up. Repeat until stable: mountinfo is not always in order.
        changed = 1
        while (changed) {
          changed = 0
          for (i = 1; i <= nrec; i++) {
            id = ids[i]
            if ((id in hidden) || id == base_proc_id || (id in above)) continue
            if (parents[id] in hidden) {
              hidden[id] = 1
              changed = 1
            }
          }
        }
        kept = 0
        for (i = 1; i <= nrec; i++) {
          id = ids[i]
          if (id in hidden) continue
          kept++
          ids[kept] = id
          pos[id] = kept
        }
        nrec = kept

        for (i = 1; i <= nrec; i++) {
          id = ids[i]
          mp = mps[id]
          if (id in above) {
            unwanted[id] = 1
          } else if (mp == sys_dir || mp == fs_dir || index(mp, target_prefix) == 1) {
            unwanted[id] = 1
          }
        }

        propagate_unwanted()

        kept_binfmt_id = ""
        kept_binfmt = 0
        first_target_seen = 0
        for (i = 1; i <= nrec; i++) {
          id = ids[i]
          if (mps[id] == target) {
            if (!first_target_seen) {
              first_target_seen = 1
              if (!(id in unwanted) && fstypes[id] == "binfmt_misc" && roots[id] == "/" && parents[id] == base_proc_id) {
                kept_binfmt_id = id
                kept_binfmt = 1
              } else {
                unwanted[id] = 1
              }
            } else {
              unwanted[id] = 1
            }
          }
        }

        propagate_unwanted()

        unwanted_count = 0
        for (i = 1; i <= nrec; i++) {
          id = ids[i]
          if (id in unwanted) {
            unwanted_count++
            if (parents[id] in unwanted) {
              has_unwanted_child[parents[id]] = 1
            }
          }
        }

        if (unwanted_count == 0) {
          print "DONE:" kept_binfmt ":1"
          exit 0
        }

        pick = ""
        for (i = 1; i <= nrec; i++) {
          id = ids[i]
          if ((id in unwanted) && !(id in has_unwanted_child) && !is_covered(id)) {
            pick = id
          }
        }
        if (pick == "") {
          for (i = 1; i <= nrec; i++) {
            id = ids[i]
            if ((id in unwanted) && !(id in has_unwanted_child)) {
              pick = id
            }
          }
        }
        if (pick == "") {
          print "ERROR:cyclic mountinfo"
          exit 0
        }

        relevant_count = unwanted_count + 1 + kept_binfmt
        needs_recursive_for_mountinfo = ((parents[pick] in unwanted) && (mps[pick] == mountinfo_path || is_prefix(mps[pick], mountinfo_path)))

        if (index(mps[pick], "\n") == 0 && !needs_recursive_for_mountinfo) {
          print "UNMOUNT:" relevant_count ":" mps[pick]
        } else {
          cur = pick
          if (index(mps[cur], "\n") > 0) {
            cur = parents[cur]
            steps = 0
            while ((cur in mps) && index(mps[cur], "\n") > 0 && steps <= nrec) {
              if (cur == parents[cur]) break
              cur = parents[cur]
              steps++
            }
          } else {
            steps = 0
            while ((parents[cur] in unwanted) && steps <= nrec) {
              if (cur == parents[cur]) break
              cur = parents[cur]
              steps++
            }
          }
          if ((cur in mps) && ((cur in unwanted) || cur == kept_binfmt_id) && index(mps[cur], "\n") == 0) {
            print "RECURSIVE:" relevant_count ":" mps[cur]
          } else {
            print "ERROR:unmountable mountpoint"
          }
        }
      }
    ' "$mountinfo"
}

passes=0
prev_relevant=0
while :; do
  check_mountinfo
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
    relevant_count=${rest%%:*}
    target=${rest#*:}
    passes=$((passes + 1))
    if [ "$passes" -gt 64 ]; then
      fail "too many mounts covering $binfmt_dir"
    fi
    if [ "$prev_relevant" -gt 0 ] && [ "$relevant_count" -ge "$prev_relevant" ]; then
      fail "unmount did not clear mount at $target"
    fi
    prev_relevant=$relevant_count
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
[ ! -L "$proc_dir" ] && [ -d "$proc_dir" ] || fail "$proc_dir is not a directory"
[ "$(fstype_of "$proc_dir")" = "proc" ] || fail "$proc_dir is not procfs"

if [ "$binfmt_count" = 0 ]; then
  [ ! -L "$binfmt_dir" ] && [ -d "$binfmt_dir" ] || fail "$binfmt_dir is not a directory"
  "$mount_cmd" -t binfmt_misc binfmt_misc "$binfmt_dir" >/dev/null 2>&1 || fail "failed to mount binfmt_misc at $binfmt_dir"
  check_mountinfo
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
