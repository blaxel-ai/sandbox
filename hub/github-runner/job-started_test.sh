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

for helper in stop-job-processes clear-binfmt-misc; do
  cat >"$bin_dir/$helper" <<EOF
#!/bin/sh
echo $helper >>"\$TEST_HELPER_LOG"
exit "\${TEST_HELPER_STATUS:-0}"
EOF
done

chmod +x "$bin_dir/docker" "$bin_dir/sleep" "$bin_dir/df" "$bin_dir/stop-job-processes" "$bin_dir/clear-binfmt-misc"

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
  actor=
  triggering_actor=
  head_ref=
  helper_status=
  case_dir=$tmp/case-$case_num
  runner_dir=$case_dir/runner
  tmp_runner_dir=$case_dir/tmp-runner
  opt_toolcache=$case_dir/opt-toolcache
  state_file=$case_dir/state
  event_file=$case_dir/event.json
  docker_log=$case_dir/docker.log
  helper_log=$case_dir/helpers.log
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
  : >"$helper_log"

  sed \
    -e "s#/var/run/blaxel-runner#$state_file#g" \
    -e "s#/usr/local/bin/#$bin_dir/#g" \
    -e "s#/tmp/runner#$tmp_runner_dir#g" \
    -e "s#/runner |#$runner_dir |#g" \
    -e "s#/opt/toolcache#$opt_toolcache#g" \
    -e "s#/proc/#$case_dir/proc/#g" \
    "$script" >"$staged_script"

  if grep -Eq '/var/run/blaxel-runner|/usr/local/bin/|/opt/toolcache|/tmp/runner|(^|[^A-Za-z0-9_.-])(/proc/|/runner \|)' "$staged_script"; then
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
  # Set every variable the hook reads, so a CI runner's own values never leak in.
  hook_output=$(
    PATH="$bin_dir:$PATH" \
      TEST_DOCKER_LOG="$docker_log" \
      TEST_DF_USED_KB="$hook_df_kb" \
      TEST_HELPER_LOG="$helper_log" \
      TEST_HELPER_STATUS="${helper_status:-0}" \
      GITHUB_EVENT_NAME="$hook_event" \
      GITHUB_REF="$hook_ref" \
      GITHUB_REF_NAME="${hook_ref#refs/heads/}" \
      GITHUB_HEAD_REF="${head_ref:-}" \
      GITHUB_ACTOR="${actor:-octocat}" \
      GITHUB_TRIGGERING_ACTOR="${triggering_actor:-octocat}" \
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

repo_event='{"repository":{"id":100,"default_branch":"main"}}'
same_repo_pr='{"repository":{"id":100,"default_branch":"main"},"pull_request":{"head":{"repo":{"id":100,"full_name":"org/repo"}}}}'
same_repo_wf_run='{"repository":{"id":100,"default_branch":"main"},"workflow_run":{"head_repository":{"id":100,"full_name":"org/repo"}}}'

assert_ok() {
  [ "$hook_status" -eq 0 ] || fail "expected exit 0, got $hook_status: $hook_output"
}

assert_refused() {
  [ "$hook_status" -ne 0 ] || fail "expected the job to be refused: $1"
  assert_contains "$hook_output" "$2"
}

test_fresh_trusted_events_mark_trusted() {
  for run in "push refs/heads/main" "push refs/heads/develop" "push refs/heads/feature/x" \
    "workflow_dispatch refs/heads/release-1" "schedule refs/heads/main" "merge_group refs/heads/gh-readonly-queue/main/pr-1" \
    "pull_request refs/pull/42/merge"; do
    setup_case
    write_state "$runner_dir" false
    case "$run" in
    pull_request*) write_event "$same_repo_pr" ;;
    *) write_event "$repo_event" ;;
    esac
    # shellcheck disable=SC2086
    run_hook $run
    assert_ok
    assert_exists "$runner_dir/.trusted"
    assert_caches_intact
    assert_exists "$case_dir/tmp"
    assert_exists "$case_dir/gotmp"
  done
}

test_reused_trusted_shares_across_branches_and_prs() {
  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event "$repo_event"
  run_hook push refs/heads/main
  assert_ok
  run_hook push refs/heads/develop
  assert_ok
  write_event "$same_repo_pr"
  run_hook pull_request refs/pull/42/merge
  assert_ok
  write_event "$repo_event"
  run_hook merge_group refs/heads/gh-readonly-queue/main/pr-42
  assert_ok
  assert_exists "$runner_dir/.trusted"
  assert_caches_intact
}

test_reused_trusted_refuses_untrusted_runs() {
  for kind in pull_request_target workflow_run release dependabot_actor dependabot_triggering dependabot_head_ref dependabot_push; do
    setup_case
    : >"$runner_dir/.trusted"
    write_state "$runner_dir" true
    event=push
    ref=refs/heads/main
    write_event "$repo_event"
    case "$kind" in
    pull_request_target) event=pull_request_target && write_event "$same_repo_pr" ;;
    workflow_run) event=workflow_run && write_event "$same_repo_wf_run" ;;
    release) event=release ;;
    dependabot_actor) actor='dependabot[bot]' ;;
    dependabot_triggering) triggering_actor='dependabot[bot]' ;;
    dependabot_head_ref) event=pull_request ref=refs/pull/7/merge head_ref=dependabot/npm_and_yarn/x && write_event "$same_repo_pr" ;;
    dependabot_push) ref=refs/heads/dependabot/go_modules/y ;;
    esac
    run_hook "$event" "$ref"
    assert_refused "$kind on a warm sandbox" "keeps warm"
    assert_missing "$runner_dir/.trusted"
    assert_docker_not_called
  done
}

test_fresh_untrusted_runs_stay_unmarked() {
  for kind in pull_request_target workflow_run release dependabot; do
    setup_case
    write_state "$runner_dir" false
    event=$kind
    write_event "$repo_event"
    case "$kind" in
    pull_request_target) write_event "$same_repo_pr" ;;
    workflow_run) write_event "$same_repo_wf_run" ;;
    dependabot) event=push actor='dependabot[bot]' ;;
    esac
    run_hook "$event" refs/heads/main
    assert_ok
    assert_missing "$runner_dir/.trusted"
    assert_caches_intact
  done
}

test_unmarked_reused_clears_before_marking() {
  setup_case
  write_state "$runner_dir" true
  write_event "$same_repo_pr"
  run_hook pull_request refs/pull/3/merge
  assert_ok
  assert_reused_cleared
  assert_exists "$runner_dir/.trusted"
  assert_exists "$runner_dir/toolcache"

  setup_case
  write_state "$runner_dir" true
  write_event "$same_repo_pr"
  run_hook pull_request_target refs/heads/main
  assert_ok
  assert_reused_cleared
  assert_missing "$runner_dir/.trusted"

  setup_case
  write_state "$runner_dir" garbage
  write_event "$repo_event"
  run_hook push refs/heads/main
  assert_ok
  assert_reused_cleared
  assert_exists "$runner_dir/.trusted"
}

test_forks_and_invalid_repo_ids_refused() {
  for event_json in \
    '{"repository":{"id":100},"pull_request":{"head":{"repo":{"id":200,"full_name":"fork/repo"}}}}' \
    '{"repository":{"id":100},"pull_request":{"head":{"repo":null}}}' \
    '{"repository":{"id":0},"pull_request":{"head":{"repo":{"id":0,"full_name":"org/repo"}}}}' \
    '{"repository":{"id":"abc"},"pull_request":{"head":{"repo":{"id":"abc","full_name":"org/repo"}}}}' \
    '{"repository":{},"pull_request":{"head":{"repo":{"full_name":"org/repo"}}}}'; do
    for marked in no yes; do
      setup_case
      [ "$marked" = no ] || : >"$runner_dir/.trusted"
      write_state "$runner_dir" true
      write_event "$event_json"
      run_hook pull_request refs/pull/1/merge
      assert_refused "fork or invalid id $event_json" "from forks"
      assert_missing "$runner_dir/.trusted"
      assert_docker_not_called
    done
  done

  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event '{"repository":{"id":100},"workflow_run":{"head_repository":{"id":200,"full_name":"fork/repo"}}}'
  run_hook workflow_run refs/heads/main
  assert_refused "fork workflow_run" "fork/repo"
  assert_missing "$runner_dir/.trusted"
}

test_symlinked_trusted_marker_counts_as_present() {
  setup_case
  ln -s "$case_dir/does-not-exist" "$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event "$repo_event"
  run_hook push refs/heads/main
  assert_ok
  assert_docker_not_called

  write_event "$same_repo_pr"
  run_hook pull_request_target refs/heads/main
  assert_refused "pull_request_target on a symlinked marker" "keeps warm"
  assert_missing "$runner_dir/.trusted"
  assert_missing "$case_dir/does-not-exist"
}

test_missing_event_name_refused() {
  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event "$repo_event"
  run_hook "" refs/heads/main
  assert_refused "missing event name" "does not name the GitHub event"
  assert_missing "$runner_dir/.trusted"
  assert_docker_not_called
}

test_pre_job_helpers_are_best_effort() {
  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event "$repo_event"
  helper_status=1
  run_hook push refs/heads/main
  assert_ok
  assert_contains "$hook_output" "Could not stop leftover processes"
  assert_contains "$hook_output" "Could not reset binfmt_misc"
  grep -qx stop-job-processes "$helper_log" || fail "expected stop-job-processes to run"
  grep -qx clear-binfmt-misc "$helper_log" || fail "expected clear-binfmt-misc to run"
  assert_exists "$runner_dir/.trusted"
  assert_caches_intact
}

test_unknown_runner_base_and_missing_state_refused() {
  setup_case
  write_state "/etc" false
  write_event "$repo_event"
  run_hook push refs/heads/main
  assert_refused "unknown runner base" "unknown base"

  setup_case
  rm -f "$state_file"
  write_event "$repo_event"
  run_hook push refs/heads/main
  assert_refused "missing state file" "job-started hook failed"
}

test_tmp_runner_fallback_base_works() {
  setup_case
  mkdir -p "$tmp_runner_dir/cache/go-build" "$tmp_runner_dir/toolcache" "$tmp_runner_dir/work"
  : >"$tmp_runner_dir/cache/go-build/entry"
  : >"$tmp_runner_dir/.trusted"
  write_state "$tmp_runner_dir" true
  write_event "$repo_event"
  run_hook push refs/heads/develop
  assert_ok
  assert_exists "$tmp_runner_dir/cache/go-build/entry"
  assert_exists "$tmp_runner_dir/toolcache/go/1.27.4"
  assert_exists "$tmp_runner_dir/.trusted"

  write_event "$same_repo_pr"
  run_hook pull_request_target refs/heads/main
  assert_refused "pull_request_target on /tmp/runner" "keeps warm"
  assert_missing "$tmp_runner_dir/.trusted"
}

test_trim_go_build_cache() {
  setup_case
  : >"$runner_dir/.trusted"
  write_state "$runner_dir" true
  write_event "$repo_event"
  run_hook push refs/heads/develop $((25 * 1024 * 1024))
  assert_ok
  assert_exists "$runner_dir/cache/go-build/entry"

  run_hook push refs/heads/develop $((35 * 1024 * 1024))
  assert_ok
  assert_missing "$runner_dir/cache/go-build"
  assert_exists "$runner_dir/cache/xdg/entry"
  assert_exists "$runner_dir/toolcache/cached-tool/sentinel"
  assert_exists "$runner_dir/.trusted"
  assert_docker_not_called
}

run_test test_fresh_trusted_events_mark_trusted
run_test test_reused_trusted_shares_across_branches_and_prs
run_test test_reused_trusted_refuses_untrusted_runs
run_test test_fresh_untrusted_runs_stay_unmarked
run_test test_unmarked_reused_clears_before_marking
run_test test_forks_and_invalid_repo_ids_refused
run_test test_symlinked_trusted_marker_counts_as_present
run_test test_missing_event_name_refused
run_test test_pre_job_helpers_are_best_effort
run_test test_unknown_runner_base_and_missing_state_refused
run_test test_tmp_runner_fallback_base_works
run_test test_trim_go_build_cache

echo "job-started_test.sh: $passed tests passed"
