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
test_timeout=90s
scenarios=()
case "${2:-connection}" in
  connection) test_name=TestSQLServerLiveConnection; config_env=NYANQL_SQLSERVER_LIVE_CONFIG ;;
  output) test_name=TestR05LiveOutput; config_env=NYANQL_SQLSERVER_OUTPUT_CONFIG ;;
  types) test_name=TestR06LiveTypes; config_env=NYANQL_SQLSERVER_TYPES_CONFIG ;;
  json) test_name=TestR06LiveJSON; config_env=NYANQL_SQLSERVER_JSON_CONFIG ;;
  timeout) test_name=TestR03LiveTimeout; config_env=NYANQL_SQLSERVER_TIMEOUT_CONFIG; test_timeout=180s ;;
  transaction) test_name=TestR07LiveTransaction; config_env=NYANQL_SQLSERVER_TRANSACTION_CONFIG; test_timeout=150s
    scenarios=(複数SQL正常 共有JS正常 複数SQL重複 共有JS重複 共有JS例外捕捉) ;;
  concurrency) test_name=TestR07LiveConcurrency; config_env=NYANQL_SQLSERVER_CONCURRENCY_CONFIG; test_timeout=240s
    scenarios=(C01 C02 C03 C04 C05 C06 C07 C08) ;;
  disconnect) test_name=TestR03LiveDisconnect; config_env=NYANQL_SQLSERVER_DISCONNECT_CONFIG; test_timeout=240s
    scenarios=(D01 D02 D02/複数SQL D02/共有JS D03 D04 D05 D06) ;;
  *) printf '%s\n' '試験名はconnection、output、types、json、timeout、transaction、concurrencyまたはdisconnectを指定してください。' >&2; exit 2 ;;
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
  ./nyanql.test -test.run="^$test_name$" -test.v -test.timeout="$test_timeout" >"$run/result.log" 2>&1 || status=$?
unset secret
if [[ "$status" -eq 0 ]] && ! grep -Eq "^--- PASS: ${test_name} \\(" "$run/result.log"; then
  printf '%s\n' '対象試験の成功を確認できません（スキップまたは未実行）。' >&2
  status=1
fi
if [[ "$status" -eq 0 && ${#scenarios[@]} -gt 0 ]]; then
  for scenario in "${scenarios[@]}"; do
    if ! grep -Eq "^[[:space:]]+--- PASS: ${test_name}/${scenario} \\(" "$run/result.log"; then
      printf '対象ケースの成功を確認できません（%s）。\n' "$scenario" >&2
      status=1
    fi
  done
fi
date -u '+%Y-%m-%dT%H:%M:%SZ' > "$run/ended-utc.txt"
printf '%d\n' "$status" >"$run/exit-code.txt"
cat "$run/result.log"
printf '終了コード %d\n記録先 %s\n' "$status" "$run"
exit "$status"
