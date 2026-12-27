#!/bin/sh
# Use only the runtime modules and this external consumer, never the CLI.
set -eu
cd "$(dirname "$0")"
example=$PWD
root=$(cd ../.. && pwd)
tmp=$(mktemp -d)
trap 'rm -f "$tmp/go.work" "$tmp/go.work.sum"; rmdir "$tmp"' EXIT
export GOWORK="$tmp/go.work"
(cd "$tmp" && go work init "$example" "$root/workspace" "$root/agent" "$root/ai-tool-loop" "$root/ai-sdk" "$root/compression")
case "${1:-run}" in
  run) go run . ;;
  test) go test -race ./... ;;
  *) echo "Usage: sh run.sh [run|test]" >&2; exit 2 ;;
esac
