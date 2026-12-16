#!/bin/sh
# Tests mount-work.sh with a stand-in for mount(8). Run: sh hub/github-runner/mount_work_test.sh
set -eu

runner_dir=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
mount_work="$runner_dir/mount-work.sh"
start_runner="$runner_dir/start-runner.sh"
runner_dockerfile="$runner_dir/Dockerfile"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

# make_case <name>: a fake runner layout with a mount(8) that logs its
# arguments, and fails when $case_dir/mount.fail exists.
make_case() {
  case_dir="$tmp/$1"
  mkdir -p "$case_dir/bin" "$case_dir/runner/work" "$case_dir/actions-runner"
  : >"$case_dir/mount.log"
  : >"$case_dir/mountinfo"
  cat >"$case_dir/bin/mount" <<EOF
#!/bin/sh
printf '%s\n' "\$*" >>"$case_dir/mount.log"
[ ! -f "$case_dir/mount.fail" ]
EOF
  chmod +x "$case_dir/bin/mount"
}

run_case() {
  case_dir="$tmp/$1"
  PATH="$case_dir/bin:$PATH" MOUNTWORK_MOUNTINFO="$case_dir/mountinfo" \
    sh "$mount_work" "$case_dir/runner/work" "$case_dir/actions-runner/_work" 2>"$case_dir/stderr"
}

# The layout before this fix: _work is a symlink to the work tree.
make_case symlink
ln -s "$tmp/symlink/runner/work" "$tmp/symlink/actions-runner/_work"
run_case symlink || fail "symlink: mount-work failed"
[ ! -L "$tmp/symlink/actions-runner/_work" ] || fail "symlink: _work is still a symlink"
[ -d "$tmp/symlink/actions-runner/_work" ] || fail "symlink: _work is not a folder"
[ "$(cat "$tmp/symlink/mount.log")" = "--bind $tmp/symlink/runner/work $tmp/symlink/actions-runner/_work" ] ||
  fail "symlink: wrong mount call: $(cat "$tmp/symlink/mount.log")"
[ -d "$tmp/symlink/runner/work" ] || fail "symlink: the work tree was removed"

# A new sandbox: no _work yet.
make_case fresh
run_case fresh || fail "fresh: mount-work failed"
[ -d "$tmp/fresh/actions-runner/_work" ] && [ ! -L "$tmp/fresh/actions-runner/_work" ] || fail "fresh: _work is not a folder"
[ "$(cat "$tmp/fresh/mount.log")" = "--bind $tmp/fresh/runner/work $tmp/fresh/actions-runner/_work" ] ||
  fail "fresh: wrong mount call: $(cat "$tmp/fresh/mount.log")"

# A reused sandbox: _work is already mounted, and its files stay.
make_case mounted
mkdir -p "$tmp/mounted/actions-runner/_work/repo"
printf '120 30 0:50 /work %s rw,relatime - ext4 /dev/vdb rw\n' "$tmp/mounted/actions-runner/_work" >"$tmp/mounted/mountinfo"
run_case mounted || fail "mounted: mount-work failed"
[ ! -s "$tmp/mounted/mount.log" ] || fail "mounted: mount called again: $(cat "$tmp/mounted/mount.log")"
[ -d "$tmp/mounted/actions-runner/_work/repo" ] || fail "mounted: the mounted work tree was cleared"

# A mount whose path only starts like _work does not count.
make_case prefix
printf '120 30 0:50 /work %s rw,relatime - ext4 /dev/vdb rw\n' "$tmp/prefix/actions-runner/_work/inner" >"$tmp/prefix/mountinfo"
run_case prefix || fail "prefix: mount-work failed"
[ -s "$tmp/prefix/mount.log" ] || fail "prefix: _work was taken for mounted"

# Where bind mounts are refused, the runner still starts, behind a symlink.
make_case refused
: >"$tmp/refused/mount.fail"
run_case refused || fail "refused: mount-work failed"
[ "$(readlink "$tmp/refused/actions-runner/_work")" = "$tmp/refused/runner/work" ] || fail "refused: _work is not a symlink to the work tree"
grep -q 'Could not bind-mount' "$tmp/refused/stderr" || fail "refused: no warning"

# shellcheck disable=SC2016 # a literal $base, as written in start-runner.sh
grep -Fq '/usr/local/bin/mount-work "$base/work" /actions-runner/_work' "$start_runner" ||
  fail "start-runner.sh must mount the work folder with mount-work"
# shellcheck disable=SC2016
! grep -Eq 'ln -s "\$base/work" _work' "$start_runner" || fail "start-runner.sh must not symlink _work"
grep -Fq 'COPY hub/github-runner/mount-work.sh /usr/local/bin/mount-work' "$runner_dockerfile" || fail "Dockerfile must copy mount-work.sh"
grep -Eq 'chmod \+x .*/usr/local/bin/mount-work' "$runner_dockerfile" || fail "Dockerfile must chmod +x /usr/local/bin/mount-work"

sh -n "$mount_work"
if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -s sh "$mount_work" "$runner_dir/mount_work_test.sh"
fi

echo "mount-work: all tests passed"
