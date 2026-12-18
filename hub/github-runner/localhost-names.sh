#!/bin/sh
# Adds myhostname to the hosts line of nsswitch.conf, so localhost and every
# *.localhost name resolve to loopback (RFC 6761), as they do on GitHub-hosted
# runners. The Dockerfile already does this, but the sandbox platform writes its
# own /etc/nsswitch.conf when it creates a sandbox, so start-runner runs this
# again before each job. Takes another file to edit as its argument (tests).
set -eu

file=${1:-/etc/nsswitch.conf}

if [ ! -e "$file" ]; then
  printf 'hosts: files myhostname dns\n' >"$file"
  exit 0
fi

# myhostname goes right after files and any [STATUS=action] that belongs to it,
# or first when the line has no files source. Other sources keep their order.
new=$(awk '
  /^hosts:/ && !seen {
    seen = 1
    for (i = 2; i <= NF; i++) if ($i == "myhostname") { print; next }
    out = "hosts:"
    added = 0
    for (i = 2; i <= NF; i++) {
      out = out " " $i
      if (!added && $i == "files") {
        while (i < NF && substr($(i + 1), 1, 1) == "[") { i++; out = out " " $i }
        out = out " myhostname"
        added = 1
      }
    }
    if (!added) out = "hosts: myhostname" substr(out, 7)
    print out
    next
  }
  { print }
  END { if (!seen) print "hosts: files myhostname dns" }
' "$file")

# Rewrite in place, so a file the platform bind-mounts keeps working.
[ "$new" = "$(cat "$file")" ] || printf '%s\n' "$new" >"$file"
