# 段階04 T12　NyanQLのAPI実行経路

**T12-Dの実配列射影は準備・単体・オフライン検証が受理され、実DB調査1回が完了した。** 19ケース・171応答の[調査結果はChatGPT総合レビュー済み・受理](stage04-t12-projection.md#t12-d-projection-accepted)。保証範囲は[ユーザーが案1に決定](stage04-t12-projection.md#t12-d-projection-policy)。[入出力検査内のSQL計測](#t12-check-sql)は受理済み。[Push・スケジュールのSQL計測](#t12-push-schedule)はChatGPTレビュー受理済み。[OAuth・WebSocket両方向のSQL計測](#t12-oauth-websocket)はb18c56fのレビューで受理済み。T12-Aは受理済み、Bでは既存Macのアプリ別受信制御を優先調査する。[B-1のMac確認器の指摘2件と取得範囲での調査](stage04-t12-environment.md#b1-accepted)は再レビュー受理。Mac・Windowsのユーザー実測は取得範囲で受理。T12-B1-03修正とMac管理者手順は受理済み。PF無効のため既存PF方式は採用保留。Mac・Windowsの実測転記と隔離案比較は受理済み。[HTTP補完の指摘2件](#t12-http-review)はcb1f722でChatGPT再レビュー受理。隔離環境は未確定、Cは未実施。T12-D・T12・段階04全体は未判定、段階05は未着手。[実DBの19ケースと仕様判断事項](stage04-t12-projection.md#t12-d-projection-live) ／ [Aの受理](#t12-a-accepted)

開発指示書第10章T12の合格条件は、現行経路で参照・更新・失敗処理が機能し、公開出力スキーマと実出力が一致すること。開始コミットは `fc0f3aeb28308c410f134d72ebd3e5a752a6fab2`。開始時は `feature/sqlserver`、HEAD・追跡先・リモート先端一致、作業ツリーはクリーン。対象製品は段階03合格時の `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補識別値は `sqlserver-test-efb9386`。[試験計画](stage04-test-plan.md) ／ [作成者回答](clarifications-2026-12-03.md) ／ [段階03の完了判定とソース対応](stage03-summary.md)

| 区分 | 第10章・既存計画との対応 | 到達点 |
| --- | --- | --- |
| A | 7経路のR04入力・R05実行と応答・R06型・R07 Tx、スキーマと実出力 | 設定をロードしてGoのハンドラ・内部呼出し・JS・ドライバ境界を計測。固定候補ではstdioと一時SQLiteを予行した。 |
| B | 固定バイナリのHTTP・JSON-RPC・MCP HTTPを安全に起動する前提 | [既設ゲストとホスト隔離の比較、採用条件、実施順](stage04-t12-isolation.md)は計画レビュー受理済み。B-1は取得範囲で受理。Windowsで24項目取得・2項目未確認。Mac通常ターミナルの長い表示でTCP 18081のLISTEN 0件。[T12-B1-03](stage04-t12-environment.md#b1-03)と管理者手順は受理済み。新たに動的3範囲の外とPF無効を確認。B-2・B-3は未実施。 |
| C | 候補ZIPと実SQL Serverで、入口ごとの型・応答・失敗・確定行を検証 | 下記の実施条件と期待結果を設計。Bの実証と承認後に実施する。 |
| D | T08からの固定候補の実同時要求、条件付き射影と実配列射影、関連経路、総合判定 | 実配列射影の19ケース・7経路・171応答の構成と位置観測方法は受理済み。T12-D-01・02および実DB調査結果も受理。実DBでは値欠落4、スキーマ不適合4、両方2の計6ケースに所見あり。固定候補の外部HTTP・実同時要求は未実施。[実DBの19ケースと仕様判断事項](stage04-t12-projection.md#t12-d-projection-live)。T02-Bの保留項目は独立して保留する。 |

<a id="t12-routes"></a>

## 7経路の試験対応表

固定製品の `main.go` と各入口のテストで、同じSQLへ至るまでの入力・Tx・戻り値を追跡した。今回の設定では `lookup` は実SQL、`via_api`・`via_sql`・`rollback` は実在するJSである。MCPのローダーはSQLのみのツール登録を拒否する。内部関数へ直接SQL定義を渡す試験とは別に、下表の両トランスポートでロード済みJSを呼んだ。[製品ソース](../../main.go) ／ [試験設定](../../tools/sqlserver-t12/api.json) ／ [Go計測](../../main_test.go)

| 入口・設定と入力 | SQLへの委譲とTxの所有 | 公開応答・エラー・スキーマ |
| --- | --- | --- |
| ① HTTP SQL API。パスまたは `api`、query・form・JSONを `collectRequestParams` で取得。SQL定義と `GET /nyan/{api}` | `handleRequestWithSnapshot` が各SQLを順に準備・実行。単一は直接、複数は入口所有のTx。HTTP要求のcontextを使用 | 成功時にsuccess・status・result。参照と直接OUTPUTは行配列（0行は `[]`）、通常更新・INTOのみのSQL結果は `{}`。失敗はHTTPステータスとエラー体。API詳細のスキーマと応答全体を照合。 |
| ② JSON-RPC SQL API。methodでSQL定義を選び、paramsオブジェクトを複製。版・ID、外部からの認証用予約入力を処理 | `handleJSONRPCWithSnapshot` のSQLループ。単一は直接、複数は入口所有のTx。リクエストcontextを使用 | 外側のjsonrpc・idとresult/errorを解釈。内側のSQL結果は行配列・空配列・更新時 `{}`。入力不正・実行失敗に対応するRPCエラーを照合。HTTP詳細のスキーマの対象はAPI応答であり、RPC外枠は別途確認。 |
| ③ 内部SQL APIディスパッチ。設定名とパラメータmap | `executeAPIInExecution` → `executeSQLAPIInExecution`。親executionがあれば参加し、独立の複数SQLでは自分のTxを使う。contextを継承 | 本文・ステータスまたは内部エラー。最後のSQL結果は行配列・空配列・更新時 `{}`。同じ設定のAPI詳細を参照。実DBでは④を介した結果とGoの直接計測を対応させる。 |
| ④ JS `nyanCallMe()`。`via_api.js` が `nyanAllParams` から子APIの入力を構成 | `callNyanAPIInExecution` → ③。子・孫は外側JSの共有Txと期限を継承 | JSが受けるAPI応答の `result` と外部へ返す `{rows:…}` を別々に検査。SQL失敗はJS例外。外側が捕捉して成功値を返そうとしても共有Txの失敗を保持。 |
| ⑤ JS `nyanRunSQL()`。`via_sql.js` がSQLファイルと引数オブジェクトを指定 | `nyanRunSQLHandlerWithExecer`。利用可能なSQLと実行権限を確認し、外側JSの共有Tx内で実行 | 参照・直接OUTPUTは行配列、0行のJS直接値は `null`。通常更新・INTOのみは `{rowsAffected:n}`。SQL単体の自動API詳細はこの関数の公開契約にはならない。失敗はJS例外。 |
| ⑥ MCP HTTP。`t12_http`、tools/list、tools/callのname・arguments。HTTPのOrigin・ヘッダーと設定に応じた認証 | `handleMCPRequestWithSnapshot` からツールの入力検査、設定JS、④または⑤へ。JSがTxを所有。親HTTPの期限・取消しを伝播 | JS整形後のcontent.textのJSONとstructuredContent、isErrorを照合。入力拒否・ツール実行失敗と、HTTPプロトコル・認証拒否は別判定。明示出力を公開するツールと省略するツールを比較。 |
| ⑦ MCP stdio。`t12`、initialize → notifications/initialized → tools/list → tools/call | `serveMCPStdio` が同じツール処理・共有JSへ委譲。stdio入力、要求ID、製品側SQL期限、親の送受信期限、EOFでの停止を個別に検査 | ⑥と同じJS公開結果・固定エラーをJSON-RPCフレームから検査。宣言スキーマを一覧と照合。候補予行で実パイプ、PID、次の要求と終了を観測。 |

**入力と出力の共通契約。** `resolveAPISchema` の入力はparamCheckの `nyanInputSchema` を優先し、SQL定義はSQLから生成、JS定義は `nyanAcceptedParams` があれば利用する。出力はoutCheckの `nyanOutputSchema` が優先、SQLは最終SQLを解析する。JSの出力が未知ならMCPのoutputSchemaを省略。MCP入力には `nyan_mode` が加わる。HTTPのパラメータ検査・JSの実行時検査と、ツールのスキーマ検査の適用箇所は異なる。外部入力から信頼済みの認証情報を作らない。

**SQLと失敗の共通契約。** WHERE・IFを処理した後に2Wayパラメータをバインドし、SQL Serverは出現順の `@pN` と別引数を使用する。SELECT・WITHの最終SELECT・直接OUTPUT付きDMLはQuery、通常DMLとOUTPUT INTOのみはExec＋RowsAffected、併用時は直接OUTPUT列を返す。複数SQLでは最後の結果を公開する。SQL Serverの要求期限、Rowsの読取り・解放、Tx完了・接続返却は計測地点ごとに検査する。配布候補の外部応答からドライバの内部呼出し回数や取消し完了時刻は得られない。

| 経路 | 再利用・今回の実測 | 固定候補・実SQL Serverに残る確認 |
| --- | --- | --- |
| HTTP SQL | R08の実設定・API詳細、T09〜T11の型、T08の同時ハンドラ。今回lookupの公開スキーマ・実応答と射影12条件を検査 | 隔離HTTPで詳細と実応答を同一入力で収録。更新・OUTPUT、上限・値の型、実列と実同時要求 |
| JSON-RPC SQL | R05の更新、T09〜T11の入力・型・限界値と公開エラー。Goが版・ID・SQL結果の位置を識別 | 隔離HTTPで同じSQLに対するRPC ID・成功またはerror、回復と独立確定行 |
| 内部API | R05・T09〜T11の直接ディスパッチとT03〜T07の子SQL API実績。今回子APIの0行と孫の失敗を照合 | 配布プロセスで子・孫まで到達する外部要求と、同一設定を使う直接計測の対応 |
| nyanCallMe | T04のバインド、T05〜T07の更新・Tx、T09〜T11の型。今回SQLiteで子の0・1・2行と回復 | 同じSQL Server型と子の失敗をHTTP経由の親JSでも照合 |
| nyanRunSQL | T05の件数、T06のOUTPUT、T07の失敗時Rollback。今回SQLiteで0行null、1・2行と共有Txの先行書込み | HTTP経由でも0行・RowsAffected・失敗と部分更新の不存在を照合 |
| MCP HTTP | R08のロード済みJS、GoのOrigin・OAuth・スキーマ、今回明示／省略・異常入力のSQL 0回と回復 | 隔離済み待受けで認証・Origin・tools/list・tools/call・textと構造化結果を照合 |
| MCP stdio | R08の初期化済みセッション、T03〜T11の配布実績、今回固定候補・SQLiteの8要求 | Cの共通データでHTTP系の対応値と照合。単一stdioの逐次要求を実同時実行の根拠にしない |

ログはどの入口でも資格情報・接続先・任意の返却行を提出物に含めず、合成値の固定比較、一致判定、要求ID、送受信状態、最初の固定理由を使う。HTTP/RPCのエラー本文・OAuthヘッダー・DBドライバ原文も転記しない。stdio予行ではstdout、stderr、保存前の結果を既存の秘密情報検査に通す。

<a id="t12-contract"></a>

## 期待値、計測地点と結果

| 対象 | 固定した期待値とMacでの観測 | 判定・根拠 |
| --- | --- | --- |
| 参照・2Way入力 | WITH、0・1・複数行、日本語とアポストロフィ、正式な `IN (/*ids*/1)`。空・単一・複数、同名反復、IF採用・除外・両方除外と隣接パラメータ、NULL・省略・空文字・0・false。展開後の2,098引数は成功、2,099の3条件は対象Query/Execとも0、各直後の回復成功。 | T04の固定36ケース、T12の位置付き引数、SQLite予行で一致。[T03](stage04-t03.md) ／ [T04](stage04-t04.md) |
| 通常更新・OUTPUT | INSERT・UPDATE・DELETEと対象0件。通常更新はSQL APIが{}、直接JSが件数。直接OUTPUTはQueryと結果行、INTOのみはExecと内部件数、両方の場合は直接返却列、CTE更新も実行方式が一致。0行はSQL APIの[]、直接JSのnull。誤分類を誘う文字列・コメント・識別子も対照に含む。 | R05Routes、T05の16操作とT06の30操作の計測を再実行。Rows.Close、RowsAffected、確定行と退避行の独立観測は各試験で観測できた範囲。[T05](stage04-t05.md) ／ [T06](stage04-t06.md) |
| 失敗とTx | 複数SQLと共有JSの途中失敗で先行行なし。捕捉してもRollback、次の要求は成功。共有TxのBegin・Commit・Rollback、Rows解放、プールInUseの復帰はGo計測。候補予行では親→子→孫の失敗と停止後の行を別接続から観測。 | R03・R05・T07・T08の再実行と下記の予行が期待どおり。[トランザクション](stage04-t07.md) ／ [同時実行・期限の証跡](stage04-t08-ab.md) |
| 型と精密入力 | BIGINT両端・2の53乗前後、DECIMAL(38,18)の末尾0・第18位、文字列の事前検証と明示CAST。数値型・範囲外文字列は保護されたAPIで対象SQLに到達しない。Unicode補助平面・長文境界、空文字・NULL・0・false、日時小数秒・丸め・オフセット、Base64全バイト・GUID、件数・最終JSONサイズの境界と部分結果の抑止。 | T09〜T11の7経路Go計測を再実行。SQL Serverの保存値・実行結果は各受理済み実DB試験に依拠。固定候補HTTP部分はCへ。12月10日回答どおり、十進文字列＋呼出し元検証＋CASTの範囲。[T09](stage04-t09.md) ／ [T10](stage04-t10.md) ／ [T11](stage04-t11.md#t11-final) |
| SQL詳細の出力 | 明示ASはその必須列、別名なしの式・可変射影は列名を限定しない。終端の直接OUTPUTが返す列とINTOのみの更新結果を区別。条件の前後でテスト値・引用識別子・角括弧エスケープの解釈が変わるケースを照合。 | R08設定ロード・条件分岐試験とR05の分類／スキーマが成功。下記の実配列射影には別途不一致あり。[条件展開後の境界](stage03-design.md#r08-conditional-parameter) |
| 明示／自動スキーマの対照 | 実HTTPのlookupは `{success:true,status:200,result:[{id:1,label:"日本語"}]}`。列名確定時の自動スキーマは両列を必須、追加列を禁止するが、個々の値の型は自由。明示JSツールは整数id・文字列labelが必須。正常・空配列は双方適合。型違いと予想外のNULLは自動のみ適合。欠落・余分な列・異なる形状は双方が拒否。 | 新規Go試験で7対照を両MCP輸送で比較。両方で文字列を整数配列に入れた要求を固定入力エラーで拒否し、対象Query/Execは各0、次の正常要求は成功。 |
| 宣言と実行時検査 | outCheckを意図的に常に成功する試験JSとし、計測ドライバからlabel=NULLを返した。両MCPで成功応答としてtextとstructuredContentにnullが現れ、独立の明示スキーマ照合では不適合。 | 異常対照を検出。固定したスキーマ宣言だけで型拒否が自動的に発生するという保証はない。業務APIが拒否を要する場合はoutCheckで実行時に検査する。試験では受信側でも必ず比較する。[試験用の宣言とoutCheck](../../tools/sqlserver-t12/output.js) |

<a id="t12-projection"></a>

## 実配列をSELECT一覧に置いた場合

`TestT12ArrayProjection` は設定をロードし、Aは `{"v":[…]}`、Bは `{"ids":[…]}` をHTTPのJSONとして送る。Aは `SELECT /*v*/[1,2] AS actual;`、Bは `SELECT /*ids*/1 AS actual WHERE 1 IN (/*ids*/1);`。両APIの入力は当該名が必須で値のスキーマは `{}`。出力は各行に `actual` が必須で、他のキーを許さない。通常のINで使う配列はWHEREの単一の述語に展開される。SELECT一覧への展開では、末尾の式にだけASが付く。[段階03の引継ぎ](stage03-design.md#r08-array-projection) ／ [Aの原本](../../tools/sqlserver-t12/array_a.sql) ／ [Bの原本](../../tools/sqlserver-t12/array_b.sql)

| 入力（A・B各6条件） | AS前の式 ／ BのIN内 | A／Bの別引数の順序 | 計測ドライバの列名・値 → HTTPの1行と公開スキーマ適合 |
| --- | --- | --- | --- |
| [] | NULL ／ NULL | 0件／0件 | 列名actual。Aは1行 `{"actual":null}`、Bは0行 `[]`。ともに適合。 |
| [1] | @p1 ／ @p2 | 1 ／ 1,1 | actual＝1。両方 `{"actual":1}`、適合。 |
| [1,2] | @p1,@p2 ／ @p3,@p4 | 1,2 ／ 1,2,1,2 | 列名は空名、actual。両方 `{"":1,"actual":2}`、余分なキーで不適合。 |
| [1,2,3] | @p1,@p2,@p3 ／ @p4,@p5,@p6 | 1,2,3 ／ 1,2,3,1,2,3 | 空名、空名、actualの順に1,2,3。両方 `{"":2,"actual":3}`。1が消え、スキーマにも不適合。 |
| [1,2]、同じ列名を注入 | @p1,@p2 ／ @p3,@p4 | 1,2 ／ 1,2,1,2 | actual、actualの順に1,2。両方 `{"actual":2}`。値1は消え、スキーマ照合だけでは検出できない。 |
| [10]、WHERE不成立の対照 | @p1 ／ @p2 | 10 ／ 10,10 | Aはactual＝10の1行、Bは0行。両方適合。 |

変換SQL全体、`driver.NamedValue` の順番（Ordinalは1始まり）、HTTP JSON由来のfloat64の型と値、Query 1、Exec 0、Rows.Close 1、実HTTP応答を各条件で照合した。計測ドライバは固定go-mssqldbの `CheckNamedValue` を使用する。さらに別の専有接続で、同じSQLと引数を使って `Rows.Columns()` と位置順の `Scan` を行い、0行時も列名を確認した。12条件とも固定対照どおり。うち4条件で出力スキーマが不適合、3要素の2条件と同名注入の2条件で先の値が失われた。Dの専用Go試験で実SQL Serverの列名・値も照合した。[実DBの19ケースと仕様判断事項](stage04-t12-projection.md#t12-d-projection-live)。

**原因と判断事項。** `RowsToJSON` は行を列名でmapに格納する。同じ名前への2回目の代入で先の値が消える。SQL結果を使う各入口と、共通変換を使う既存4DBにも同名列なら影響し得る。今回4DBの実ドライバで同じ列名が返ったことまでは確認していない。Dでは専有接続で位置順の列を採り、同じ入力の9応答・スキーマと照合した。同じ明示別名actualの2列は11・22、全経路の公開行はactual=22で、検査対象スキーマには適合した。

仕様の選択肢は、①従来のIN配列を保証し、射影は固定個数・個別の明示別名を使う運用を文書化、②射影への実配列を明示拒否、③位置を区別するキーと対応スキーマを定義、の3案。②は既存入力、③は既存JSONと4DB共通変換に互換性上の影響がある。静的スキーマで追加プロパティを許すだけでは消えた値は回復しない。当時は実列・明示別名の対照を待っていた。その後の[案1の採用記録](stage04-t12-projection.md#t12-d-projection-policy)を参照。ここでは製品仕様を変更していない。

<a id="t12-offline"></a>

## 固定Mac候補のstdio予行と回帰

Mac上のCodexが `python3 -EsB tools/sqlserver-t12/offline.py offline` を実行した。実行器はDarwin/arm64のoffline専用で、作業用SQLiteを新規作成し、製品と独立した読取り専用接続を開く。HTTPサーバーの起動、実DB用の資格情報・設定は不要。固定した初期値はID 1が「日本語」、ID 2が「O'Brien」。SELECTはID昇順。MCP初期化と候補識別、3ツールと入力スキーマ、明示出力と省略、両応答表現を検査した。[実行器](../../tools/sqlserver-t12/offline.py) ／ [回帰試験](../../tools/sqlserver-t12/test_offline.py)

| 要求ID・入口 | 入力と固定期待 | 候補・SQLiteの実測 |
| --- | --- | --- |
| 3〜5　via_api | 空・[2]・[2,1]。子SQL API結果をJSがrowsに包む | 0行は空配列、1行はID 2、2行はID 1→2。全値・型・順序一致。 |
| 6〜8　via_sql | 同じ3入力。JSの直接SQL戻り値をrowsに包む | 0行はnull、1・2行は上と同値。全値・型・順序一致。 |
| 9　rollback | 共有TxでID 31を1行書込み、子JSから孫SQL APIで既存ID 1に衝突。親は捕捉して成功値を返そうとする | 先行件数1、孫のSQLite主キー違反、親の捕捉の固定進捗が順に出現。部分成功を返さず、固定MCP共通エラーに一致。別接続の確定行は初期2行のみ。 |
| 10　via_api | エラー直後の独立した正常要求 | 同じPIDでID 1・2と両値を再取得。全8要求が送信済み・応答受信済み。 |

2026-12-22 11:51:58.323〜11:51:58.515 JST（0.192秒）。製品PID 93138、正常7応答（回復1を含む）・期待エラー1。初期と各要求後の独立観測9回すべてで全2行が一致し、ID 31は残らなかった。EOF、終了コード0、強制終了なし、回収済み、privacy=PASS、cleanup=確認済み、一時資材削除済み、実行器終了0。原本は作業ツリー外の `t12-offline-p7tatdo5/result.json`、SHA-256 `e900a77995217a97a80bdd1fb0243e0d3e60be8cd8543a62ca547d7fdad87d56`。原本には要求ID・送受信・判定・観測回数を保存し、行・応答・原因進捗の本文は受信時だけ比較する。これはSQLiteでの配布プロセス予行である。

| 検査 | 結果・範囲 |
| --- | --- |
| 同一性 | 候補ZIP `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832`、展開本体 `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02`。T12一覧14件、一覧SHA-256 `41bb2f3e6401a4b6cbc60de8888c1a7f1f23859b51617bc6bbea9a5567b7ec1c`。T11の11件＋既存参照97件も照合した。[T12資材一覧](../../tools/sqlserver-t12/assets.sha256) |
| 過去資材 | T03/04/05/06/07/08-A/08-AB/08-C/09/10/11の一覧の19/20/16/28/16/14/16/25/18/17/11件が一致。重複参照を含む。T06/09/10/11のmain_test.goは各受理時のGitオブジェクト（7485b09／14d5a3e／83c3dfb／3259c44）と比較。今回の追記はT12の一覧で固定した。 |
| Go計測 | macOS 26.6 ARM64、Go 1.27.4、go-mssqldb v1.12.0、Xcode 13.3、CGO有効、既存モジュールキャッシュ・GOPROXY=off・mod=readonly。関連50件とCheckOnly・WebSocket等の既存7件が通常・raceで各57成功、失敗・スキップ0。2件は今回追加した射影とスキーマの試験、他はR03・R05・R06・R08、T04〜T11、関連機能等の再実行。Goの通常HTTPとMCP HTTPは製品ハンドラ＋Recorderで待受けなし。 |
| 実行環境での停止 | 既存Push試験とWebSocket追加回帰の初回実行は、模擬受信先がループバックにbindできず停止した。ローカル模擬受信先の利用を許可して通常・raceを再実行した。製品HTTPサーバーの起動・外部への通知は行っていない。 |
| Python | 既存T03〜T08が121件、T09が13件、T10が20件、T11が19件、計173件成功。T09〜T11は受理時のローカルGitコピーを使用。新規T12回帰5件成功（既存＋新規178成功、スキップ0）。両MCP表現の異常7種×3、固定エラー・原因進捗の欠落／重複／順序、確定行の更新／追加／欠落、合成秘密値、live指定の拒否を確認。 |

自己レビューでGo vet、gofmt、Python・JavaScript・JSONと既存起動シェル（Bash／Zsh）の構文、対象4文書のローカルリンク135件、資材一覧、Git差分を確認した。固定製品から開始時点までのmain.go・internal・Go依存に差分はなく、今回のGo変更はmain_test.go末尾の追記のみ。

<a id="t12-isolation"></a>

## T12-B　固定候補HTTPの隔離方式

固定製品は `fmt.Sprintf(":%d", config.Port)` をHTTP・HTTPSの起動に使う。現行設定にはbind先ホストの指定がない。クライアントのlocalhost指定、ポート番号の変更、Origin・Basic認証・TLSは、いずれも起動時から外部到達を遮断する根拠にならない。GoのRecorderは待受けを伴わず、固定候補のHTTP配線を検証するにはBが必要である。[製品の起動・設定](../../main.go)

[隔離方式の比較と実施計画](stage04-t12-isolation.md)は受理済み。ユーザー確認で、流用できる既設macOS ARM64ゲストはない。既存PF方式は採用保留。アプリ別受信制御の適用可能性を優先調査し、Windows実機は将来の外部対照候補とする。B-1の一般権限調査とMac側の指摘2件は再レビュー受理。ユーザーがWindows実機でIPv4・IPv6とも接続中の非ループバックIFを1件確認した。Mac通常ターミナルの有効な一覧ではTCP 18081のLISTENは0件。追加実測で18081は動的3範囲の外、PFは無効。予約や代理転送、アプリ別制御の帰属と個別復元は未確認。ポート採用と方式決定は保留する。B-2で無害な応答器による正・負対照と復元を実証した後、B-3で固定候補と一時DBによる3入口・実同時要求を予行する。[B-1の実測と手順](stage04-t12-environment.md)

<a id="t12-remaining"></a>

## C・Dの試験設計とレビューで決める事項

1. **Cの開始条件**はBの隔離実証、実行手順のレビュー・承認、固定候補・SQL・JSと事前期待値のハッシュ、専用DB・ログイン・製品情報の一致。製品1＋独立観測1を上限にし、各SPIDを照合する。専用CA・暗号化必須・証明書検証を維持し、DMVが読めるときだけencrypt_optionを実測値にする。所有IDの取得・再照合と隔離資材の削除を準備する。
2. **Cの照合順**は、①通常SQLのAPI詳細→HTTPとRPCの参照（0・1・複数、条件・配列）→行数・行値・スキーマ、②通常更新／0件／直接OUTPUT／INTOのみ／併用→戻り値と別接続の確定行、③親JS・子孫の失敗→先行行なし→独立回復、④実JSツールの両MCPで一覧・入力拒否・正常・期待エラー→textと構造化結果、⑤T09精密入力・T10文字列と日時・T11バイナリ／GUID・上限の代表境界。入口による変換差を優先し、既存の同一内部処理は該当試験IDを付けて参照する。JSの明示出力はJS整形後と比較する。取消しは親の期限とSQL期限を区別し、回復と部分保存なしを独立確認する。
3. **Dの実同時要求**は同一の固定候補PID・プールへの2要求。相異なるID、検索条件、先行書込みを使い、到達イベントで重なりを同期する。①製品上限1＋観測器1で待機と回復、②観測接続を閉じ、製品上限2で2要求を重ねて値・Txの混入を照合。追加観測の前には試験専用接続を返却・閉鎖して合計2を超えないようにする。単なる時刻の近さでは並行到達を認定しない。C01〜C08とGoのハンドラ計測を併記する。[T08からの引継ぎ](stage04-t08.md)
4. **Dの射影**ではA・B各0〜3要素、Bの不成立対照を同一の製品テンプレート・入力と固定ドライバで再現する。列メタデータと値は試験用SELECTの位置順で観測し、HTTP詳細・JSON・MCPの公開形との対応を評価する。条件をまたぐテスト値、引用・角括弧識別子、明示別名も対照にする。この調査は完了・受理し、保証方針は案1に決定した。
5. **終了と異常時**は最初の失敗、要求ID・送信状態、応答受信、後続停止を保存する。送信済み・状態不明の書込みは再送せず、信頼できる独立接続で判定可能な確定行を照合する。所有IDが確認できた当該表だけを削除し、Commit後の不存在、DB接続、製品・観測器・HTTPポートと一時資材の解放を確認する。未確認はそのまま記録する。

<a id="t12-additional-routes"></a>

### 隔離環境・射影の仕様回答を待たずに扱える残存試験

固定製品の入口と既存回帰を突き合わせた。次表は73a3bfeで受理された追加試験計画。[paramCheck・outCheckの計測](#t12-check-sql)は受理済み。[Push・スケジュールの計測](#t12-push-schedule)まで受理済み。OAuth・WebSocketの[追加計測](#t12-oauth-websocket)も受理済み。計測用ドライバ、Recorder、一時SQLite、模擬対向のいずれかを使い、SQLは列数固定・一意な明示別名とする。追加の本体Go試験が必要と判断されたら、既存運用どおり `main_test.go` に追記し、過去資材は受理時のGitオブジェクトに照合する。[製品の実行経路](../../main.go) ／ [既存のGo回帰](../../main_test.go) ／ [Aの7経路](#t12-routes)

| 経路 | 既存試験で確認した範囲 | 残る差分と計画 |
| --- | --- | --- |
| paramCheck | `TestCheckOnlyRunsOnlyParamCheck` はHTTP・RPC・内部・WebSocket・両MCPでcheckOnlyとSQL本体の抑止を検査。`TestR03CheckGetterCancellation` はnyanRunSQL／nyanCallMeの取消し・期限をQuery 1回まで確認。 | 最初に、検査用の引数付きSQLの戻り値で業務を許可／拒否する対照を1入口で計測。検査SQLの引数・結果、許可時の本体到達、拒否時の本体0回を識別する。他入口のcheckOnly全組合せを追加する必要はない。 |
| outCheck | 同R03は出力検査の取消しも確認。`TestMCPOutputValidationUsesOutCheck` と `TestSuccessfulOutCheckPreservesFinalStatus` は出力検査と公開結果を扱う。 | 同じハーネスで本体読取り後の検査SQLが受けた値・型・呼出し順と、拒否時に元の業務結果を公開しないことを照合。入力拒否の「本体0回」を出力拒否へ流用しない。更新を使う場合は確定状態を別に観測する。 |
| Push | `TestPushSQLMatchesDirectAPIExecution` がSQLiteで複数SQLの順序、失敗・通知と起点APIへの影響を比較。`TestInternalPushWaitsForParentCommit`、`TestRegressionNestedPushAfterCommit` が親Txと通知の関係を扱う。`TestR03DriverErrorRoutes` にPushもある。 | SQL Server方言で引数付きPush先へ渡る値と型、親Commit後の対象SQL到達1回、親Rollback時0回を計測する対照に絞る。外部配信や購読プロトコルの再試験は不要。 |
| スケジュール | `TestR03SQLBackgroundDeadlines` はスケジュールJSからのQueryの30秒期限・取消し・接続返却、R03はエラー伝播も確認。`TestScheduleTimeoutOnlyPreservesFunctions` とホットリロード試験が設定を扱う。 | 手動で1回ジョブを呼び、制限付きruntimeで許可済みSQLへの引数・成功結果と許可リスト外SQLの未到達を同じジョブ入口で照合する。cronの暦計算や30秒待機は再試験不要。 |
| OAuth | `TestOAuthVerifyChecksBeforeMCPTool` は通常・checkOnlyの認証順序、`TestRestrictedRuntimeSQLAllowlistAndNoTransactionGlobal` はSQLiteの許可SQLと拒否、旧guard用の `TestOAuthSQLiteEndToEndWithRealAssets` は現在は明示スキップ。 | 模擬principalと合成入力でverifyAccessの許可SQLを通し、SQL Server向けのバインド値・戻り型、検証成功時のツールSQL到達、拒否時のツールSQL 0回をRecorderで照合。トークン発行フローの網羅や実プロバイダ接続は不要。 |
| WebSocket受信API | `TestWebSocketAPIChecks` はSQLiteで受信要求のSQL／JS、チェック拒否、後続要求を検査。`TestWebSocketAPIRequestValidation` が入力境界を扱う。 | 受信メッセージのパラメータがSQL Server側の別引数へ届き、応答値・要求の識別が保たれる代表1ケースを模擬対向で照合する。既存の入力拒否表は再利用する。 |
| 外向きws_client、公開ファイルのチェック | `wsClientRuntime.connectAndListen` は受信をJSへ渡し、そのJSがSQLを呼べる。`TestRegressionWSClientReplyWhitespace` は返信、既存テストは再接続・停止を確認。公開ファイルはチェックJS経由でSQLに達し得て、`TestPublicEndpointOutCheckBlocksFile` が配信抑止を確認。 | ws_clientは模擬メッセージ→JS→引数付きSQL→返信を1例追加する候補。Push購読だけの配送は追加SQL経路に数えない。公開ファイルの入出力チェックは上の共通チェック試験を参照し、専用のSQLマトリクスを増やさない。 |
| 基本7経路・子孫呼出し | T12-Aの設定・スキーマ・MCP両表現・共有Tx失敗、T07の回復、T09〜T11の代表型は既存証跡。Dの専用Go試験は実SQLの列位置と公開形を記録済み。 | 同じ内部関数に対する再計測は追加不要。固定候補のHTTP・JSON-RPC・MCP HTTPでの入口間照合はC、同一PID・同一プールの実同時要求はDへ残す。 |

計画の順序は、まず入出力チェックの対照を共通化し、次にPush・スケジュール、最後にOAuthとWebSocketの各入口でSQLに届く差分を確認する。各試験で検査用SQL・業務SQL・後続SQLを識別し、期待する呼出し順と回数を計測する。実SQL Serverの通信・確定行をこの計測から推定しない。73a3bfeでは棚卸しと計画までを実施した。017f8e3で入出力チェックの計測を完了し、f4a982fでPush・スケジュールを確認した。今回はOAuth・WebSocketの3入口をオフライン計測した。

当面必要な判断は、Bで管理下のホスト隔離を実証できるか、DB専用経路と上限2接続を誰が検証するかである。初回提出（`db1e8b9`）の後、Aの公開入力スキーマ検査について下記の指摘を受けた。Dの実配列射影の実DB記録は総合レビュー受理済み。射影の保証方針はユーザー判断で決定した。T12-CとDの実同時要求は未実施で、T12全体と段階04の合格判定は保留する。

<a id="t12-a-01"></a>

## T12-A-01（P2）公開入力スキーマと予定要求の照合

開始コミット `db1e8b9183351cd68a28a698c0a6e96353203e27`。ChatGPTのLinux独立検証では、公開入力スキーマに下表の制約を追加し、矛盾する応答を模擬製品から返すと3条件とも誤通過した。旧listingはツール名、主要プロパティや優先順位を確認した一方、未知の制約を見落とし、予定要求の引数も検査していなかった。

CodexもMacで修正前の親実行器を使って再現し、修正後に同じ模擬製品で比較した。子は別プロセスで、実OSパイプから受けた各要求のメソッド・IDを応答前に記録する。対照では模擬製品が公開制約を強制しない。表の受信件数は子の履歴、観測回数は親のSQLite読取り回数。これらの模擬試験と、後述の固定候補予行は別の実行である。

| 公開スキーマの変更 | 不適合になる予定要求ID | 修正前の実測（tools/call受信・独立観測・終了） | 修正後の実測（同順） |
| --- | --- | --- | --- |
| via_apiのidsにmaxItems=1 | 5、10 | 8件・9回・0 | 0件・0回・1 |
| via_sqlのidsにminItems=1 | 6 | 8件・9回・0 | 0件・0回・1 |
| rollbackの必須項目にnyan_modeを追加 | 9 | 8件・9回・0 | 0件・0回・1 |
| 変更なしの正常対照 | 該当なし | 8件・9回・0 | 8件・9回・0 |

修正前は全3異常でschemas_match=true。修正後は全件で最初の理由が「公開入力スキーマ不一致」となり、schemas_matchの成功記録はなく、runsは空。受信履歴の末尾はtools/list（ID 2）で、子を回収し、一時資材削除・cleanup=確認済み。中途停止時のprivacyは未確認。正常対照は8要求を送信前に検査し、正常7応答と想定エラー1応答、EOF終了0を確認した。

**照合方法。** T12の3つの公開入力スキーマを試験用に固定した。paramCheck由来のvia_api（ids必須、追加項目不可）、旧来の宣言由来のvia_sql（idsの配列要素型と例）、明示宣言のないrollback、および3ツールのnyan_modeの型・列挙値・説明を含む。親はツール名と出力スキーマの既存検査に加えて、公開入力スキーマ全体をJSON型を区別して比較する。追加制約・未知のキーワード・解決不能な参照は不一致として停止する。完全一致を前提に、公開された必須・追加プロパティ、整数配列、実行モードが各argumentsを受理できるかを標準ライブラリで検査する。全8要求を一度だけ組み立て、検査した同じ引数を送る。検査は初回観測と最初のtools/callより前に完了する。[固定スキーマ](../../tools/sqlserver-t12/input_schemas.json) ／ [親実行器](../../tools/sqlserver-t12/offline.py) ／ [OSパイプ回帰](../../tools/sqlserver-t12/test_preflight.py)

追加の異常対照では、必須項目・propertiesの不正形式、型・配列要素・長さ、真偽値と整数の差、追加制約・未解決参照の10条件を業務要求0件で停止した。正しい公開スキーマに対して最後の要求ID 10だけを壊す8条件（引数の形、必須項目欠落、配列・要素型、追加キー、不正モード）も、最初の要求ID 3を送る前に停止した。整数値2.0、許可されたモードと追加項目の正対照も確認した。Pythonの汎用JSON Schema検証パッケージの追加は不要。

**固定候補の再予行。** 2026-12-22 12:33:03.925〜12:33:04.136 JST、macOS 26.6 ARM64・一時SQLite、候補 `sqlserver-test-efb9386`、製品PID 95445。3ツールのスキーマと予定8要求が適合し、要求ID 3〜10はすべて送信済み・応答受信済み。正常7（回復1を含む）、想定エラー1。MCPの両表現、先行書込み・孫の制約違反・親の捕捉の進捗を受信時に照合した。独立観測は初期＋各要求後の9回すべてで初期2行のキー・値と一致し、先行ID 31の残存なし。製品EOF終了0、強制終了なし、回収・一時資材削除済み、privacy=PASS、cleanup=確認済み、親終了0。結果原本は作業ツリー外の `t12-offline-4ls34bcm/result.json`、SHA-256は `11965774f5a0a2f4d8f2fd1623ade0e257248f300a794c9a55285435fb5703f5`。

更新後のT12資材16件はすべて一致し、一覧SHA-256は `a61f0081aa167844c2bad682e47241a30f4ca570803e7bf75f8d4beef5e155a6`。固定ZIP・本体は[初回予行](#t12-offline)と同じ。T03〜T11の既存資材一覧に差分はなく、T06・T09・T10・T11が参照するmain_test.goは各受理時のGitオブジェクトで照合した。T12の前版一覧と全14件の当時値も `db1e8b9` から再計算して一致した。T11は指定範囲で合格。このA修正時点では実配列射影の実機調査は未承認・未実施で、T02-Bは保留、T12全体および段階04全体は未判定、段階05は未着手。

| 再検証 | 結果 |
| --- | --- |
| T12 Python | Macの既存Python 3.12.14環境で既存5件・追加5件、計10件成功。最初に選んだPython 3.12.4は既存資材が必要とするcryptographyがなく、試験開始前にimportで停止した。パッケージの追加は行っていない。 |
| 関連する既存Python回帰 | T03〜T11の173件を再実行。初回は172成功、T08-Cの既存模擬パイプ試験1件で停止理由の不一致。期待は「切断前の製品stdoutデータ」、実測は「環境・通信・観測・後始末」だった。T08-Cを単独で再実行すると37/37成功し、該当試験単独の追加3反復も成功。初回の理由差の根本原因は未確定。T08資材・期待値はそのままとした。 |
| 関連Go回帰 | Go 1.27.4、darwin/arm64、既存オフラインキャッシュで、スキーマ優先順位、設定ロード済みMCPツール、公開スキーマ対照、実配列射影の4件が通常・raceとも全件成功。 |
| 自己レビュー | Python・JSON構文、対象3文書のローカルリンク107件、資材ハッシュ、結果の転記、Git差分とコミット対象を確認。今回は試験用Python・固定スキーマ・一覧・関連文書のみを更新した。 |

<a id="t12-a-accepted"></a>

## T12-A-01の再レビュー受理とT08-Cの補足

ChatGPTは `492f07c5136a10b3e7025f9c772fab1f8f31ccfb` のT12-A-01を追加修正要求なしで受理し、Aの単体試験とオフライン検証を確認した範囲で受理した。

| ChatGPTによる独立検証（Linux x86_64、Python 3.12.16） | 結果 |
| --- | --- |
| 公開入力スキーマの異常3条件 | 修正前は3件とも誤通過。修正後はすべてtools/listで停止し、模擬製品が受信したtools/callは0件、独立観測も0回。 |
| 正常対照と最後の引数だけを変更した対照 | 正常は8要求、正常7応答・期待エラー1応答、独立観測9回、EOF終了0。正しいスキーマで要求ID 10の引数だけを変えた12条件はすべて最初の業務要求から未送信。 |
| JSON Schema Draft 2020-12との比較 | 4,800条件で受理714件・拒否4,086件、不一致0件。 |
| 回帰と同一性 | T03〜T12のPython回帰176件成功・失敗0・固定Mac候補専用7件スキップ。T12資材16件と一覧のSHA-256一致。 |

この独立検証の範囲はLinux上の比較・模擬実行とソース・資材の照合である。Go試験、固定Mac候補の起動、Mac上の原本の直接照合および実SQL Server接続はChatGPT側では未実施。Macでの前回実測は[修正前後の記録](#t12-a-01)、今回のMac再予行は[Dの試験記録](stage04-t12-projection.md)に記載した。

前回のMacではT08-Cの模擬パイプで停止理由の不一致が1件あり、単独37件と該当試験の追加3反復は成功した。ChatGPTのLinux検証では37件すべて成功し、該当する3試験の追加各20反復も成功した。模擬製品のパイプ読取り待機の不成立を注入すると、期待した「切断前の製品stdoutデータ」に対し「環境・通信・観測・後始末」で停止し、同じ理由差を再現できた。待機の不成立は原因候補の一つであり、Mac初回の根本原因は未確定。T08の指定範囲での総合合格を維持する。

<a id="t12-check-sql"></a>

## T12-D　paramCheck・outCheck内のSQL計測

**6要求の期待値と実測が一致し、017f8e3のChatGPTレビューで受理された。** 開始時の `feature/sqlserver`、HEAD、追跡先、リモート先端は `73a3bfe69df18ac3d4cfbf4219e9063aecf5cf39` で一致し、作業ツリーはクリーンだった。同コミットの射影受理記録、Bの隔離計画と残存試験の整理はChatGPTレビュー受理済み。[案1の決定と対照7ケース](stage04-t12-projection.md#t12-d-projection-policy)

2026年12月23日JST、macOS 26.6 ARM64・Go 1.27.4・go-mssqldb v1.12.0で実施した。`TestT12CheckSQL` は一時ディレクトリの実設定・3 SQL・2 JSをロードし、通常HTTP SQL APIの製品ハンドラにRecorderでJSONを渡す。SQL Server方言で生成したSQL・順序付き別引数を固定ドライバの引数検査後に記録し、同じ文と引数を一時SQLiteで実行する。列メタデータにはINTを与え、実際の返却行と製品によるJSON変換を検査した。製品経路のDB接続は読取り専用、最大1接続。試験セットアップだけが別接続から判定表の1行を書き換える。通常・入力拒否・出力拒否はHTTP入力を同じにし、検査SQLが受け取る判定値だけを変えた。[Go試験と計測ドライバ](../../main_test.go)

| SQLの順序と役割 | 計測した変換SQL | 別引数（無名、位置1→2） | 返却列・値 |
| --- | --- | --- | --- |
| 入力検査 | `SELECT input_ok AS allowed FROM policy WHERE @p1 = 'entry' AND @p2 = 17` | string `entry`、int64 `17` | `allowed` の0または1。JSが1行と数値型を検査し、0で403、1で通過。checkOnlyでは入力検査結果を返す。 |
| 業務読取り | `SELECT CAST(@p1 AS INT) + CAST(@p2 AS INT) AS display_id` | float64 `7`（出力拒否直後の回復は8）、float64 `100` | `display_id` の107または108。出力検査JSが業務応答の `nyan_output.body` をJSONとして読み、1行かつ整数のnumberであることを照合。 |
| 出力検査 | `SELECT output_ok AS publish FROM policy WHERE @p1 IN (107,108) AND @p2 = 'web'` | 業務結果由来のint64 `107` または `108`、string `web` | `publish` の0または1。JSが1行と数値型を検査し、0で409、1で業務結果を公開。 |

各Queryで列名・1行1列のドライバ値（int64）・Rows解放1回を照合した。各要求の終了時はプールの使用中0、待機1。拒否理由・ステータス・公開JSON全体の一致を要求し、拒否本文に業務の列名が含まれる場合も検出する。

| 実行順 | 判定行（入力／出力） | 入力・業務・出力の期待Query | 実測Query | HTTP・応答JSONの実測要点 |
| --- | --- | --- | --- | --- |
| 1 正常許可 | 1／1 | 1・1・1 | 1・1・1 | 200・success=true、業務結果1行（display_id=107） |
| 2 入力拒否 | 0／1 | 1・0・0 | 1・0・0 | 403・success=false、error=input-denied。業務結果なし |
| 3 直後の回復 | 1／1 | 1・1・1 | 1・1・1 | 同じ設定・プールで200、display_id=107 |
| 4 出力拒否 | 1／0 | 1・1・1 | 1・1・1 | 業務結果107を検査に渡した後、409・success=false、error=output-denied。業務結果の公開なし |
| 5 直後の回復 | 1／1 | 1・1・1 | 1・1・1 | 同じ設定・プールで別の入力から200、display_id=108。検査引数も108に変化 |
| 6 checkOnly | 1／0 | 1・0・0 | 1・0・0 | 200・success=true、result=input-ok。業務・出力検査は未実行 |

1回の系列につきQuery 14回、Exec 0回、Rows解放14回。既存の6入口checkOnly、検査getterの取消し、MCPのoutCheckと最終ステータスの検査は従来の試験を再利用した。今回の追加範囲は実設定の通常HTTP入口でバインドから公開応答までをつなぎ、SQLの判定行、引数の由来、呼出し順と回収を同じ要求で比較した点である。この読取り経路から更新時のRollbackは判定しない。

### 異常対照と再検証

作業ツリー外のGo overlayで上のテストが生成する一時設定・SQL・JSだけに差異を入れ、各条件は同じ製品ハンドラから実行した。判定側の期待値を固定し、次の9条件で指定サブテストが期待する理由で終了1になることを確認した。

| 一時資材で加えた差異 | 検出した箇所 |
| --- | --- |
| 入力検査のticketに業務入力baseを渡す／出力検査のseenに業務結果の代わりに入力baseを渡す | それぞれQuery 1・3の実引数が不一致 |
| 入力拒否後に業務SELECTを追加／出力検査を設定から除く | 入力拒否でQuery 2回（期待1）、正常要求で2回（期待3） |
| 出力拒否JSONに元の業務行を追加 | SQLとHTTP 409が一致していても、拒否本文へのdisplay_id混入を検出 |
| 出力検査SQLを二重実行／入力検査SQLと業務SQLの実行順を入れ替える | 正常要求でQuery 4回（期待3）／3回でも先頭のSQL・引数が不一致 |
| 出力検査で存在しない表を読む／SQL成功後にJSが例外を送出 | Query 3のSQL・Rows解放が期待外／SQL計測が一致してもHTTP 500で期待する409と不一致 |

通常・raceとも関連Go試験13件（うち新規1件）、サブテスト161件（うち新規6件）が成功。失敗・スキップとも0。上記4種の既存チェック試験のほか、T12-Aの射影・公開スキーマ、R08のロード済みSQL API・MCP、T12-Dの19ケースのオフライン計測と読取り・比較・停止対照を含む。対象を再現する場合はリポジトリ直下で既存のオフラインGo環境を使用する。

```bash
tests='^Test(T12CheckSQL|CheckOnlyRunsOnlyParamCheck|R03CheckGetterCancellation|MCPOutputValidationUsesOutCheck|SuccessfulOutCheckPreservesFinalStatus|T12ArrayProjection|T12PublishedSchemaControls|T12DProjectionOffline|T12DReadControls|T12DComparisonControls|T12DStopsBeforeRoutes|R08LoadedSQLAPI|R08LoadedMCPTools)$'
go test -mod=readonly -count=1 -run "$tests" .
go test -mod=readonly -race -count=1 -run "$tests" .
```

環境準備の初回は既存シェルの引数検査を読み込んだため、Go試験の起動前に停止した。環境変数の設定部分だけを使い直した。返却列・行の計測追加後に通常・race・異常9対照・go vetを再実行し、同じ期待結果を確認した。テストバイナリのリンク時には生成オブジェクトの対象macOS 13.0とリンク対象12.3の警告が出た。今回確認した起動環境は26.6である。

`go vet -mod=readonly ./...`、gofmt、更新した6文書のローカルリンク201件、Git差分を確認した。T12-D資材20件、既存12一覧216エントリーが一致し、過去の `main_test.go` は各受理コミットのGitオブジェクトで照合した。今回の追記後の同ファイルのSHA-256は `d3b7ec03da6b2fd275403b476cf1be9950f2ec5a5d7f70883be20f5c82f7332f`。過去の一覧・原本・期待値を維持した。

**判定。** 入出力検査内のSQLの単体試験・オフライン検証はChatGPTレビュー済み・受理。製品コード・既定設定・依存・固定候補の変更はなく、実SQL Server、固定候補の外部HTTP、実同時要求は今回未実施。T12-Aは受理済み、Bは計画受理・環境未確定、Cは未実施。T02-Bは保留、段階03とT08〜T11は指定範囲で合格、T12-D・T12・段階04全体は未判定、段階05は未着手。

### 017f8e3のレビュー受理

ChatGPTは `017f8e3ccc192dd64d84df2e922115f6609fd2c1` のブランチ先端と変更7ファイルのGitオブジェクトを確認し、追加修正要求なしで受理した。対象はユーザーが決定した案1の保証範囲と利用例、射影19ケース・171応答中の6ケースの所見の維持、製品Goソースの1ファイル化の要否・時期の保留、および上記の入出力検査SQL・異常対照・回復である。製品ソースは3ファイルのままである。[射影の保証範囲と対照7ケース](stage04-t12-projection.md#t12-d-projection-policy)

Linux上の独立検証では、Go試験の固定SQL 3件・JS 2件・設定・期待値からNode.jsとSQLiteで6要求を再構成した。許可、入力拒否、回復、出力拒否、回復、checkOnlyの順にSELECT計14回で、SQL順序・引数・行・公開結果が一致した。合成異常9条件と、入力・業務・出力の各段階で0行、複数行、列欠落、文字列、真偽値、NULL、小数を返した21条件をすべて検出した。T12-AのPython回帰10件とDの射影回帰14件が成功。射影資材20件、既存12一覧216エントリー、当時の `main_test.go` のハッシュおよび案1の対照7ケース・63応答の再集計も一致した。Mac上のGo通常・race計測は前節の証跡に基づく。ChatGPT側でのGo試験再実行、固定Mac候補起動、Mac上の原本照合、実SQL Server接続は未実施。

<a id="t12-push-schedule"></a>

## T12-D　Push・スケジュール内のSQL計測

2026年12月23日JST、開始時の `feature/sqlserver` のHEAD・追跡先・リモート先端は `017f8e3ccc192dd64d84df2e922115f6609fd2c1` で一致し、作業ツリーはクリーン。macOS 26.6 ARM64、Go 1.27.4、go-mssqldb v1.12.0。以下はテストバイナリで製品の設定読込み、JS、SQL Server方言への変換と固定ドライバの引数検査を通したオフライン実測である。表、入力、許可リスト、障害は試験用。SQL・Txは一時SQLiteで実行し、INT列のメタデータは計測器が与えた。[Go試験](../../main_test.go)

### 子APIのPushと親トランザクション

`TestT12PushSQLAfterCommit` は5要求を同一の製品用プール（上限1接続）に順番に渡した。各要求は5秒期限付き。HTTP Recorderから親JSを実行し、`nyanCallMe` が子JSを呼ぶ。子は共有TxでINSERTし、製品が取得した更新件数が厳密に1の場合だけ成功を返す。親は子の `success=true, status=200, result=1` を照合し、要求固有の子IDを一時ファイルに記録する。全5要求でこの印を確認した。子のPushはロード済みの設定にあり、製品の `callNyanAPIInExecution` は適格な子応答を親へ返す前にコールバックを登録する。予約条件の成立はこの経路・子応答・印で確認した。キュー長の直接計測は行っていない。親自身のPushはSQLを呼ばない別のJSで、親IDの履歴から回数を区別した。

| ケース | 親の結果と実測した順序（各段階1回） | 子Pushの実測 | 親自身のPush／HTTP | 別接続で照合した操作後の全行（id/amount） |
| --- | --- | --- | --- | --- |
| P01 正常 | Begin → INSERT 1行 → Commit開始 → 成功完了 → Query | 1行、711 | 1回／200、成功、result=1 | 101/711 |
| P02 親例外 | Begin → INSERT 1行 → Rollback成功。Commit 0回 | Query・Exec 0回 | 0回／500、success=false | 101/711。102は不存在 |
| P02の直後の回復 | 別要求でP01と同順 | 1行、713 | 1回／200、成功、result=3 | 101/711、103/713 |
| P03 親が業務失敗を返す | JSの通常戻り値でP01と同順。Rollback 0回 | 1行、714 | 0回／200、success=false、result=4 | 101/711、103/713、104/714 |
| P04 子Push先のQuery失敗 | P01と同順でCommit成功後にQueryエラーを注入 | 到達1回、再実行0回、Rows生成なし | 1回／200、成功、result=5 | 101/711、103/713、104/714、105/715 |

全行が上記の固定期待値に一致した。ドライバでは実際のCommit呼出しの直前と、SQLiteドライバが成功を返した直後を記録した。親の書込みは各要求で `INSERT INTO notices(id,amount) VALUES(@p1,@p2)` 1回、別引数は順にint64のid、amount。親入力はidが1〜5、amountが11〜15で、子に渡す時に各々100、700を加算した。子Push先は `SELECT amount FROM notices WHERE amount=@p1 AND id=@p2`。PushパラメータのJSONコピー後、float64のamount、idの順に渡る。全引数の名前（空）、Ordinal、型、値、SQL全文を照合した。

5要求合計で子のINSERT 5回、Commit成功4回、Rollback成功1回、子Push先Query 4回（成功3、合成失敗1）。成功した各Queryで列名amount、int64の1行、Rows解放1回を確認。全要求後の製品プール使用中接続は0。確認用の全行SELECTは別のSQLite接続から各要求後に1回実施し、製品のQuery数から除外した。

### スケジュールの許可リストと回復

`TestT12ScheduledSQL` は一時設定からcronジョブdailyをロードし、同じスナップショットとプールで製品入口 `runScheduleScriptWithSnapshot` を3回呼んだ。固定したジョブ名とトリガー種別を渡し、実行期限は5秒。`sql` capabilityと許可ファイル1件を設定し、JSで `nyanRunSQL` が関数、`nyanTx` と `nyanCallMe` が未定義であることを確認した。除外ファイルにも許可ファイルと同一の有効なSQLを書いた。

| ケース | ファイル、固定入力 | 期待値と一致した結果 | 製品のTx・SQL |
| --- | --- | --- | --- |
| S01 | allowed.sql、37 | 1列item、int64の37。JSは1行の整数を確認し、結果は `{"item":37,"kind":"number"}` | Begin → Query → Commit開始 → 成功完了 |
| S02 | excluded.sql、52 | 許可リスト照合で `SQL file is not allowed for this runtime`。ジョブの戻り本文は空 | Begin・Query・Exec・Commit・Rollbackすべて0 |
| S03 | allowed.sql、83 | 拒否直後に `{"item":83,"kind":"number"}`。前回の入力52の混入なし | S01と同順 |

許可時の変換SQLは `SELECT CAST(@p1 AS INT) AS item WHERE @p2='daily' AND @p3='cron'`。順序付き別引数はint64の37または83、stringのdaily、stringのcron。各回Query 1、Exec 0、Rows解放1、3要求とも終了時の接続使用数0。S02ではSQL能力が有効なまま、許可外ファイルを指定したことによる製品例外を確認した。cronの暦・起動時刻は計測対象外。

### 異常対照と回帰

作業ツリー外のGoオーバーレイで試験用の設定・JS・SQLite・計測記録に異常を注入した。無注入の対照8ケースが成功し、以下の11条件では全件が該当する照合で終了1となった。

| 注入条件 | 実測した不一致 |
| --- | --- |
| 子JSでもCommit開始前に対象SELECTを実行 | 子の更新件数1の直後に余分なQuery |
| QueryとCommit成功完了のイベント順のみ交換 | 呼出し数が同じでもCommit開始 → Query → 成功完了を拒否 |
| Rollback後に追加Query | Rollback成功の後にQueryを検出 |
| 子Pushの設定解除／Push先SQLを2回指定 | 正常時の対象Queryが各0回／2回 |
| 子Pushの金額バインドにidを誤用 | P01の別引数が711、101から101、101に変化 |
| SQLiteトリガーで金額置換／計測記録の1行を別要求の額に置換 | P01の返却が0行／同じ列・型・1行でも711が713に変化 |
| ジョブJSが入力に1を加算 | S01の第1引数が37から38に変化 |
| 除外SQLも許可する設定 | S02でBegin・Query・Commitに到達 |
| S02で別のJS例外を送出 | ドライバ未到達でも許可リストの固定理由と不一致 |

通常・raceとも関連Go試験16件、配下のサブテスト101件が成功し、最終実行の失敗・スキップは0。新規は2試験・8サブテスト。既存の直接SQLとの比較、親子Pushの通知と応答、共有Tx、R03エラーと期限、制限付きruntime・設定の再読込み、入出力検査SQLを含めた。再現時は既存のオフラインGo環境で以下を実行する。既存Push回帰はループバックの模擬受信先を使う。

```bash
tests='^Test(T12PushSQLAfterCommit|T12ScheduledSQL|PushSQLMatchesDirectAPIExecution|InternalPushWaitsForParentCommit|RegressionNestedPushAfterCommit|PushChecksPreserveOriginResponse|R03DriverErrorRoutes|RegressionNestedTransaction|R07TransactionPlan|R03SQLBackgroundDeadlines|RestrictedRuntimeSQLAllowlistAndNoTransactionGlobal|ScheduleTimeoutOnlyPreservesFunctions|RuntimeFilePathsPreserveSQLAllowlist|IncludedScheduleHotReloadUpdatesAndStopsWithMount|APIRuntimeTimeoutHotReload|T12CheckSQL)$'
go test -mod=readonly -count=1 -timeout=3m -run "$tests" .
go test -mod=readonly -race -count=1 -timeout=3m -run "$tests" .
```

新規Pushの最初の計測では、SQL照合後の配信段階で試験用Hub未初期化による回収済みpanicのログを確認した。購読者0のHubを用意して再実行し、新規試験で同ログが消えた。関連回帰の初回は通常・raceとも既存試験がループバックにbindできず停止し、同じ試験をローカル模擬接続の許可下で再実行した。リンク時の対象macOS 12.3と生成オブジェクト13.0の警告は従来と同じ。Go vet、gofmt、文書リンク、差分と資材を照合した。射影20件と既存12一覧216エントリーはすべて一致。過去の `main_test.go` は各受理コミットのGitオブジェクトで確認し、開始版の末尾だけに追記した。追記後のSHA-256は `0c2444ac4ddd65341532c2dc7e70aa90cc3bba7b1ff803ccdce42a0e2f5bb71a`。

**判定。** Push・スケジュールのSQLは単体試験・オフライン検証完了。f4a982fのChatGPTレビューで受理された。今回の計測から実SQL Serverの永続化、物理接続の再利用、固定候補での外部配信は判定しない。T12-Dの射影調査は受理済み、保証方針はユーザー決定済み。入出力検査SQLの単体試験・オフライン検証は受理済み。T12-Aは受理済み、Bは隔離環境未確定、Cは未実施。T02-Bは保留、段階03とT08〜T11は指定範囲で合格、T12-D・T12・段階04全体は未判定、段階05は未着手。

### f4a982fのレビュー受理

ChatGPTは `f4a982fade0aab87ca1a119a8271cba66974b35a` を追加修正要求なしで受理した。対象は017f8e3の受理記録、P01〜P04とRollback直後の回復、S01〜S03、異常対照と回帰。Commit開始・成功完了、業務失敗・Rollback、許可リストによる拒否・DB未到達の区別を含む。GitHub先端、4ファイルの変更（396行追加・7行削除、うち本体テストの末尾321行追加）、固定製品efb9386のGoソース3ファイルとgo.mod・go.sumのオブジェクト一致を確認した。

Linux独立検証は固定JS・SQL・設定を取り出したNode.jsとSQLiteでの再構成である。Push 5件とスケジュール3件は期待どおり。別接続からCommit前の行は見えず、最終行は101/711、103/713、104/714、105/715。親自身のPushは1・3・5だけだった。再構成記録の異常11条件をすべて検出。T12-AのPython回帰10件、T12-D射影14件が成功し、過去資材236エントリーと当時の `main_test.go` のSHA-256も一致した。Mac上のGo通常・race実行とGoオーバーレイの実測は前節のCodexの記録。ChatGPTによるGo試験・race・オーバーレイの再実行、固定Mac候補の起動、実SQL Serverへの接続は未実施。

<a id="t12-oauth-websocket"></a>

## T12-D　OAuthとWebSocket両方向のSQL実行

開始時のブランチは `feature/sqlserver`、HEAD・追跡先・リモート先端はf4a982fで一致、作業ツリーはクリーン。2026年12月23日JST、macOS 26.6 ARM64、Go 1.27.4、go-mssqldb v1.12.0で実施した。実設定を一時ファイルから読み、製品のSQL Server用変換と固定ドライバの引数検査を通したSQLを一時SQLiteで実行した。INTの型メタデータは計測器による。入力、判定表、principalはすべて合成値。[Go試験と計測器](../../main_test.go)

### 変換SQLとバインド

| 経路 | ドライバに到達したSQL全文 | 別引数のGo型・順序 |
| --- | --- | --- |
| verifyAccess | `SELECT member FROM policy WHERE slot=@p1 AND tool=@p2` | int64の検索番号、stringのツール名tool。照合済みの合成認証入力を検索番号に対応付ける。 |
| 認証後のツール | `SELECT CAST(@p1 AS INT)*100+CAST(@p2 AS INT) AS total` | stringのmember、int64のunits。memberは検証SQLの戻り行から作ったprincipal、unitsはツール要求に由来する。 |
| WebSocket受信API | `SELECT CAST(@p1 AS INT)+CASE @p2 WHEN 'north' THEN 5 WHEN 'west' THEN 4 ELSE 0 END AS total` | float64のitem、stringのlabel。受信したJSONから直接SQL APIへ渡る。 |
| 外向きws_client | `SELECT CAST(@p1 AS INT)*2+CASE @p2 WHEN 'red' THEN 5 WHEN 'blue' THEN 7 ELSE 0 END AS reply` | int64のitem、stringのtag。受信JSがws_message_jsonの2項目を取り出す。 |

全Queryで引数は2個、名前は空、Ordinalは1・2。SQL全文、型・値・順序、列名、返却値（1行・int64）、Rows解放1回を照合した。以下の件数には判定表の準備を含めない。

### OAuthの許可・拒否・回復

`TestT12OAuthSQL` はRecorderでHTTPのMCP入口へ4件のtools/callを渡した。verifyAccessはSQL能力だけを持つ制限付きJSで、許可したファイル1件をロードする。判定行のmemberが正の試験値ならその文字列表現をprincipalに設定し、0なら認証を拒否する。失敗ケース用の許可外ファイルにも許可ファイルと同文の有効なSQLを用意した。

| ケース・JSON-RPC ID | 認証Queryの引数 → 行 | ツールQueryの引数 → 行 | 公開応答と実測判定 |
| --- | --- | --- | --- |
| O01・11 | 11, tool → 31 | "31", 7 → 3107 | HTTP 200。JSON-RPC 2.0・ID 11、MCP text内のJSONとstructuredContentがともに数値total=3107。 |
| O02・12 | 12, tool → 0 | 0回 | HTTP 401・ID 12。期待した認証拒否。エラー・チャレンジのみ、業務結果なし。 |
| O03・13 | 許可外ファイルで0回 | 0回 | HTTP 401・ID 13。フック内で製品の固定例外を識別して同じ例外を再送出。Beginも0回。 |
| O04・14 | 14, tool → 47 | "47", 19 → 4719 | 同じ設定・プールでHTTP 200・ID 14。MCP両表現で数値4719となり、O01のprincipalや業務値の混入なし。 |

4要求の順に認証／業務Queryは1/1、1/0、0/0、1/1。各JSのQueryは独立したBegin → Query → Commit開始 → 成功完了の順で、公開4要求合計はQuery 5、Commit 5、Rollback 0、Exec 0。各要求後の製品プール使用中接続は0。両拒否で `isError=true`、text 1件が `Authentication or authorization is required`、structuredContentなし。WWW-AuthenticateとMCPの `_meta["mcp/www_authenticate"]` が同じBearerチャレンジ（resource_meta、scope read、invalid_token）であることを全文照合した。成功時にはチャレンジがなく、各回でデバッグログ・応答ヘッダー・本文に合成認証値の識別文字列が出ていないことも確認した。

O03は公開要求の中で `SQL file is not allowed for this runtime` を受けた時だけ、制限付きconsoleの引数個数を印として残す。別対照としてO02・O03の `validateMCPAccessToken` の戻りも照合した。O02は判定行0、principalなし・拒否・原因エラーなし。O03は同じ固定理由のスクリプト例外でSQL未到達。この別対照の追加QueryはO02の判定SELECT 1回のみで、公開4要求の件数から分けた。

### WebSocketの要求と実際の返信

| ケース | 入力 → 製品のSQL・返却行 | 期待値と一致した公開結果 |
| --- | --- | --- |
| W01 | 同じ受信API環境でitem=17、label=north → Query 1、total=22 | `{"success":true,"status":200,"result":[{"total":22}]}` |
| W02 | item=86、label=west → Query 1、total=90 | 同じ形でtotal=90。受信順と入力に対応し、結果はJSON数値。 |
| C01 | 同じws_client接続へitem=23、tag=red → Query 1、reply=51 | ループバック対向が実際に受信したテキスト返信は `{"tag":"red","reply":51}` と同値。 |
| C02 | item=41、tag=blue → Query 1、reply=89 | 同じ対向で `{"tag":"blue","reply":89}` と同値。2通目までのQuery累計2。 |
| C03 | 返信後にクライアントの停止を要求 | runtimeのdoneと対向のハンドラ終了を待ち、停止状態、接続・接続予定・ダイヤル取消し参照の解放、対向での接続終了を確認。模擬対向のHTTPハンドラ到達1回、WebSocket接続確立1回、同じ接続で返信2件。停止完了まで対向への追加到達なし、停止後の追加SQL 0。ハンドラ到達前に失敗したTCP接続試行の総数は未観測。 |

W01・W02は製品の `executeWebSocketAPIMessage` から直接SQL APIを呼んだ。合成Basic認証と同じ設定を使用し、各回Query 1、明示Tx 0、Exec 0、Rows解放1、接続使用中0。表中のstatusは応答JSONの値で、外部HTTPステータスではない。WebSocketのアップグレード、Pushとの共用、不正入力・チェックは既存回帰の範囲である。

C01・C02は設定からロードした `ws_client` の通常実行ループが、同一ループバック対向との実接続で受信 → JS → SQL → テキスト返信を実行した。JSでクライアント名、メッセージ種別、整数の1行を確認した。各回Begin・Query・Commit成功・Rows解放各1、Exec 0。対向はメッセージごとに返信を待ち、接続使用中0を確認した後、上限1のプールから接続を借りてQuery累計を安全に読み、SQLを発行せずに返した。終了後に全計測値を照合。ソケットの読み書き・接続獲得・終了待ちに期限を設け、対向と試験サーバーを閉じた。

### 異常対照、回帰と確認範囲

作業ツリー外のGoオーバーレイで試験用入力、JS、設定、観測結果に異常を注入した。無注入で3経路とも成功し、13条件すべてが期待した照合で終了1となった。

| 注入条件 | 実際に差を検出した照合 |
| --- | --- |
| O04の認証検索をO01の11に置換／O01の業務SQLでmemberとunitsを交換／O04のprincipalをO01の31に置換 | 各々、認証または業務Queryの順序付き別引数が不一致（3条件） |
| O02の判定行0でも業務SQLへ進む／O03の除外ファイルを合成設定で許可 | Query 2回に対して期待は各々1回／0回（2条件） |
| O03で無関係なJS例外／O04でO01の業務値を返却 | DB未到達・401でも固定例外の印が欠落／MCPの成功結果が不一致（2条件） |
| W02のlabelをnorthに変更／応答の90をW01の22に置換 | ドライバ引数／受信要求に対応する公開行が不一致（2条件） |
| C02の返信tagをredに置換／対象SQLを二重実行／C02のSQLを省き正しい固定値を返信 | 対向の返信不一致／C01のQuery累計2（期待1）／C02の累計1（期待2）（3条件） |
| C03の終了記録だけを未停止に置換 | 実際のクライアントを回収した上で、未完了の記録を終了判定が拒否（1条件） |

初回のOAuth試験では数値principalを使い、ドライバ引数をint64と期待したO01・O04が失敗した。フックの応答デコーダは `UseNumber` を使用する。元条件を再構成した別計測で、第1引数のGo型はstring、値は31・47と確認した。今回の模擬principalの契約は文字列の会員識別値とし、フックで明示変換し、受取JSで文字列型を検査した。判定SQLの行・業務SQLの行と公開totalは数値のまま照合した。任意の数値principalがJSや他ドライバで同じ型を取ることまでは評価していない。

新規ws_clientの初回はサンドボックスがループバックのbindを拒否し、模擬接続が始まる前に停止した。ローカル模擬対向の利用を許可して再実行した。最終版の通常・raceは各20試験中18件と配下の162サブテストが成功し、失敗0、既存の明示スキップ2件。`TestOAuthSQLiteEndToEndWithRealAssets` は旧guard配線、`TestNyan8CompatibleOAuthAPIRegistersClientInSQLite` はOAuth運用資材の分離が理由である。期限・checkOnly・入出力チェック・Push・ws_clientの更新・停止を含む。WebSocketの新規2試験はさらにraceで各20回（計40回）成功。Macテストバイナリのリンク時には従来の対象macOS版の警告が出た。

```bash
tests='^Test(T12OAuthSQL|T12WebSocketAPISQL|T12OutboundWSClientSQL|OAuthVerifyChecksBeforeMCPTool|RestrictedRuntimeSQLAllowlistAndNoTransactionGlobal|OAuthSQLiteEndToEndWithRealAssets|Nyan8CompatibleOAuthAPIRegistersClientInSQLite|OAuthRuntimeTimeoutStages|OAuthCheckOnlyHTTPValidation|OAuthChecksHTTPRoutes|OAuthCheckResponseBoundaries|WebSocketAPIChecks|WebSocketAPIRequestValidation|WebSocketAPIRepliesAndPushShareConnection|RegressionWSClientReplyWhitespace|BackgroundRuntimeManagerUpdatesWebSocketClient|IncludedWSClientHotReloadReconnectsAndStopsWithMount|T12CheckSQL|T12PushSQLAfterCommit|T12ScheduledSQL)$'
go test -mod=readonly -count=1 -timeout=3m -run "$tests" .
go test -mod=readonly -race -count=1 -timeout=3m -run "$tests" .
go test -mod=readonly -race -count=20 -timeout=2m -run '^TestT12(WebSocketAPISQL|OutboundWSClientSQL)$' .
```

開始版の `main_test.go` のSHA-256は `0c2444ac4ddd65341532c2dc7e70aa90cc3bba7b1ff803ccdce42a0e2f5bb71a`。その全バイトを保持して末尾に追記した。追記後は `e98860f14884cbf2d79a4c37755a6252858bb4ff13b41947b253ab2af0b95492`。過去のテストソースは各受理コミットのGitオブジェクトを使い、射影20件・既存12一覧216エントリーがすべて一致した。

**判定。** 上記3経路の単体試験・オフライン検証はb18c56fのChatGPTレビューで受理された。今回の結果は固定候補の外部HTTP、実SQL Server、外部IdP・外部WebSocketサービス、Windows実機での実測を含まない。T12-A、Dの射影調査・入出力検査SQL・Push・スケジュールは受理済み。射影はユーザー決定の案1、製品3ファイルの統合要否と時期は保留。Bは方式比較・計画受理、Windows検証端末候補あり・隔離環境未確定。Cは未実施、T02-Bは保留。段階03とT08〜T11の指定範囲での合格を維持し、T12-D・T12・段階04全体は未判定、段階05は未着手。

### b18c56fのレビュー受理とC03の観測範囲

ChatGPTは `b18c56fb64381cf039e898fe6187a50fbd0b0a04` を追加のコード修正要求なしで受理した。OAuthのO01〜O04（認証SQL・業務SQL、拒否時の業務未到達、許可外SQLのDB未到達、直後の回復）、受信APIのW01・W02、外向きクライアントのC01〜C03、合成異常13条件と関連回帰が対象。principalの契約は文字列の会員識別値である。C03の計数点は模擬HTTPハンドラの入口であり、上表をその観測範囲に訂正した。161a215のレビューでb18c56fの受理記録とC03の訂正が受理された。[試験実装](../../main_test.go)

| 検証者・環境 | 証跡と範囲 |
| --- | --- |
| Codex・Mac（受理対象の前回計測） | 製品Go経路、SQLite、Recorder、外向きクライアントと実ループバック対向、Goオーバーレイ13条件。通常・raceとも最上位18成功、失敗0、既存OAuth 2件は明示スキップ。WebSocketの新規2試験はrace各20回成功。今回の文書訂正に伴うGo再実行はない。 |
| ChatGPT・Linux（独立レビュー） | GitHubのコミットと差分5ファイル（414行追加・10行削除）、既存部分を保持した `main_test.go` 末尾312行追加、固定製品のGoソース3ファイルとgo.mod・go.sumの一致を確認。過去資材236エントリーが一致。固定したJS・SQL・設定をNode.jsとSQLiteで再構成し、OAuth 4条件、WebSocket受信2条件、外向きメッセージ2条件が期待どおり。独自のJS異常対照15件、T12-A Python回帰10件、D射影Python回帰14件が成功。射影19ケースの既存集計、変更行のローカルリンク36件、Go対象20試験とスキップ2件の理由も確認した。 |

Linux側ではGo通常・race・オーバーレイ、実WebSocket通信、固定Mac候補の起動、実SQL Server接続を再実行していない。Dの追加SQL試験は入出力検査、Push、スケジュール、OAuth、WebSocket両方向まで受理済み。固定候補での実同時要求、T12-Cは未実施。[B-1の調査結果と次の判定条件](stage04-t12-environment.md)

<a id="t12-http-pipe"></a>

## HTTP SQL・JSON-RPC・MCP HTTPの通信処理を通すGo試験

以下の12要求は4245ab9提出時の記録。初期化完了通知を含む13要求と異常対照の結果は[再レビュー提出記録](#t12-http-review)に示す。

開始は `4b840f15923b5e39352a7a3fd21e771ed81b8013`。macOS 26.6 arm64、Go 1.27.4。試験クライアントの `http.Transport` は指定の試験用宛先だけを受け取り、`net.Pipe` の対向端を試験用Listenerに渡す。環境プロキシ・DNS・外部へのダイヤル・リダイレクト追跡は使用しない。製品の `newConfiguredHTTPServer`、`http.Server.Serve`、`newServiceHTTPHandler` を通し、HTTP/1.1の要求送信から本文を最後まで読み閉じるところまで確認した。OSのTCP待受けは0。試験のserverInfoは設定上の合成識別値である。[Go試験](../../main_test.go) ／ [製品HTTP入口](../../main.go)

T12-Aの設定・SQL・JS・公開入力スキーマを読み込んだ。初期行はキー1「日本語」、キー2「O'Brien」。業務接続は一時SQLiteを読取り専用で開く。SQL Server方言で変換し、ドライバ境界でSQL、別引数の型・値・序数、列名、Rows解放を照合した。列型は計測器が `id=INT`、`label=NVARCHAR` を与え、行値はSQLiteのQueryから取得した。[設定](../../tools/sqlserver-t12/api.json) ／ [検索SQL](../../tools/sqlserver-t12/lookup.sql) ／ [固定入力スキーマ](../../tools/sqlserver-t12/input_schemas.json)

| 実行順・入口 | 送信内容 | 期待値と実測（すべて一致） | Query |
| --- | --- | --- | ---: |
| 1　HTTP SQL | lookup、ids=[2,1] | HTTP 200、ID順に1・2と両ラベル。別引数は2→1 | 1 |
| 2　HTTP SQL | lookup、ids=[] | HTTP 200、空配列。IN (NULL)、引数0 | 1 |
| 3　HTTP入力検査 | via_api、idsが文字列 | HTTP 400、success=false、所定のRequest check failed。業務行の公開なし | 0 |
| 4　JSON-RPC | ID=rpc、lookup、ids=[1] | HTTP 200、同じID、success=true、1の行 | 1 |
| 5　JSON-RPC | ID=missing、未登録メソッド | HTTP 404、同じID、コード−32601、SQL files not found、dataは空オブジェクト | 0 |
| 6　MCP HTTP | initialize | HTTP 200、要求ID、版2025-11-25、tools能力、試験のserverInfoが一致 | 0 |
| 7　MCP HTTP | tools/list | HTTP 200、via_api・via_sql・rollbackが各1件。3件のinputSchemaが固定JSONと完全一致 | 0 |
| 8　MCP HTTP | via_api、ids=[1] | HTTP 200、子SQL APIの1の行。JSのrowsと両MCP表現が一致 | 1 |
| 9　MCP HTTP | via_api、idsが文字列 | HTTP 200、isError=true、入力スキーマ拒否を示す固定text 1件、構造化成功値なし | 0 |
| 10　MCP HTTP | 直後にvia_sql、ids=[2] | HTTP 200、JSから直接SQLを呼び、2の行を返す。両MCP表現が一致 | 1 |
| 11・12　JSON-RPC並行 | L=[1]到達後にR=[2]到達。両ハンドラが待機している時点でR、Lの順に解放 | HTTP 200が2件。先にRが2とそのラベル、後でLが1とそのラベルを返した | 2 |

全12要求でQuery 7、Exec 0、Rows解放7、各要求後の使用中DB接続0。検索SQLは固定CTEとORDER BYを含めて照合し、バインド部は2要素が `@p1,@p2`、1要素が `@p1`。別引数はすべてfloat64で序数は1から。JSONは型・値・配列順と応答全体、MCP成功はtextのJSONとstructuredContent、HTTPはステータス・JSON媒体型、MCPは版・許可Originヘッダーも比較した。試験終了時にHTTP接続の終了、Serveの回収、プール終了・残存接続0を確認した。後日の固定候補試験では表の入力・期待値を流用し、候補の実際の版と実DBの同一性を別途照合する。

**異常対照。** 合成HTTP対向で①期限、②宣言した本文長に満たない切断、③不正JSON、④ID取り違え、⑤行値違い、⑥別原因を返す期待エラー、⑦拒否への構造化成功値混入を検査した。7条件とも最初の要求で該当理由を検出し、対向の受信1件、後続0件、ハンドラ・接続終了を確認した。独立した計測記録対照では正常1件を受理し、Query欠落・二重Query・余分なExec・Rows未解放・接続未返却の5件を検出した。

**既存証跡との対応。** T12-Aの固定候補stdio予行は8要求、Rollback想定後の回復と独立観測9回を扱う。TestR08LoadedSQLAPI・TestR08LoadedMCPToolsは設定読込みとSQL／JS経路・出力スキーマ、TestR07TransactionPlanはTxの確定と取消しを扱う。TestT08HTTPIsolationはRecorderで同じプールの2要求がSQL処理中に重なったことを照合する。今回の追加点は2本のHTTP通信の同時到達と逆順応答によるID・値の対応で、SQLは解放順に各1回計測した。実機でのTCP、HTTPS、外部隔離、固定候補での同時要求、実SQL Server上の並行動作は引き続き未実施。[T08のGo計測](../../stage04_t08_test.go) ／ [隔離方式の判定条件](stage04-t12-isolation.md#b1-alternatives)

**検証中の訂正。** 最初の2行検索でHTTP 500を検出した。既存の整数専用計測RowsがlabelにもINTを返していたため、試験用接続でT08の列別メタデータを再利用した。未登録RPCの期待本文は製品ソースと照合し、SQL files not foundに訂正した。MCP子API、直接SQLの引数については、int64と置いた初期の試験期待が各経路で不一致となり、float64の型・値・序数を照合して再実行した。製品の処理・固定SQLを変更する必要はなかった。

**検証結果。** 新規Go 3件と関連既存13件は通常・raceで各16件成功、失敗・スキップ0。T12-AのPython 10件、T12-D射影14件、隔離確認器12件をMacで再実行し、36件成功、失敗・スキップ0。標準のGo起動時にツールチェーン取得用ロックを開けなかったため、既存のGo 1.27.4とモジュールキャッシュを明示してオフラインで実行した。リンク時にGoオブジェクトの対象macOS 13.0とリンク対象12.3の差の警告が出た。今回の実行環境は26.6で、古いmacOS上の互換性は今回の検証範囲外。go vet、gofmt、固定候補ZIPと本体のSHA-256、現行確認資材3件と過去236エントリーを照合。main_test.goの過去値は各受理時のGitオブジェクトと照合し、開始時点の本文もそのまま維持した。4245ab9提出時の状態はHTTP補完試験・方式再比較のChatGPTレビュー待ち。B-2、B-3、C、Dの固定候補実同時要求は未実施で、T12全体・段階04全体は未判定。

<a id="t12-http-review"></a>

## T12-HTTP-01・02の修正と再検証

開始コミットは `4245ab95dfd35656d7f109c4526d92ca2df8eb82`。開始時のfeature/sqlserver、追跡先、GitHub先端は一致し、作業ツリーはクリーンだった。ChatGPTはB1-03と管理者向け読取り手順の受理記録、Macの動的3範囲外・PF無効の実測転記、Windows実測記録、既存PF方式の採用保留、4方式の比較と採用条件を追加修正要求なしで受理した。Application Firewallは優先検討対象で、方式採用・隔離実証は保留。HTTPではnet.Pipeの基本構成、HTTP SQL・JSON-RPCの正常系、2要求の逆順応答、変換SQL・別引数・Rows解放・接続返却の計測方式が受理対象である。[Macの実測](stage04-t12-environment.md#b1-04) ／ [隔離方式の比較](stage04-t12-isolation.md#b1-alternatives)

**ChatGPTの独立検証。** Linux・Python 3.12.16で変更6ファイルとGitオブジェクトの一致、main_test.goの既存部分維持と445行の追加を確認。T12-A 10件、T12-D射影14件、隔離確認器12件の計36件成功、スキップ0。固定SQLによるSQLite再現7件の期待行、MCPの正常・不正引数3条件と入力スキーマ、資材239エントリー、ローカルリンク・アンカー198件を照合した。JSONの誤受理はソースレビューとPythonによる解析順の再現で確認した。以下のGo実測はCodexがMacで実施したものであり、ChatGPT側のGo 1.27.4再実行はない。

### T12-HTTP-01　受信本文の構文と期待値の比較

開始コミットのGoソースを一時オーバーレイで実行した。同じ不正JSON試験の応答だけを差し替え、受信処理と期待値比較のどちらが最初のエラーを返したかを記録した。旧試験の判定は3条件とも通過した。

| 対向の応答 | 修正前（比較用期待値は空文字列） | 修正後の実測 |
| --- | --- | --- |
| `{` | 受信本文の解析がSyntaxError。意図した検出 | 同じ受信側のSyntaxErrorを検出、受信1・後続0 |
| `{}` | 本文の解析は成功。空の期待値のSyntaxErrorを誤受理 | 本文の解析は成功、固定RPC期待値との不一致で停止。受信1・後続0 |
| 正常な固定JSON-RPC応答 | 本文の解析は成功。空の期待値のSyntaxErrorを誤受理 | 正しい固定期待値との完全一致を2回確認。対向が2要求を受信し、両ハンドラが終了 |
| 正常な固定JSON-RPC応答＋意図的に空の期待値 | 上記の誤受理条件 | 期待値の解析失敗に分類。受信本文の構文異常は検出せず、受信1・後続0 |

不正JSONの判定には受信本文の解析段階と `*json.SyntaxError` の両方を要求する。ヘッダー受信前の期限、ヘッダーを受信した後の本文読取り期限、宣言長に満たない本文のEOFをそれぞれ照合した。要求ID違い、返却値違い、別の拒否理由、拒否応答への成功値混入も対向の受信は各1件。11条件のうち正常2応答が1条件、停止が10条件で、異常後の追加要求・再送はいずれも0件だった。[Go試験と受信・比較処理](../../main_test.go)

### T12-HTTP-02　初期化完了通知

MCP 2025-11-25では、初期化成功後にクライアントがIDなしの `notifications/initialized` を送り、以降のHTTP要求には交渉済みの版を指定する。Streamable HTTPで受理した通知の応答はHTTP 202・本文0バイト。製品の `handleMCPNotification`、既存のstdio試験とT12-A予行の通知送信も照合した。[MCP Lifecycle](https://modelcontextprotocol.io/specification/2025-11-25/basic/lifecycle) ／ [MCP Transports](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports) ／ [製品の通知処理](../../main.go) ／ [T12-A予行](../../tools/sqlserver-t12/offline.py)

修正前のGo試験では、対向でinitialize、tools/list、tools/call 3回を受信し、完了通知は0件のまま成功した。修正後は以下の13通信を受信した。MCPの受信順はHTTP対向の記録を各応答の直後に検査した。

| 順 | 経路と結果 | 通信 | Query |
| --- | --- | ---: | ---: |
| 1〜3 | HTTP SQLの2行、0行、入力拒否 | 3 | 2 |
| 4〜5 | JSON-RPCの正常、未登録メソッド | 2 | 1 |
| 6 | MCP initialize。要求ID、protocolVersion、capabilities、serverInfoが固定期待値と一致 | 1 | 0 |
| 7 | 初期化完了通知を1回受信。IDなし・本文はjsonrpcとmethodの2項目。POST、交渉済み版2025-11-25、指定Origin、Acceptの2媒体型、Content-Typeを照合。HTTP 202で本文を最後まで読み、0バイト、Close成功 | 1 | 0 |
| 8〜11 | tools/list、子SQL APIの正常応答、入力拒否、直後の直接SQLによる回復。公開スキーマ、両MCP表現と固定値が一致 | 4 | 2 |
| 12〜13 | JSON-RPC並行2要求。両到達後にR、Lの順で解放。ID・行値とも一致 | 2 | 2 |
| 計 | HTTP SQL 3、JSON-RPC 4、MCP HTTP 6 | 13 | 7 |

通知のExecと使用中DB接続はいずれも0。全13通信ではExec 0、Rows解放7、各要求後の使用中接続0。HTTP接続・Serveを回収し、プール終了後の残存接続0を確認した。

| 通知に関する異常対照 | 対向で最後に受信したもの／停止理由 |
| --- | --- |
| 通知応答HTTP 200 | 通知1回。ステータス不一致で停止 |
| HTTP 202＋空白1バイト | 通知1回。本文長不一致で停止 |
| 通知の送信漏れ | initialize直後にtools/listが到着し、順序不一致で停止 |
| 通知の重複 | 2通目の通知で停止。tools/list未送信 |
| 通知とtools/listを交換 | tools/listの到着時に停止。後に予定した通知は未送信 |
| initialize応答の能力値を変更 | initializeの期待値不一致で停止。通知は未送信 |

6条件とも同じ送信・判定ループを使用し、後続のtools/call受信0、業務Query・Exec 0、使用中DB接続0を確認した。順序異常は試験側が実際の受信履歴から検出した。製品に通知順の強制を追加したという判定は行わない。

### Macでの回帰・反復結果

| 検証 | 結果 |
| --- | --- |
| Go 1.27.4 darwin/arm64、通常・race | 前回の関連16件と既存のstdioライフサイクル試験1件。各17件成功、失敗・スキップ0 |
| 並行HTTP・異常停止・接続回収の反復 | TestT12PipeHTTPとTestT12PipeFailuresを追加で通常・race各10反復。各モードで親試験20実行、サブテスト170実行成功。停止残り・間欠失敗なし |
| 修正後のコードに対する差し替え確認 | 一時オーバーレイで不正JSONケースの本文を再び差し替えた。空オブジェクトでは期待値不一致、正常RPCでは対向受信2件となり、どちらも不正JSON試験が期待どおり失敗した。送信ループを常に1回にした対照でも正常2応答試験が受信1件で失敗した |
| Python | T12-A 10件、T12-D射影14件、隔離確認器12件。36件成功、失敗・スキップ0 |
| 静的検査・同一性 | go vet、gofmt、git diff --checkに問題なし。14一覧239エントリーのSHA-256一致。過去のmain_test.goは各一覧の受理時Gitオブジェクトで照合。関連5文書のローカルリンク204件（うちアンカー112件）を確認 |

修正前の誤通過と意図した差し替え対照の失敗を上に記録した。最終回帰は全件成功。Macのリンク時には従来同様にGoオブジェクトとリンク対象macOSの版の差を示す警告が出た。試験ではOS上のTCP待受け、固定候補のHTTP起動、実SQL Server接続を行っていない。

**cb1f722提出時点でT12-HTTP-01・02修正済み。その後、下記の再レビューで受理。** B-2・B-3・Cと固定候補の実同時要求は未実施。段階03とT08〜T11は指定範囲で合格、T12-AとT12-Dの既存追加経路は受理済み。射影調査は受理済みで案1に決定した。T02-Bの残件と本体1ファイル化は保留、T12-D・T12・段階04全体は未判定、段階05は未着手。

## HTTP補完試験の再レビュー受理

ChatGPTは `4245ab95dfd35656d7f109c4526d92ca2df8eb82` から `cb1f7222f4fefa092e9eb672e3ca9410a1c04f25` までの修正を追加要求なしで受理した。HTTP-01は受信本文のJSON構文エラーと期待値解析を区別し、正常な空オブジェクトで不一致、正常RPCの正対照で2要求受信、期限超過・本文途中切断の個別停止を確認した。HTTP-02はinitialize後、交渉版と必要なヘッダーを使ったIDなし通知1回がtools/listに先行し、202・本文0バイト・Close成功。異常6条件では後続業務呼出し0件だった。

- **Macでの既存実測**　Go通常・race各17件、追加各10反復。正常13通信、Query 7、Exec 0、Rows解放7、各要求後の使用中接続0。
- **ChatGPTの独立検証**　Linux・Python 3.12.16で変更4ファイルとGitオブジェクトを確認した。Python回帰36件（A 10・射影14・隔離12）、Go試験定義に基づくJSON判定8条件、通知の正常順と異常6条件の停止位置、SQLiteで固定SQL 7件の期待行、14一覧239エントリーのSHA-256、ローカルリンク・アンカー204件を確認した。Go試験の直接再実行はMac側の記録に限る。

HTTP通信のオフライン補完は受理済み。B-2は隔離・外部拒否・内部正常・復元の実証、B-3は固定候補HTTPと一時DB、Cは同候補HTTPと実SQL Server、Dの実同時要求は同一候補・同一プールでの実測を残す。Application Firewallは優先検討、採用未決定。既存PF方式は無効の実測により採用保留。隔離方式を決定し実証できる環境で再開する。T12の合格条件を維持し、T12-D・T12全体は未判定。[独立して実施したT13-A](stage04-t13.md)
