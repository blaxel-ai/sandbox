#!/bin/sh
set -eu

runner_dir=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
hub_dir=$(CDPATH='' cd -- "$runner_dir/.." && pwd)
clear_binfmt="$runner_dir/clear-binfmt-misc.sh"
stop_procs="$runner_dir/stop-job-processes.sh"
start_runner="$runner_dir/start-runner.sh"
job_started="$runner_dir/job-started.sh"
runner_entrypoint="$runner_dir/entrypoint.sh"
runner_dockerfile="$runner_dir/Dockerfile"
docker_entrypoint="$hub_dir/docker-in-sandbox/entrypoint.sh"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

escape_mountinfo() {
  printf '%s' "$1" | awk '
    {
      out = ""
      n = length($0)
      for (i = 1; i <= n; i++) {
        c = substr($0, i, 1)
        if (c == "\\") out = out "\\134"
        else if (c == " ") out = out "\\040"
        else if (c == "\t") out = out "\\011"
        else out = out c
      }
      printf "%s", out
    }
  '
}

make_fixture() {
  case_dir="$tmp/$1"
  rm -rf "$case_dir"
  mkdir -p "$case_dir/proc/sys/fs/binfmt_misc" "$case_dir/bin"
  : >"$case_dir/proc/sys/fs/binfmt_misc/register"
  printf '%s\n' enabled >"$case_dir/proc/sys/fs/binfmt_misc/status"
  : >"$case_dir/umount.log"
  : >"$case_dir/mount.log"

  proc_esc=$(escape_mountinfo "$case_dir/proc")
  binfmt_esc=$(escape_mountinfo "$case_dir/proc/sys/fs/binfmt_misc")
  cat >"$case_dir/mountinfo" <<EOF
20 1 0:21 / $proc_esc rw,nosuid,nodev,noexec,relatime - proc proc rw
50 20 0:38 / $binfmt_esc rw,relatime shared:1 - binfmt_misc binfmt_misc rw
EOF

  cat >"$case_dir/bin/statfs" <<EOF
#!/bin/sh
set -eu
case "\$1" in
"$case_dir/mountinfo")
  if [ -f "$case_dir/override.mountinfo.fstype" ]; then
    cat "$case_dir/override.mountinfo.fstype"
  else
    printf '%s\n' proc
  fi
  ;;
"$case_dir/proc")
  if [ -f "$case_dir/override.proc.fstype" ]; then
    cat "$case_dir/override.proc.fstype"
  else
    TARGET="$case_dir/proc" awk '
      function unescape(s,    out, i, n, seq) {
        out = ""
        n = length(s)
        i = 1
        while (i <= n) {
          if (substr(s, i, 1) == "\\\\" && i + 3 <= n) {
            seq = substr(s, i, 4)
            if (seq == "\\\\040") { out = out " "; i += 4; continue }
            if (seq == "\\\\011") { out = out "\t"; i += 4; continue }
            if (seq == "\\\\012") { out = out "\n"; i += 4; continue }
            if (seq == "\\\\134") { out = out "\\\\"; i += 4; continue }
          }
          out = out substr(s, i, 1)
          i++
        }
        return out
      }
      {
        sep = 0
        for (i = 7; i <= NF; i++) {
          if (\$i == "-") { sep = i; break }
        }
        if (sep > 0 && unescape(\$5) == ENVIRON["TARGET"]) {
          found = \$(sep + 1)
        }
      }
      END {
        if (found != "") print found
        else print "proc"
      }
    ' "$case_dir/mountinfo"
  fi
  ;;
"$case_dir/proc/sys/fs/binfmt_misc" | "$case_dir/proc/sys/fs/binfmt_misc/"*)
  if [ -f "$case_dir/override.fstype" ]; then
    cat "$case_dir/override.fstype"
  else
    printf '%s\n' binfmt_misc
  fi
  ;;
*)
  printf '%s\n' tmpfs
  ;;
esac
EOF

  cat >"$case_dir/bin/umount" <<EOF
#!/bin/sh
set -eu
recursive=0
if [ "\${1:-}" = "-R" ]; then
  recursive=1
  shift
fi
if [ "\${1:-}" = "--" ]; then
  shift
fi
target=\$1
printf '%s:%s\n' "\$recursive" "\$target" >>"$case_dir/umount.log"
if [ -f "$case_dir/umount.fail" ]; then
  exit 1
fi
if [ -f "$case_dir/umount.noop" ]; then
  exit 0
fi
pop_first=0
if [ -f "$case_dir/umount.pop_first" ]; then
  pop_first=1
fi
TARGET=\$target REC=\$recursive POP_FIRST=\$pop_first awk '
  function unescape(s,    out, i, n, seq) {
    out = ""
    n = length(s)
    i = 1
    while (i <= n) {
      if (substr(s, i, 1) == "\\\\" && i + 3 <= n) {
        seq = substr(s, i, 4)
        if (seq == "\\\\040") { out = out " "; i += 4; continue }
        if (seq == "\\\\011") { out = out "\t"; i += 4; continue }
        if (seq == "\\\\012") { out = out "\n"; i += 4; continue }
        if (seq == "\\\\134") { out = out "\\\\"; i += 4; continue }
      }
      out = out substr(s, i, 1)
      i++
    }
    return out
  }
  BEGIN {
    target = ENVIRON["TARGET"]
    rec = ENVIRON["REC"] + 0
    pop_first = ENVIRON["POP_FIRST"] + 0
    count = 0
  }
  {
    count++
    lines[count] = \$0
    ids[count] = \$1
    parents[\$1] = \$2
    mps[count] = unescape(\$5)
  }
  END {
    drop = 0
    if (pop_first == 1 && rec == 0) {
      for (i = 1; i <= count; i++) {
        if (mps[i] == target) {
          drop = i
          break
        }
      }
    } else {
      for (i = count; i >= 1; i--) {
        if (mps[i] == target) {
          drop = i
          break
        }
      }
    }
    if (drop == 0) {
      exit 3
    }
    if (rec == 0) {
      for (i = 1; i <= count; i++) {
        if (i != drop) print lines[i]
      }
    } else {
      rm_id[ids[drop]] = 1
      changed = 1
      while (changed) {
        changed = 0
        for (i = 1; i <= count; i++) {
          id = ids[i]
          if (!(id in rm_id) && (parents[id] in rm_id)) {
            rm_id[id] = 1
            changed = 1
          }
        }
      }
      for (i = 1; i <= count; i++) {
        if (!(ids[i] in rm_id)) print lines[i]
      }
    }
  }
' "$case_dir/mountinfo" >"$case_dir/mountinfo.next"
mv "$case_dir/mountinfo.next" "$case_dir/mountinfo"
EOF

  cat >"$case_dir/bin/mount" <<EOF
#!/bin/sh
set -eu
printf '%s\n' "\$*" >>"$case_dir/mount.log"
if [ -f "$case_dir/mount.fail" ]; then
  exit 1
fi
if [ "\$#" -ne 4 ] || [ "\$1" != "-t" ] || [ "\$2" != "binfmt_misc" ]; then
  exit 2
fi
mp_esc=\$(printf '%s' "\$4" | awk '
  {
    out = ""
    n = length(\$0)
    for (i = 1; i <= n; i++) {
      c = substr(\$0, i, 1)
      if (c == "\\\\") out = out "\\\\134"
      else if (c == " ") out = out "\\\\040"
      else if (c == "\t") out = out "\\\\011"
      else out = out c
    }
    printf "%s", out
  }
')
next_id=\$(awk 'BEGIN { max = 100 } { if ((\$1 + 0) > max) max = \$1 + 0 } END { print max + 1 }' "$case_dir/mountinfo")
# Like the kernel: the new mount sits on the topmost mount of /proc.
parent_id=\$(awk -v mp="\${mp_esc%/sys/fs/binfmt_misc}" '\$5 == mp { p = \$1 } END { print (p == "" ? 20 : p) }' "$case_dir/mountinfo")
printf '%s %s 0:38 / %s rw,relatime - binfmt_misc binfmt_misc rw\n' "\$next_id" "\$parent_id" "\$mp_esc" >>"$case_dir/mountinfo"
EOF

  chmod +x "$case_dir/bin/statfs" "$case_dir/bin/umount" "$case_dir/bin/mount"
}

run_clear_expect_ok() {
  case_dir="$tmp/$1"
  if ! "$clear_binfmt" \
    "$case_dir/proc/sys/fs/binfmt_misc" \
    "$case_dir/mountinfo" \
    "$case_dir/bin/umount" \
    "$case_dir/bin/mount" \
    "$case_dir/bin/statfs" >"$case_dir/out" 2>"$case_dir/err"; then
    fail "$1: expected success, got stderr: $(cat "$case_dir/err")"
  fi
  if [ -s "$case_dir/out" ]; then
    fail "$1: unexpected stdout: $(cat "$case_dir/out")"
  fi
  if [ -s "$case_dir/err" ]; then
    fail "$1: unexpected stderr: $(cat "$case_dir/err")"
  fi
}

run_clear_expect_fail() {
  case_dir="$tmp/$1"
  if "$clear_binfmt" \
    "$case_dir/proc/sys/fs/binfmt_misc" \
    "$case_dir/mountinfo" \
    "$case_dir/bin/umount" \
    "$case_dir/bin/mount" \
    "$case_dir/bin/statfs" >"$case_dir/out" 2>"$case_dir/err"; then
    fail "$1: expected failure, but succeeded"
  fi
  if [ ! -s "$case_dir/err" ]; then
    fail "$1: expected error message on stderr"
  fi
}

make_fixture clean
run_clear_expect_ok clean
[ "$(cat "$tmp/clean/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "clean: expected -1 in status"
[ ! -s "$tmp/clean/umount.log" ] || fail "clean: unexpected umount call"
[ ! -s "$tmp/clean/mount.log" ] || fail "clean: unexpected mount call"

make_fixture "path with spaces"
run_clear_expect_ok "path with spaces"
[ "$(cat "$tmp/path with spaces/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "spaces: expected -1 in status"

make_fixture ifs_poisoned
if ! env IFS=: "$clear_binfmt" \
  "$tmp/ifs_poisoned/proc/sys/fs/binfmt_misc" \
  "$tmp/ifs_poisoned/mountinfo" \
  "$tmp/ifs_poisoned/bin/umount" \
  "$tmp/ifs_poisoned/bin/mount" \
  "$tmp/ifs_poisoned/bin/statfs" >"$tmp/ifs_poisoned/out" 2>"$tmp/ifs_poisoned/err"; then
  fail "ifs_poisoned: expected success under IFS=:, stderr: $(cat "$tmp/ifs_poisoned/err")"
fi
[ "$(cat "$tmp/ifs_poisoned/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "ifs_poisoned: expected -1 in status"

make_fixture decoy_status_bind
binfmt_esc=$(escape_mountinfo "$tmp/decoy_status_bind/proc/sys/fs/binfmt_misc")
printf '51 50 0:99 /decoy %s/status rw - tmpfs tmpfs rw\n' "$binfmt_esc" >>"$tmp/decoy_status_bind/mountinfo"
run_clear_expect_ok decoy_status_bind
[ "$(cat "$tmp/decoy_status_bind/umount.log")" = "0:$tmp/decoy_status_bind/proc/sys/fs/binfmt_misc/status" ] || fail "decoy_status_bind: wrong umount log: $(cat "$tmp/decoy_status_bind/umount.log")"
[ "$(cat "$tmp/decoy_status_bind/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "decoy_status_bind: expected -1 in status"

make_fixture decoy_dir_overmount
binfmt_esc=$(escape_mountinfo "$tmp/decoy_dir_overmount/proc/sys/fs/binfmt_misc")
printf '51 50 0:99 / %s rw - tmpfs tmpfs rw\n' "$binfmt_esc" >>"$tmp/decoy_dir_overmount/mountinfo"
run_clear_expect_ok decoy_dir_overmount
[ "$(cat "$tmp/decoy_dir_overmount/umount.log")" = "0:$tmp/decoy_dir_overmount/proc/sys/fs/binfmt_misc" ] || fail "decoy_dir_overmount: wrong umount log"
[ "$(cat "$tmp/decoy_dir_overmount/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "decoy_dir_overmount: expected -1"

make_fixture stacked_overmounts
binfmt_esc=$(escape_mountinfo "$tmp/stacked_overmounts/proc/sys/fs/binfmt_misc")
cat >>"$tmp/stacked_overmounts/mountinfo" <<EOF
51 50 0:98 /decoy $binfmt_esc/status rw - ext4 /dev/vda rw
52 50 0:99 / $binfmt_esc rw - tmpfs tmpfs rw
53 52 0:97 /child $binfmt_esc/status rw - tmpfs tmpfs rw
EOF
run_clear_expect_ok stacked_overmounts
expected_stacked=$(printf '0:%s/status\n0:%s\n0:%s/status' \
  "$tmp/stacked_overmounts/proc/sys/fs/binfmt_misc" \
  "$tmp/stacked_overmounts/proc/sys/fs/binfmt_misc" \
  "$tmp/stacked_overmounts/proc/sys/fs/binfmt_misc")
[ "$(cat "$tmp/stacked_overmounts/umount.log")" = "$expected_stacked" ] || fail "stacked_overmounts: wrong order: $(cat "$tmp/stacked_overmounts/umount.log")"

make_fixture ancestor_overmount
sys_esc=$(escape_mountinfo "$tmp/ancestor_overmount/proc/sys")
fs_esc=$(escape_mountinfo "$tmp/ancestor_overmount/proc/sys/fs")
cat >>"$tmp/ancestor_overmount/mountinfo" <<EOF
60 20 0:99 / $sys_esc rw - tmpfs tmpfs rw
61 60 0:98 / $sys_esc/other rw - tmpfs tmpfs rw
62 60 0:97 / $fs_esc rw - tmpfs tmpfs rw
EOF
run_clear_expect_ok ancestor_overmount
expected_anc=$(printf '0:%s\n0:%s/other\n0:%s' \
  "$tmp/ancestor_overmount/proc/sys/fs" \
  "$tmp/ancestor_overmount/proc/sys" \
  "$tmp/ancestor_overmount/proc/sys")
[ "$(cat "$tmp/ancestor_overmount/umount.log")" = "$expected_anc" ] || fail "ancestor_overmount: wrong order: $(cat "$tmp/ancestor_overmount/umount.log")"

make_fixture proc_tmpfs_overmount
proc_esc=$(escape_mountinfo "$tmp/proc_tmpfs_overmount/proc")
printf '60 20 0:99 / %s rw - tmpfs tmpfs rw\n' "$proc_esc" >>"$tmp/proc_tmpfs_overmount/mountinfo"
run_clear_expect_ok proc_tmpfs_overmount
[ "$(cat "$tmp/proc_tmpfs_overmount/umount.log")" = "0:$tmp/proc_tmpfs_overmount/proc" ] || fail "proc_tmpfs_overmount: wrong umount log: $(cat "$tmp/proc_tmpfs_overmount/umount.log")"
[ ! -s "$tmp/proc_tmpfs_overmount/mount.log" ] || fail "proc_tmpfs_overmount: unexpected mount call"
[ "$(cat "$tmp/proc_tmpfs_overmount/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "proc_tmpfs_overmount: expected -1"

make_fixture proc_proc_overmount_with_child
proc_esc=$(escape_mountinfo "$tmp/proc_proc_overmount_with_child/proc")
binfmt_esc=$(escape_mountinfo "$tmp/proc_proc_overmount_with_child/proc/sys/fs/binfmt_misc")
cat >>"$tmp/proc_proc_overmount_with_child/mountinfo" <<EOF
60 20 0:21 / $proc_esc rw - proc proc rw
61 60 0:38 / $binfmt_esc rw - binfmt_misc binfmt_misc rw
EOF
# A sandbox mounts its own procfs over the one of the VM init: the topmost
# procfs is the one its processes see, and unmounting it would leave a /proc
# from another PID namespace. It is kept with its binfmt_misc.
run_clear_expect_ok proc_proc_overmount_with_child
[ ! -s "$tmp/proc_proc_overmount_with_child/umount.log" ] || fail "proc_proc_overmount_with_child: the visible procfs was unmounted: $(cat "$tmp/proc_proc_overmount_with_child/umount.log")"
[ ! -s "$tmp/proc_proc_overmount_with_child/mount.log" ] || fail "proc_proc_overmount_with_child: unexpected mount call"
[ "$(cat "$tmp/proc_proc_overmount_with_child/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "proc_proc_overmount_with_child: expected -1"

# The stack comes from the parent links, not the order mountinfo lists the
# mounts in: the sandbox procfs is kept even when it is listed first.
make_fixture proc_stack_listed_out_of_order
proc_esc=$(escape_mountinfo "$tmp/proc_stack_listed_out_of_order/proc")
binfmt_esc=$(escape_mountinfo "$tmp/proc_stack_listed_out_of_order/proc/sys/fs/binfmt_misc")
cat >"$tmp/proc_stack_listed_out_of_order/mountinfo" <<EOF
60 20 0:22 / $proc_esc rw - proc proc rw
61 60 0:38 / $binfmt_esc rw - binfmt_misc binfmt_misc rw
20 1 0:21 / $proc_esc rw - proc proc rw
EOF
run_clear_expect_ok proc_stack_listed_out_of_order
[ ! -s "$tmp/proc_stack_listed_out_of_order/umount.log" ] || fail "proc_stack_listed_out_of_order: the visible procfs was unmounted: $(cat "$tmp/proc_stack_listed_out_of_order/umount.log")"
[ ! -s "$tmp/proc_stack_listed_out_of_order/mount.log" ] || fail "proc_stack_listed_out_of_order: unexpected mount call"

make_fixture proc_overmount_hiding_decoy
proc_esc=$(escape_mountinfo "$tmp/proc_overmount_hiding_decoy/proc")
binfmt_esc=$(escape_mountinfo "$tmp/proc_overmount_hiding_decoy/proc/sys/fs/binfmt_misc")
cat >>"$tmp/proc_overmount_hiding_decoy/mountinfo" <<EOF
51 50 0:98 /decoy $binfmt_esc/status rw - tmpfs tmpfs rw
60 20 0:21 / $proc_esc rw - proc proc rw
EOF
# The decoy sits under the covered procfs, out of reach: it is left alone and
# a binfmt_misc is mounted on the topmost procfs, the one processes see.
run_clear_expect_ok proc_overmount_hiding_decoy
[ ! -s "$tmp/proc_overmount_hiding_decoy/umount.log" ] || fail "proc_overmount_hiding_decoy: the visible procfs was unmounted: $(cat "$tmp/proc_overmount_hiding_decoy/umount.log")"
[ "$(cat "$tmp/proc_overmount_hiding_decoy/mount.log")" = "-t binfmt_misc binfmt_misc $tmp/proc_overmount_hiding_decoy/proc/sys/fs/binfmt_misc" ] || fail "proc_overmount_hiding_decoy: expected a binfmt_misc on the topmost procfs"
[ "$(cat "$tmp/proc_overmount_hiding_decoy/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "proc_overmount_hiding_decoy: expected -1"

make_fixture decoy_under_binfmt_same_parent
proc_esc=$(escape_mountinfo "$tmp/decoy_under_binfmt_same_parent/proc")
binfmt_esc=$(escape_mountinfo "$tmp/decoy_under_binfmt_same_parent/proc/sys/fs/binfmt_misc")
cat >"$tmp/decoy_under_binfmt_same_parent/mountinfo" <<EOF
20 1 0:21 / $proc_esc rw - proc proc rw
50 20 0:99 / $binfmt_esc rw - tmpfs tmpfs rw
51 20 0:38 / $binfmt_esc rw - binfmt_misc binfmt_misc rw
EOF
run_clear_expect_ok decoy_under_binfmt_same_parent
expected_under=$(printf '0:%s\n0:%s' \
  "$tmp/decoy_under_binfmt_same_parent/proc/sys/fs/binfmt_misc" \
  "$tmp/decoy_under_binfmt_same_parent/proc/sys/fs/binfmt_misc")
[ "$(cat "$tmp/decoy_under_binfmt_same_parent/umount.log")" = "$expected_under" ] || fail "decoy_under_binfmt_same_parent: wrong umount log: $(cat "$tmp/decoy_under_binfmt_same_parent/umount.log")"
[ "$(cat "$tmp/decoy_under_binfmt_same_parent/mount.log")" = "-t binfmt_misc binfmt_misc $tmp/decoy_under_binfmt_same_parent/proc/sys/fs/binfmt_misc" ] || fail "decoy_under_binfmt_same_parent: expected remount"
[ "$(cat "$tmp/decoy_under_binfmt_same_parent/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "decoy_under_binfmt_same_parent: expected -1"

make_fixture decoy_under_binfmt_stacked_with_hidden_child
proc_esc=$(escape_mountinfo "$tmp/decoy_under_binfmt_stacked_with_hidden_child/proc")
binfmt_esc=$(escape_mountinfo "$tmp/decoy_under_binfmt_stacked_with_hidden_child/proc/sys/fs/binfmt_misc")
cat >"$tmp/decoy_under_binfmt_stacked_with_hidden_child/mountinfo" <<EOF
20 1 0:21 / $proc_esc rw - proc proc rw
50 20 0:99 / $binfmt_esc rw - tmpfs tmpfs rw
60 20 0:38 / $binfmt_esc rw - binfmt_misc binfmt_misc rw
51 50 0:97 / $binfmt_esc/status rw - tmpfs tmpfs rw
EOF
run_clear_expect_ok decoy_under_binfmt_stacked_with_hidden_child
expected_hidden_child=$(printf '0:%s\n0:%s/status\n0:%s' \
  "$tmp/decoy_under_binfmt_stacked_with_hidden_child/proc/sys/fs/binfmt_misc" \
  "$tmp/decoy_under_binfmt_stacked_with_hidden_child/proc/sys/fs/binfmt_misc" \
  "$tmp/decoy_under_binfmt_stacked_with_hidden_child/proc/sys/fs/binfmt_misc")
[ "$(cat "$tmp/decoy_under_binfmt_stacked_with_hidden_child/umount.log")" = "$expected_hidden_child" ] || fail "decoy_under_binfmt_stacked_with_hidden_child: wrong order: $(cat "$tmp/decoy_under_binfmt_stacked_with_hidden_child/umount.log")"
[ "$(cat "$tmp/decoy_under_binfmt_stacked_with_hidden_child/mount.log")" = "-t binfmt_misc binfmt_misc $tmp/decoy_under_binfmt_stacked_with_hidden_child/proc/sys/fs/binfmt_misc" ] || fail "decoy_under_binfmt_stacked_with_hidden_child: expected remount"

make_fixture out_of_order_kept_popped_first
binfmt_esc=$(escape_mountinfo "$tmp/out_of_order_kept_popped_first/proc/sys/fs/binfmt_misc")
printf '51 20 0:99 / %s rw - tmpfs tmpfs rw\n' "$binfmt_esc" >>"$tmp/out_of_order_kept_popped_first/mountinfo"
: >"$tmp/out_of_order_kept_popped_first/umount.pop_first"
run_clear_expect_ok out_of_order_kept_popped_first
expected_ooo=$(printf '0:%s\n0:%s' \
  "$tmp/out_of_order_kept_popped_first/proc/sys/fs/binfmt_misc" \
  "$tmp/out_of_order_kept_popped_first/proc/sys/fs/binfmt_misc")
[ "$(cat "$tmp/out_of_order_kept_popped_first/umount.log")" = "$expected_ooo" ] || fail "out_of_order_kept_popped_first: wrong umount log: $(cat "$tmp/out_of_order_kept_popped_first/umount.log")"
[ "$(cat "$tmp/out_of_order_kept_popped_first/mount.log")" = "-t binfmt_misc binfmt_misc $tmp/out_of_order_kept_popped_first/proc/sys/fs/binfmt_misc" ] || fail "out_of_order_kept_popped_first: expected remount"

make_fixture double_ancestor_cover_with_late_hidden_child
sys_esc=$(escape_mountinfo "$tmp/double_ancestor_cover_with_late_hidden_child/proc/sys")
fs_esc=$(escape_mountinfo "$tmp/double_ancestor_cover_with_late_hidden_child/proc/sys/fs")
binfmt_esc=$(escape_mountinfo "$tmp/double_ancestor_cover_with_late_hidden_child/proc/sys/fs/binfmt_misc")
cat >>"$tmp/double_ancestor_cover_with_late_hidden_child/mountinfo" <<EOF
60 20 0:99 / $sys_esc rw - tmpfs tmpfs rw
61 60 0:98 / $sys_esc rw - tmpfs tmpfs rw
62 61 0:97 / $fs_esc rw - tmpfs tmpfs rw
51 50 0:96 / $binfmt_esc/status rw - tmpfs tmpfs rw
EOF
run_clear_expect_ok double_ancestor_cover_with_late_hidden_child
expected_dbl=$(printf '0:%s
0:%s
0:%s
0:%s/status'   "$tmp/double_ancestor_cover_with_late_hidden_child/proc/sys/fs"   "$tmp/double_ancestor_cover_with_late_hidden_child/proc/sys"   "$tmp/double_ancestor_cover_with_late_hidden_child/proc/sys"   "$tmp/double_ancestor_cover_with_late_hidden_child/proc/sys/fs/binfmt_misc")
[ "$(cat "$tmp/double_ancestor_cover_with_late_hidden_child/umount.log")" = "$expected_dbl" ] || fail "double_ancestor_cover_with_late_hidden_child: wrong order: $(cat "$tmp/double_ancestor_cover_with_late_hidden_child/umount.log")"

make_fixture duplicate_binfmt
binfmt_esc=$(escape_mountinfo "$tmp/duplicate_binfmt/proc/sys/fs/binfmt_misc")
printf '51 50 0:38 / %s rw - binfmt_misc binfmt_misc rw\n' "$binfmt_esc" >>"$tmp/duplicate_binfmt/mountinfo"
run_clear_expect_ok duplicate_binfmt
[ "$(cat "$tmp/duplicate_binfmt/umount.log")" = "0:$tmp/duplicate_binfmt/proc/sys/fs/binfmt_misc" ] || fail "duplicate_binfmt: expected duplicate popped"

make_fixture unmounted_remount
proc_esc=$(escape_mountinfo "$tmp/unmounted_remount/proc")
printf '20 1 0:21 / %s rw - proc proc rw\n' "$proc_esc" >"$tmp/unmounted_remount/mountinfo"
run_clear_expect_ok unmounted_remount
[ "$(cat "$tmp/unmounted_remount/mount.log")" = "-t binfmt_misc binfmt_misc $tmp/unmounted_remount/proc/sys/fs/binfmt_misc" ] || fail "unmounted_remount: expected mount call"
[ "$(cat "$tmp/unmounted_remount/proc/sys/fs/binfmt_misc/status")" = "-1" ] || fail "unmounted_remount: expected -1"

make_fixture escaped_mountpoint
binfmt_esc=$(escape_mountinfo "$tmp/escaped_mountpoint/proc/sys/fs/binfmt_misc")
printf '51 50 0:99 / %s/a\\040b\\011c\\134d rw - tmpfs tmpfs rw\n' "$binfmt_esc" >>"$tmp/escaped_mountpoint/mountinfo"
run_clear_expect_ok escaped_mountpoint
expected_esc=$(printf '0:%s/a b\tc\\d' "$tmp/escaped_mountpoint/proc/sys/fs/binfmt_misc")
[ "$(cat "$tmp/escaped_mountpoint/umount.log")" = "$expected_esc" ] || fail "escaped_mountpoint: wrong decoded target: $(cat "$tmp/escaped_mountpoint/umount.log")"

make_fixture newline_mountpoint
binfmt_esc=$(escape_mountinfo "$tmp/newline_mountpoint/proc/sys/fs/binfmt_misc")
printf '51 50 0:99 / %s/bad\\012name rw - tmpfs tmpfs rw\n' "$binfmt_esc" >>"$tmp/newline_mountpoint/mountinfo"
run_clear_expect_ok newline_mountpoint
[ "$(cat "$tmp/newline_mountpoint/umount.log")" = "1:$tmp/newline_mountpoint/proc/sys/fs/binfmt_misc" ] || fail "newline_mountpoint: expected recursive umount"
[ "$(cat "$tmp/newline_mountpoint/mount.log")" = "-t binfmt_misc binfmt_misc $tmp/newline_mountpoint/proc/sys/fs/binfmt_misc" ] || fail "newline_mountpoint: expected remount"

make_fixture umount_fails
binfmt_esc=$(escape_mountinfo "$tmp/umount_fails/proc/sys/fs/binfmt_misc")
printf '51 50 0:99 /decoy %s/status rw - tmpfs tmpfs rw\n' "$binfmt_esc" >>"$tmp/umount_fails/mountinfo"
: >"$tmp/umount_fails/umount.fail"
run_clear_expect_fail umount_fails
[ "$(cat "$tmp/umount_fails/proc/sys/fs/binfmt_misc/status")" = "enabled" ] || fail "umount_fails: wrote to status despite failed umount"

make_fixture umount_noop
binfmt_esc=$(escape_mountinfo "$tmp/umount_noop/proc/sys/fs/binfmt_misc")
printf '51 50 0:99 /decoy %s/status rw - tmpfs tmpfs rw\n' "$binfmt_esc" >>"$tmp/umount_noop/mountinfo"
: >"$tmp/umount_noop/umount.noop"
run_clear_expect_fail umount_noop
[ "$(cat "$tmp/umount_noop/proc/sys/fs/binfmt_misc/status")" = "enabled" ] || fail "umount_noop: wrote to status despite uncleared mount"

make_fixture mount_fails
proc_esc=$(escape_mountinfo "$tmp/mount_fails/proc")
printf '20 1 0:21 / %s rw - proc proc rw\n' "$proc_esc" >"$tmp/mount_fails/mountinfo"
: >"$tmp/mount_fails/mount.fail"
run_clear_expect_fail mount_fails

make_fixture wrong_fstype
printf '%s\n' tmpfs >"$tmp/wrong_fstype/override.fstype"
run_clear_expect_fail wrong_fstype
[ "$(cat "$tmp/wrong_fstype/proc/sys/fs/binfmt_misc/status")" = "enabled" ] || fail "wrong_fstype: wrote to non-binfmt_misc file"

make_fixture remaining_handler
: >"$tmp/remaining_handler/proc/sys/fs/binfmt_misc/qemu-aarch64"
run_clear_expect_fail remaining_handler

make_fixture remaining_dot_handler
: >"$tmp/remaining_dot_handler/proc/sys/fs/binfmt_misc/.evil"
run_clear_expect_fail remaining_dot_handler

make_fixture remaining_star_handler
: >"$tmp/remaining_star_handler/proc/sys/fs/binfmt_misc/*"
run_clear_expect_fail remaining_star_handler

make_fixture missing_register
rm -f "$tmp/missing_register/proc/sys/fs/binfmt_misc/register"
run_clear_expect_fail missing_register

make_fixture missing_status
rm -f "$tmp/missing_status/proc/sys/fs/binfmt_misc/status"
run_clear_expect_fail missing_status

make_fixture symlink_status
printf '%s\n' keep >"$tmp/symlink_status/target"
rm -f "$tmp/symlink_status/proc/sys/fs/binfmt_misc/status"
ln -s "$tmp/symlink_status/target" "$tmp/symlink_status/proc/sys/fs/binfmt_misc/status"
run_clear_expect_fail symlink_status
[ "$(cat "$tmp/symlink_status/target")" = "keep" ] || fail "symlink_status: followed symlink"

make_fixture readonly_status
chmod 444 "$tmp/readonly_status/proc/sys/fs/binfmt_misc/status"
if [ "$(id -u)" -ne 0 ]; then
  run_clear_expect_fail readonly_status
  [ "$(cat "$tmp/readonly_status/proc/sys/fs/binfmt_misc/status")" = "enabled" ] || fail "readonly_status: modified readonly file"
fi
chmod 644 "$tmp/readonly_status/proc/sys/fs/binfmt_misc/status"

make_fixture bad_proc_mount
proc_esc=$(escape_mountinfo "$tmp/bad_proc_mount/proc")
binfmt_esc=$(escape_mountinfo "$tmp/bad_proc_mount/proc/sys/fs/binfmt_misc")
cat >"$tmp/bad_proc_mount/mountinfo" <<EOF
20 1 0:21 / $proc_esc rw - tmpfs tmpfs rw
50 20 0:38 / $binfmt_esc rw - binfmt_misc binfmt_misc rw
EOF
run_clear_expect_fail bad_proc_mount

make_fixture bad_proc_with_decoy
proc_esc=$(escape_mountinfo "$tmp/bad_proc_with_decoy/proc")
binfmt_esc=$(escape_mountinfo "$tmp/bad_proc_with_decoy/proc/sys/fs/binfmt_misc")
cat >"$tmp/bad_proc_with_decoy/mountinfo" <<EOF
20 1 0:21 / $proc_esc rw - tmpfs tmpfs rw
50 20 0:38 / $binfmt_esc rw - binfmt_misc binfmt_misc rw
51 50 0:99 /decoy $binfmt_esc/status rw - tmpfs tmpfs rw
EOF
run_clear_expect_fail bad_proc_with_decoy
[ ! -s "$tmp/bad_proc_with_decoy/umount.log" ] || fail "bad_proc_with_decoy: called umount despite non-proc mount"

make_fixture bad_mountinfo_fstype
printf '%s\n' tmpfs >"$tmp/bad_mountinfo_fstype/override.mountinfo.fstype"
run_clear_expect_fail bad_mountinfo_fstype

make_fixture nonroot_binfmt_bind
proc_esc=$(escape_mountinfo "$tmp/nonroot_binfmt_bind/proc")
binfmt_esc=$(escape_mountinfo "$tmp/nonroot_binfmt_bind/proc/sys/fs/binfmt_misc")
cat >"$tmp/nonroot_binfmt_bind/mountinfo" <<EOF
20 1 0:21 / $proc_esc rw - proc proc rw
50 20 0:38 /subdir $binfmt_esc rw - binfmt_misc binfmt_misc rw
EOF
run_clear_expect_ok nonroot_binfmt_bind
[ "$(cat "$tmp/nonroot_binfmt_bind/umount.log")" = "0:$tmp/nonroot_binfmt_bind/proc/sys/fs/binfmt_misc" ] || fail "nonroot_binfmt_bind: expected umount"
[ "$(cat "$tmp/nonroot_binfmt_bind/mount.log")" = "-t binfmt_misc binfmt_misc $tmp/nonroot_binfmt_bind/proc/sys/fs/binfmt_misc" ] || fail "nonroot_binfmt_bind: expected remount"

make_fixture malformed_mountinfo
printf '20 1 0:21 / /proc rw proc proc\n' >"$tmp/malformed_mountinfo/mountinfo"
run_clear_expect_fail malformed_mountinfo

add_fake_proc() {
  f_dir=$1
  f_pid=$2
  f_ppid=$3
  f_state=$4
  f_threads=$5
  f_kthread=$6
  f_exe=$7
  f_cmdline=$8

  mkdir -p "$f_dir/proc/$f_pid/task/$f_pid"
  cat >"$f_dir/proc/$f_pid/status" <<EOF
Name:	proc$f_pid
State:	$f_state
Tgid:	$f_pid
Pid:	$f_pid
PPid:	$f_ppid
Threads:	$f_threads
EOF
  if [ -n "$f_kthread" ]; then
    printf 'Kthread:\t%s\n' "$f_kthread" >>"$f_dir/proc/$f_pid/status"
  fi
  cp "$f_dir/proc/$f_pid/status" "$f_dir/proc/$f_pid/task/$f_pid/status"
  if [ -n "$f_exe" ]; then
    ln -s "$f_exe" "$f_dir/proc/$f_pid/exe"
  fi
  if [ -n "$f_cmdline" ]; then
    printf '%s' "$f_cmdline" >"$f_dir/proc/$f_pid/cmdline"
  fi
}

make_proc_fixture() {
  p_dir="$tmp/$1"
  rm -rf "$p_dir"
  mkdir -p "$p_dir/proc" "$p_dir/run/docker/containerd" "$p_dir/bin"
  : >"$p_dir/kill.log"
  ln -s 150 "$p_dir/proc/self"

  add_fake_proc "$p_dir" 1 0 "S (sleeping)" 1 0 "/usr/local/bin/sandbox-api" ""
  add_fake_proc "$p_dir" 2 0 "S (sleeping)" 1 1 "" ""
  add_fake_proc "$p_dir" 7 2 "I (idle)" 1 "" "" ""
  add_fake_proc "$p_dir" 8 0 "S (sleeping)" 1 1 "" ""
  add_fake_proc "$p_dir" 10 1 "S (sleeping)" 1 0 "/usr/bin/dash" ""
  printf '/bin/sh\0/entrypoint.sh\0' >"$p_dir/proc/10/cmdline"
  printf '%s\n' 10 >"$p_dir/run/dockerd-loop.pid"
  add_fake_proc "$p_dir" 11 10 "S (sleeping)" 1 0 "/usr/bin/dockerd" ""
  printf '%s\n' 11 >"$p_dir/run/docker.pid"
  add_fake_proc "$p_dir" 12 11 "S (sleeping)" 1 0 "/usr/bin/containerd" ""
  printf '%s\n' 12 >"$p_dir/run/docker/containerd/containerd.pid"

  add_fake_proc "$p_dir" 120 1 "S (sleeping)" 1 0 "/actions-runner/bin/Runner.Listener" ""
  add_fake_proc "$p_dir" 130 120 "S (sleeping)" 1 0 "/actions-runner/bin/Runner.Worker" ""
  add_fake_proc "$p_dir" 140 130 "S (sleeping)" 1 0 "/usr/bin/dash" ""
  add_fake_proc "$p_dir" 150 140 "S (sleeping)" 1 0 "/usr/bin/dash" ""

  cat >"$p_dir/bin/statfs" <<EOF
#!/bin/sh
set -eu
if [ -f "$p_dir/override.statfs" ]; then
  while IFS=: read -r path fs; do
    if [ "\$1" = "\$path" ]; then
      printf '%s\n' "\$fs"
      exit 0
    fi
  done <"$p_dir/override.statfs"
fi
printf '%s\n' proc
EOF

  cat >"$p_dir/bin/kill" <<EOF
#!/bin/sh
set -eu
if [ "\${1:-}" != "-9" ]; then
  exit 2
fi
pid=\$2
printf '%s\n' "\$pid" >>"$p_dir/kill.log"
if [ -f "$p_dir/immortal.\$pid" ]; then
  exit 0
fi
if [ -f "$p_dir/spawn_on_kill.\$pid" ]; then
  child=\$(cat "$p_dir/spawn_on_kill.\$pid")
  rm -f "$p_dir/spawn_on_kill.\$pid"
  mkdir -p "$p_dir/proc/\$child/task/\$child"
  cat >"$p_dir/proc/\$child/status" <<STATUS
Name:	child\$child
State:	S (sleeping)
Tgid:	\$child
Pid:	\$child
PPid:	1
Threads:	1
STATUS
  cp "$p_dir/proc/\$child/status" "$p_dir/proc/\$child/task/\$child/status"
fi
rm -rf "$p_dir/proc/\$pid"
EOF

  chmod +x "$p_dir/bin/statfs" "$p_dir/bin/kill"
}

run_stop_expect_ok() {
  p_dir="$tmp/$1"
  passes=${2:-10}
  if ! "$stop_procs" \
    "$p_dir/proc" \
    "$p_dir/run" \
    "$p_dir/bin/kill" \
    "$passes" \
    0 \
    150 \
    "$p_dir/bin/statfs" \
    "/usr/bin/dockerd" \
    "/usr/bin/containerd" \
    "/usr/bin/dash" >"$p_dir/out" 2>"$p_dir/err"; then
    fail "$1: expected success, got stderr: $(cat "$p_dir/err")"
  fi
  if [ -s "$p_dir/out" ]; then
    fail "$1: unexpected stdout: $(cat "$p_dir/out")"
  fi
  if [ -s "$p_dir/err" ]; then
    fail "$1: unexpected stderr: $(cat "$p_dir/err")"
  fi
}

run_stop_expect_fail() {
  p_dir="$tmp/$1"
  passes=${2:-10}
  if "$stop_procs" \
    "$p_dir/proc" \
    "$p_dir/run" \
    "$p_dir/bin/kill" \
    "$passes" \
    0 \
    150 \
    "$p_dir/bin/statfs" \
    "/usr/bin/dockerd" \
    "/usr/bin/containerd" \
    "/usr/bin/dash" >"$p_dir/out" 2>"$p_dir/err"; then
    fail "$1: expected failure, but succeeded"
  fi
  if [ ! -s "$p_dir/err" ]; then
    fail "$1: expected error message on stderr"
  fi
}

make_proc_fixture proc_clean_with_kthreads_and_zombie
add_fake_proc "$tmp/proc_clean_with_kthreads_and_zombie" 400 1 "Z (zombie)" 1 0 "" ""
run_stop_expect_ok proc_clean_with_kthreads_and_zombie
[ ! -s "$tmp/proc_clean_with_kthreads_and_zombie/kill.log" ] || fail "proc_clean: unexpectedly signaled $(cat "$tmp/proc_clean_with_kthreads_and_zombie/kill.log")"

make_proc_fixture proc_unreadable_exe_survivor
add_fake_proc "$tmp/proc_unreadable_exe_survivor" 500 1 "S (sleeping)" 1 0 "" ""
run_stop_expect_ok proc_unreadable_exe_survivor
[ "$(cat "$tmp/proc_unreadable_exe_survivor/kill.log")" = "500" ] || fail "proc_unreadable_exe_survivor: wrong kill log: $(cat "$tmp/proc_unreadable_exe_survivor/kill.log")"

make_proc_fixture proc_zombie_leader_live_thread
add_fake_proc "$tmp/proc_zombie_leader_live_thread" 501 1 "Z (zombie)" 2 0 "" ""
mkdir -p "$tmp/proc_zombie_leader_live_thread/proc/501/task/502"
cat >"$tmp/proc_zombie_leader_live_thread/proc/501/task/502/status" <<EOF
Name:	worker
State:	R (running)
Tgid:	501
Pid:	502
PPid:	1
Threads:	2
EOF
run_stop_expect_ok proc_zombie_leader_live_thread
[ "$(cat "$tmp/proc_zombie_leader_live_thread/kill.log")" = "501" ] || fail "proc_zombie_leader_live_thread: wrong kill log: $(cat "$tmp/proc_zombie_leader_live_thread/kill.log")"

make_proc_fixture proc_zombie_leader_live_thread_threads1
add_fake_proc "$tmp/proc_zombie_leader_live_thread_threads1" 503 1 "Z (zombie)" 1 0 "" ""
mkdir -p "$tmp/proc_zombie_leader_live_thread_threads1/proc/503/task/504"
cat >"$tmp/proc_zombie_leader_live_thread_threads1/proc/503/task/504/status" <<EOF
Name:	worker
State:	S (sleeping)
Tgid:	503
Pid:	504
PPid:	1
Threads:	1
EOF
run_stop_expect_ok proc_zombie_leader_live_thread_threads1
[ "$(cat "$tmp/proc_zombie_leader_live_thread_threads1/kill.log")" = "503" ] || fail "proc_zombie_leader_live_thread_threads1: wrong kill log"

make_proc_fixture proc_multi_generation_beyond_5
add_fake_proc "$tmp/proc_multi_generation_beyond_5" 600 1 "S (sleeping)" 1 0 "" ""
printf '%s\n' 601 >"$tmp/proc_multi_generation_beyond_5/spawn_on_kill.600"
printf '%s\n' 602 >"$tmp/proc_multi_generation_beyond_5/spawn_on_kill.601"
printf '%s\n' 603 >"$tmp/proc_multi_generation_beyond_5/spawn_on_kill.602"
printf '%s\n' 604 >"$tmp/proc_multi_generation_beyond_5/spawn_on_kill.603"
printf '%s\n' 605 >"$tmp/proc_multi_generation_beyond_5/spawn_on_kill.604"
printf '%s\n' 606 >"$tmp/proc_multi_generation_beyond_5/spawn_on_kill.605"
run_stop_expect_ok proc_multi_generation_beyond_5 10
expected_chain=$(printf '600\n601\n602\n603\n604\n605\n606')
[ "$(cat "$tmp/proc_multi_generation_beyond_5/kill.log")" = "$expected_chain" ] || fail "proc_multi_generation_beyond_5: wrong chain: $(cat "$tmp/proc_multi_generation_beyond_5/kill.log")"

make_proc_fixture proc_fail_closed_no_clean_pass
add_fake_proc "$tmp/proc_fail_closed_no_clean_pass" 700 1 "S (sleeping)" 1 0 "" ""
printf '%s\n' 701 >"$tmp/proc_fail_closed_no_clean_pass/spawn_on_kill.700"
run_stop_expect_fail proc_fail_closed_no_clean_pass 2

make_proc_fixture proc_fail_closed_immortal
add_fake_proc "$tmp/proc_fail_closed_immortal" 800 1 "D (disk sleep)" 1 0 "" ""
: >"$tmp/proc_fail_closed_immortal/immortal.800"
run_stop_expect_fail proc_fail_closed_immortal 4
[ "$(wc -l <"$tmp/proc_fail_closed_immortal/kill.log" | tr -d ' ')" = "4" ] || fail "proc_fail_closed_immortal: expected 4 kill attempts"

make_proc_fixture proc_spoofed_kthread_pid_mismatch
mkdir -p "$tmp/proc_spoofed_kthread_pid_mismatch/proc/900"
cp "$tmp/proc_spoofed_kthread_pid_mismatch/proc/2/status" "$tmp/proc_spoofed_kthread_pid_mismatch/proc/900/status"
run_stop_expect_ok proc_spoofed_kthread_pid_mismatch
[ "$(cat "$tmp/proc_spoofed_kthread_pid_mismatch/kill.log")" = "900" ] || fail "proc_spoofed_kthread_pid_mismatch: failed to kill spoofed pid 900"

make_proc_fixture proc_spoofed_kthread_tmpfs_status
add_fake_proc "$tmp/proc_spoofed_kthread_tmpfs_status" 901 2 "S (sleeping)" 1 1 "" ""
printf '%s:tmpfs\n' "$tmp/proc_spoofed_kthread_tmpfs_status/proc/901/status" >"$tmp/proc_spoofed_kthread_tmpfs_status/override.statfs"
run_stop_expect_ok proc_spoofed_kthread_tmpfs_status
[ "$(cat "$tmp/proc_spoofed_kthread_tmpfs_status/kill.log")" = "901" ] || fail "proc_spoofed_kthread_tmpfs_status: failed to kill non-proc status pid 901"

make_proc_fixture proc_non_proc_root
printf '%s:tmpfs\n' "$tmp/proc_non_proc_root/proc" >"$tmp/proc_non_proc_root/override.statfs"
run_stop_expect_fail proc_non_proc_root

make_proc_fixture proc_missing_self
rm -f "$tmp/proc_missing_self/proc/self"
run_stop_expect_fail proc_missing_self

run_job_started_case() {
  js_name=$1
  js_stop_rc=$2
  js_clear_rc=$3
  js_dir="$tmp/$js_name"
  rm -rf "$js_dir"
  mkdir -p "$js_dir/runner/work" "$js_dir/runner/cache/go-build" "$js_dir/runner/toolcache" "$js_dir/bin"
  : >"$js_dir/runner/.trusted"
  : >"$js_dir/order.log"
  printf '%s %s\n' "$js_dir/runner" false >"$js_dir/blaxel-runner"

  cat >"$js_dir/bin/stop-job-processes" <<EOF
#!/bin/sh
printf 'stop\n' >>"$js_dir/order.log"
exit $js_stop_rc
EOF
  cat >"$js_dir/bin/clear-binfmt-misc" <<EOF
#!/bin/sh
printf 'clear\n' >>"$js_dir/order.log"
exit $js_clear_rc
EOF
  chmod +x "$js_dir/bin/stop-job-processes" "$js_dir/bin/clear-binfmt-misc"

  awk -v runner_state="$js_dir/blaxel-runner" \
      -v runner_base="$js_dir/runner" \
      -v stop_bin="$js_dir/bin/stop-job-processes" \
      -v clear_bin="$js_dir/bin/clear-binfmt-misc" '
    {
      gsub(/\/var\/run\/blaxel-runner/, runner_state)
      gsub(/\/usr\/local\/bin\/stop-job-processes/, stop_bin)
      gsub(/\/usr\/local\/bin\/clear-binfmt-misc/, clear_bin)
      gsub(/\/runner \| \/tmp\/runner/, runner_base)
      gsub(/sleep 1/, "true")
      print
    }
  ' "$job_started" >"$js_dir/job-started.sh"
  chmod +x "$js_dir/job-started.sh"

  set +e
  GITHUB_EVENT_NAME=schedule TMPDIR="$js_dir/tmp" GOTMPDIR="$js_dir/tmp" \
    "$js_dir/job-started.sh" >"$js_dir/out" 2>"$js_dir/err"
  js_rc=$?
  set -e
}

expected_js_order=$(printf 'stop\nclear')

run_job_started_case js_stop_fails 1 0
[ "$js_rc" -eq 0 ] || fail "js_stop_fails: expected exit 0, got $js_rc (out=$(cat "$tmp/js_stop_fails/out"), err=$(cat "$tmp/js_stop_fails/err"))"
[ "$(cat "$tmp/js_stop_fails/order.log")" = "$expected_js_order" ] || fail "js_stop_fails: wrong call order: $(cat "$tmp/js_stop_fails/order.log")"
[ -e "$tmp/js_stop_fails/runner/.trusted" ] || fail "js_stop_fails: .trusted was removed although the job was not refused"
grep -Fq 'Could not stop leftover processes before this job: continuing.' "$tmp/js_stop_fails/err" || fail "js_stop_fails: missing warning"
! grep -Fq '::error::' "$tmp/js_stop_fails/out" || fail "js_stop_fails: the job must not be refused"

run_job_started_case js_clear_fails 0 1
[ "$js_rc" -eq 0 ] || fail "js_clear_fails: expected exit 0, got $js_rc (out=$(cat "$tmp/js_clear_fails/out"), err=$(cat "$tmp/js_clear_fails/err"))"
[ "$(cat "$tmp/js_clear_fails/order.log")" = "$expected_js_order" ] || fail "js_clear_fails: wrong call order: $(cat "$tmp/js_clear_fails/order.log")"
[ -e "$tmp/js_clear_fails/runner/.trusted" ] || fail "js_clear_fails: .trusted was removed although the job was not refused"
grep -Fq 'Could not reset binfmt_misc before this job: continuing.' "$tmp/js_clear_fails/err" || fail "js_clear_fails: missing warning"
! grep -Fq '::error::' "$tmp/js_clear_fails/out" || fail "js_clear_fails: the job must not be refused"

run_job_started_case js_both_ok 0 0
[ "$js_rc" -eq 0 ] || fail "js_both_ok: expected exit 0, got $js_rc (out=$(cat "$tmp/js_both_ok/out"), err=$(cat "$tmp/js_both_ok/err"))"
[ "$(cat "$tmp/js_both_ok/order.log")" = "$expected_js_order" ] || fail "js_both_ok: wrong call order: $(cat "$tmp/js_both_ok/order.log")"

grep -qx 'set -eu' "$start_runner" || fail "start-runner.sh must keep set -eu"
grep -q '^exec env -i ' "$start_runner" || fail "start-runner.sh must keep exec env -i"
grep -qx 'stop_job_processes' "$start_runner" || fail "start-runner.sh must invoke stop_job_processes"
grep -qx 'clear_binfmt_misc' "$start_runner" || fail "start-runner.sh must invoke clear_binfmt_misc"
grep -Fq '/usr/local/bin/stop-job-processes' "$start_runner" || fail "start-runner.sh must call /usr/local/bin/stop-job-processes"
grep -Fq '/usr/local/bin/clear-binfmt-misc' "$start_runner" || fail "start-runner.sh must call /usr/local/bin/clear-binfmt-misc"
! grep -q '/usr/local/bin/stop-job-processes.*||' "$start_runner" || fail "start-runner.sh must not ignore stop-job-processes failure"
! grep -q '/usr/local/bin/clear-binfmt-misc.*||' "$start_runner" || fail "start-runner.sh must not ignore clear-binfmt-misc failure"

grep -qx 'set -eu' "$job_started" || fail "job-started.sh must keep set -eu"
grep -Fq '/usr/local/bin/stop-job-processes' "$job_started" || fail "job-started.sh must call /usr/local/bin/stop-job-processes"
grep -Fq '/usr/local/bin/clear-binfmt-misc' "$job_started" || fail "job-started.sh must call /usr/local/bin/clear-binfmt-misc"
stop_line=$(grep -n '/usr/local/bin/stop-job-processes' "$job_started" | awk -F: 'NR == 1 { print $1 }')
clear_line=$(grep -n '/usr/local/bin/clear-binfmt-misc' "$job_started" | awk -F: 'NR == 1 { print $1 }')
[ -n "$stop_line" ] && [ -n "$clear_line" ] && [ "$stop_line" -lt "$clear_line" ] || fail "job-started.sh must run stop-job-processes before clear-binfmt-misc"

grep -Fq 'COPY hub/github-runner/clear-binfmt-misc.sh /usr/local/bin/clear-binfmt-misc' "$runner_dockerfile" || fail "Dockerfile must copy clear-binfmt-misc.sh"
grep -Fq 'COPY hub/github-runner/stop-job-processes.sh /usr/local/bin/stop-job-processes' "$runner_dockerfile" || fail "Dockerfile must copy stop-job-processes.sh"
grep -Fq '/usr/local/bin/clear-binfmt-misc' "$runner_dockerfile" || fail "Dockerfile must chmod +x /usr/local/bin/clear-binfmt-misc"
grep -Fq '/usr/local/bin/stop-job-processes' "$runner_dockerfile" || fail "Dockerfile must chmod +x /usr/local/bin/stop-job-processes"

mount_line='mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc 2>/dev/null || true'
grep -Fq "$mount_line" "$runner_entrypoint" || fail "$runner_entrypoint is missing the binfmt_misc mount"
grep -Fq "$mount_line" "$docker_entrypoint" || fail "$docker_entrypoint is missing the binfmt_misc mount"

for script in "$runner_entrypoint" "$start_runner" "$job_started" "$clear_binfmt" "$stop_procs" "$docker_entrypoint" "$runner_dir/binfmt_test.sh"; do
  sh -n "$script"
done

if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -s sh "$runner_entrypoint" "$start_runner" "$job_started" "$clear_binfmt" "$stop_procs" "$docker_entrypoint" "$runner_dir/binfmt_test.sh"
fi
