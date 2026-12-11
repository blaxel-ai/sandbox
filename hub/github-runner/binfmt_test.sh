#!/bin/sh
set -eu

runner_dir=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
hub_dir=$(CDPATH='' cd -- "$runner_dir/.." && pwd)
clear_binfmt="$runner_dir/clear-binfmt-misc.sh"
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
"$case_dir/proc" | "$case_dir/mountinfo")
  printf '%s\n' proc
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
TARGET=\$target REC=\$recursive awk '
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
    prefix = target "/"
    count = 0
  }
  {
    count++
    lines[count] = \$0
    mps[count] = unescape(\$5)
  }
  END {
    drop = 0
    if (rec == 0) {
      for (i = count; i >= 1; i--) {
        if (mps[i] == target) {
          drop = i
          break
        }
      }
      if (drop == 0) {
        exit 3
      }
      for (i = 1; i <= count; i++) {
        if (i != drop) print lines[i]
      }
    } else {
      removed = 0
      for (i = 1; i <= count; i++) {
        if (mps[i] == target || index(mps[i], prefix) == 1) {
          removed++
          continue
        }
        print lines[i]
      }
      if (removed == 0) {
        exit 3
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
printf '55 20 0:38 / %s rw,relatime - binfmt_misc binfmt_misc rw\n' "\$mp_esc" >>"$case_dir/mountinfo"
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

grep -qx 'set -eu' "$start_runner" || fail "start-runner.sh must keep set -eu"
grep -q '^exec env -i ' "$start_runner" || fail "start-runner.sh must keep exec env -i"
grep -qx 'clear_binfmt_misc' "$start_runner" || fail "start-runner.sh must invoke clear_binfmt_misc"
grep -Fq '/usr/local/bin/clear-binfmt-misc' "$start_runner" || fail "start-runner.sh must call /usr/local/bin/clear-binfmt-misc"
! grep -q '/usr/local/bin/clear-binfmt-misc.*||' "$start_runner" || fail "start-runner.sh must not ignore clear-binfmt-misc failure"

grep -qx 'set -eu' "$job_started" || fail "job-started.sh must keep set -eu"
grep -Fq '/usr/local/bin/clear-binfmt-misc' "$job_started" || fail "job-started.sh must call /usr/local/bin/clear-binfmt-misc"

grep -Fq 'COPY hub/github-runner/clear-binfmt-misc.sh /usr/local/bin/clear-binfmt-misc' "$runner_dockerfile" || fail "Dockerfile must copy clear-binfmt-misc.sh"
grep -Fq '/usr/local/bin/clear-binfmt-misc' "$runner_dockerfile" || fail "Dockerfile must chmod +x /usr/local/bin/clear-binfmt-misc"

mount_line='mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc 2>/dev/null || true'
grep -Fq "$mount_line" "$runner_entrypoint" || fail "$runner_entrypoint is missing the binfmt_misc mount"
grep -Fq "$mount_line" "$docker_entrypoint" || fail "$docker_entrypoint is missing the binfmt_misc mount"

for script in "$runner_entrypoint" "$start_runner" "$job_started" "$clear_binfmt" "$docker_entrypoint" "$runner_dir/binfmt_test.sh"; do
  sh -n "$script"
done

if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -s sh "$runner_entrypoint" "$start_runner" "$job_started" "$clear_binfmt" "$docker_entrypoint" "$runner_dir/binfmt_test.sh"
fi
