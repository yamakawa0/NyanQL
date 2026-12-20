# 段階04 T06　OUTPUT・自動採番

**T06試験準備のT06-01修正済み・ChatGPT再レビュー待ち。T06実DB試験は未実施・未判定。** 初回準備開始時の `feature/sqlserver` のHEAD・追跡先・リモート先端は `7b12dde085853a7ca664d4832c1c7b12c1890d2d` で一致し、作業ツリーはクリーンだった。固定製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補版は `sqlserver-test-efb9386`。開発指示書v1.0のR05・T06、12月3日の作成者回答を適用する。[作成者回答](clarifications-2026-12-03.md) ／ [段階03のOUTPUT実測](stage03-output.md) ／ [T05の総合判定](stage04-t05.md#t05-accepted)

## 固定ケースと期待結果

AはMCP stdio → JS → nyanCallMe → 内部SQL API、Bは同じJS → nyanRunSQL。2経路が順に同じ元表と退避表を使い、各経路の最後に両表を空にする。表中の「元／退避」は操作後に独立接続から見える確定行数。全行の期待値を別ファイルに固定し、各操作の直前・直後に両表を読み、対象外行も照合する。[固定期待値](../../tools/sqlserver-t06/expected.json) ／ [JSの固定入力](../../tools/sqlserver-t06/cases.js) ／ [SQL Server用SQL](../../tools/sqlserver-t06/sql)

| 順 | 項目・操作 | 期待する方式・返却／更新 | 元／退避 |
| --- | --- | --- | --- |
| 1 | 01 insert_one | Query。K1「山田」と採番IDを1行返す | 1／0 |
| 2 | 02 insert_two | Query。K2「O'Brien」、K3「第三」と各IDを2行返す。順序は任意 | 3／0 |
| 3 | 03 update | Query。K1の同じID、old_label「山田」、new_label「更新」を返す | 3／0 |
| 4 | 04 delete | Query。DELETEDのK3・ID・削除前「第三」を1行返し、元表から消える | 2／0 |
| 5 | 05 update_zero | Query。存在しないK0を更新。AのSQL結果は空配列、Bの直接戻り値はnull | 2／0 |
| 6 | 05 delete_zero | Query。K0を削除。0行の経路別応答は順5と同じ | 2／0 |
| 7 | 06 into_only | Exec・1件。K1の旧値「更新」を退避、元表は「退避後」。直接結果行なし | 2／1 |
| 8 | 07・08 both | CTE UPDATE。DELETEDをINTO、後続のOUTPUT INSERTEDはQuery。K2の旧値「O'Brien」を退避し、新値「併用後」を1行返す。退避列prior_labelは直接結果・公開SQLスキーマの列に含まれない | 2／2 |
| 9 | 08 cte | ;WITHで選んだK1を更新。Queryで同じID、K1、「CTE後」を返す | 2／2 |
| 10 | 09 pseudo | 文字列・行コメント・ブロックコメント・角括弧識別子内のOUTPUT。Exec・1件。K2は「OUTPUT」 | 2／2 |
| 11 | 09 mixed | 疑似句と実句を混在させ、二重引用符識別子を列として参照。QueryでK2「実句」と整数marker=7を返す | 2／2 |
| 12 | 10 duplicate | 直接OUTPUTの複数行INSERT。新規K4と既存K1を1文で指定し、UNIQUE違反想定の共通エラー。K4の部分挿入なし、違反前後の両表が一致 | 2／2 |
| 13 | 10 recover | 同一プロセスの次要求でK1「CTE後」→「回復」の旧値・新値を1行返す | 2／2 |
| 14 | clear_items | Exec・2件。所有元表を空にし、退避行を維持 | 0／2 |
| 15 | clear_audit | Exec・2件。所有退避表を空にする | 0／0 |

実行器は両経路合計30要求のうち正常28応答（違反直後の回復2件を含む）と、想定した共通エラー2応答を要求する。エラー時にOUTPUT行がクライアントに届く場合もあるため、返却行の受信と確定行の観測は独立して判定する。SQL ServerではOUTPUTの返却順もIDENTITYの連続性も保証されない。[Microsoft LearnのOUTPUT句](https://learn.microsoft.com/ja-jp/sql/t-sql/queries/output-clause-transact-sql) ／ [IDENTITYプロパティ](https://learn.microsoft.com/ja-jp/sql/t-sql/statements/create-table-transact-sql-identity-property)

### 採番・応答・スキーマの照合

- 元表は `INT IDENTITY(1,1) PRIMARY KEY` と固有の合成キーを持つ。各返却行の列集合、JSON型、行数、キーの一意性、IDの一意性、値を検査する。IDは正のINT範囲のJSON整数とし、真偽値・文字列・小数を拒否する。新規登録では観測したIDを過去の登録とも照合し、各経路のキー別対応を結果に残す。後続UPDATE・DELETEでは、削除前までに独立観測したIDも参照する。開始値・欠番・返却順を期待値にせず、LastInsertIdは使わない。
- 直接OUTPUTのAは `{"success":true,"status":200,"result":[...]}`、Bは行配列を返す。Bの試験用JSだけが本来の戻り値を `{value: 戻り値}` に包むため、0行は `{"value":null}`。Aは `result:[]`。INTOのみを含むExecではAのSQL結果が `{}`、件数は対応するDEBUGイベント1個から取得。Bの直接戻り値は `{"rowsAffected":n}`。正常時はMCPのtextをJSONとして読み、structuredContentと型・値を照合する。違反時は `isError=true`、固定text 1個、structuredContentなしの完全一致を要求する。[判定器](../../tools/sqlserver-t06/t06.py)
- 製品の `prepareSQLExecution` はバインド後のSQLを `tsql.Analyze` に渡す。一方、SQL APIの公開スキーマは設定ファイルから `resolveAPISchema` → `generateSQLOutputSchemaFromSource` → `AnalyzeTemplate` で決まる。Go試験は実SQL・JSを設定ローダーから読み、httptestでAPI詳細の自動スキーマ全体を固定列・別名と比較する。両OUTPUT時は直接返却列のみ。実行時のJSON型・値はMCP応答で別途照合する。`buildMCPToolDefinition` が公開するJSツールには明示出力スキーマがなく、tools/listではoutputSchemaの省略とinputSchemaのobject型を検査する。全公開経路と実DBのスキーマ総合照合はT12。[製品コード](../../main.go) ／ [SQL分類](../../internal/tsql/result.go) ／ [設定経由の試験](../../main_test.go)

## 接続先照合、観測、異常時の記録

実DBモードでは専用CA、暗号化必須、証明書検証有効、固定ドライバを使用する。製品・観測器とも接続枠1。先に観測器でDB・元ログイン・版・エディション・互換性を照合し、製品のMCP初期化（候補版を含む）、ツール名集合・一意性・入力スキーマと接続先を検査する。専用DB `nyanql_sqlserver_test`、既存の `nyanql_probe_login`、17.0.5065.9 Standard Developer Edition (64-bit)、互換性170に一致し、異なる正のSPIDを確認してから作表を許可する。製品側はDMVの参照権限があればencrypt_option=TRUEを検査し、権限がなければ未観測と記録する。

観測器が1本の物理接続を保持し、128ビットの実行固有乱数からグローバル一時表2個の名前を生成する。DDLのコミット後に所有object_idを登録する。元表のcodeはUNIQUE、退避表はid・code・prior_labelを保存する。読取りは所有IDを再照合し、READ COMMITTEDで各表をキー順に最大5行まで取得する。期待する最大件数は元表3・退避表2。5行取得時は総件数未確定とし、期待件数の一致にはしない。2表は順次観測する。[実DB観測器](../../tools/sqlserver-t06/observer/main.go)

各要求で送信前・送信済み・送信不明を区別する。異常時は後続要求を停止し、書込みを再送しない。最初の失敗理由を保持し、安全に取得した件数・既知の列名・合成キーと整数ID・値の一致を記録する。送信済み／不明で応答後に観測が欠けた表は、製品回収後・DROP前に診断する。各表に観測時点・成否を記録し、観測できなかった場合と、表の削除を確認できなかった場合を区別する。通信断後の観測値は、その読取り時点の状態を示す。任意のDB値、応答原文、SQL、生ログ、資格情報は結果に保存しない。

正常時はEOFで製品が終了0となり、強制終了せず回収されることを確認する。中断・失敗時も製品を回収し、観測器は所有する各表を8秒期限でロック・所有ID再照合・DROP・コミットし、OBJECT_IDがNULLかつトランザクション深さ0を確認する。既存同名表・所有不明表は削除しない。観測器の同期喪失時は次の要求を送らず、EOFで期限付き後始末を試みる。後始末応答と観測器終了0を確認できなければ未確認・終了1。結果原本は作業用一時ディレクトリの外に残す。[T05から再利用する観測器通信](../../tools/sqlserver-t05/observe.py)

## 初回準備時のMacでの単体・計測試験とオフライン予行

2026年12月20日、macOS 26.6 ARM64、Go 1.27.4、go-mssqldb v1.12.0。段階03では実SQL Serverで採番、CTE更新、INTO単独・直接OUTPUT併用を実測済みだが、今回のT06配布候補実DBの件数には含めない。

| 試験 | 実測結果 |
| --- | --- |
| Goの実設定・SQL Server方言 | T06の30操作を計測用ドライバで実行。Query 22回、Exec 8回、各要求1回。バインドSQL・別引数の型／順序／値が一致。ExecのみRowsAffectedを各1回取得。非連続の合成IDと逆順の複数行、両経路の0行・戻り値、API詳細の自動スキーマ、MCPの一覧と2表現が一致 |
| 返却行の読取り異常 | A・B各4件。有効な先頭行の送出後に末尾読取り、Close、追加結果セット、次結果取得の異常を注入。すべて共通エラーのみで部分成功なし。各Query 1回・Close 1回・RowsAffected 0回。既存R05で取消し・ロールバックも回帰。実SQL Serverからの異常注入は未実施 |
| Go回帰と観測器 | T06・R05（OFFSET・THROWを含む）・R08・T04・T05の計17試験が通常・競合検出付きともに成功。別途、T05の観測器用合成ドライバの一時コピーで名前をT06用に合わせ、T06観測器の元表・退避表それぞれで所有5条件（正常削除、既存同名、ID差替え、CREATE確定不明、DROP後残存）を通常・raceともに確認 |
| Python回帰 | T06の12試験と既存T03の6件・T04の4件・T05の24件が成功。欠落・重複・型・ID取り違え、旧値／新値、削除後残存、退避表の内容・余分な行、直接列への混入、nullと空配列、2表現不一致、秘密混入を検出。模擬通信断・未送信・送信不明・観測不能・後始末未確認で所定の停止。別経路での採番ID再使用も拒否 |
| 固定候補のSQLite予行 | MCP stdioとJSは実物を使用。30操作・正常28応答・想定エラー2応答。元／退避両表の送信前・応答後を照合。AのK1/K2/K3は1/2/3、Bは4/5/6。これは今回のSQLite観測値。MCP初期化、秘密情報検査、EOF・終了0、強制終了なし、製品回収、2表・一時資材の削除まで成功 |
| 静的検査・同一性 | go vet、gofmt、Python構文、資材ハッシュを確認。実DB観測器だけを一時ビルドし、Go 1.27.4と埋込みドライバv1.12.0を確認。試験用Goバイナリのリンク時に従来のmacOSターゲット13.0／12.3警告あり |

固定候補予行は準備途中を含め3回すべて完了。順に `ak4q7tni`（21:56:27 JST）、`saltjkop`（21:57:44）、最終資材 `t06-offline-9x2i3p91/result.json`（21:59:12.273〜21:59:12.404、製品PID 72351）。最終結果原本SHA-256は `a1a48c206adbeaac488d1645153f88960fab72c0dcda01f5c646dd9e948963e2`。不意の停止・失敗は0回。

SQLiteでは8種類の予行専用SQLを一時配置し、RETURNINGと旧値用の列、退避用トリガーを使う。残る3種類は同じSQLを使う。MCPの応答とSQLiteの別接続で確定行を照合できるが、SQL ServerのOUTPUT句、IDENTITY実装、グローバル一時表、制約エラー番号、TLS接続はこの予行の対象外。実DBモードでは11種類のSQL Server用原本に対して表名だけを置換することを合成試験で確認した。[SQLite専用SQL](../../tools/sqlserver-t06/sqlite) ／ [予行用観測器](../../tools/sqlserver-t06/local.py) ／ [合成回帰](../../tools/sqlserver-t06/test_t06.py)

<a id="t06-review-01"></a>

## 試験準備レビュー T06-01（P3）

修正開始時の `feature/sqlserver` のHEAD・追跡先・リモート先端は `041d1d282aa452f715e166e66d067d2a3fe5de87` で一致し、作業ツリーはクリーンだった。ChatGPTはこのコミットのT05合格記録を修正要求なしで受理した。T06の固定ケース、SQL実行方式、採番IDと確定行、両OUTPUTとスキーマの照合、所有確認・後始末への修正要求はなかった。T06試験準備全体は、以下の指摘修正の再レビュー待ち。

**ChatGPTの独立検証（修正前）。** Linux x86_64・Python 3.12.16でGitHubの変更32ファイルを確認。T06／T05／T04／T03／T01のSHA-256は28／16／20／19／7件一致、Python回帰46件成功。実際のcases.jsの30入力、SQLiteの独立2接続による30操作・操作前後120観測が一致した。欠番のあるID・逆順返却を受理し、不正応答908件を拒否した。模擬製品・観測器の28条件で停止・回収等を確認し、正常応答想定28操作の誤分類とA・Bのrecoverでの保存理由の一致を再現した。ChatGPTによるGo試験・Mac配布候補・実SQL Serverの実行はない。

**原因と修正。** 正常応答を期待する場合、T06の判定器は固定エラーの平文textも成功時のJSON本文として共通検査器に渡していた。修正後は `isError` が真偽値trueで、応答全体が所定の1個のtextブロック（`Tool execution failed`）だけを持つ固定形に一致した場合に限り、秘密情報検査を通して分類する。duplicateでは受理し、正常応答想定時は「想定外のMCP共通エラー」で停止する。他の応答には既存のJSON・秘密情報検査を適用する。固定分類からDB側のエラー番号・原因は特定しない。[T06判定器](../../tools/sqlserver-t06/t06.py) ／ [共通検査器](../../tools/sqlserver-t02/run.py)

| Macでの照合（Python 3.12.14） | 修正前 | 修正後 |
| --- | --- | --- |
| 正常応答を期待するA・B各14操作に固定共通エラー | 全28件が `invalid JSON` | 全28件が「想定外のMCP共通エラー」 |
| A・Bのduplicateに正しい固定共通エラー | 両経路とも受理 | 両経路とも受理 |
| A・Bのrecoverで保存された `first_failure` と最上位 `reason` | 固定共通エラー・壊れたtextとも、両項目が `invalid JSON` | 固定共通エラーは両項目が「想定外のMCP共通エラー」、壊れたtextは両項目が `invalid JSON` |
| 不正な固定エラー類似応答 | — | `isError` が整数1・小数1.0・false・null・文字列・欠落、余分なフィールド、structuredContent、textの件数・型・内容違い等13形を、各経路のrecover・duplicateですべて拒否 |

recoverの再現・回帰は、一時SQLiteを使う模擬製品をstdioで実際に起動し、実行器が保存したresult.jsonを確認した。固定共通エラー・壊れたtextとも、修正前後で終了1、要求は送信済み、応答受信済み。模擬製品の受信履歴はAのrecoverまで13要求、Bの場合は28要求で止まり、後続更新・再送は0回。製品回収後に独立接続で元表・退避表を各2行観測し、後始末で両表の不存在と一時資材削除を確認した。

修正後は後始末応答の喪失も模擬し、元の失敗理由を保持したまま `cleanup=未確認`、終了1となることを確認した。合成秘密マーカーを含む応答・ログは `privacy` で停止し、マーカーは端末・保存結果に現れなかった。Goコード・依存に変更はなく、Go通常試験とrace試験は初回準備時の成功記録を参照した。[追加回帰試験](../../tools/sqlserver-t06/test_t06.py)

**修正後の再検証。** T06は既存12件と新規3件の全15件に成功。既存T03・T04・T05の6／4／24件も再実行し、合計49件成功。T06資材一覧28件のうち更新したハッシュは判定器と回帰試験の2件。固定ZIP・本体、T05／T04／T03／T01の16／20／19／7件も照合した。

固定macOS 26.6 ARM64候補による今回のSQLite予行は2回とも終了0。各回30操作で正常28応答（回復2件を含む）・duplicateの想定共通エラー2応答、元表・退避表の操作前後120観測が一致した。秘密情報検査PASS、EOF・製品終了0、強制終了なし、回収・所有表削除・一時資材削除を確認した。

| 順 | 実施日時（2026年12月20日 JST） | PID | 結果原本・SHA-256 |
| --- | --- | --- | --- |
| 1　判定器修正後 | 22:15:58.258〜22:15:58.439 | 73543 | `t06-offline-2sdjldii/result.json` ／ `d8eed360b5b28b4df8f0801dd5ba5388f66617fd28eec2ddf6774f48358ee9f7` |
| 2　回帰試験の合成秘密マーカーを専用値にした最終資材 | 22:17:15.149〜22:17:15.282 | 73671 | `t06-offline-kk_4cqkl/result.json` ／ `4639af8c3eb751392410079127e37b9e6ce14a02aadc20049a698f19a95c5eda` |

## 後日のMac実DB試験手順

**ChatGPTによる準備の再レビュー受理とユーザーの実施承認後に1回実行する。** 既存トンネル、専用CA、既存試験ログイン、固有一時表2個に対する作成・更新・削除が利用できる環境で行う。T05の権限実績はT05の2表に対するもの。T06ではIDENTITY・UNIQUEと退避表を使用するため、実際の成否は実DB試験時に確認する。

| 照合対象 | SHA-256 |
| --- | --- |
| 固定ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
| 展開済み本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` |
| [T06資材一覧（28件）](../../tools/sqlserver-t06/assets.sha256) | `7ae9a0c2944f4bbdf85da354851d2d128dde219d47370bd0d0c7850d480aaecc` |

以下は今回の指摘修正コミット（親は041d1d2）を再レビュー対象とする手順。レビュー対象と手元のコミットが一致することを確認する。実行器もパスワード入力前に固定ZIP・本体・T06一覧、参照するT05・T04・T03・T01資材を照合する。記載した既存キャッシュを移動した場合は、固定Goと依存キャッシュの場所を合わせる。

```bash
(
  set -eu
  cd /Users/tota/workspace/codex/NyanQL
  test "$(git branch --show-current)" = feature/sqlserver
  test -z "$(git status --porcelain)"
  test "$(git rev-parse HEAD)" = "$(git rev-parse origin/feature/sqlserver)"
  test "$(git rev-parse HEAD^)" = 041d1d282aa452f715e166e66d067d2a3fe5de87
  git rev-parse HEAD
  printf '%s  %s\n' 7ae9a0c2944f4bbdf85da354851d2d128dde219d47370bd0d0c7850d480aaecc tools/sqlserver-t06/assets.sha256 | shasum -a 256 -c -
  shasum -a 256 -c tools/sqlserver-t06/assets.sha256
  t06_cache=/private/tmp/nyanql-r03-live.cPxlJQB0
  export GOMODCACHE="$t06_cache/modules" GOCACHE="$t06_cache/gocache"
  export PATH="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin:$PATH"
  export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
  export GOTOOLCHAIN=local GOPROXY=off GOWORK=off
  go version
  go list -mod=readonly -m github.com/microsoft/go-mssqldb
  t06_rc=0
  "$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t06/t06.py live || t06_rc=$?
  printf 'T06_exit=%s\n' "$t06_rc"
  exit "$t06_rc"
)
```

結果保存先が表示された後、正しいパスワードは端末の非表示プロンプトだけに入力する。各要求の経路・操作名が表示される。終了後は `$HOME/NyanQL-stage04-efb9386/t06-live-*/result.json` の保存先と終了コードを報告する。終了0の期待条件は `completed`・完了、30要求の応答・独立観測一致、privacy=PASS、EOF・製品／観測器終了0と回収、cleanup=確認済み、一時資材削除。途中停止・結果欠落・後始末未確認時は、保存先、最後の段階・操作・送信状態と終了コードを残し、再試験や所有不明の表の削除を行わず原因を確認する。

T05は指定環境で合格。T02-Bの誤認証・回復とその際の秘密情報保護、一時ログインと対応DBユーザーの後始末は引き続き保留。T06実DBは未実施・未判定、段階04全体は進行中・未判定、段階05は未着手。
