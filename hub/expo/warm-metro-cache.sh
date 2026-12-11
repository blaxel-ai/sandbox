#!/bin/sh
set -eu

origin=http://localhost:8081

npx expo start --web --port 8081 &
server=$!

until curl -sf -o /dev/null "$origin/status"; do
  kill -0 "$server"
  sleep 1
done

page=$(curl -sf -H 'accept: text/html' "$origin/")
for bundle in $(printf '%s\n' "$page" | grep -o '"/[^"]*\.bundle?[^"]*"' | tr -d '"' | sed 's/&amp;/\&/g' | sort -u); do
  source=$(curl -sf "$origin$bundle")
  for chunk in $(printf '%s\n' "$source" | grep -o '"/[^"]*\.bundle?platform=web[^"]*"' | tr -d '"' | sort -u); do
    curl -sf -o /dev/null "$origin$chunk"
  done
done

for platform in android ios; do
  manifest=$(curl -sf -H "expo-platform: $platform" -H 'accept: application/expo+json,application/json' "$origin/")
  curl -sf -o /dev/null "$(printf '%s' "$manifest" | node -p 'JSON.parse(require("fs").readFileSync(0, "utf8")).launchAsset.url')"
done

kill "$server"
wait "$server"
