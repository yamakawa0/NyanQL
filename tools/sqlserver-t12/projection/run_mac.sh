#!/bin/bash
# レビュー後の読み取り専用試験。引数は受理された準備コミット。
set -u
run_projection() (
    set -eu
    cd "$(dirname "$0")/../../.."
    test "$#" -eq 1 && [[ "$1" =~ ^[a-f0-9]{40}$ ]] || exit 1
    export GOMODCACHE=/private/tmp/nyanql-t07-go.WAnSJckb/modules
    export GOCACHE=/private/tmp/nyanql-t07-go.WAnSJckb/gocache
    export PATH="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin:$PATH"
    export GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOENV=off GOFLAGS= CGO_ENABLED=1
    export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
    "$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -EsB tools/sqlserver-t12/projection/projection.py live "$1"
)
run_projection "$@"
code=$?
printf 'T12_D_exit=%s\n' "$code"
exit "$code"
