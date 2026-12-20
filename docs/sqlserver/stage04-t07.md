# 段階04 T07　トランザクション

**T07は試験準備・単体試験・オフライン検証完了、ChatGPTレビュー待ち。T07実DB試験は未実施・未判定。** 開始時のブランチは `feature/sqlserver`。HEAD・追跡先・リモート先端は `3723a44d02fce64a68010950b8e9cfaef7208c5b` で一致し、作業ツリーはクリーンだった。リポジトリの規約ファイルは `agent.md`。今回の指示に従い、T06資材一覧が参照する `main_test.go` を保全し、追加Go試験を `stage04_t07_test.go` に置いた。

開発指示書v1.0のR07・T07、8.2の専用DB・専用ログイン・合成データの条件、第9章の「2件目のNOT NULL違反で先行書込みも取り消す」試験例を適用した。更新件数の扱いは12月3日の作成者回答に従う。2つのINSERTの成否、トランザクションの境界、別接続が見る確定状態を照合する。[作成者回答](clarifications-2026-12-03.md) ／ [段階04計画](stage04-test-plan.md) ／ [T06の総合レビュー](stage04-t06.md#t06-accepted)

## 経路とトランザクションの管理主体

| 経路 | 入口と管理主体 | 今回と後日の確認範囲 |
| --- | --- | --- |
| A　SQL APIの直接実行 | 固定設定の `pair` にSQLを2ファイル登録。HTTPの `handleRequestWithSnapshot` は複数ファイルを検出して自らBegin、最後にCommit、途中失敗ではRollbackする。内部APIの `executeSQLAPIInExecution` も `execution == nil && len(sqlFiles) > 1` のとき自身でTxを開始する | 実設定をロードし、HTTPハンドラを `httptest.NewRecorder` で5要求、別に `callNyanAPIInExecution(..., nil)` で5要求計測。ポートは不要。段階03の実DB証跡は内部APIの直接実行を補う |
| B　JS → nyanCallMe → 複数SQL API | MCPツール `transaction` のJSが `pair` を呼ぶ。子APIは親の `sqlExecution` を引き継ぐ。1件目のExecで共有Txを開始し、子から戻った後に親JSが確定する | 同一の設定・JS・SQLでGo計測、固定候補のSQLite予行を実施。後日のSQL Serverも同じstdio入口 |
| C　JS → nyanRunSQL × 2 | 1回のJS内で2ファイルを順に実行。初回Execで接続を専有し、共有Txを遅延開始する。例外を伝播するケースと、JS内で捕捉して成功値を返そうとするケースを用意 | Bと同じ。各Execの件数、JSの到達点、失敗後の確定行を照合 |

B・Cともに `sqlExecution.fail` が最初の失敗を保持する。JSが例外を捕捉しても所有者の `commit` は保持した失敗を返し、`close` がRollbackと接続返却を行う。固定候補のMCP設定検証ではツールの参照先にJSが必要で、通常JSのnyanCallMeは親の共有Txを渡す。このstdio試験でAの固定候補実測は得られない。Aは上記のGoハンドラ・内部API計測と段階03の独立観測を組み合わせる。固定候補のHTTP入口そのものは未確認で、公開経路を扱うT12の際に対象範囲を確認する。[固定製品と同じ実装](../../main.go) ／ [T07のGo計測](../../stage04_t07_test.go) ／ [実設定](../../tools/sqlserver-t07/api.json)

## ケースと固定期待値

両ファイルは同じ実行固有表へのINSERT。1件目はキー・値を別引数で挿入し、2件目は値に `NULLIF` を適用する。NOT NULLケースも通常の文字列を渡し、SQLを実行した時点でNULLになる。主キー違反では同一Txの1件目と同じキーを2件目に指定する。手動Tx文や補償DELETEは使用しない。[1件目のSQL](../../tools/sqlserver-t07/sql/first.sql) ／ [2件目のSQL](../../tools/sqlserver-t07/sql/second.sql) ／ [固定入力JS](../../tools/sqlserver-t07/cases.js) ／ [固定期待値](../../tools/sqlserver-t07/expected.json)

表のキーに経路の接頭辞を付ける（例：Bの `1a` は `b1a`）。1件目の値は `first-N`、2件目は `second-N`。Nは順番1〜7。Aの2通りの計測はそれぞれ別の接頭辞で順1〜5を実行し、B・Cは順1〜7を連続して実行する。各要求の送信前・応答後に別接続から表全体のキーと値を固定期待値と比較する。

| 順・ケース | 対応ID | 1件目／2件目のキーと条件 | 期待応答と確定状態 | SQLite予行の操作後行数 B／C |
| --- | --- | --- | --- | --- |
| 1 commit | T07-01 | 1a／1b | 正常、指定の2行が増える | 2／10 |
| 2 not_null | T07-02 | 2a／2b。2件目に文字列 `t07-null` | 要求失敗、2a・2bとも0行。順1の行と値を維持 | 2／10 |
| 3 recover_null | T07-05 | 3a／3b | 次の正常要求が2行を保存。失敗キーは不在 | 4／12 |
| 4 duplicate | T07-03 | 4a／4a。異なる値で主キー重複 | 要求失敗、4aは0行。以前の確定行は不変 | 4／12 |
| 5 recover_duplicate | T07-05 | 5a／5b | 次の正常要求が2行を保存。4aは不在 | 6／14 |
| 6 caught | T07-04 | 6a／6a。JSが例外を捕捉し正常値を返そうとする | 要求全体が失敗、6aは0行、部分成功なし | 6／14 |
| 7 recover_caught | T07-05 | 7a／7b | 次の正常要求が2行を保存。6aは不在 | 8／16 |

### 1件目の成功と2件目への到達

- **Go計測**　実SQLiteを包むドライバでSQL Server方言を使用し、各物理接続とBeginに識別子を付ける。各要求でBegin → Exec成功 → RowsAffected(1) → 同じ接続・Txで2件目のExecを各1回確認。正常時はRowsAffected(1) → Commit、違反時はSQLiteのNOT NULLまたはPRIMARY KEYの拡張エラー → Rollbackを照合する。SQL、2つの別引数の型・順序・値、余分なExec・Queryがないこと、処理後のInUse=0と確定行を検査する。
- **固定候補のB**　各成功INSERTに対応する `pair` のDEBUGイベントを、ファイル・件数1・順序まで検査する。失敗ケースでは1件目のイベントに続き、固定製品がExec失敗時に付ける接頭辞をJSで識別した `pair-exec-error` を要求する。JSは例外本文を出力せず再送出する。これにより1件目の実行前や2件目のファイル読込み時の失敗も除外できる。`caught` だけは外側のcatchで捕捉し、正常値を返そうとしたことを固定識別値で確認する。
- **固定候補のC**　1件目の直接戻り値が `rowsAffected === 1` の時だけ `first-one` を記録し、2件目の呼出し直前に `enter-second` を記録する。通常の違反では例外がJSの外へ伝播する。`caught` では捕捉識別値も必須。正常時のMCP結果には各件数1を要求する。呼出し直前の識別値はDB受信回数の実測ではない。
- **共通判定**　同じ製品プロセスで各失敗直後の回復を照合する。固定MCP共通エラーは真偽値trueの `isError`、所定のtextブロック1個の完全一致を要求する。正常時はtextとstructuredContentのJSON型・値を照合する。進捗、応答、確定行のいずれかが違えば停止する。候補からDB内部のTx ID、再送回数、エラー番号を直接得ることはできない。これらを共通エラーや0行だけから推定しない。[実行器と判定処理](../../tools/sqlserver-t07/t07.py)

## 段階03の証跡を利用する範囲

`ae593bf8a8568a6c186c079aa884dfe870e201aa` の `TestR07LiveTransaction` で、複数SQLの直接実行と共有JSの正常各1件・重複各1件・共有JS捕捉1件が受理された。観測SPID 59、製品SPID 60、10回のINSERTで同一セッション内の引数を照合。異常では1件目成功・2件目で主キー違反2627・先行書込み0行、確定済み正常4行の維持、接続返却とDROPを確認している。[段階03実DBの5ケース](stage03-transaction.md#r07-live-results)

固定製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` までの差分を `git diff ae593bf efb9386 -- main.go internal go.mod go.sum` で確認した。Tx所有・開始・失敗保持・Commit／Rollback・接続解放と両JS呼出しに差分はない。SQLに関わる変更は2Wayプレースホルダ判定の共通化とテンプレートの出力スキーマ解析にあり、今回使うSQLの変換・引数・実行回数は固定製品のGo計測で再確認した。go.mod・go.sumに差分はなく、両バイナリはmacOS ARM64、CGO有効、Go 1.27.4、go-mssqldb v1.12.0。段階03は試験バイナリ、段階04は固定ZIPの製品であり、Bの入れ子の複数SQL、2件目のNOT NULL、各違反直後の新要求、配布物と実DBでのMCP応答・独立観測は新たな確認範囲とする。

## Macでの単体試験・オフライン検証

2026年12月20日、macOS 26.6 ARM64、Go 1.27.4、go-mssqldb v1.12.0、Python 3.12.14（観測側SQLite 3.53.1）。固定候補は `sqlserver-test-efb9386`。DBへの追加接続は行わず、予行は作業用SQLiteと独立した観測接続を使用した。

| 検証 | 実測・判定 |
| --- | --- |
| Go計測 | AのHTTP／共有実行なし各5件、B・C各7件、合計24要求が通常・raceとも成功。各実行でBegin 24、Exec 48、RowsAffected 38、Commit 14、Rollback 10。先行INSERT成功、2件目の制約種別、独立接続での前後48観測、再送なし・接続解放を確認 |
| 関連Go回帰 | T04〜T07、R05の実行経路・読取り失敗、R07の計画・番号、共有Txの捕捉・入れ子・接続返却を含む本体13試験とT05観測器の所有試験が通常・raceで成功。初回は既存R03の模擬TDSがサンドボックスのループバックbind制限で両方失敗。ループバックが使用できる環境で同じ選択を再実行して成功。リンク時のmacOS対象版13.0／12.3警告は従来どおり |
| 観測器 | T07観測器を保存済みGo・依存でオフラインビルド。最終ソースでの一時バイナリのSHA-256は `a1d421f958f188a301fe6cae5f518764f220649827636da9cc37ed98b1024a51`。後日の実行器はその実行時のハッシュを別途保存する。T05の合成ドライバ試験を一時コピーし、表名・操作対象をT07に合わせ、所有表削除、既存同名、ID差替え、作成確定不明、削除後残存の5条件を通常・raceで照合 |
| Python | T07の9試験と既存T03／T04／T05／T06の6／4／24／15試験が成功。最初のSQLに届かないエラー、先行行または両行の残存、捕捉後の誤成功、対象外行変更、回復失敗、二重実行の進捗、送信不明、通信断、時間切れ、観測・所有・後始末失敗、秘密混入を検出。後続停止・再送禁止・元の失敗理由と診断の分離を確認 |
| 固定候補のSQLite予行 | 下記3回とも終了0。同じPIDでB→Cの計14要求、正常8応答（直後の回復6件を含む）、想定共通エラー6応答、前後28観測が期待どおり。最終16行の全キーと値、秘密情報検査、EOF・終了0・強制終了なし・回収、所有表と作業資材の削除を確認 |
| 静的検査 | go vet、gofmt、Python・JS構文、資材のSHA-256、文書リンク、差分を確認。Mac用コマンドはBash・Zshで構文を確認し、実行部を模擬して各4条件（終了0／異常終了／不正長／コミット不一致）の終了表示を照合した。SQLiteはSQL ServerのSPID、TLS、グローバル一時表、サーバーエラー番号の実測を含まない |

| SQLite予行の実行順（JST） | 製品PID | 保管した原本・SHA-256 |
| --- | --- | --- |
| 1　23:37:18.329〜23:37:18.551 | 76311 | `t07-offline-0zyosww2/result.json` ／ `3f4a625d3cdd8527a169fce15cff6b2d69134971b95673c7bc6ed977fa77b861` |
| 2　23:38:45.615〜23:38:45.771 | 76599 | `t07-offline-ie2ny4pu/result.json` ／ `97d9770131658da9b74109585f8d88b4354f4e965c49ee6834cd579720076ae8` |
| 3　23:45:26.441〜23:45:26.697 | 77122 | `t07-offline-0hwh6235/result.json` ／ `d87adb93ec16d8a99661485f859a68e56bdc1e7d5b5fb284d155d92a945d1d41` |

初回予行後に、Bの2件目に対するExec失敗の識別と、失敗キーの存在／不存在を原本で確認できるよう判定を強化した。2回目はこの強化後、3回目は進捗の出所（Bの製品ログ／CのJS識別値）の取り違えも拒否する最終資材で成功。両回ともBの3失敗すべてに `first-one` と `pair-exec-error` が順にあり、B・Cの捕捉時には `caught` が続いた。SQLiteの予行に失敗・中断はなかった。

## 後日のMac実DB試験

**準備レビュー受理とユーザーの実施承認後に1回実行する。** 既存トンネル・専用CA・専用DB・既存試験ログインが利用できることを前提とする。固定ZIP・展開本体とT07資材10件、T06／T05／T04／T03／T01の28／16／20／19／7件を照合してからパスワードを非表示で入力する。実行器は実行ごとに新しい保存先を表示する。

| 対象 | 照合用SHA-256 |
| --- | --- |
| 固定ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
| 展開本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` |
| [T07資材一覧](../../tools/sqlserver-t07/assets.sha256) | `f3476a15c8a1c8e73e74ee58afd53b21d6b14b208c598015901660b62d35617c` |

後日、準備レビューで受理された**完全なコミットハッシュ**を最初のプロンプトに入力する。事前確認で停止した場合を含め、最後に終了コードを表示する。

```bash
(
  set +e
  (
    set -eu
    cd /Users/tota/workspace/codex/NyanQL
    printf 'ChatGPTが受理したT07準備コミット（40桁） '
    IFS= read -r t07_reviewed
    test "${#t07_reviewed}" -eq 40
    test "$(git rev-parse --abbrev-ref HEAD)" = feature/sqlserver
    test -z "$(git status --porcelain)"
    test "$(git rev-parse HEAD)" = "$t07_reviewed"
    test "$(git rev-parse origin/feature/sqlserver)" = "$t07_reviewed"
    t07_python="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
    t07_cache=/private/tmp/nyanql-r03-live.cPxlJQB0
    export GOMODCACHE="$t07_cache/modules" GOCACHE="$t07_cache/gocache"
    t07_gobin="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin"
    export PATH="$t07_gobin:$PATH" GOTOOLCHAIN=local GOPROXY=off GOWORK=off
    export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
    test -x "$t07_python"
    "$t07_python" --version
    test -x "$t07_gobin/go"
    test "$(go version)" = "go version go1.27.4 darwin/arm64"
    test "$(go list -mod=readonly -m github.com/microsoft/go-mssqldb)" = "github.com/microsoft/go-mssqldb v1.12.0"
    test -r "$HOME/.config/nyanql-probe/ca.pem"
    test -s "$HOME/.config/nyanql-probe/ca.pem"
    printf '%s  %s\n' f3476a15c8a1c8e73e74ee58afd53b21d6b14b208c598015901660b62d35617c tools/sqlserver-t07/assets.sha256 | shasum -a 256 -c -
    shasum -a 256 -c tools/sqlserver-t07/assets.sha256
    "$t07_python" -E -s -B tools/sqlserver-t07/t07.py live
  )
  t07_rc=$?
  printf 'T07_exit=%s\n' "$t07_rc"
  exit "$t07_rc"
)
```

### 接続・停止・証跡

1. 製品・観測器とも専用CA、暗号化必須、証明書検証有効、接続枠1。双方で専用DB・ログイン、SQL Server 17.0.5065.9、Standard Developer Edition (64-bit)、互換性170を照合する。候補識別、ツール一覧、正で異なる両SPIDが一致条件を満たした後に作表を許可する。製品側のDMV参照権限がない場合は `encrypt_option=unobserved`。観測器は同項目を直接照会しない。
2. 観測器は128ビット乱数の固有表名で、未存在を確認してグローバル一時表を作成し、コミット成功後にobject_idを所有登録する。各要求の前後にREAD COMMITTEDの別接続から、所有IDを照合してキー順に最大17行を読む。合格時は最大16行で全件が確定する。17行に達した場合は件数を確定できず、未取得キーの不存在も判定しない。[実DB観測器](../../tools/sqlserver-t07/observer/main.go)
3. 各MCP要求の期限は45秒。最初の不一致・通信異常・時間切れ・割込みで後続更新を停止する。送信済み／不明で事後観測が欠けた場合は製品回収後・DROP前に独立接続で診断し、観測時点・成否を保存する。書込みは再送しない。正常時はEOF、終了0、強制終了なしを確認。観測器は所有表をロックしてIDを再照合し、DROPをコミットしてOBJECT_IDがNULLかつトランザクション深さ0を確認する。各所有操作には8秒の期限があり、後始末応答と観測器終了0を必要とする。
4. `$HOME/NyanQL-stage04-efb9386/t07-live-*/result.json` を全ディレクトリ分確認し、原本のパスと端末の `T07_exit` を報告する。各原本で `mode=live`、版・ハッシュ、SPID、所有ID、14操作の送受信・進捗・前後28観測、`status=completed`、`phase=完了`、`privacy=PASS`、終了コード・回収、`cleanup=確認済み`、`fixtures_removed=true` を照合する。秘密値、応答原文、生ログ、任意のDB値は保存しない。失敗・中断・原本欠落・後始末未確認は実行順に残し、保存先と最後の段階を報告する。状態不明の表の削除や再試験は行わず、元の失敗理由と観測済みの範囲を確認する。

次はT07の準備に対するChatGPTレビュー。T02-BのB03・B04・失敗時と回復時のB05、一時ログインと対応DBユーザーの後始末は保留。段階04全体は進行中・未判定、段階05は未着手。
