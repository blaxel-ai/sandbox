#!/bin/sh
set -eu

script=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)/job-started.sh
sh -n "$script"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

bin_dir=$tmp/bin
mkdir -p "$bin_dir"

cat >"$bin_dir/docker" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >>"$TEST_DOCKER_LOG"
if [ "${1:-}" = "ps" ]; then
  printf 'fake-container-1\n'
fi
EOF

cat >"$bin_dir/sleep" <<'EOF'
#!/bin/sh
exit 0
EOF

cat >"$bin_dir/df" <<'EOF'
#!/bin/sh
if [ -n "${TEST_DF_USED_KB:-}" ]; then
  printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
  printf '/dev/vda 41943040 %s 10485760 50%% /runner\n' "$TEST_DF_USED_KB"
  exit 0
fi
exec /bin/df "$@"
EOF

chmod +x "$bin_dir/docker" "$bin_dir/sleep" "$bin_dir/df"

case_num=0
passed=0

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

assert_exists() {
  [ -e "$1" ] || [ -L "$1" ] || fail "expected $1 to exist"
}

assert_missing() {
  if [ -e "$1" ] || [ -L "$1" ]; then
    fail "expected $1 to be absent"
  fi
}

assert_file_equals() {
  [ -f "$1" ] && [ ! -L "$1" ] || fail "expected $1 to be a regular file"
  printf '%s\n' "$2" | cmp -s - "$1" || fail "expected $1 to equal '$2', got: $(cat "$1")"
}

assert_contains() {
  case "$1" in
  *"$2"*) ;;
  *) fail "expected output to contain '$2', got: $1" ;;
  esac
}

assert_docker_not_called() {
  if [ -s "$docker_log" ]; then
    fail "expected docker not to be called, got: $(cat "$docker_log")"
  fi
}

assert_docker_pruned() {
  grep -qx 'rm -fv fake-container-1' "$docker_log" || fail "expected docker rm -fv, got: $(cat "$docker_log")"
  grep -qx 'system prune -af --volumes' "$docker_log" || fail "expected docker system prune, got: $(cat "$docker_log")"
}

setup_case() {
  case_num=$((case_num + 1))
  case_dir=$tmp/case-$case_num
  runner_dir=$case_dir/runner
  tmp_runner_dir=$case_dir/tmp-runner
  opt_toolcache=$case_dir/opt-toolcache
  state_file=$case_dir/state
  event_file=$case_dir/event.json
  docker_log=$case_dir/docker.log
  staged_script=$case_dir/job-started.sh

  mkdir -p \
    "$runner_dir/cache/go-build" \
    "$runner_dir/cache/xdg" \
    "$runner_dir/toolcache/cached-tool" \
    "$runner_dir/work/repo" \
    "$runner_dir/work/_actions" \
    "$runner_dir/work/_temp" \
    "$runner_dir/work/_PipelineMapping" \
    "$opt_toolcache/go/1.27.4/x64" \
    "$case_dir/proc"

  : >"$runner_dir/cache/go-build/entry"
  : >"$runner_dir/cache/xdg/entry"
  : >"$runner_dir/toolcache/cached-tool/sentinel"
  : >"$runner_dir/work/repo/file"
  : >"$runner_dir/work/_actions/keep"
  : >"$runner_dir/work/_temp/keep"
  : >"$runner_dir/work/_PipelineMapping/keep"
  : >"$opt_toolcache/go/1.27.4/x64/go"
  : >"$docker_log"

  sed \
    -e "s#/var/run/blaxel-runner#$state_file#g" \
    -e "s#/tmp/runner#$tmp_runner_dir#g" \
    -e "s#/runner |#$runner_dir |#g" \
    -e "s#/opt/toolcache#$opt_toolcache#g" \
    -e "s#/proc/#$case_dir/proc/#g" \
    "$script" >"$staged_script"

  if grep -Eq '/var/run/blaxel-runner|/opt/toolcache|/tmp/runner|(^|[^A-Za-z0-9_.-])(/proc/|/runner \|)' "$staged_script"; then
    fail "staged script still references an unredirected host path"
  fi
  sh -n "$staged_script"
}

write_state() {
  printf '%s %s\n' "$1" "$2" >"$state_file"
}

write_event() {
  printf '%s\n' "$1" >"$event_file"
}

run_hook() {
  hook_event=$1
  hook_ref=$2
  hook_df_kb=${3:-1048576}
  hook_status=0
  hook_output=$(
    PATH="$bin_dir:$PATH" \
      TEST_DOCKER_LOG="$docker_log" \
      TEST_DF_USED_KB="$hook_df_kb" \
      GITHUB_EVENT_NAME="$hook_event" \
      GITHUB_REF="$hook_ref" \
      GITHUB_EVENT_PATH="$event_file" \
      GITHUB_WORKSPACE="$runner_dir/work/repo" \
      TMPDIR="$case_dir/tmp" \
      GOTMPDIR="$case_dir/gotmp" \
      "${TEST_SHELL:-sh}" "$staged_script" 2>&1
  ) || hook_status=$?
}

assert_caches_intact() {
  assert_exists "$runner_dir/cache/go-build/entry"
  assert_exists "$runner_dir/cache/xdg/entry"
  assert_exists "$runner_dir/toolcache/cached-tool/sentinel"
  assert_exists "$runner_dir/work/repo/file"
  assert_exists "$opt_toolcache/go/1.27.4/x64/go"
  assert_exists "$runner_dir/toolcache/go/1.27.4"
  assert_docker_not_called
}

assert_reused_cleared() {
  assert_missing "$runner_dir/cache/go-build/entry"
  assert_missing "$runner_dir/cache/xdg/entry"
  assert_missing "$runner_dir/toolcache/cached-tool/sentinel"
  assert_missing "$runner_dir/work/repo/file"
  assert_missing "$opt_toolcache"
  assert_exists "$runner_dir/cache/xdg"
  assert_exists "$runner_dir/toolcache"
  assert_exists "$runner_dir/work/_actions/keep"
  assert_exists "$runner_dir/work/_temp/keep"
  assert_exists "$runner_dir/work/_PipelineMapping/keep"
  assert_exists "$runner_dir/work/repo"
  assert_docker_pruned
}

run_test() {
  "$1"
  passed=$((passed + 1))
}

test_fresh_main_push_marks_trusted() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_exists "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact
  assert_exists "$case_dir/tmp"
  assert_exists "$case_dir/gotmp"
}

test_fresh_schedule_marks_trusted() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"schedule":"23 7 * * *"}'
  run_hook schedule refs/heads/main
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_exists "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact
}

test_fresh_workflow_dispatch_main_marks_trusted() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook workflow_dispatch refs/heads/main
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_exists "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact
}

test_reused_trusted_main_keeps_caches() {
  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_exists "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact
}

test_reused_trusted_refuses_develop_push() {
  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected refusal for develop on .trusted"
  assert_contains "$hook_output" "kept for default-branch jobs"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_docker_not_called
}

test_reused_trusted_refuses_same_repo_pr() {
  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/42/merge
  [ "$hook_status" -ne 0 ] || fail "expected refusal for same-repo PR on .trusted"
  assert_contains "$hook_output" "kept for default-branch jobs"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_docker_not_called
}

test_fresh_develop_push_marks_branch_with_repo_and_ref() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact
}

test_fresh_workflow_dispatch_branch_marks_branch() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook workflow_dispatch refs/heads/develop
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact
}

test_reused_branch_matching_ref_keeps_caches() {
  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact

  run_hook workflow_dispatch refs/heads/develop
  [ "$hook_status" -eq 0 ] || fail "expected workflow_dispatch on develop to keep caches, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_caches_intact
}

test_reused_branch_refuses_different_branch_ref() {
  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/feature-x
  [ "$hook_status" -ne 0 ] || fail "expected refusal for different branch ref on .branch"
  assert_contains "$hook_output" "does not match the branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.pr"
  assert_docker_not_called
}

test_reused_branch_refuses_different_repo_id() {
  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":999,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected refusal for different repo id on .branch"
  assert_contains "$hook_output" "does not match the branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_docker_not_called
}

test_reused_branch_refuses_same_repo_pr() {
  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/42/merge
  [ "$hook_status" -ne 0 ] || fail "expected refusal for PR on .branch"
  assert_contains "$hook_output" "does not match the branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_missing "$runner_dir/.pr"
  assert_docker_not_called
}

test_reused_branch_refuses_main_schedule_and_privileged_events() {
  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'

  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for main push on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected second main push to stay refused on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  run_hook schedule refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for schedule on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  run_hook workflow_dispatch refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for workflow_dispatch on main on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  run_hook push refs/tags/v1.0.0
  [ "$hook_status" -ne 0 ] || fail "expected refusal for tag push on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  run_hook push refs/tags/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for tag named main on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  run_hook merge_group refs/heads/gh-readonly-queue/main/pr-1
  [ "$hook_status" -ne 0 ] || fail "expected refusal for merge_group on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request_target refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for pull_request_target on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  write_event '{"repository":{"id":100,"default_branch":"main"},"workflow_run":{"head_repository":{"id":100,"full_name":"org/repo"}}}'
  run_hook workflow_run refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for workflow_run on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook release refs/tags/v1.0.0
  [ "$hook_status" -ne 0 ] || fail "expected refusal for release on .branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.pr"
  assert_docker_not_called
}

test_fresh_same_repo_pr_marks_pr_with_repo_id() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/42/merge
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_caches_intact
}

test_reused_pr_different_same_repo_pr_keeps_caches() {
  setup_case
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/99/merge
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_caches_intact
}

test_reused_pr_refuses_different_repo_id() {
  setup_case
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":999,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":999,"full_name":"org/other"}}}}'
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected refusal for different repo id on .pr"
  assert_contains "$hook_output" "same-repo pull request tier"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_docker_not_called
}

test_reused_pr_refuses_develop_main_and_privileged_events() {
  setup_case
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'

  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected refusal for develop push on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  run_hook workflow_dispatch refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected refusal for workflow_dispatch on develop on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for main push on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected second main push to stay refused on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  run_hook schedule refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for schedule on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  run_hook push refs/tags/v1.0.0
  [ "$hook_status" -ne 0 ] || fail "expected refusal for tag push on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  run_hook merge_group refs/heads/gh-readonly-queue/main/pr-1
  [ "$hook_status" -ne 0 ] || fail "expected refusal for merge_group on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request_target refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for pull_request_target on .pr"
  assert_file_equals "$runner_dir/.pr" "100"

  write_event '{"repository":{"id":100,"default_branch":"main"},"workflow_run":{"head_repository":{"id":100,"full_name":"org/repo"}}}'
  run_hook workflow_run refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for workflow_run on .pr"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_docker_not_called
}

test_fresh_other_events_stay_unmarked() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/tags/v1.0.0
  [ "$hook_status" -eq 0 ] || fail "expected exit 0 for fresh tag push, got $hook_status: $hook_output"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact

  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook merge_group refs/heads/gh-readonly-queue/main/pr-1
  [ "$hook_status" -eq 0 ] || fail "expected exit 0 for fresh merge_group, got $hook_status: $hook_output"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_caches_intact
}

test_unmarked_reused_clears_before_marking_each_tier() {
  setup_case
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_exists "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_reused_cleared

  setup_case
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.pr"
  assert_reused_cleared

  setup_case
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/7/merge
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_reused_cleared

  setup_case
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/tags/v1.0.0
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_reused_cleared
}

test_unmarked_malformed_reused_flag_clears() {
  setup_case
  write_state "$runner_dir" malformed
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_reused_cleared
}

test_fork_pr_refused_in_all_marker_states() {
  fork_pr='{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":200,"full_name":"fork/repo"}}}}'
  deleted_fork_pr='{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":null}}}'
  fork_wf_run='{"repository":{"id":100,"default_branch":"main"},"workflow_run":{"head_repository":{"id":200,"full_name":"fork/repo"}}}'

  setup_case
  write_state "$runner_dir" false
  write_event "$fork_pr"
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected fork PR refusal on fresh sandbox"
  assert_contains "$hook_output" "from forks"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$runner_dir/.branch"
  assert_missing "$runner_dir/.pr"
  assert_docker_not_called

  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event "$fork_pr"
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected fork PR refusal on .trusted sandbox"
  assert_contains "$hook_output" "from forks"
  assert_missing "$runner_dir/.trusted"
  assert_docker_not_called

  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event "$fork_pr"
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected fork PR refusal on .branch sandbox"
  assert_contains "$hook_output" "from forks"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_docker_not_called

  setup_case
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event "$fork_pr"
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected fork PR refusal on .pr sandbox"
  assert_contains "$hook_output" "from forks"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_docker_not_called

  setup_case
  write_state "$runner_dir" true
  write_event "$deleted_fork_pr"
  run_hook pull_request_target refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected deleted fork pull_request_target refusal"
  assert_contains "$hook_output" "a deleted repository"
  assert_docker_not_called

  setup_case
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event "$fork_wf_run"
  run_hook workflow_run refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected fork workflow_run refusal on .pr sandbox"
  assert_contains "$hook_output" "from forks"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_docker_not_called
}

test_conflicting_markers_quarantined() {
  setup_case
  : >"$runner_dir/.trusted"
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for trusted+branch conflict"
  assert_contains "$hook_output" "conflicting trust markers"
  assert_exists "$runner_dir/.trusted"
  assert_exists "$runner_dir/.branch"

  setup_case
  : >"$runner_dir/.trusted"
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected refusal for trusted+pr conflict"
  assert_contains "$hook_output" "conflicting trust markers"
  assert_exists "$runner_dir/.trusted"
  assert_exists "$runner_dir/.pr"

  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected refusal for branch+pr conflict"
  assert_contains "$hook_output" "conflicting trust markers"
  assert_exists "$runner_dir/.branch"
  assert_exists "$runner_dir/.pr"
}

test_empty_and_symlink_markers_fail_closed() {
  setup_case
  : >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected empty .branch marker to fail closed"
  assert_exists "$runner_dir/.branch"

  setup_case
  : >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected empty .pr marker to fail closed"
  assert_exists "$runner_dir/.pr"

  setup_case
  printf '100 refs/heads/develop\n' >"$case_dir/fake-branch"
  ln -s "$case_dir/fake-branch" "$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected symlinked .branch marker to fail closed"
  assert_exists "$runner_dir/.branch"

  setup_case
  printf '100\n' >"$case_dir/fake-pr"
  ln -s "$case_dir/fake-pr" "$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
  run_hook pull_request refs/pull/1/merge
  [ "$hook_status" -ne 0 ] || fail "expected symlinked .pr marker to fail closed"
  assert_exists "$runner_dir/.pr"

  setup_case
  ln -s "$case_dir/does-not-exist" "$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected dangling .branch symlink to refuse main"
  assert_exists "$runner_dir/.branch"

  setup_case
  ln -s "$case_dir/does-not-exist" "$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected dangling .trusted symlink to refuse develop"
  assert_missing "$runner_dir/.trusted"
}

test_missing_event_fields_refused() {
  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook "" refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected missing event name to be refused"
  assert_contains "$hook_output" "does not name the GitHub event"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected missing default_branch to be refused"
  assert_contains "$hook_output" "default branch"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"

  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":0,"default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected invalid repository id 0 to be refused"
  assert_contains "$hook_output" "valid repository id"
  assert_missing "$runner_dir/.branch"

  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":"abc","default_branch":"main"}}'
  run_hook push refs/heads/develop
  [ "$hook_status" -ne 0 ] || fail "expected non-numeric repository id to be refused"
  assert_contains "$hook_output" "valid repository id"
  assert_missing "$runner_dir/.branch"
}

test_unknown_runner_base_and_missing_state_refused() {
  setup_case
  write_state "/etc" false
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected unknown runner base to be refused"
  assert_contains "$hook_output" "unknown base"

  setup_case
  rm -f "$state_file"
  write_event '{"repository":{"id":100,"default_branch":"main"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected missing state file to be refused"
  assert_contains "$hook_output" "job-started hook failed"
}

test_non_main_default_branch_respected() {
  setup_case
  write_state "$runner_dir" false
  write_event '{"repository":{"id":100,"default_branch":"trunk"}}'
  run_hook push refs/heads/main
  [ "$hook_status" -eq 0 ] || fail "expected main branch on trunk-default repo to mark .branch, got $hook_status: $hook_output"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/main"
  assert_missing "$runner_dir/.trusted"

  write_state "$runner_dir" true
  run_hook push refs/heads/trunk
  [ "$hook_status" -ne 0 ] || fail "expected trunk push to be refused on .branch sandbox"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/main"
}

test_tmp_runner_fallback_base_works() {
  setup_case
  mkdir -p "$tmp_runner_dir/cache/go-build" "$tmp_runner_dir/toolcache" "$tmp_runner_dir/work"
  : >"$tmp_runner_dir/cache/go-build/entry"
  printf '100 refs/heads/develop\n' >"$tmp_runner_dir/.branch"
  write_state "$tmp_runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'

  run_hook push refs/heads/develop
  [ "$hook_status" -eq 0 ] || fail "expected exit 0 on /tmp/runner .branch, got $hook_status: $hook_output"
  assert_exists "$tmp_runner_dir/cache/go-build/entry"
  assert_exists "$tmp_runner_dir/toolcache/go/1.27.4"
  assert_file_equals "$tmp_runner_dir/.branch" "100 refs/heads/develop"

  run_hook push refs/heads/main
  [ "$hook_status" -ne 0 ] || fail "expected refusal for main on /tmp/runner .branch"
  assert_file_equals "$tmp_runner_dir/.branch" "100 refs/heads/develop"

  setup_case
  mkdir -p "$tmp_runner_dir/cache/go-build" "$tmp_runner_dir/toolcache" "$tmp_runner_dir/work"
  : >"$tmp_runner_dir/cache/go-build/entry"
  printf '100\n' >"$tmp_runner_dir/.pr"
  write_state "$tmp_runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'

  run_hook pull_request refs/pull/5/merge
  [ "$hook_status" -eq 0 ] || fail "expected exit 0 on /tmp/runner .pr, got $hook_status: $hook_output"
  assert_exists "$tmp_runner_dir/cache/go-build/entry"
  assert_file_equals "$tmp_runner_dir/.pr" "100"
}

test_trim_go_build_cache_on_branch_and_pr_sandboxes() {
  setup_case
  printf '100 refs/heads/develop\n' >"$runner_dir/.branch"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"}}'

  run_hook push refs/heads/develop $((25 * 1024 * 1024))
  [ "$hook_status" -eq 0 ] || fail "expected exit 0 below 30 GB, got $hook_status: $hook_output"
  assert_exists "$runner_dir/cache/go-build/entry"

  run_hook push refs/heads/develop $((35 * 1024 * 1024))
  [ "$hook_status" -eq 0 ] || fail "expected exit 0 above 30 GB, got $hook_status: $hook_output"
  assert_missing "$runner_dir/cache/go-build"
  assert_exists "$runner_dir/cache/xdg/entry"
  assert_exists "$runner_dir/toolcache/cached-tool/sentinel"
  assert_file_equals "$runner_dir/.branch" "100 refs/heads/develop"
  assert_docker_not_called

  setup_case
  printf '100\n' >"$runner_dir/.pr"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'

  run_hook pull_request refs/pull/8/merge $((35 * 1024 * 1024))
  [ "$hook_status" -eq 0 ] || fail "expected exit 0 above 30 GB on .pr, got $hook_status: $hook_output"
  assert_missing "$runner_dir/cache/go-build"
  assert_exists "$runner_dir/cache/xdg/entry"
  assert_exists "$runner_dir/toolcache/cached-tool/sentinel"
  assert_file_equals "$runner_dir/.pr" "100"
  assert_docker_not_called
}

run_test test_fresh_main_push_marks_trusted
run_test test_fresh_schedule_marks_trusted
run_test test_fresh_workflow_dispatch_main_marks_trusted
run_test test_reused_trusted_main_keeps_caches
run_test test_reused_trusted_refuses_develop_push
run_test test_reused_trusted_refuses_same_repo_pr
run_test test_fresh_develop_push_marks_branch_with_repo_and_ref
run_test test_fresh_workflow_dispatch_branch_marks_branch
run_test test_reused_branch_matching_ref_keeps_caches
run_test test_reused_branch_refuses_different_branch_ref
run_test test_reused_branch_refuses_different_repo_id
run_test test_reused_branch_refuses_same_repo_pr
run_test test_reused_branch_refuses_main_schedule_and_privileged_events
run_test test_fresh_same_repo_pr_marks_pr_with_repo_id
run_test test_reused_pr_different_same_repo_pr_keeps_caches
run_test test_reused_pr_refuses_different_repo_id
run_test test_reused_pr_refuses_develop_main_and_privileged_events
run_test test_fresh_other_events_stay_unmarked
run_test test_unmarked_reused_clears_before_marking_each_tier
run_test test_unmarked_malformed_reused_flag_clears
run_test test_fork_pr_refused_in_all_marker_states
run_test test_conflicting_markers_quarantined
run_test test_empty_and_symlink_markers_fail_closed
run_test test_missing_event_fields_refused
run_test test_unknown_runner_base_and_missing_state_refused
run_test test_non_main_default_branch_respected
run_test test_tmp_runner_fallback_base_works
run_test test_trim_go_build_cache_on_branch_and_pr_sandboxes

echo "job-started_test.sh: $passed tests passed"
