#!/bin/sh
# Tests localhost-names.sh on stand-in files. Run: sh hub/github-runner/localhost_names_test.sh
set -eu

runner_dir=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
script="$runner_dir/localhost-names.sh"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

# check <name> <input> <expected hosts line>: runs the script twice on a file
# holding <input> and checks its hosts line, and that the other lines stay.
check() {
  file="$tmp/$1"
  printf '%s\n' "# header" "$2" "networks: files" >"$file"
  sh "$script" "$file"
  sh "$script" "$file"
  got=$(grep '^hosts:' "$file")
  [ "$got" = "$3" ] || fail "$1: hosts line is '$got', want '$3'"
  [ "$(grep -c '^hosts:' "$file")" = 1 ] || fail "$1: more than one hosts line"
  grep -qx '# header' "$file" || fail "$1: lost the header"
  grep -qx 'networks: files' "$file" || fail "$1: lost the networks line"
}

# The line the sandbox platform writes.
check platform 'hosts:          files dns' 'hosts: files myhostname dns'
# Already there: the line is left as written.
check present 'hosts:          files myhostname dns' 'hosts:          files myhostname dns'
check present-last 'hosts: files dns myhostname' 'hosts: files dns myhostname'
# An action that belongs to files stays with it.
check action 'hosts: files [NOTFOUND=return] dns' 'hosts: files [NOTFOUND=return] myhostname dns'
# No files source: myhostname goes first.
check no-files 'hosts: dns' 'hosts: myhostname dns'
# No hosts line at all.
check no-hosts 'passwd: files' 'hosts: files myhostname dns'

# A missing file gets the default line.
sh "$script" "$tmp/missing"
[ "$(cat "$tmp/missing")" = 'hosts: files myhostname dns' ] || fail "missing: wrong content"

# An unchanged file is not rewritten.
printf 'hosts: files myhostname dns\n' >"$tmp/same"
chmod 444 "$tmp/same"
sh "$script" "$tmp/same" || fail "same: rewrote a file that needed no change"

echo "localhost-names: all cases passed"
