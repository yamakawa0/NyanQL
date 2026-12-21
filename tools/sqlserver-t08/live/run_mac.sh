#!/bin/bash
# 総合レビュー担当者が今回の準備を受理し、ユーザーが実施を決めた後のコマンド。
set -u
t08_preflight() (
    set -eu
    cd /Users/tota/workspace/codex/NyanQL
    echo '1. レビューで受理されたコミットを照合'
    test "$#" -ge 1 && test "$#" -le 2 || exit 1
    t08_mode=${2-live}
    case "$t08_mode" in live|check) ;; *) exit 1 ;; esac
    [[ "$1" =~ ^[0-9a-f]{40}$ ]]
    t08_git_check() {
        local label="$1" expected="$2" actual
        shift 2
        actual="$(git "$@")" || { printf '%sを取得できませんでした。\n' "$label" >&2; return 1; }
        if [ "$actual" != "$expected" ]; then
            printf '%sが開始条件と一致しません。\n' "$label" >&2
            return 1
        fi
    }
    t08_git_check ブランチ feature/sqlserver rev-parse --abbrev-ref HEAD
    t08_git_check HEAD "$1" rev-parse HEAD
    t08_git_check 追跡先 origin/feature/sqlserver rev-parse --abbrev-ref --symbolic-full-name '@{u}'
    t08_git_check 追跡先コミット "$1" rev-parse '@{u}'
    t08_git_check 作業ツリーの状態 '' status --porcelain
    echo '2. macOS、Python、Go、ドライバ、固定資材を照合'
    test "$(uname -sm)" = "Darwin arm64"
    t08_python="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
    t08_cache=/private/tmp/nyanql-t07-go.WAnSJckb
    export GOMODCACHE="$t08_cache/modules" GOCACHE="$t08_cache/gocache"
    export PATH="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin:$PATH"
    export GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOENV=off DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
    test "$(go version)" = "go version go1.27.4 darwin/arm64"
    test "$(go list -mod=readonly -m github.com/microsoft/go-mssqldb)" = "github.com/microsoft/go-mssqldb v1.12.0"
    "$t08_python" -E -s -B -c 'import sys; assert sys.version_info[:2] == (3,12); sys.path.insert(0,"tools/sqlserver-t08/live"); import suite; suite.verify()'
    echo '3. 専用CAとSSHのローカル待受を照合'
    test -s "$HOME/.config/nyanql-probe/ca.pem" && test -r "$HOME/.config/nyanql-probe/ca.pem" || exit 1
    lsof -nP -a -c ssh -iTCP:11433 -sTCP:LISTEN -Fcn | awk '/^c/{cmd=substr($0,2)} cmd=="ssh" && $0=="n127.0.0.1:11433"{found=1} END{exit !found}'
    printf '4. 実行モード %s を1回実施\n' "$t08_mode"
    "$t08_python" -E -s -B tools/sqlserver-t08/live/run_live.py "$t08_mode"
)
echo '結果保存先は実行器が作成時に表示します。事前確認で停止した場合は結果原本はありません。'
t08_preflight "$@"
t08_exit=$?
printf 'T08_exit=%s\n' "$t08_exit"
exit "$t08_exit"
