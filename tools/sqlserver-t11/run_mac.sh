#!/bin/bash
# レビュー受理後、利用者が一度だけ実行する。
set -u
t11_script=$0
t11_start() (
    set -eu
    set -o pipefail
    cd "$(dirname "$t11_script")/../.."
    test "$#" -eq 1 && [[ "$1" =~ ^[a-f0-9]{40}$ ]] || { echo "受理コミットは40桁の小文字のハッシュを1件指定してください。" >&2; exit 1; }
    test "$(uname -sm)" = "Darwin arm64" || { echo "対象OS・CPUの不一致" >&2; exit 1; }
    export GOMODCACHE=/private/tmp/nyanql-t07-go.WAnSJckb/modules
    export GOCACHE=/private/tmp/nyanql-t07-go.WAnSJckb/gocache
    export PATH="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin:$PATH"
    export GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOENV=off GOFLAGS= DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
    py="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
    echo '1. Git、固定資材、配布候補を照合'
    "$py" -EsB tools/sqlserver-t11/t11.py preflight "$1"
    echo '2. Go、固定ドライバ、専用CA、専用待受を照合してT11を1回実施'
    "$py" -EsB tools/sqlserver-t11/t11.py live "$1"
)
t11_start "$@"
t11_result=$?
printf 'T11_exit=%s\n' "$t11_result"
exit "$t11_result"
