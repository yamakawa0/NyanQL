#!/bin/bash
set +x
set +a
set -eu
unset NYANQL_SQLSERVER_LIVE_PASSWORD
umask 077
here=$(cd -P -- "$(dirname -- "$0")" && pwd)
exec python3 -I -B "$here/t01.py" "${1:?候補の保管先を指定してください}" "$here/bundle.sha256"
