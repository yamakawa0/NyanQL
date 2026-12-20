# 段階04 T05　通常のINSERT・UPDATE・DELETE（R05）

**T05は試験準備のレビュー指摘2件を修正、ChatGPT再レビュー待ち。T05実DB試験は未実施・未判定。** 初回準備の開始時の `feature/sqlserver`、追跡先、リモート先端は `4280727e2aa5f7e1b46dbb9201a245d61a88bbe0` で一致し、作業ツリーはクリーンだった。固定製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補版は `sqlserver-test-efb9386`。[作成者回答（R05/T05）](clarifications-2026-12-03.md) ／ [段階03の経路別実測](stage03-output.md) ／ [段階04試験計画](stage04-test-plan.md)

## 合格条件と証跡の対応

| T05の合格条件 | 今回の実測 | 後日の実SQL Serverで取得する証跡 |
| --- | --- | --- |
| 1. DB内容が変化する | 固定候補＋SQLiteの独立接続で、各操作の直前・直後のID、文字列、行順、他経路に残る行数を照合 | 観測専用セッションで同じ期待行を照合 |
| 2. 正しい内部更新件数を取得する | Goで各DMLのExec、Query、RowsAffected呼出しを計測。固定候補ではAのdebugイベント、Bの整数応答で2・1・0を実測 | 同じ2経路・操作・件数の照合 |
| 3. 各実行経路が現行の応答仕様に従う | 下表の7経路。MCP HTTP・stdioは実在するJSを設定ローダーから読み、同一のT05資材でも検証 | 配布候補はMCP stdioのA・B。全公開経路のSQL Server総合試験はT12 |
| 4. 0件と制約違反を処理する | 0件更新・削除は成功。重複INSERTでは部分挿入がなく、同一プロセスの次のUPDATEが1件成功 | 共通エラー応答、違反前後の確定行、直後の回復、EOF終了を総合 |

| 実行経路 | 外側の応答とSQL結果部分 | 照合方法 |
| --- | --- | --- |
| HTTP SQL API | HTTP 200、本文の `success=true, status=200, result={}` | 既存R05のhttptest |
| JSON-RPC SQL API | HTTP 200。RPCの `result` に `success=true, result={}`。SQL結果は `result.result` | 既存R05のhttptestでID・外形も照合 |
| 内部SQL API、nyanCallMe | `{"success":true,"status":200,"result":{}}` | 既存R05と今回のA。内部SQL処理がExec成功後にRowsAffectedを読み、debugの `sql_mutation_completed` に記録する |
| nyanRunSQL | `{"rowsAffected":n}` | 既存R05と今回のB。整数型・値・キーの集合を検査 |
| MCP HTTP、MCP stdio | `tools/call` のtextをJSONとして読んだ値とstructuredContentが一致。実際にJSが返した上記AまたはBの値が入る | 追加Go試験で両transport、配布候補でstdio。HTTPはhttptestで完結 |

Aでは要求ごとにメモリ内の標準エラーを読み、イベント名、DEBUG水準、API名、対応するSQLファイル、整数の `rows_affected`、イベントが1回であることを検査する。Bは同じログを出さないため、実行中に直接観測できる件数はJSの戻り値。ドライバ呼出しの回数・別引数・二重実行の有無はGo計測で確認する。完了ログはコミットより前なので、両経路とも独立接続による確定行の一致を別の合格条件にしている。[製品ソース](../../main.go) ／ [Go計測](../../stage04_t05_test.go) ／ [配布候補の判定器](../../tools/sqlserver-t05/t05.py)

## 入力・操作順・固定期待値

A・Bが各1表を使用する。初期状態は双方とも空。各行の「直後」が次の操作の「直前」で、並びは常に `id` 昇順。各操作後に他方の表が空であることも確認する。期待値は事前に記述した。[入力を生成するJS](../../tools/sqlserver-t05/cases.js) ／ [固定期待値](../../tools/sqlserver-t05/expected.json) ／ [設定](../../tools/sqlserver-t05/api.json)

| 順 | 操作 | SQLに渡す別引数（順番どおり） | 期待件数／SQLiteでのA・B各実測 | 操作直後の確定行 (id, label) |
| --- | --- | --- | --- | --- |
| 1 | insert | 10、山田、20、O'Brien | 2／2 | (10, 山田), (20, O'Brien) |
| 2 | update | 更新、10 | 1／1 | (10, 更新), (20, O'Brien) |
| 3 | update_zero | 対象外、90 | 0／0 | (10, 更新), (20, O'Brien) |
| 4 | duplicate | 30、部分挿入、20、重複 | 共通エラー／一致 | (10, 更新), (20, O'Brien)。先頭の新規キー30も残らない |
| 5 | recover | 回復、20 | 1／1 | (10, 更新), (20, 回復) |
| 6 | delete_one | 10 | 1／1 | (20, 回復) |
| 7 | delete_zero | 90 | 0／0 | (20, 回復) |
| 8 | delete_last | 20 | 1／1 | 空 |

[INSERT](../../tools/sqlserver-t05/sql/insert.sql)は1文2組のVALUES、[UPDATE](../../tools/sqlserver-t05/sql/update.sql)はlabel・idの順、[DELETE](../../tools/sqlserver-t05/sql/delete.sql)はidのみ。実行器が一時コピーで置換するのは角括弧内の表名だけ。SQL Server方言では値を順に `@p1` 以降の別引数にする。JSツールは固定した経路と操作名から入力を選ぶ。

duplicateでは両経路とも `isError=true`、text 1個の `Tool execution failed`、structuredContentなしを要求する。この応答からDB原因や番号は確定できない。Goでは同じ制約の実行がSQLiteの主キー違反で終了してRowsAffectedを呼ばなかった。配布候補では同じINSERTの正常対照、違反前後で同一の行集合、次の更新の成功を照合した。段階03で観測したSQL Server番号2627は今回の観測値に含めない。

## 初回準備時のMacでの実施記録

2026年12月20日、macOS 26.6 ARM64、Go 1.27.4、固定go-mssqldb v1.12.0。候補バイナリのビルド情報はdarwin/arm64、go-sqlite3 v1.14.29（同梱ソースのSQLite 3.50.3）。独立観測側はPython 3.12.14のSQLite 3.53.1。SQLite予行では実行ごとに一時ファイルを作り、製品と観測器が別接続を持つ。SQLiteの表はそのファイル内の通常表、型はINTEGER PRIMARY KEYとTEXT、削除前にSQLiteのrootpageを照合した。SQL Serverではグローバル一時表、INTとNVARCHAR、object_idを使う。DB固有のバインド記号・主キーエラー・ロック・表の寿命はそれぞれの環境で評価する。

| 検証 | 実結果 |
| --- | --- |
| 既存Go回帰6試験 | R05の分類・7経路（15ケースずつ）・捕捉後の取消し、R07の制約番号、R08の設定読込SQL API・MCPツールが成功。R05旧MCP計測は設定検証を省略した当時の範囲を維持 |
| 追加Go計測 | MCP stdio／HTTP × A／B × 8操作の32件が成功。全件でExec 1回・Query 0回、SQL本文が期待する記号列に一致し、別引数の型・順序・値も一致。成功28件はRowsAffected各1回、主キー違反4件は各0回。全操作後の確定行を別接続で照合 |
| Go観測器の合成試験 | 照合前の作表と同一セッションを拒否。所有表の削除、既存同名表、ID変更、CREATEのコミット結果不明、DROP後残存の5ケースで、期待するSQLと終了判定に一致 |
| 通常・競合検出・静的検査 | 上記Go試験は通常と `-race` の双方で成功。`go vet`、gofmt、Python構文検査成功。Macリンカーに既存のdeployment target警告（13.0/12.3）あり。観測器だけを一時ビルドし、固定ドライバの版を確認 |
| Python合成回帰9試験 | 件数・型・外形・text不一致、件数ログの重複、同数で値や対象外行が違う場合、異常な成功、回復失敗での停止、通信異常・時間切れ・子異常終了、秘密情報、所有不一致・後始末失敗を検出。後始末未確認は終了1 |
| 配布候補のSQLite最終予行 | PID 66806でA→Bの16操作。正常14応答・共通エラー2応答・回復2件（正常14件に含む）が期待どおり。対象外行を含む確定行、MCP初期化・ツール一覧、出力の秘密情報検査、EOF・製品終了0・回収、両表と一時資材の削除を確認。強制終了なし |

### 途中停止と再検証

| SQLite予行順・識別子 | 実測結果（2026年12月20日、JST） |
| --- | --- |
| 1 `37hdohrp` | 17:33:02、Aの重複要求で共通応答照合後、異常ログの期待が不一致。後続要求を停止し製品を強制終了・回収、両表と一時資材の後始末を確認 |
| 2 `5cg5r7tm` | 17:33:15、固定ソースのstdio経路に合わせて判定器を修正後、16操作が完了 |
| 3 `3jtcqpjq` | 17:35:24、観測・判定器の追加検証後、16操作が完了 |
| 4 `7s_imfqq` | 17:36:28.398〜17:36:28.866、最終資材で16操作が完了。結果原本SHA-256 `d555c32ba94796f7907a94511d558d4f8c99f7fa211e7518346760868b1fa680` |

初回の期待に入れていた `mcp_tool_execution_failed` はHTTP経路のログだった。stdioの制約違反では共通エラーの完全一致と、当該要求に予期しないログがないことを検査する。別途、Goのhttptest追加時は一時HTTP設定の `allowedOrigins` 欠落で通常・raceとも設定読込時に停止した。httptestが使う合成Originを一時HTTP設定に登録し、両方を再実行して成功した。Macの標準Goからの自動ツールチェーン取得は利用できず、既存のローカルGo 1.27.4とキャッシュでビルド・試験を完了した。今回の途中停止は試験資材・実行環境に起因し、製品不具合は検出していない。

## T05試験準備のレビューと修正

修正開始時の `feature/sqlserver` のHEAD・追跡先・リモート先端は `54e14895eb39daaa7687a690d46974031e53105a` で一致し、作業ツリーはクリーンだった。ChatGPTは変更17ファイルを確認し、T04の合格記録を修正要求なしで受理した。T05のケース、更新件数の検査方針、一時表の所有・削除方針に対する修正要求は次の2件。

**ChatGPT側の独立検証（修正前・Linux）**　T05資材15件・T04参照20件・T03参照19件・T01参照7件のSHA-256が一致し、既存Python回帰9件が成功した。実際のcases.jsの16入力とSQLテンプレートから独立に生成したプレースホルダーを使い、SQLiteの2接続で16操作を照合。正常・想定エラー16応答を受理し、独自の不正244応答を拒否した。模擬MCP・観測プロセスではDB名、ログイン、SPID、互換性、製品版、エディションの不一致6条件で作表前に停止し、更新未確定時の不一致も検出した。このレビューではGo試験、Mac配布候補の実行、実SQL Server接続を再実行していない。

### Macで再現した修正前後の差

模擬MCPプロセスが一時SQLiteへ書き込み、実行器の観測接続で照合した。回帰試験側でも後始末直前にDBを読み、保存されたresult.jsonと突き合わせた。[追加回帰試験](../../tools/sqlserver-t05/test_review.py)

| 指摘・条件 | 修正前（54e1489） | 修正後 |
| --- | --- | --- |
| T05-01（P2）AのINSERTで2行確定、debug件数1 | 終了1。最初の内部件数不一致だけが残り、取得値と操作後の行が欠落 | 期待2・実測1・取得元 `debug.rows_affected`。対象は2行で期待操作後に一致、他方は空。要求1回で停止 |
| 同・BのINSERTで2行確定、JS応答1 | 終了1。更新応答不一致だけで実測1と確定行が欠落 | 取得元 `MCP.structuredContent.rowsAffected`、実測1。対象2行・他方0行。Aの8操作に続くBの先頭で停止 |
| 同・ID 10更新時にID 20の値も変化 | 終了1。件数は合っており、どの行の値が違うか特定不能 | 2行を取得。ID 10は更新後の値に一致し、ID 20は存在するが更新前・期待更新後の値にともに不一致。任意の値は保存しない |
| T05-02（P3）mutationのinputSchema欠落／false | どちらも `tools_list=true`、16操作を完了し終了0 | どちらも「ツール入力スキーマ」で終了1。作表・更新0回、tools_list成功の記録なし |

再現用の模擬製品を最初に起動した際、Macの一時ディレクトリの実体パスと実行器が渡したパスの表記差により、意図した件数検査より先にログのSQLファイル照合で停止した。模擬製品が起動引数の設定パスを使うよう直し、実行器を変更する前に上表の全5条件を再現した。

### 異常時の結果ファイルの読み方

- 各操作の `send_state` は「未送信」「送信済み」「不明」。製品へのフレーム書込みとflushが完了して初めて送信済みとなる。書込み中の例外は不明。応答フレームを照合できた場合は `response_received` を記録する。
- `expected` と、取得できた `affected`・`affected_source` を分ける。Bでは対応する応答のstructuredContent、Aでは該当要求のAPI名・ファイル・水準に合うdebugイベントから、非負の64ビット符号付き整数だけを採取する。型が不正な場合や要求への対応が確認できない場合は実測値を省く。件数の記録後も外形、MCPの2表現、期待値、ログ件数の照合を行う。
- 送信前の不一致は後続更新を止める。送信後・送信不明の場合は `first_failure` を保持し、両表の `post.target`・`post.other` に要求応答後の読取りを残す。欠けた側は製品の停止・回収後、DROP前に観測する。各観測には時点と日時、観測成否、操作前・期待操作後との一致、取得行数、想定外行の有無、既知キー10・20・30・90の存在・値の一致フラグを記録する。両表は順次読むため、同一時刻のスナップショットを保証しない。
- TOP／LIMITは各表4行。取得が4行なら `row_count_exact=false` であり、総件数は4以上。取得範囲にないキーの存在はこの場合null。値の比較が適用できない場合もnullとする。任意のキー・値、SQL、応答・ログの原文は転記しない。例えば実際に6行ある回帰ケースでは「取得4・総件数未確定・想定外行あり」だけが残る。
- 診断読取りにも個別の期限を置く。SQLiteでは所有確認と読取りを同じ読取トランザクションで行い、ロック待ち上限3秒・処理期限8秒。実DB用は既存観測器の所有ID照合と8秒のDB期限、親側12秒の応答期限を使用する。所有を確認できない表は未確認。観測器の同期を失った場合は次のコマンドを送らず、EOFで所有表の後始末を試みる。後始末を確認できなければ `cleanup=未確認`、終了1。
- 通信断や応答不正の場合も書込みを再送しない。観測値はその時点で独立接続から読めた状態であり、通信断後の最終コミット／ロールバックや原因を断定する証拠にはしない。最初の失敗、各表を観測できなかった理由、後始末の成否は別に残す。

tools/listは配列・件数・要素のオブジェクト型・名称の文字列型・期待名の集合と一意性、全ツールのinputSchemaがオブジェクトで `type="object"` であることを検査する。offlineはmutation、liveはmutationとconnection_infoの両方が対象。ツール一覧検査は作表許可・CREATE・DMLに先行する。各プロパティと各引数の詳細なスキーマ適合性はT12の範囲。

### 修正後の再検証

| 検証 | 実測結果 |
| --- | --- |
| Python合成回帰 | 既存9件＋追加15件＝24件成功。2件確定と件数1、正常応答2件で反映0、対象外行・他方の表の変化、制約違反時の部分挿入、取得上限、応答形式・型・秘密混入、送信前失敗・送信途中の不明・送信後切断、診断不能・所有不一致・同期喪失・後始末未確認を検査。代表例では後続要求・再送がないことを模擬製品側の受信順でも確認 |
| tools/list | 正常な両モードと、欠落・null・false・配列・文字列・type欠落／不正、要素・名称の型、名称の重複・欠落・過剰を検査。live模擬ではmutationのみ異常、connection_infoのみ異常を含む25通りで作表許可・作表・更新要求がすべて0回 |
| 固定候補のSQLite予行 | 2026年12月20日 18:21:24.780〜18:21:24.911 JST、macOS 26.6 ARM64、PID 68318。1回実施、終了0。A→B各8操作の順に、各経路の実測件数は2・1・0・共通エラー・1・1・0・1。正常14応答、共通エラー2応答、違反直後の回復2件。両経路とも各操作後の行数は2・2・2・2・2・1・1・0で、キー・値・順序および他方の空状態が固定期待値に一致 |
| 予行の証跡・終了 | `t05-offline-cb1u0_on/result.json`、SHA-256 `f0c73336895f875829c6ddab5fe7b8d878f2a819846815fbf1d5cf977a882524`。秘密情報検査、EOF終了0、強制終了なし、子回収、所有表と一時資材の削除を確認 |
| 同一性・静的検査 | ZIP・本体、T05一覧16件・T04参照20件・T03参照19件・T01参照7件のSHA-256を照合。変更したPythonの構文・インデント・空白・importを確認。Goコードに差分はなく、Go試験は初回準備時の通常・race成功記録を参照 |

## 実SQL Server試験の手順（レビュー・承認後）

1. 専用試験DB、既存の `nyanql_probe_login`、既存トンネルのループバック11433番、専用CA、正しいパスワードを使用できるMacで実施する。ベースラインはSQL Server 17.0.5065.9 Standard Developer Edition (64-bit)、互換性170。接続枠は製品1・観測1。同時実行をロックで拒否する。実行開始の承認と、今回の固有名のグローバル一時表だけを作成・変更・削除する範囲を確認する。
2. リポジトリルートでブランチ、レビュー対象コミット、クリーンな作業ツリー、下記の固定SHAを照合する。標準Go 1.22.5のMacでは、以下の実行例と同じ保存済みGo 1.27.4と固定依存キャッシュを使う。配布候補と観測器を区別し、後者だけを一時ビルドする。

   ```bash
   git status --short --branch && git rev-parse HEAD
   shasum -a 256 tools/sqlserver-t05/assets.sha256
   shasum -a 256 -c tools/sqlserver-t05/assets.sha256
   ```

   | 照合対象 | SHA-256 |
   | --- | --- |
   | 固定ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
   | 展開済み本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` |
   | [T05一覧（参照込み16件）](../../tools/sqlserver-t05/assets.sha256) | `81c623b9742a6cb5cd25774ac3e454188e3611ee2044585fa3d67004145d041e` |
   | [T04一覧（20件）](../../tools/sqlserver-t04/assets.sha256) | `a58d17b256762da4c5baa6d84ef90f6154813536f76110d8a909d5d704d3c238` |
   | [T03一覧（19件）](../../tools/sqlserver-t03/assets.sha256) | `9fbd6c2a20884063974e87bad81476a16596c0615d33b7f2bc7b477d98ccc746` |

   実行器も非表示入力より先にZIP・本体・T05/T04/T03一覧とT01参照資材を再計算する。版・資材の不一致、事前条件の不足時は停止する。

3. 承認後に以下を1回実行する。このMacの保存済みGoキャッシュが移動した場合は、利用可能な固定版と依存の場所を先に確認する。パスワードは非表示プロンプトでのみ入力する。

   ```bash
   (
     cd /Users/tota/workspace/codex/NyanQL || exit 1
     t05_cache=/private/tmp/nyanql-r03-live.cPxlJQB0
     export GOMODCACHE="$t05_cache/modules" GOCACHE="$t05_cache/gocache"
     export PATH="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin:$PATH"
     export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
     "$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t05/t05.py live
     t05_rc=$?
     printf 'T05_exit=%s\n' "$t05_rc"
     exit "$t05_rc"
   )
   ```

4. 実行器は結果保存先を先に表示し、各要求の経路・操作名を表示する。`$HOME/NyanQL-stage04-efb9386/t05-live-*/result.json` のパスと終了コードを伝える。全回の保存先について開始・終了、phase、runs、status、cleanup、製品・観測器の終了と回収、一時資材削除を確認する。終了0は16応答・行・件数の照合と後始末を含む手順完了を表す。試験結果は別途レビューする。失敗・中断・結果欠落・cleanup未確認時は保存先と最後の進捗を報告し、自動再試行しない。

### 接続先照合・所有・停止条件

[観測器](../../tools/sqlserver-t05/observer/main.go)は固定Goドライバで専用の `sql.Conn` を保持し、自動コミット・READ COMMITTEDに設定する。観測側のDB名・元ログイン・版・エディション・互換性・SPIDを照合してから製品を起動する。製品側は接続時Pingの成功を前提とするMCP初期化を確認し、同じ参照値をT01の照合ツールで検査する。双方とも暗号化必須・専用CA・証明書検証有効。製品側でDMVを参照可能なら `encrypt_option=TRUE` を要求し、権限がなければ未観測と記録する。両者のSPIDが異なることを確認して観測側に許可するまで、作表・DMLは実行しない。

観測側は128ビットの乱数を小文字16進32桁にし、`##nyanql_t05_<乱数>_a` と `_b` の2表を保持する。試験外の表名を受け付けない。既存同名表なら停止。CREATEとobject_id取得を同一トランザクションで行い、コミット成功後に所有を登録する。観測読取り前にもIDを照合する。停止時は先に製品を回収し、観測側が各所有表に独立の8秒期限を設定する。テーブルロックを持つトランザクションで所有IDを再確認し、一致した表だけDROP・コミットする。最後にobject_idがNULLでトランザクション深さ0であることを確認する。

作成結果が不明な名前は存在照会だけを行う。所有不一致、DROPや確認の失敗、観測器との通信断は後始末未確認。親のEOFでも観測器は所有表の後始末を試みる。応答を失えば成功を付けない。結果に残る乱数・経路・取得済みobject_idと停止段階を用いて管理者が残存を確認する。既存の専用ログインでのR07実績はあるが、今回の両表のCREATE・ロック・DROP権限は実DBでは未確認。拒否時は停止し、既存の隔離試験環境で実施できるかを管理者と確認する。恒久表への書込み、権限追加、書込みの再送は手順に含めない。

MCP応答期限45秒、EOF後の製品停止期限8秒。予期しない応答・更新件数・行集合、秘密情報の検出、通信異常、時間切れ、異常終了・中断で後続操作を停止する。標準入出力・ログはメモリ内で検査し、結果には分類・件数・照合フラグだけを残す。製品・観測器の子環境に非表示入力を引き渡し、設定や引数・生ログにパスワードを保存しない。

## オフライン検証の再現と残件

リポジトリルートで次を実行する。Goは上記の固定Go・キャッシュを用意する。試験名を限定し、HTTP待受や実DB接続を開始しない。

```bash
py="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
"$py" -E -s -B -m unittest discover -s tools/sqlserver-t05 -p 'test*.py' -v
"$py" -E -s -B tools/sqlserver-t05/t05.py offline
t05_tests='^Test(T05(LoadedMutations|ObserverOwnership)|R05Routes|R05ClassificationAndSchema|R05CaughtReadFailureRollsBack|R07ConstraintNumbers|R08LoadedSQLAPI|R08LoadedMCPTools)$'
GOTOOLCHAIN=local GOPROXY=off GOWORK=off go test -mod=readonly -count=1 -run "$t05_tests" . ./tools/sqlserver-t05/observer
GOTOOLCHAIN=local GOPROXY=off GOWORK=off go test -race -mod=readonly -count=1 -run "$t05_tests" . ./tools/sqlserver-t05/observer
```

段階03合格、T01・T03・T04は指定環境で合格、T02-A合格。T02-Bは正常接続部分まで受理済み。B03・B04・失敗時／回復時のB05と一時ログイン・対応DBユーザーの後始末は保留。T02全体は未判定。次の判断は修正したT05試験準備のChatGPT再レビュー。T05実DBは未実施・未判定、段階04全体は進行中・未判定、段階05は未着手。直接OUTPUT・OUTPUT INTOはT06、トランザクション総合試験はT07に残す。
