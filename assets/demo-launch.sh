#!/bin/sh
# Open a shell with a fresh, synthetic recall history.
set -eu
umask 077
repo=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
scratch=$(mktemp -d /tmp/recall-demo.XXXXXX)
trap 'rm -rf "$scratch"' EXIT

# Keep Go's existing caches available after switching to the demo home.
export GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)"
export HOME="$scratch/home" RECALL_SOVA_URL=off
unset RECALL_INDEX SOVA_URL PI_SESSION_ID HISTFILE PROMPT_COMMAND
mkdir -p "$HOME"

cd "$repo"
tag=$(git describe --tags --abbrev=0 --match 'v[0-9]*')
go build -ldflags "-X main.version=${tag#v}" -o "$scratch/recall" .
python3 scripts/demo/corpus.py "$HOME"

cd "$HOME"
export PATH="$scratch:$PATH" PS1='~ $ '
clear
bash --noprofile --norc -i
