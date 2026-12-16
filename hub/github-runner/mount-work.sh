#!/bin/sh
# Usage: mount-work <work tree> <runner work folder>
#
# Puts the runner's work folder (/actions-runner/_work) on the work tree of the
# cache volume. It must be a bind mount, not a symlink: git resolves symlinks
# in a repository's path, and actions/checkout v6 scopes the job token with
# includeIf.gitdir:<workspace>/.git, so behind a symlink git never loads the
# token and every fetch of a private repository fails.
#
# Runs before every job, after start-runner cleaned the work tree. A job runs
# as root and can mount its own tree on or under the work folder, so no mount
# found there is trusted: all of them are removed and the cleaned work tree is
# bound again. If they cannot be removed the runner does not start.
set -eu

work=$1
target=$2
mountinfo=${MOUNTWORK_MOUNTINFO:-/proc/self/mountinfo}

# mounted: a mount sits on the work folder or anywhere under it.
mounted() {
  awk -v mp="$target" '$5 == mp || index($5, mp "/") == 1 { found = 1 } END { exit !found }' "$mountinfo" 2>/dev/null
}

tries=0
while mounted; do
  tries=$((tries + 1))
  if [ "$tries" -gt 10 ]; then
    echo "Could not unmount everything on $target: not starting the runner." >&2
    exit 1
  fi
  umount -R "$target" 2>/dev/null || umount -l "$target" 2>/dev/null || true
done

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
