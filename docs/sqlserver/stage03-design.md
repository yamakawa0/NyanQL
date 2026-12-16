# R08　SQL Server対応の設計確認

2026年12月17日。開発指示書 v1.0 第7節・R08（6ページ）を、段階01の基準 `f92cf355f44ee687e35422d23a89cde369c69414` と製品ソース `850e047c06610fc6223516d3e83ec0b936300a6e` で比較した。指示書の例は[12月3日の作成者回答](clarifications-2026-12-03.md)と[12月10日確定の入力契約](stage03-types.md#precise-input-contract)を優先する。

**`4193774` の設計調査・文書整備はChatGPTレビュー済み・受理。** R08-01・02・04は変更不要。R08-03の評価Cを受けた[通常のテスト値に関する修正](#r08-03-fix)は `4c61d74` で受理された。下表は発見時の評価である。

| 要件 | 評価 | 判定を支える事実 |
| --- | --- | --- |
| R08-01 製品と接続方式 | B | 公開設定で製品を選び、接続方法は `connectDB` 内で選ぶ。既存4DBでは登録名を内部の製品識別にも使う。現在の1プロセス・1製品では区別できる。 |
| R08-02 記号と解析 | A | 条件・値・配列の処理は共通で、`nextPlaceholder` がDB別の記号を返す。SQL Serverだけが展開後の件数を検査する。 |
| R08-03 実行・変換・スキーマ | C | 実行4か所と委譲先が同じ判定・変換を使う。一方、SQL Serverの自動出力スキーマが2Wayの既定値を必須列名とする例を製品関数で再現した。 |
| R08-04 設定と秘密情報 | A | SQL Serverの資格情報・証明書・期限・エラー保護を専用経路で扱い、既存のファイル接続とネットワーク接続の設定を維持している。 |

Aは現行構造で充足、Bは充足し将来の変更時に留意、CはSQL Server対応に直接必要な修正、Dは要求の解釈について確認が必要な場合を指す。今回、新たなD項目はない。

## R08-01　起動時に選ぶ製品とドライバ

[main.go](../../main.go) の `Config.DatabaseType` のJSON名が `DBType`。同梱設定の値は `sqlite`。起動時に `connectDB` がこれを読み、返したプールを製品で共有する。次表は実際の登録名・選択方法である。

| 製品 | 公開DBType | 内部dbType | ドライバ・接続 |
| --- | --- | --- | --- |
| MySQL | mysql | mysql | mysql、従来のTCP接続文字列で `sql.Open` |
| PostgreSQL | postgres | postgres | postgres、従来のキーワード形式で `sql.Open` |
| SQLite | sqlite | sqlite3 | sqlite3、DBNameをファイルとして `sql.Open` |
| DuckDB | duckdb | duckdb | duckdb、DBNameをファイルとして `sql.Open` |
| SQL Server | sqlserver | sqlserver | sqlserver系統。`openSQLServer` が専用コネクタを `sql.OpenDB` に渡す |

基準コミットから、既存4DBは `driverName` を選び `dbType = driverName`、`sql.Open`、プール設定、Pingという流れ。SQLiteの設定名・内部値・登録名・処理分岐を維持した。SQL Serverは `sqlServerParams` で構造化設定を作る。`sqlServerConnector.Connect` が物理接続ごとに `mssql.NewConnectorConfig` と期限付きダイヤラを使い、ログイン後のPingを確認する。`openSQLServer` が起動時の接続をプールに戻せたとき、`connectDB` が内部値を設定する。

固定版では `init` が `mssql`（SQL記号書換えあり）と `sqlserver`（書換えなし）を登録する。製品のimport別名 `mssql` はGoパッケージ参照で、登録名を指定して開く呼出しではない。`NewConnectorConfig` は内部で `driverInstanceNoProcess` を選ぶ。`@pN` は製品で生成される。指示書の `sql.Open` と期限付きPingの例に対し、本体は `sql.OpenDB` 経由で同じドライバ系統を使い、物理接続ごとの期限とPingを適用する。[固定版の生成・登録処理](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go) ／ [接続・SQLiteとDuckDBの実接続を含む既存試験](stage03-connection.md)

同じ製品に別ドライバを採用する場合、`connectDB` の登録名変更だけでは `nextPlaceholder`・`prepareSQLExecution`・`RowsToJSON` が参照する製品の識別値まで変わり得る。その時点で公開値・内部値・ドライバの対応を明示すればよい。今回のSQL Serverには固有の分岐があり、既存4DBの識別値を変更する必要はない。

## R08-02　2Way SQLのどこで差が生じるか

1. 各直接実行経路は `processWhereBlock`・`processConditionals` を適用する。共通の `processSQLConditionalBlocks` がIF・BEGIN・ENDとWHEREの不要な接続語を処理する。引用部分・コメントを飛ばし、除外した分岐は後段に渡さない。
2. `prepareSQLExecution` → `prepareQueryWithParams` がSQLを先頭から走査する。`sqlQuotedEnd`、`sqlCommentEnd`、`sqlParameterCommentClose`、`findPlaceholderDefault` 等で通常の引用・コメントと対象の名前・既定値を区別する。実値は `params[paramName]` から得る。
3. SQLごとに空の引数列から開始する。出現順に値を追加し、同名の再出現にも新しい位置を割り当てる。未指定・NULLはnilの1引数。スライスは要素順、空ならSQLは `NULL` で0引数。バイト列・RawMessageは文字列1引数として扱い、マップ等は従来のJSON表現を使う。
4. `nextPlaceholder(len(args))` のみが位置を表記する。MySQL・SQLite・DuckDBは `?`、PostgreSQLは `$1,$2`、SQL Serverは `@p1,@p2`。正式な `IN (/*ids*/1)` は要素2件なら `IN (@p1,@p2)`、空なら `IN (NULL)`。値は別引数となる。
5. SQL Serverだけ `sqlServerParameterLimit` と展開後の合計を比較する。超過時は必要数を数え終えて空のSQL・nil引数・エラーを返し、当該Query／Exec前に停止する。固定ドライバの通常SQLは本文・型宣言に2枠使う。実DBのQuery／Execはいずれも利用者引数2,098まで成功、2,099〜2,101で8003だった。[境界実測と経路試験](stage03-r04.md)
6. 入力スキーマは実値取得と別に `generateSQLInputSchemaFromSources` → `collectSQLInputParameterInferences` が全SQLファイルから名前・既定値・配列の位置・条件付きパラメータを収集し、`inferSQLSchemaDefault` が形と型を推定する。作成者回答のIN記法・既存の必須判定を引き継ぐ。自動生成されたスキーマを全入口が強制する契約はない。[入力精度と検証経路](stage03-types.md)

`TestSQLServerParameterConversion`、`TestSQLServerParameterBoundary`、`TestSQLServerParameterLimitAcrossRoutes`、`TestR04ExistingDialects` がバインド結果と既存4DBを検査する。将来別の記号が必要な場合の変更点は `nextPlaceholder` とそのDB固有の上限判定。設計調査時に残っていた旧4DB時点の記号説明は、P2修正と併せて[配布README](../../README.md)の「パラメータ置換」で訂正した。利用者のSQL記法の変更は不要である。

## R08-03　実行・応答・トランザクション

次表の直接実行4か所には、いずれも上記の条件処理と `prepareSQLExecution` がある。SQL Serverはバインド後のSQLを [tsql.Analyze](../../internal/tsql/result.go) で判定する。CTEの後の主文、通常更新、直接OUTPUT（INTOの後に直接OUTPUTがある場合を含む）、OUTPUT INTO単独を区別する。既存4DBは `isSelectQuery`・`isReturningQuery`。Queryは `RowsToJSON`、Execは `RowsAffected` を使用する。委譲側がこの選択を上書きする分岐は見当たらなかった。

| 入口 | 実際にSQLを実行するまで | 公開応答とTxの所有者 |
| --- | --- | --- |
| HTTP SQL API | `handleRequestWithSnapshot` が直接実行 | 標準SQL結果は行配列（0件 `[]`）か更新 `{}`。単一SQLは自動コミット、複数ファイルは1 Txで最後のSQL結果を返す。入力拒否・実行失敗はHTTPのエラー処理へ。 |
| JSON-RPC SQL API | `handleJSONRPCWithSnapshot` が直接実行 | JSON-RPCのresult内にSQL結果。更新 `{}`。パラメータ不正と内部エラーを分ける。複数SQLは1 Tx。 |
| 内部SQL API | `executeAPIWithSnapshot` → `executeAPIInExecution` → `executeSQLAPIInExecution` が直接実行 | ディスパッチがparamCheckを実行し、CheckRejectedと本文を保持する。SQL関数単独ではチェックを自動実行しない。共有中は既存Tx、それ以外は単一／複数SQLの境界に従う。 |
| JSのnyanRunSQL | `nyanRunSQLHandlerWithExecer` が直接実行 | 行配列、0行はnull、通常更新は `{"rowsAffected":n}`。共有JSでは最初のSQLで接続・Txを取得し、例外を捕捉しても記録済みの失敗でロールバックする。 |
| JSのnyanCallMe | `callNyanAPIInExecution` → `executeAPIInExecution` → 対象APIのSQLまたはスクリプト | 対象のチェック拒否応答と実行エラーを区別する。呼出し元の共有Txを引き継ぐ。 |
| MCP HTTP | `handleMCPToolCall` → 入力スキーマ検証 → `executeAPIInExecution` | toolのtext・structuredContentまたはツールエラーに変換。HTTP親context・対象APIのTxを使用する。 |
| MCP stdio | `handleMCPStdioMessage` → `executeMCPToolForStdio` → `executeAPIWithSnapshot` | 入力を検証し同じAPI結果をMCP形式にする。独立した呼出し。SQLエラー後も後続要求を処理する。 |
| paramCheck・outCheck | `runCheckScriptInExecution`・`runOutCheckScriptInExecution` がJSにSQL関数を登録し、呼出しがあれば上記のJS／内部経路へ | 前者は却下やcheckOnly、後者は応答本文・状態の変更が可能。トップレベルのチェックと本体全体を包むTxはない。既存の共有実行を渡した場合はその境界を使う。 |
| Push | `performPushForResponseInExecution` → `performPushContext` → `executeAPIInExecution` | 共有実行中は成功コミット後に配送。配送先は独立実行で、配送先の失敗を元Txに遡及させない。 |
| スケジュール・OAuth | `runScheduleScriptWithSnapshot`、または `invokeMCPOAuthHook` → `oauthScriptExecution.run` → `runScriptInExecutionWithTimeout` → JSのSQL関数 | ジョブ／フックの起動と結果処理は各入口に属する。SQLを呼ぶJSの実行単位がTxを所有する。制限ランタイムでは許可された機能・SQLファイルに従う。OAuth設定・メタデータだけでSQLは発生しない。 |
| WebSocket・ファイル応答等 | `executeWebSocketAPIMessage` → `callNyanAPIFromVMWithSnapshot`、クライアントのイベントスクリプト、公開ファイルのチェック → 上記ディスパッチ／JS | メッセージ・ファイルの応答形式を各入口が扱う。SQLに到達したときは委譲先の変換とTx境界を使う。 |

[main.go](../../main.go)の `RowsToJSON` は列名と共通の行数・JSONサイズ制限（既定10,000行・4 MiB）を扱う。SQL Serverだけ、行ループ前に `sqlServerColumnTypes` を1回呼び、[sqlserverjson.Plan](../../internal/sqlserverjson/column.go) で列ごとの変換関数を用意する。メタデータ取得時のドライバpanicは局所的に保護し、0行でも未知型・必須情報不足を拒否する。失敗で部分JSONを返さない。既存4DBは先頭が `{` または `[`、あるいは全体が `null` で、有効なJSONであるバイト列をJSONとして保持する。他のバイト列は文字列にする。元からstringの値をJSONに読み替えない。[型契約・経路別試験](stage03-types.md)

`sqlLifetime` はSQL Serverで親contextとSQL期限を読取り・終了まで維持する。`sqlExecution` は最初の共有失敗を保持し、所有者がRollback・接続解放を行う。Rollbackに失敗した物理接続は `sqlServerTx.Rollback` と `sqlServerConn.IsValid` により再貸出しから外れる。固定ドライバの送信時の再試行分類と、既に応答を待っていた実測を区別する。[R05の7経路・読取り異常](stage03-output.md) ／ [期限・共有Tx](stage03-timeout.md) ／ [切断点別の確定結果](stage03-disconnect.md)

<a id="r08-03-schema"></a>
### C　投影した2Wayパラメータの既定値が必須列名になる

R08の共有判定とT12の「出力スキーマと実出力が一致する」に関係する。自動生成スキーマを使うSQL Server APIで、SQLに送られない文字列をクライアントが必須列名として受け取る。`resolveAPISchema` を使うAPI詳細（`handleNyanDetailWithSnapshot`）が影響を受ける。MCPのツール定義（`buildMCPToolDefinition`）にも同じ関数を使うが、SQLだけのAPIをツールに指定した設定は読込時に拒否される。明示的なoutCheckの `nyanOutputSchema` は優先される。SQL実行・値のバインド・実行時の列名取得は別途正常な経路を通る。

`850e047` の `main.go`・`internal` と固定Modulesを作業ツリー外に展開し、同一パッケージの診断から `dbType="sqlserver"`、`v="abc"` で `prepareSQLExecution` と `generateSQLOutputSchemaFromSource` を呼んだ。次は2026年12月17日のオフライン実測。第3列は実行SQLを `tsql.Analyze` した `Columns()` と、自動スキーマの `result.items` の照合である。

| SQLテンプレート | 実行SQLと引数（全てQuery） | 実行SQLから識別できる列名 ／ 自動スキーマの制約 |
| --- | --- | --- |
| `SELECT /*v*/"sample";` | `SELECT @p1;`、`["abc"]` | 不明 ／ `sample` だけを許可・必須 |
| `SELECT /*v*/"other";` | `SELECT @p1;`、`["abc"]` | 不明 ／ `other` だけを許可・必須 |
| `SELECT /*v*/'sample';` | `SELECT @p1;`、`["abc"]` | 不明 ／ 列名の限定なし |
| `SELECT /*v*/"sample" AS actual;` | `SELECT @p1 AS actual;`、`["abc"]` | `actual` ／ `actual` 必須 |
| `SELECT "sample" FROM (SELECT 1 AS "sample") AS t;` | テンプレートどおり、引数0 | `sample` ／ `sample` 必須 |

先頭2例は実行SQLも値も同一なのに、互いに両立しない必須列を公開する。実行時のJSONキーは `rows.Columns()` が返す列名で決まる。今回、この無名式を実DBで読み取った実列名の記録はない。同一結果を両スキーマが表せないことはDB接続なしで確認できる。

原因は `generateSQLOutputSchemaFromSource` が元SQLを直接 `tsql.Analyze` に渡す点にある。字句解析が `/*v*/` をコメントとして飛ばし、二重引用の既定値を識別子として `Result.Columns` に渡す。`sqlResultSetOutputSchema` がその名前を `required` とし `additionalProperties:false` を設定する。一方、実行経路は2Way規則に従ってコメントと既定値を一緒に置換してから解析する。条件によって列が不明なため許容しているスキーマとは異なり、ここでは誤った列名を確定している。

**発見時に提出した最小修正案**　SQL Serverの静的射影の判定で既存の2Wayの名前・既定値の認識を再利用し、対象部分を列名の分からない式として扱う。明確なAS別名は採用し、判定できない場合は既存の列名を限定しないスキーマに落とす。通常の引用識別子、文字列・コメント、条件・配列の構造を保存する。空のparamsで全条件を評価する方法は、実行可能な分岐を消す。製品修正はこのSQL Server分岐に限定できる。

**発見時に挙げた回帰条件**　既存の `main_test.go` で上表、引用符を含む識別子、条件分岐、直接OUTPUTの投影を比較する。API詳細とMCPの自動スキーマを代表的な実行結果に照合し、4DBの既存スキーマ・応答とR05のCTE・OUTPUT・識別子試験を回帰する。段階04のT12では候補配布物と実DBの列を照合する。既に受理されたR05のOFFSET・THROW修正の判定は維持する。

<a id="r08-03-fix"></a>
### R08-03（P2）の修正と回帰結果

**`4c61d74` の通常の2Wayテスト値に対する修正はChatGPTレビュー済み・受理。** 2026年12月17日の修正開始時、`feature/sqlserver` のHEADと追跡先は `4193774c44e2ed4988108c720333b2538bcf9bd9` で一致し、作業ツリーはクリーンだった。[本体試験](../../main_test.go)に先に回帰試験を追加し、上記の発見時の診断を自動試験でも再現した。

[main.go](../../main.go) の `sqlParameterDefaultEnd` に、バインド時のコメント名・テスト値の認識条件をそのまま取り出した。SQL Serverの静的解析では [tsql.AnalyzeTemplate](../../internal/tsql/result.go) が引用・コメント・IF／BEGIN／ENDを識別し、通常のブロックコメントにだけこの認識処理を適用する。バインド対象はテスト値の末尾まで読み飛ばし、1個の変数式として解析する。`Result.Columns` は変数式単独なら列名不明、明示AS別名があればその名前を返す。条件評価、配列展開、引数上限の検査はここでは行わない。実行時の `prepareSQLExecution` はバインド後のSQLを従来どおり `tsql.Analyze` に渡す。

下表の各行は `TestR08SQLServerSchemaParameters` の修正前後の結果。`v="abc"`、すべてQuery。列名が「限定なし」の行も `result` は行オブジェクトの配列である。

| ケース・SQL | 両版の実行SQL ／ 別引数 | 修正前の必須列名 | 修正後の必須列名 |
| --- | --- | --- | --- |
| A　`SELECT /*v*/"sample";` | `SELECT @p1;` ／ `["abc"]` | `sample` | 限定なし |
| B　`SELECT /*v*/"other";` | `SELECT @p1;` ／ `["abc"]` | `other` | 限定なし |
| C　`SELECT /*v*/'sample';` | `SELECT @p1;` ／ `["abc"]` | 限定なし | 限定なし |
| D　`SELECT /*v*/"sample" AS actual;` | `SELECT @p1 AS actual;` ／ `["abc"]` | `actual` | `actual` |
| E　`SELECT "sample" FROM (SELECT 1 AS "sample") AS t;` | 左記SQL ／ 引数0件 | `sample` | `sample` |
| `SELECT /*v*/true;` | `SELECT @p1;` ／ `["abc"]` | `true` | 限定なし |
| `SELECT /*v*/false;` | `SELECT @p1;` ／ `["abc"]` | `false` | 限定なし |
| `SELECT /*v*/[1,2];` | `SELECT @p1;` ／ `["abc"]` | `1,2`（1列名） | 限定なし |

`[1,2]` はここではSQL中のテスト値であり、実入力は1個の文字列だった。配列展開は従来どおり実入力に従う。13ケース中、修正前の不一致はA・B・追加3例と、不明式を含む複数列SELECT・直接OUTPUTの計7件。修正後は13件すべて一致した。引用符をエスケープした識別子、角括弧識別子、文字列・入れ子コメント内の疑似パラメータ、CTE・明示別名も照合した。

`TestR08SQLServerConditionalSchema` では、条件付きの列は列名を限定せず、条件付きOUTPUTは `result` の形を限定せず、OUTPUT INTOのみは更新になることを確認した。さらに、条件を含めると2,099引数となるSQLでも静的な別名を公開できた。実行時は条件を含めたときだけ上限超過、除外時は1引数のQueryとなった。

`TestR08PublishedOutputSchema` は2つのSQLファイルを持つAPIを `newAPIConfigSnapshot` で直接組み立てる内部関数の単体試験である。MCPの設定読込を省略している。API詳細とMCP `tools/list` の出力スキーマは一致。`tools/call` はQueryを2回、Execを0回呼び、最後のSQL・引数は `SELECT @p1;`・`["abc"]` だった。計測用ドライバの返却行 `{"計測列":"abc"}` は両版で応答に届いた。その応答を試験側で公開スキーマに照合すると、修正前は不適合、修正後は適合だった。`result` に文字列を置いた対照は修正後も拒否される。明示 `nyanOutputSchema` の優先も確認した。「計測列」は試験ドライバで指定した名前。無名式の実際のSQL Server列名の照合は[段階04のT12](stage04-test-plan.md)に残る。

**射影に実配列を渡す場合の留保**　`SELECT /*v*/[1,2] AS actual;` に、上表の単一値と異なる実入力 `v=[1,2]` を渡す対照も作業ツリー外で調べた。修正前・後ともに生成SQLは `SELECT @p1,@p2 AS actual;`、引数は2件、Queryである。自動入力スキーマの `v` は `{}` で、出力は `actual` のみを許す。実行SQLの射影は2式あり、先頭の式には別名がない。これは実入力によって結果列数が変わる既存の境界で、テスト値を列名にする今回のP2とは発生条件が異なる。実DBの列名・JSONキーは未観測。射影での実配列まで保証するか、その場合に出力スキーマをどう公開するかは別途判断事項とする。現行の配列展開と明示AS別名の契約を維持した。

**検証環境と件数**　macOS ARM64、Go 1.27.4、Xcode 13.3（13E113）、CGO有効、Go Modules読み取り専用。開始コミットを作業ツリー外に展開し、製品・試験の差分を重ね、実DB用の設定を外して実行した。件数は最上位試験単位で、各行には重複がある。

| 検証 | 成功／失敗／スキップ | 観測 |
| --- | --- | --- |
| 修正前・新規3試験 | 1／2／0 | 射影13ケースのうち7件が不一致。公開スキーマの照合も失敗。条件付きスキーマの試験は修正前から成功。 |
| 修正後・新規3試験 | 3／0／0 | 射影13ケース、条件・上限、公開経路を確認。 |
| 関連回帰 | 35／0／1 | R04、R05（OFFSET／THROWを含む）、入出力スキーマ、API詳細、MCP、既存4DBのバインド・JSON。廃止済みの旧MCP Tool object形式の1件が従来どおりスキップ。 |
| 関連試験の `-race` | 22／0／0 | 新規3試験と関連経路を含む。競合報告0。 |
| 全Go試験 `go test -count=1 -json ./...` | 374／0／19 | 本体50.224秒。旧MCP 3、別管理OAuth資材5、VPS固有設定3、明示実行のSQL Server試験8。初回はサンドボックスが既存WebSocket試験のループバック待受を拒否し、58件成功後に1件失敗して中断した。同じソース・期待値のままローカル待受を許可して再実行した結果を記載。 |
| 静的検査・ビルド | 成功 | `go vet ./...`、gofmt、`git diff --check`、`go build -trimpath`（`main.go` 指定）。本体はMach-O arm64。リンク警告は従来のGoオブジェクト13.0とリンク対象12.3の差のみ。 |

4DBの公開設定・内部名・記号・スキーマ分岐・型変換・API応答の変更はない。共通バインドから取り出した名前・テスト値の判定は以前と同じで、`TestR04ExistingDialects` では4製品のSQLと引数の型・値・個数、R05・R06では分類・結果スキーマとJSONの互換性を照合した。SQL Serverの実接続、既存4製品すべての実接続回帰、配布物の総合試験は今回未実施。

<a id="r08-loaded-tools"></a>
### 追加指摘A　設定読込を通したSQL APIとMCP

開始時のHEAD・追跡先・originの `feature/sqlserver` は `4c61d74a9cd359242389b4550fefd8c4ad38a9d7` で一致し、作業ツリーはクリーンだった。同コミットのパラメータ認識の共有、SQL Server専用 `AnalyzeTemplate`、13射影・条件と上限の試験、既存4DBの実行処理維持、配布READMEとT10の訂正はChatGPTレビュー済み・受理。`TestR08PublishedOutputSchema` の受理範囲は内部関数の単体試験である。

基準 `f92cf355f44ee687e35422d23a89cde369c69414` と `4c61d74` で、`decodeAPIConfigDefinition`、`loadAPIConfigFile` とその読込処理、`validateConfiguredAPIExtensions`、`validateMCPServerConfig` は同一。通常APIには `script` と `sql` を併記できず、MCPは実在する通常ファイルの `script` を持つAPIを参照する。`resolveAPISchema`、`buildMCPToolDefinition`、`executeMCPToolForStdio` の関数本体も同一。`handleMCPToolCall` の差分はAPI実行とPushへのHTTP親contextの引継ぎである。

| これまでの証跡 | MCPに関して確認した範囲 |
| --- | --- |
| R03 エラー・期限 | `TestR03DriverErrorRoutes`、`TestR03SQLRequestCancellation`、`TestR03SQLBackgroundDeadlines` はSQL APIを参照する手組みのツールでハンドラの固定文・親取消し・stdioでの期限を計測。接続失敗時の子プロセス終了試験は受付前の挙動。 |
| R04 引数上限 | `TestSQLServerParameterLimitAcrossRoutes` のMCPは複数SQLの定義を直接参照する。先行書込みと上限拒否はこの内部構成での観測。独立プローブでの2,098件の実測は別の証跡。 |
| R05 行結果・通常更新 | `TestR05Routes` の `r05Route` はSQL定義を直接参照。MCPに格納したSQL APIの更新 `{}` や0行 `[]` はこの構成での値。実際のツールではJSが `nyanRunSQL` の結果を整形できる。 |
| R06 精密入出力・異常 | `TestR06InputPrecision`、`TestR06JSONAcrossRoutes`、`TestR06PreciseAPIExampleRoutes`、`TestR06ColumnMetadataPanicRoutes` のMCPは設定読込を省略。精密値、スキーマ拒否とチェック拒否、エラー後の再要求は各ハンドラの実績。SQLから生成した入力スキーマがJSツールに自動継承される契約はない。 |
| R07 Tx・同時実行・通信断 | 実DB試験は複数SQLや共有JS等で確定行・回復を照合した。MCPツール登録や両トランスポートを通した実測は含まない。 |
| R08 スキーマ | `TestR08PublishedOutputSchema` はSQLだけのAPIを直接参照。基準のMCP設定試験 `TestNyan8CompatibleMCPConfigurationAndRouting` は実ファイルを読むが、SQL Serverの計測値と両トランスポートの結果を照合する試験ではない。 |

`TestR08LoadedSQLAPI` と `TestR08LoadedMCPTools` は一時 `api.json` と実ファイルを `loadAPIConfigFile` で読む。設定読込と製品ハンドラでの応答は実測し、Queryの列名・メタデータ・返却値は計測用ドライバで与えた。指摘A単独でR03〜R08・MCP・API詳細・既存DBの関連回帰は最上位68件成功、失敗0、明示実DB用8件スキップ。新設の2試験は競合検出付きでも成功した。

| 設定・入口 | 確認結果 |
| --- | --- |
| 設定拒否 | SQLだけのAPIを参照するツール、同じAPIへのscript/sql併記、実在しないツール用scriptを各々の検証理由で拒否。 |
| 通常SQL API | `GET /nyan/op` の自動出力スキーマを `POST /op` の応答に照合。先頭の更新をExec、最後のSELECTをQueryで実行。応答にはSELECTの結果だけが残り、最後の無別名パラメータ・`UPPER` 式では列名自由の行配列、`AS actual` では必須列 `actual`。最後のSQLの引数はすべて文字列 `abc` 1個。 |
| 設定可能なMCP | 許可Origin付きHTTPと、`initialize` → `notifications/initialized` を通した同一stdioセッションで `tools/list`・`tools/call` を実行。精密値ツールはparamCheckの `nyanInputSchema` がJSの `nyanAcceptedParams` に優先し、outCheckの `nyanOutputSchema` が `values` を必須とする。別ツールはJSの旧入力定義を使い、出力定義は省略された。参照したSQLの自動出力スキーマはどちらにも掲載されない。 |
| 両トランスポートでの成功応答 | JSの `nyanRunSQL` が精密文字列2個を別引数にしてQuery。固定したBIGINT最大値・DECIMAL(38,18)の文字列がJSの `values` に届き、明示スキーマに適合した。通常更新はExecで `rowsAffected:1`、直接OUTPUTはQueryで行配列。各オブジェクト応答のtextをJSONとして読み、structuredContentと比較した。 |
| 上限・失敗・回復 | 同一SQLで1要素のINはQuery、2,099要素ではQuery・Execとも0回。共有JSの先行INSERT後に次のINSERTが失敗し、JSが例外を捕捉しても要求は失敗。別のSQLite接続から、先に正常終了したキー1件、失敗要求のキー0件を確認。両失敗は `isError:true`、textは `Tool execution failed`、structuredContentなし。各失敗直後の精密SELECTは成功。 |

<a id="r08-array-projection"></a>
### 射影に実配列を渡した場合の観測

`4c61d74` の実行準備と入出力スキーマ生成をオフラインで呼び出した。Aは `SELECT /*v*/[1,2] AS actual;`、Bは `SELECT /*ids*/1 AS actual WHERE 1 IN (/*ids*/1);`。すべてQuery。列数は生成SQLのSELECT一覧に並ぶ式の数である。

| 入力 | Aの生成SQL ／ 引数（順序どおり） | Bの生成SQL ／ 引数（順序どおり） | 列数 A・B |
| --- | --- | --- | --- |
| `[]` | `SELECT NULL AS actual;` ／ 0件 | `SELECT NULL AS actual WHERE 1 IN (NULL);` ／ 0件 | 1 |
| `[10]` | `SELECT @p1 AS actual;` ／ `[10]` | `SELECT @p1 AS actual WHERE 1 IN (@p2);` ／ `[10,10]` | 1 |
| `[10,20]` | `SELECT @p1,@p2 AS actual;` ／ `[10,20]` | `SELECT @p1,@p2 AS actual WHERE 1 IN (@p3,@p4);` ／ `[10,20,10,20]` | 2 |
| `[10,20,30]` | `SELECT @p1,@p2,@p3 AS actual;` ／ `[10,20,30]` | `SELECT @p1,@p2,@p3 AS actual WHERE 1 IN (@p4,@p5,@p6);` ／ `[10,20,30,10,20,30]` | 3 |

入力スキーマはいずれもobject、追加プロパティ可。Aは必須 `v` の定義が `{}`、Bは同名の単一値とIN配列の推定が競合し、必須 `ids` の定義が `{}` だった。出力スキーマは常にSQL成功応答の行配列、行は `actual` が必須で追加プロパティ不可。展開後の列数は実入力に依存し、2要素以上ではASが付くのは最後の式だけである。Bの行を観測する実DB試験では、WHEREが真になるよう配列に1を含める。通常の `IN (/*ids*/1)` は引き続き保証対象。射影の無名列の実名、同名列が行mapで上書きされる可能性と値の保持は、[T12](stage04-test-plan.md)で実結果と照合してから保証範囲を判断する。

<a id="r08-conditional-parameter"></a>
### 追加指摘B　条件展開で初めてテスト値に隣接するパラメータ

`TestR08ConditionalParameterBoundary` は元のテンプレートから出力スキーマを生成し、各入力の実行準備は製品と同じ `processWhereBlock` → `processConditionals` → `prepareSQLExecution` の順で照合した。A・BともFROM句は `FROM (SELECT 1 AS sample, 2 AS other) AS t;`。以下は修正前・修正後に共通する実行SQLの先頭、引数、Query判定である。

| 元のSELECT一覧 | 入力 `v` | 実行SQLの先頭 ／ 別引数 | 修正前の静的な必須列 | 修正後の静的な行スキーマ |
| --- | --- | --- | --- | --- |
| A　`/*IF v != null*//*v*//*END*/"sample"` | `"abc"` | `SELECT @p1` ／ `["abc"]`、Query | `sample` | 行オブジェクトの配列、列名を限定しない |
| A　同上 | 省略・nullを個別実行 | `SELECT "sample"` ／ 0件、Query | `sample` | 同上 |
| B　`/*IF v != null*//*v*//*END*/"other"` | `"abc"` | `SELECT @p1` ／ `["abc"]`、Query | `other` | 同上 |
| B　同上 | 省略・nullを個別実行 | `SELECT "other"` ／ 0件、Query | `other` | 同上 |

修正前はパラメータコメントの直後に `/*END*/` があり、静的な字句解析は後続の引用識別子をテスト値候補として調べなかった。静的スキーマはすべての入力に共通なので、6ケースとも期待する列名自由のスキーマとの不一致を再現した。角括弧付きの候補と、パラメータの後の行コメントが条件次第で消える場合にも同種の誤認があった。

`internal/tsql/result.go` の静的解析は、次のSQLトークンに隣接し得るコメント名を保持する。条件ブロックの終端で、ブロックを除外した場合の候補を含め、テスト値候補を `sqlParameterDefaultEnd` で判定する。条件の組合せの列挙や引数の生成は行わない。1つでもバインドされ得る式にはテスト値由来の列名を付けず、外側の明示 `AS actual` は保持する。WHEREだけが条件付きの `"sample"`、テスト値に該当しない裸の列名、行コメントが常にバインドを隔てる場合の識別子も維持した。条件内に通常のパラメータとテスト値を置いた任意列では、従来どおり行の列名を限定しない。

実行時の `Analyze` はコールバックを渡さず、条件処理済み・バインド済みSQLの判定を従来どおり行う。既存4DBにはこの静的解析への分岐がなく、入力・バインド・実行・JSON・MCP設定の製品コードにも差分はない。配布物・実SQL Serverでの確認は[T12の計画](stage04-test-plan.md)に残す。

#### 追加レビュー指摘A・Bの最終検証

Go 1.27.4、Xcode 13.3、CGO有効、darwin/arm64、Go Modules読み取り専用。作業ツリー外のコピーで実行し、試験後に製品・試験のGoファイルの内容一致を確認した。件数は最上位テスト単位で、各行の重複は合算しない。

| 対象 | 成功／失敗／スキップ | 照合結果 |
| --- | --- | --- |
| Bの修正前 | 0／1／0 | 新規試験のA・B各3入力は実行SQL・引数・Query判定が一致し、静的スキーマの期待値で失敗。角括弧候補と条件内の行コメントの対照も確認。 |
| 修正後のR08 | 6／0／0 | `TestR08ConditionalParameterBoundary` が同じ6入力で成功。有効な設定を読む2試験、従来の射影・条件・内部関数試験を含む。 |
| 関連回帰 | 69／0／8 | R03〜R08、SQL Serverのパラメータ・期限・Tx、MCP設定・実行、API詳細、既存4DBの記号・分類・JSON。スキップ8件は明示実DB用。 |
| 関連 `-race` | 11／0／0 | R08、MCPの設定読込とstdio初期化、R04・R05・R06の既存DB回帰を含む。 |
| `go test -count=1 -json ./...` | 377／0／19 | 本体50.173秒。旧MCP 3、分離済みOAuth資材5、VPS設定3、明示実DB試験8。internalの2パッケージには個別テストファイルがなく、件数に含めていない。 |
| 静的検査・ビルド | 成功 | `go vet ./...`、gofmt、`git diff --check`、`main.go` 指定の `go build -trimpath`。本体はMach-O arm64。リンク対象12.3とオブジェクト13.0の既知警告のみ。 |

**ChatGPT最終レビュー済み。** MCPの有効な設定を読み込む追試と証跡訂正（`1584bda`）、条件展開後の2Wayテスト値に対するP2修正（`efb9386`）を受理した。R01〜R08の段階03の実装・単体試験は合格。実配列射影の無名列・JSONキー・値の保持と通常SQL API／JS経由MCPの実DB照合は段階04のT12に引き継ぐ。

## R08-04　設定の取得・利用・保護

`resolveServiceFilePaths` は起動引数、パス指定用の環境変数、実行ファイルと同じディレクトリの設定ファイルの順に場所を選ぶ。`main` が既定値を用意し、設定ファイルを `Config` に読み込む。ファイル系の値は `adjustPaths`・`resolveConfigPathFromBase` で環境変数展開・設定ファイル基準の相対パス解決を行う。DBの選択・プール生成は受付前。`watchAPIFile` の更新対象はAPI定義と関連ファイルであり、配備済みDBの接続設定変更はプロセス再起動で適用する。[設定例と項目別検証結果](stage03-connection.md)

| 項目・適用製品 | 既定・取得／検証・使用 | 秘密の扱いと既存4DB |
| --- | --- | --- |
| DBType・DBName（共通） | DBType省略は未対応値、`connectDB` で選択。SQL ServerはDB名必須、既存ネットワークDBは従来のDB名、組込み2DBはファイル名。 | 製品種別は公開可能。実DB名・実ファイル名を障害例に使わない。 |
| DBHost・DBPort・DBUser | SQL Serverは `sqlServerParams` がTCPホスト、SQL認証ユーザーを必須とする。名前付きインスタンスへの接続にも固定TCPポートを用い、インスタンス指定構文とドメインユーザーは受け付けない。IPv6可、ポート別指定、空なら1433、1〜65535。 | 接続先・識別情報。MySQL・PostgreSQLは既存値・認証・接続文字列生成のまま、組込み2DBは使用しない。 |
| DBPassword・DBPasswordEnv | SQL Serverは環境変数名指定ならその非空値が必須、名前省略時のみDBPassword。値の空白・特殊文字を保持。`sqlServerParams` が設定構造体に代入。 | パスワードは秘密。変数名と秘密値を区別する。既存ネットワーク2DBは従来のDBPassword、ファイル2DBは不要。 |
| DBCAFile・DBTrustServerCertificate（SQL Server） | CA省略はOS信頼ルート。指定時は `sqlServerRootCAs` がPEMとCAを検査して追加。信頼の例外指定は既定false。常にTCP・暗号化を要求し、ホスト名を照合する。trueは隔離試験向けの明示的例外。 | CAは公開証明書だが実ファイル・内容は記録に含めない。秘密鍵不要。既存4DBのTLS設定には適用されない。 |
| MaxOpenConnections・MaxIdleConnections・ConnMaxLifetimeSeconds（共通） | `configureDBPool` は正数のみsetterに反映。省略時は最大接続数無制限、アイドルはGo既定2（上限内）、寿命による破棄なし。 | 秘密なし。既存4DBと共通。試験の上限2は環境条件。 |
| 物理接続期限・SQL実行期限（SQL Serverの内部定数） | `openSQLServer` の起動確認と `sqlServerConnector.Connect` は最長30秒。後者はDNS・TCPからTLS・ログイン・Pingまで通算。`sqlLifetime.start` は最初のSQL用接続取得から30秒を共有し、短い親期限・取消しを優先。 | 秘密なし。SQL予算は物理接続の各段に加算しない。取消し後のドライバ応答待ち・解放を含む厳密な応答時刻の保証はない。従来contextを持たなかった既存4DB入口の動作は `sqlServerRequestParent` で維持。 |
| 接続・実行エラー（SQL Server） | `safeSQLServerError` が接続失敗の段階・認証・取消し等を分類。`sqlDriverError` はSQL実行エラーの種別・番号と必要な原因判定を残す。設定は `net/url` と `net.JoinHostPort` で組み立て、資格情報をURLへ入れない。 | ドライバ原文、SQL、引数、資格情報を新たな公開エラー・ログへ出さない。既存4DBのエラー処理を維持。[エラー経路試験](stage03-errors.md) |

将来DBを追加する際の確認点は `main.go` の接続・記号生成・判定・スキーマ・型変換の入口と、その先の製品別解析・変換である。現行の単一DB設定にプラグイン機構や方言変換を導入する根拠は見つからなかった。[段階03判定資料](stage03-summary.md) ／ [段階04計画](stage04-test-plan.md)
