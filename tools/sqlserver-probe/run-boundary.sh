#!/bin/bash
set +x
set +a
set -eu
umask 077
unset probe_password NYANQL_PROBE_PASSWORD
trap 'unset probe_password NYANQL_PROBE_PASSWORD' EXIT

# ビルド済みバイナリとログは作業ツリー外の同じ専用ディレクトリに置く。
cd -P -- "${1:?境界試験のビルド先を指定してください}"
/usr/bin/shasum -a 256 -c bundle.sha256 >/dev/null
export NYANQL_PROBE_HOST=127.0.0.1 NYANQL_PROBE_PORT=11433
export NYANQL_PROBE_DATABASE=nyanql_sqlserver_test NYANQL_PROBE_USER=nyanql_probe_login
export NYANQL_PROBE_CA_FILE="$HOME/.config/nyanql-probe/ca.pem"
if [[ ! -r "$NYANQL_PROBE_CA_FILE" || ! -s "$NYANQL_PROBE_CA_FILE" ]]; then
  printf '%s\n' '試験用CAファイルを読み取れません。' >&2
  exit 2
fi
run_dir=$(mktemp -d "$PWD/run.XXXXXXXX")
cp build-info.txt bundle.sha256 "$run_dir/"
printf '専用ログインのパスワード（非表示） ' >/dev/tty
if ! IFS= read -r -s probe_password </dev/tty || [[ -z "$probe_password" ]]; then
  printf '\n%s\n' '入力を取得できませんでした。' >/dev/tty
  exit 2
fi
printf '\n' >/dev/tty
date -u '+%Y-%m-%dT%H:%M:%SZ' >"$run_dir/started-utc.txt"
status=0
NYANQL_PROBE_PASSWORD="$probe_password" ./sqlserver-probe -boundary >"$run_dir/stdout.log" 2>"$run_dir/stderr.log" || status=$?
unset probe_password
date -u '+%Y-%m-%dT%H:%M:%SZ' >"$run_dir/ended-utc.txt"
printf '%d\n' "$status" >"$run_dir/exit-code.txt"
cat "$run_dir/stdout.log"
cat "$run_dir/stderr.log" >&2
printf '調査終了コード %d\n記録先 %s\n' "$status" "$run_dir"
exit "$status"
