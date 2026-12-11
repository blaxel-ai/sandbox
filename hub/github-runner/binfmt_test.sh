#!/bin/sh
set -eu

runner_dir=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
hub_dir=$(CDPATH='' cd -- "$runner_dir/.." && pwd)
start_runner="$runner_dir/start-runner.sh"
runner_entrypoint="$runner_dir/entrypoint.sh"
docker_entrypoint="$hub_dir/docker-in-sandbox/entrypoint.sh"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

run_clear() {
  clear_binfmt_misc "$1" >"$tmp/out" 2>"$tmp/err"
  if [ -s "$tmp/out" ]; then
    fail "clear_binfmt_misc wrote unexpected stdout: $(cat "$tmp/out")"
  fi
  if [ -s "$tmp/err" ]; then
    fail "clear_binfmt_misc wrote unexpected stderr: $(cat "$tmp/err")"
  fi
}

grep -qx 'set -eu' "$start_runner" || fail "start-runner.sh must keep set -eu"
grep -q '^exec env -i ' "$start_runner" || fail "start-runner.sh must keep exec env -i"
grep -qx 'clear_binfmt_misc' "$start_runner" || fail "start-runner.sh must invoke clear_binfmt_misc"

clear_binfmt_fn=$(awk '/^clear_binfmt_misc\(\) [{]/,/^[}]/' "$start_runner")
[ -n "$clear_binfmt_fn" ] || fail "clear_binfmt_misc helper not found in $start_runner"
case "$clear_binfmt_fn" in
  *"/proc/sys/fs/binfmt_misc/status"*) ;;
  *) fail "clear_binfmt_misc must default to /proc/sys/fs/binfmt_misc/status" ;;
esac
eval "$clear_binfmt_fn"

printf '%s\n' enabled >"$tmp/status"
run_clear "$tmp/status"
if [ "$(cat "$tmp/status")" != "-1" ]; then
  fail "expected clear_binfmt_misc to write -1 to regular status file"
fi

mkdir -p "$tmp/path with spaces"
printf '%s\n' enabled >"$tmp/path with spaces/status"
run_clear "$tmp/path with spaces/status"
if [ "$(cat "$tmp/path with spaces/status")" != "-1" ]; then
  fail "expected clear_binfmt_misc to handle paths with spaces"
fi

run_clear "$tmp/missing"
if [ -e "$tmp/missing" ] || [ -L "$tmp/missing" ]; then
  fail "clear_binfmt_misc created a missing status file"
fi

printf '%s\n' enabled >"$tmp/readonly"
chmod 444 "$tmp/readonly"
if [ "$(id -u)" -ne 0 ]; then
  run_clear "$tmp/readonly"
  if [ "$(cat "$tmp/readonly")" != "enabled" ]; then
    fail "clear_binfmt_misc modified an unwritable status file"
  fi
fi
chmod 644 "$tmp/readonly"

printf '%s\n' keep-me >"$tmp/target"
ln -s "$tmp/target" "$tmp/status-link"
run_clear "$tmp/status-link"
if [ ! -L "$tmp/status-link" ]; then
  fail "clear_binfmt_misc removed symlink"
fi
if [ "$(cat "$tmp/target")" != "keep-me" ]; then
  fail "clear_binfmt_misc followed symlink and overwrote target"
fi

ln -s "$tmp/dangling-target" "$tmp/dangling-link"
run_clear "$tmp/dangling-link"
if [ -e "$tmp/dangling-target" ]; then
  fail "clear_binfmt_misc followed dangling symlink"
fi

mkdir -p "$tmp/status-dir"
run_clear "$tmp/status-dir"
if [ ! -d "$tmp/status-dir" ]; then
  fail "clear_binfmt_misc altered directory path"
fi

mount_line='mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc 2>/dev/null || true'
grep -Fq "$mount_line" "$runner_entrypoint" || fail "$runner_entrypoint is missing the binfmt_misc mount"
grep -Fq "$mount_line" "$docker_entrypoint" || fail "$docker_entrypoint is missing the binfmt_misc mount"

for script in "$runner_entrypoint" "$start_runner" "$docker_entrypoint" "$runner_dir/binfmt_test.sh"; do
  sh -n "$script"
done

if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -s sh "$runner_entrypoint" "$start_runner" "$docker_entrypoint" "$runner_dir/binfmt_test.sh"
fi
