# 段階04 T13　既存DBの回帰試験

**T13-AはSQLite・DuckDBともに、基準版と固定候補が事前期待値・確定行・版間比較の3判定を満たした。ChatGPTレビュー待ち。** T13-BはPostgreSQL、CはMySQL、Dは既存4DBの集約・残存経路確認と総合判定。B〜Dは未実施。開発指示書第10章T13・R08、関連するR04〜R07と[段階04の合格条件](stage04-test-plan.md)を適用した。[段階03の既存4DBの設計と試験](stage03-design.md) ／ [作成者の配列に関する回答](clarifications-2026-12-03.md)

## 対象と証跡

2026年12月23日、macOS 26.6 ARM64。同日の基準版先行調査で、エンジン版、型・DECIMALの公開形、空集合、ツールのスキーマ、重複キーの進捗を調べた。ソース・段階03の既存契約・この先行調査に基づいて[固定期待値](../../tools/sqlserver-t13/plan.py)と[SQL](../../tools/sqlserver-t13/sql.json)を用意した。両版に個別に期待値を適用し、その後に応答、成功Execの記録、JS進捗、独立読取りを版間比較した。

| 項目 | SQL Server対応前の基準版 | 固定配布候補 |
| --- | --- | --- |
| 製品コミット | `f92cf355f44ee687e35422d23a89cde369c69414` | `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` |
| 起動時の版・MCP serverInfo | `v1.0.25` | `sqlserver-test-efb9386` |
| 実行ファイル SHA-256 | `37c5787d28a306fcd7711040432c2a260cc58fd3291e0f16b3a8f78379b467d9` | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` |
| ZIP | 基準コミットを空の一時領域に展開してビルド | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
| 実バイナリのビルド情報 | Go 1.27.4、darwin/arm64、CGO_ENABLED=1 | 同じGo版、OS、CPU、CGO |
| 組み込みドライバ | go-sqlite3 v1.14.29、duckdb-go/v2 v2.5.2、mysql v1.8.1、lib/pq v1.10.9 | 4モジュールとも版・モジュールハッシュ一致 |

基準版は04:37:33 JSTにビルド開始、生成ファイル最終更新04:38:04。Xcode 13.3、Apple clang 13.1.6、既定のCGO CFLAGS `-O2 -g`、`go build -mod=readonly -trimpath`、版の上書きなし。元のmain.go・go.mod・go.sumとGitオブジェクトのバイト一致を確認した。固定候補は保管中のZIPと展開済み本体を別々に再計算した。

**正式比較**　04:45:04.561〜04:45:12.995 JST（8.434秒、事前の資材検証を除く）。終了0。原本はローカル保管先の `t13-a-comparison-RvKETGUK/result.json`。SHA-256は `689f720bac7b2cc2b9584dc328bb040b7a71f706b11456e043238e27ca9bc48a`。独立観測用Goテストバイナリは `4efee7fbc7ff604ad9f831b1a875f1c87dea3dd4f94546e5dfab951b3edac291`。[T13資材一覧](../../tools/sqlserver-t13/assets.sha256)の9件と一覧SHA-256 `405df3f43f13ee6c114972f4657fa3f7ba9d67923d5102f7a19086a4f8b1d5c1`、既存14一覧239エントリーを照合した。過去のmain_test.goは各一覧の受理時点のGitオブジェクトを使用した。

| DB・実測エンジン | 版 | 新規DB／製品起動 | MCP業務要求 | 正常／期待拒否／直後の回復（正常の内数） | 事前期待値・確定行 | 同じDBでの版間差 |
| --- | --- | ---: | ---: | ---: | --- | ---: |
| SQLite 3.50.3 | 基準版 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |
| SQLite 3.50.3 | 固定候補 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |
| DuckDB v1.4.2 | 基準版 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |
| DuckDB v1.4.2 | 固定候補 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |

4組で計272要求、正常236・期待拒否36。比較単位は同じDB・ケース・経路。原本に要求順、送信状態、応答受信、照合済みの合成値、PID、各起動のEOF・終了コード・回収、確定行を記録した。各版でPID、実行時刻、一時ファイル絶対パス、実行ファイルの版識別・ハッシュは個別に扱う。業務結果・列名・配列順・JSON型・更新件数はそのまま比較した。生成した各SQL、JS、api.jsonのハッシュは対応する両版の群で一致。config.jsonのハッシュは起動別に記録した。

## 設定・参照・2Way SQL（A01〜A03・A07）

各群に[同じ表定義・初期行](../../tools/sqlserver-t13/seed.sql)を新規投入した。旧設定のDBTypeは `sqlite`／`duckdb`、内部ドライバ名は `sqlite3`／`duckdb`。DBName、従来のプール設定とログ設定を使用した。SQL Server固有設定は0件。製品を設定ディレクトリの子から起動し、相対DBNameで13起動、各CRUD群の再起動では同じファイルの絶対DBNameで10起動（各DB・各版）。A01-reopenでは初期2行に前の製品プロセスで保存した10/追加を加えた3行を両経路で確認した。

以下の表は各DB・各版で子SQL API（`nyanCallMe`）と直接SQL（`nyanRunSQL`）をそれぞれ実行した結果。初期行は1/日本語、2/山田。子経路のSELECTは `success=true,status=200,result=行配列`、直接経路は行配列を返し、試験JSが `value` に入れる。0行では子経路が空配列、直接経路がnull。列名も含む完全な期待JSONと引数は[ケース定義](../../tools/sqlserver-t13/plan.py)にある。

| ケース | 入力・事前期待 | 基準版実測 | 候補版実測 |
| --- | --- | --- | --- |
| A01-version | sqlite_version()／version() | 3.50.3／v1.4.2 | 同値 |
| A02-bind | text=`O'Brien・日本語 SELECT '猫'`、n=37。text、n、textの順 | first_value、n、repeatedが元の文字列・整数37・元の文字列 | 同値 |
| A02-null／missing | item=null／省略 | いずれも1行のitem=null | 同値 |
| A02-empty／one／many／repeat | IN配列 []、[2]、[2,1]、[2,2]。id順 | 0、1、2、1行。非空のキー列は [2]、[1,2]、[2]、label一致 | 同値 |
| A02-if／omit | wanted=1／省略 | 条件採用で1/日本語、除外で初期2行 | 同値 |
| A03-select | id順の2行 | 初期2行のid・label・順序一致 | 同値 |
| A03-join | a.idと相手行のlabel、a.id順 | 1/山田、2/日本語 | 同値 |
| A03-aggregate | 件数とid合計 | total=2、sum_id=3 | 同値 |
| A03-subquery／cte | 最大idのlabel／CTEでid≧2 | 山田／id=2 | 同値 |
| A03-native | SQLiteのprintf／DuckDBのlpadと `::VARCHAR` | 文字列 `002` | 同値 |
| A05-types | 下記の19列 | 各DBの型別表どおり | 同値 |

各起動でMCP 2025-11-25のinitialize、IDなしnotifications/initialized、tools/listの順を使用した。serverInfoとcapabilitiesを照合し、ツール1個、入力オブジェクト（route・opは文字列、inputはobject、3項目必須、追加不可、nyan_modeのenumと説明）、明示出力スキーマ省略を固定値と照合した。A07-rejectは必須routeを欠く要求で入力スキーマ拒否の固定文、A07-recoverは同じPIDの次の正常要求で初期2行。すべての正常応答でtextのJSONとstructuredContentと期待値が一致した。

## 更新とトランザクション（A04・A06）

A04の固定順に対する両DBの基準版・候補版実測は以下のとおり。APIの外側の `value` を除き、子の更新成功は `{success:true,status:200,result:{}}`、直接は `{rowsAffected:n}`。子の件数は要求中の該当SQLファイルのdebugイベントから取得した。通常HTTP SQL APIについても後述のRecorderで両ソースを照合した。

| A04ケース | 入力・期待件数 | 基準／候補の実測（子・直接とも） | 確定行（初期2行に加わるキーと値） |
| --- | --- | --- | --- |
| insert | 10/追加、1 | 1／1 | 10/追加 |
| update | 10/更新、1 | 1／1 | 10/更新 |
| update-zero | 90/対象外、0 | 0／0 | 10/更新 |
| duplicate | 既存1/違反、主キー違反 | 両版で固定MCPエラー・経路とDB別の原因一致 | 10/更新。既存1の値を維持 |
| recover | 同じPIDで11/回復、1 | 1／1 | 10/更新、11/回復 |
| delete | 10を削除、1 | 1／1 | 11/回復 |
| delete-zero | 90を削除、0 | 0／0 | 11/回復 |

A06は各群を初期2行から開始。複数SQL APIは2ファイル、共有JSは同じ要求内のnyanRunSQLを使用した。以下は両DB・両版で一致。失敗想定の判定には固定MCPエラーに加え、先行成功・原因・独立再読取りを必要とした。

| ケース | 入力・事前期待 | 基準版と候補版の実測 |
| --- | --- | --- |
| multi-commit | 31/先行、32/後続を2文で保存 | debugで先行・後続の順に各1件。両行確定 |
| multi-rollback | 31/先行の後に既存1へINSERT | 1文目の成功1件、続いてpairから主キー違反。31は残存0 |
| js-commit | 同じ2行を直接SQLで保存 | JSの先行件数1の進捗、後続の戻り件数1、両行確定 |
| js-rollback | JSの2件目でキー1に重複 | 先行件数1、直接SQLの重複原因、31は残存0 |
| js-throw | 先行件数1の確認後、固定JS例外 | 先行・例外の順で進捗、要求失敗、31は残存0 |
| js-caught | 2件目の主キー違反をJSで捕捉し成功値を返そうとする | 先行件数1、DB別の例外捕捉、要求全体は失敗。31は残存0 |
| recover（失敗4群に各1件） | 同一PIDで新しい60/回復を保存 | 各1件成功。初期2行と60/回復のみ |

JSは既存実装の経路別例外接頭辞と、SQLiteの `UNIQUE constraint failed: items.id`、DuckDBのキー1に対する固定の主キー制約診断を全文照合し、合成した固定識別値だけを報告した。エラー原文・内部再送回数は結果原本に含めない。

## 型、JSON、上限（A05・A08）

独立観測器は各DBのGoドライバで実ファイルの19列をScanし、型名と値を照合した。製品経路の公開値は別に2種類のバイナリ、2経路で照合した。表の公開値が各DBでの事前期待値および両版の実測。生の列やGo型をMCPから推定していない。

| 列 | 独立ScanのGo型（SQLite／DuckDB） | 公開JSON |
| --- | --- | --- |
| unicode_text、empty_text、date_text | string／string | `"猫🌸"`、`""`、`"2026-01-02 03:04:05"` |
| missing、zero_n、flag | nil、int64、bool／nil、int32、bool | null、数値0、真偽値true |
| whole、fraction | int64、float64／同じ | 9007199254740991（JS安全整数最大）、1.25 |
| precise（DECIMAL(8,2)） | float64／duckdb.Decimal | SQLiteは数値1.25。DuckDBは `{"Width":8,"Scale":2,"Value":125}` |
| stamp（TIMESTAMP） | time.Time／time.Time | `"2026-01-02T03:04:05Z"` |
| ordinary、empty_blob、broken_blob | []uint8／[]uint8 | `"ab"`、`""`、`"{bad"` |
| object_blob、array_blob、null_blob | []uint8／[]uint8 | オブジェクト `{"x":1}`、配列 `[1]`、null |
| object_text、array_text、null_text | string／string | 同じ字面の文字列3個。JSON内の型を維持 |

A08-row-exact／over／recoverは最大1行の設定で、id 1の1行が正常、[1,2]は行数上限で拒否、同じPIDでid 2の1行を再取得。A08-byte-exact／over／recoverは最大10バイトとし、単一の `[{"id":1}]` と `[{"id":2}]` は各10バイトで成功、2行はサイズ上限で拒否された。両版・両DBでそれぞれの固有原因をJSで照合した。SQL Server固有の変換を既存DBの期待値に使っていない。

## 独立観測、通常HTTP、判定器と終了

- **SQLite**　各版で13群の初期状態、全68要求直後に独立した読取り専用接続で全キー・値・順序を照合し、さらに各23回のEOF後にGo観測器で再読取りした。要求直後のPython接続のSQLiteは3.53.1。製品とGo観測器のSQLiteは3.50.3。
- **DuckDB**　各版13群の初期状態と、各23回のEOF・回収後にGo観測器がファイルを読取り専用で開いて照合した。更新の途中状態は起動を区切った。書込み失敗直後の回復は同じプロセス内で行い、回復が別キー11または60に書く構成で、先行31の残存や元の行の変化を検出できる。実行中の未確定行やサーバー内部のRollback時刻は観測対象外。
- **通常HTTP SQL API**　`TestT13LocalHTTP` はRecorderで各DB・各ソース8要求。INSERT 1、UPDATE 1、対象外UPDATE 0、重複INSERT（HTTP 500）、直後のUPDATE 1、DELETE 1、対象外DELETE 0、最終SELECTで1/既存を確認。成功時HTTP 200と自動出力スキーマ、更新の公開result={}、debug件数、拒否原因を検査した。独立した接続で毎回全行を観測し、製品接続返却後の使用中は観測用1、終了時0。基準版には同じGoテスト関数を一時overlayした。候補側は固定製品と同一の製品ソースを使用。両配布バイナリの実ネットワーク入口の実測はT12の残件。
- **既存単体証跡**　`TestR04ExistingDialects` では既存4方言で反復配列等2,106個の別引数と順序が一致し、SQLite・DuckDBの記号はすべて `?`。SQL Serverの2,098上限は適用されなかった。`TestR05ClassificationAndSchema` と `TestQueryClassification` は既存方言でSELECT／WITH／RETURNING／更新の判定、SQL ServerのOUTPUT分岐の非適用を確認。`TestR06ExistingDBJSON` は合成ドライバのJSON推定・false等を補完した。件数・JSONサイズ境界、失敗のRollback、複数経路の制限は `TestSQLResultLimits*` の対象。今回の実DB行集合だけから内部Query・Exec回数を推定していない。
- **異常対照**　[Python回帰](../../tools/sqlserver-t13/test_compare.py)7件。正常固定値と、同件数の値違い、別キー、行順、真偽値・数値・文字列、NULL・空、JSON風のBLOB・文字列、更新件数違いを比較。MCP両表現が同時に誤る場合と片方だけ誤る場合を拒否した。独立観測だけの変化、Rollbackキー残存、SQLイベントの省略・二重・逆順、進捗欠落・順序違い・別DBの拒否原因、回復時の拒否、後始末未確認を検出。実OSパイプの途中EOFと期限超過は個別の理由で停止した。各要求は1回のみ送信し、送信状態と最初の失敗理由、回収・削除の結果を分けて扱う。
- **終了**　正式比較の全92起動でEOF終了、終了コード0、強制終了0、回収92。一時DBを含む52作業ディレクトリすべて削除。生ログ、DB、バイナリをGitに含めず、原本には照合済みの合成値を保存した。

## 検査と再現手順

MacでGo通常・race各14トップレベル試験（内訳はT13の2件、関連既存12件。サブテストを含め各71件成功）。基準ソースの追加Recorder試験は別枠で通常・race各1件、SQLite・DuckDB双方成功。PythonはT12-A 10、T12-D射影14、隔離確認器12、T13判定器7の計43件成功。これらの正式検証は失敗・スキップ0。Go vet、gofmt、Python・JS構文、リンク、資材一覧と差分を自己レビューした。

Go通常・raceは同じ選択で実施した。新規は `TestT13FileObservation`、`TestT13LocalHTTP`。既存は `TestHandleRequestExecutesSQLAPI`、`TestHandleJSONRPCExecutesSQLAPI`、`TestQueryClassification`、`TestR04ExistingDialects`、`TestR05ClassificationAndSchema`、`TestR06ExistingDBJSON`、`TestCaughtSQLFailuresRollbackSharedExecution` と、`TestSQLResultLimits` に続く `Configuration`、`RowBoundaries`、`ByteBoundaries`、`AcrossCallPaths`、`RollBackScript` の5件。

実施途中、基準版のオフラインビルドは未キャッシュの `golang.org/x/crypto v0.54.0` で停止した。元のgo.sumで検証される固定版だけを取得し、元のGo Modulesでビルドした。既定Pythonでの初回起動は既存試験資材のimportに必要なcryptographyがなく、DB作成前に停止。既設Python 3.12.14に切り替えた。一時overlay作成用のPythonに非ASCIIバイトリテラルの構文誤りがあり、作成処理を訂正してGo試験を実行した。リンク時にmacOSターゲット13.0と12.3の差の警告が出た。実行確認範囲は26.6 ARM64。先行調査、最初の44群、上限を含む52群の開発時確認とは別に、資材を固定して正式比較を行った。

再現は同じMac環境、Go 1.27.4とCGO、既設のcryptographyを読み込めるPythonで行う。リポジトリのルートで次の順に実行する。比較器は既存結果ファイルへの上書きを拒否する。基準版のハッシュを今回の証跡と照合し、異なる場合はビルド条件と元のGitオブジェクトを確認する。

```sh
set -eu
work=$(mktemp -d)
mkdir "$work/base"
git archive f92cf355f44ee687e35422d23a89cde369c69414 | tar -x -C "$work/base"
export GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=1
(cd "$work/base" && go build -mod=readonly -trimpath -o "$work/baseline" .)
go test -mod=readonly -c -o "$work/observer" .
export PYTHONDONTWRITEBYTECODE=1
python3 tools/sqlserver-t13/compare.py "$work/baseline" \
  37c5787d28a306fcd7711040432c2a260cc58fd3291e0f16b3a8f78379b467d9 \
  "$work/observer" "$work/result.json"
python3 -m unittest discover -s tools/sqlserver-t13
go test -mod=readonly -count=1 -run '^TestT13' .
go test -mod=readonly -count=1 -race -run '^TestT13' .
```

基準版のRecorder試験を追試する場合は基準版のmain_test.goを一時コピーし、現行の `TestT13LocalHTTP` 関数だけを追記する。基準版のルートに試験用 `tools/sqlserver-t13/sql.json` を置き、`go test -overlay` のReplaceで元のmain_test.goの絶対パスを一時コピーに対応させ、通常・raceで同じ関数を選択する。製品ソース・依存を変更する操作はない。

T13-AはChatGPTレビュー待ち。段階03・T08〜T11の指定範囲の合格、T12-Aと既存のT12オフライン証跡の受理を継続する。T02-Bは保留、T12の隔離・固定候補HTTP・実同時要求は未実施。T12-D、T12、T13全体、段階04全体は未判定、段階05は未着手。
