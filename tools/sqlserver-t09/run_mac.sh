#!/bin/bash
# レビュー受理後、利用者が一度だけ実行する。
set -u
t09_script=$0
t09_start() (
    set -eu
    set -o pipefail
    cd "$(dirname "$t09_script")/../.."
    test "$#" -eq 1 && [[ "$1" =~ ^[a-f0-9]{40}$ ]] || { echo "受理コミットは40桁の小文字のハッシュを1件指定してください。" >&2; exit 1; }
    test "$(uname -sm)" = "Darwin arm64" || { echo "対象OS・CPUの不一致" >&2; exit 1; }
    export GOMODCACHE=/private/tmp/nyanql-t07-go.WAnSJckb/modules
    export GOCACHE=/private/tmp/nyanql-t07-go.WAnSJckb/gocache
    export PATH="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin:$PATH"
    export GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOENV=off GOFLAGS= DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
    py="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
    echo '1. Git、固定資材、配布候補を照合'
    "$py" -EsB tools/sqlserver-t09/t09.py preflight "$1"
    echo '2. Go、固定ドライバ、専用CA、専用待受を照合'
    go_version=$(go version) && test "$go_version" = "go version go1.27.4 darwin/arm64" || { echo "Go版の照合失敗" >&2; exit 1; }
    driver=$(go list -mod=readonly -m github.com/microsoft/go-mssqldb) && test "$driver" = "github.com/microsoft/go-mssqldb v1.12.0" || { echo "ドライバ版の照合失敗" >&2; exit 1; }
    test -s "$HOME/.config/nyanql-probe/ca.pem" && test -r "$HOME/.config/nyanql-probe/ca.pem" || { echo "専用CAの事前確認失敗" >&2; exit 1; }
    lsof -nP -a -c ssh -iTCP:11433 -sTCP:LISTEN -Fcn | awk '/^c/{cmd=substr($0,2)} cmd=="ssh" && $0=="n127.0.0.1:11433"{ok=1} END{exit !ok}' || { echo '専用待受の照合失敗' >&2; exit 1; }
    echo '3. T09を1回実施'
    "$py" -EsB tools/sqlserver-t09/t09.py live "$1"
)
t09_start "$@"
t09_result=$?
printf 'T09_exit=%s\n' "$t09_result"
exit "$t09_result"
