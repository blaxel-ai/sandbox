#!/bin/sh
# Usage: mount-work <work tree> <runner work folder>
#
# Puts the runner's work folder (/actions-runner/_work) on the work tree of the
# cache volume. It must be a bind mount, not a symlink: git resolves symlinks
# in a repository's path, and actions/checkout v6 scopes the job token with
# includeIf.gitdir:<workspace>/.git, so behind a symlink git never loads the
# token and every fetch of a private repository fails.
set -eu

work=$1
target=$2
mountinfo=${MOUNTWORK_MOUNTINFO:-/proc/self/mountinfo}

mounted() {
  awk -v mp="$target" '$5 == mp { found = 1 } END { exit !found }' "$mountinfo" 2>/dev/null
}

mounted && exit 0

# A symlink (the layout before this script) or a leftover folder.
if [ -L "$target" ] || [ -e "$target" ]; then
  rm -rf "$target"
fi
mkdir -p "$work" "$target"

if mount --bind "$work" "$target"; then
  exit 0
fi

echo "Could not bind-mount $work on $target: using a symlink, through which actions/checkout v6 cannot authenticate." >&2
rmdir "$target"
ln -s "$work" "$target"
