#!/bin/bash
set +x
set +a
set -eu
umask 077
unset secret NYANQL_SQLSERVER_LIVE_PASSWORD
trap 'unset secret NYANQL_SQLSERVER_LIVE_PASSWORD' EXIT
cd -P -- "${1:?作業ツリー外の試験バイナリのディレクトリを指定してください}"
shasum -a 256 -c bundle.sha256 >/dev/null
if [[ ! -s "$HOME/.config/nyanql-probe/ca.pem" || ! -r "$HOME/.config/nyanql-probe/ca.pem" ]]; then
  printf '%s\n' '試験用CAファイルを読み取れません。' >&2
  exit 2
fi
case "${2:-connection}" in
  connection) test_name=TestSQLServerLiveConnection; config_env=NYANQL_SQLSERVER_LIVE_CONFIG ;;
  output) test_name=TestR05LiveOutput; config_env=NYANQL_SQLSERVER_OUTPUT_CONFIG ;;
  types) test_name=TestR06LiveTypes; config_env=NYANQL_SQLSERVER_TYPES_CONFIG ;;
  json) test_name=TestR06LiveJSON; config_env=NYANQL_SQLSERVER_JSON_CONFIG ;;
  *) printf '%s\n' '試験名はconnection、output、typesまたはjsonを指定してください。' >&2; exit 2 ;;
esac
if [[ "$(./nyanql.test -test.list "^$test_name$")" != "$test_name" ]]; then
  printf '%s\n' '指定した試験がバイナリに存在しません。' >&2
  exit 2
fi
run=$(mktemp -d "$PWD/run.XXXXXXXX")
cp build-info.txt bundle.sha256 "$run/"
cat > "$run/config.json" <<'JSON'
{
  "DBType":"sqlserver", "DBHost":"127.0.0.1", "DBPort":"11433",
  "DBName":"nyanql_sqlserver_test", "DBUser":"nyanql_probe_login",
  "DBPasswordEnv":"NYANQL_SQLSERVER_LIVE_PASSWORD",
  "DBCAFile":"${HOME}/.config/nyanql-probe/ca.pem", "DBTrustServerCertificate":false,
  "MaxOpenConnections":2, "MaxIdleConnections":2
}
JSON
printf '専用ログインのパスワード（非表示） ' >/dev/tty
if ! IFS= read -r -s secret </dev/tty || [[ -z "$secret" ]]; then
  printf '\n%s\n' '入力を取得できませんでした。' >/dev/tty
  exit 2
fi
printf '\n' >/dev/tty
date -u '+%Y-%m-%dT%H:%M:%SZ' > "$run/started-utc.txt"
status=0
export "$config_env=$run/config.json"
NYANQL_SQLSERVER_LIVE_PASSWORD="$secret" \
  ./nyanql.test -test.run="^$test_name$" -test.v -test.timeout=90s >"$run/result.log" 2>&1 || status=$?
unset secret
date -u '+%Y-%m-%dT%H:%M:%SZ' > "$run/ended-utc.txt"
printf '%d\n' "$status" >"$run/exit-code.txt"
cat "$run/result.log"
printf '終了コード %d\n記録先 %s\n' "$status" "$run"
exit "$status"
