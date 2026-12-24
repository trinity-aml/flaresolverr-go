#!/usr/bin/env bash
# Starts an image, waits until it is healthy and has its browser open a page.
# Usage: .github/smoke-image.sh IMAGE      (ENGINE=podman for Podman)
set -euo pipefail
engine=${ENGINE:-docker}
id=$("$engine" run -d "$1")
finish() {
    status=$?
    [[ $status == 0 ]] || "$engine" logs "$id" 2>&1 | tail -40
    "$engine" rm -f "$id" > /dev/null
    exit "$status"
}
trap finish EXIT

health=
for _ in $(seq 60); do
    health=$("$engine" inspect --format '{{.State.Health.Status}}' "$id")
    [[ $health != healthy ]] || break
    sleep 1
done
echo "health: $health"
[[ $health == healthy ]]

# Its own address: a page that needs no network.
answer=$("$engine" exec "$id" curl -sS -m 90 -H 'Content-Type: application/json' \
    -d '{"cmd": "request.get", "url": "http://127.0.0.1:8191/health"}' http://127.0.0.1:8191/v1)
echo "$answer" | cut -c1-600
grep -qF '{"status":"ok","message":"Challenge not detected!"' <<< "$answer"
grep -qF '{\"status\":\"ok\"}' <<< "$answer"
echo "the browser works"
