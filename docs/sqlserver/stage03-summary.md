# 段階03　完了判定資料

**`4c61d74` の通常の2Wayテスト値に関するP2修正はChatGPTレビュー済み・受理。** `4193774` の設計調査・文書は受理済み。R08-01（B）・02（A）・04（A）の評価も受理済み。R08-03（C）は自動出力スキーマの修正とオフライン回帰を終えた。従来のAPI詳細とMCPの比較は内部関数の検証として受理した。実際の設定を読み込む試験の結果は[追加レビュー指摘A](stage03-design.md#r08-loaded-tools)に記録した。

**段階03はChatGPT最終レビュー済み・合格。** MCP実設定の追試・証跡訂正 `1584bda9e4ae3f5735b1f5d43739c9ac7a9c7c13` と、条件展開後の2Wayテスト値のP2修正 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` を受理。後者がR01〜R08の実装・単体試験の製品基準である。 [条件展開後の認識と検証結果](stage03-design.md#r08-conditional-parameter)

2026年12月17日の設計調査開始時、`feature/sqlserver` のHEADと追跡先 `origin/feature/sqlserver` は想定の `850e047c06610fc6223516d3e83ec0b936300a6e` で一致し、作業ツリーはクリーンだった。指示書 v1.0 第11章の段階03に対し、変更前の `f92cf355f44ee687e35422d23a89cde369c69414` と比較した。以下の合格・受理は各行に明記した実装・試験に限る。

## 要求別の実装・受理と残件

| 要求・作成者による補足 | 実装と既存仕様への影響 | 単体・実DBの証拠と受理範囲 | 未確認事項・段階04での判断 |
| --- | --- | --- | --- |
| R01 ドライバ選定・固定。旧4DBを維持 | `31af687`。main.goの `connectDB`・`openSQLServer`、go.mod・go.sum。Microsoft版を追加。既存ドライバを維持。 | 接続設定・起動失敗試験、Macの本体試験から実SQL Serverへ接続。採用と接続実装は受理済み。[接続記録](stage03-connection.md) | T01・T14。3 OSの候補配布物・対象版を管理者と確定する。 |
| R02 SQL認証・TCP・設定。指示書の名称は案、組立てはnet/urlとnet | `31af687`。main.goの `sqlServerParams`・`sqlServerRootCAs`・`configureDBPool`。専用設定をSQL Serverのみに適用。 | 設定異常・特殊文字・CA・プール、SQLite/DuckDB接続と実DBの正常起動確認。接続設定は受理済み。[設定契約](stage03-connection.md) | T01・T02・T13。秘密を表示しない特殊文字資格情報の試験条件と各DBの既存設定を準備する。 |
| R03 暗号化・認証・障害。SQL実行の期限と親取消しを含む | `31af687`、`8de78aa`、`359aa93`＋`e7b95a1`。main.goの `sqlServerConnector.Connect`、`safeSQLServerError`、`sqlDriverError`、`sqlLifetime`。物理接続の期限とSQL期限を区別。旧4DBへの新期限はない。 | TLS・物理接続・分類・秘密保護、共有Txの取消し修正3件は受理済み。[実DB取消し4ケース](stage03-timeout.md#r03-live-fourth-run)と[通信断D01〜D06](stage03-disconnect.md#disconnect-live-results)も受理。 | T01・T02・T08。配布物での異常起動・停止・復旧、正式な対象環境を確認。通信エラーだけから書込みの成否を決められない。 |
| R04 2Way互換。正式なIN例は `IN (/*ids*/1)` | `ff6c90b`。main.goの `prepareQueryWithParams`・`nextPlaceholder`。条件適用後・SQLごとに実引数を数え、SQL Serverだけ2,098件。 | 記号・配列・条件・境界・共有経路と既存4DBの比較。固定ドライバで通常Query/Execの境界を実測。今回の実装範囲は受理済み。[実測表](stage03-r04.md) | T04・T12・T13。配布物の公開入力、実DBの検索結果と旧4DBの設定・応答を照合。追加の構文決定は不要。 |
| R05 結果行・更新件数。経路別応答を維持し、直接OUTPUTを追加 | `5691eb9`＋`18043e9`。main.goの `prepareSQLExecution`・`generateSQLOutputSchemaFromSource`、internal/tsql/result.go の `Analyze`。既存4DBのSELECT/RETURNINGを維持。 | 実DBの通常更新・直接OUTPUT・INTO、7経路の計測、OFFSET・THROWのP2修正は受理済み。[修正前後・実測](stage03-output.md) | T03・T05・T06・T12。2Way射影の静的スキーマの受理結果はR08-03を参照。 |
| R06 正確な入出力。旧4DBのJSON推定を維持。12月10日共有の入力方針を適用 | `b729c45`、`699fdb8`、`4f6121c`、`b806e27`、`db0c6ac`。main.goの `RowsToJSON`・`sqlServerColumnTypes`、internal/sqlserverjson/column.goの `Plan`。精密値は十進文字列＋検証＋CAST。 | 54列の生値、13列の製品JSONを実DBで照合。CLR UDTのpanic保護、計測ドライバでの型・上限・7経路の精密文字列・検証例を含め受理済み。[型契約・入力方針](stage03-types.md) | T09〜T13。配布物・実DBで入力から最終応答まで照合。引用符なしのJSON数値は精度保証外。全入口での一律強制について新たな判断は不要。 |
| R07 Tx・同時実行。SQLファイルと共有JSの既存の所有単位を維持 | main.goの `directSQLExecer`・`sqlExecution`・`runScriptInExecutionWithTimeout`。失敗した共有Txに先行書込みを残さない。 | `ae593bf`／`fa97367` の[Tx 5ケース](stage03-transaction.md)、`164fdff`／`52ec49c` の[同時実行8ケース](stage03-concurrency.md)、`464b781`／`850e047` の[通信断](stage03-disconnect.md)が受理済み。計測・SQLite・模擬・実DBは下表の範囲。 | T07・T08・T12。配布経路での開始・完了・独立観測を確認する。利用者再送時の重複排除・任意の障害でのexactly-onceは保証外。 |
| R08 将来拡張時の差分箇所を明確にする。小さな分岐を許容 | `f92cf35` と `850e047` を比較。main.goの接続・記号・結果分岐、internalの2パッケージ。4DBの公開名と内部名を維持。 | R04〜R07の既存証跡と既存コードの呼出し関係を照合。`4193774` の評価B/A/C/Aは受理済み。[R08の設計確認](stage03-design.md) | R08-03の追加指摘A・Bは受理済み。T12の配布候補・実DB照合とT13の既存DB回帰は未実施。 |

12月3日の回答は、INの例を誤記、更新件数と既存4DBのJSON形式を従来契約、SQL Serverの記号とOUTPUTを追加要件と区別する。指示書作成時の公開mainのリビジョンは不明で、変更前の比較には合意済みの基準を用いた。`4c61d74` のP2は単一値を投影する際の誤認を対象とした。射影へ実配列を渡し列数が変わる場合の保証は[別途判断事項](stage03-design.md#r08-array-projection)である。同コミットでは、列名が不明な式と明示別名を区別し、配布READMEの記号説明を訂正した。[作成者回答](clarifications-2026-12-03.md) ／ [精密数値入力の確定方針](stage03-types.md#precise-input-contract)

## 提出物と影響点検

| 成果物 | 所在・充足状況 |
| --- | --- |
| 実装・依存・ライセンス | [本体](../../main.go)、[SQL Serverの判定](../../internal/tsql/result.go)、[列変換](../../internal/sqlserverjson/column.go)、[go.mod](../../go.mod)・[go.sum](../../go.sum)。Go 1.27.4、go-mssqldb v1.12.0、civil・sqlexp・decimalを含む依存、x/crypto v0.54.0→v0.55.0。mysql v1.8.1、pq v1.10.9、go-sqlite3 v1.14.29、duckdb-go/v2 v2.5.2を維持。[ライセンス告知](../../SQLSERVER-LICENSES.txt)は[配布手順](../../.github/workflows/release.yml)に含まれる。 |
| 設定例・暗号化・秘密情報 | [製品設定例](stage03-connection.md)・[配布README](../../README.md)。SQL認証、環境変数の優先順位、CA追加、証明書検証、物理接続期限とプールを記載。配布の[config.json](../../config.json)・[api.json](../../api.json)は基準から変更なし。 |
| SQLと型契約・利用例 | [パラメータ](stage03-r04.md)・[更新・OUTPUTの契約と制約](stage03-output.md)・[型契約と精密入力](stage03-types.md)・[配布型表](../../README.md#sqlserver-json)・[入力チェックJS](../../javascript/sqlserver/precise_check.js)・[CASTするSQL](../../sql/sqlserver/precise_values.sql)。既存4DBの内容依存のJSON推定も比較済み。配布READMEに5製品の記号とSQL Serverの2Way射影の例を記載。 |
| 運用・失敗時の仕様 | [エラー保護](stage03-errors.md)・[SQL期限と取消し](stage03-timeout.md)・[Tx](stage03-transaction.md)・[同時要求](stage03-concurrency.md)・[通信断](stage03-disconnect.md)。対象要求失敗とDBの確定状態の両方を記録。 |
| 単体・実DB試験コードと実行手順 | [main_test.go](../../main_test.go)に本体試験とヘルパー。[独立プローブ](../../tools/sqlserver-probe/README.md)・[境界実行](../../tools/sqlserver-probe/run-boundary.sh)・[本体実DBの明示実行](../../tools/sqlserver-connection/run.sh)。各記録にコード・版・環境・期待値・実測値を掲載。バイナリと資格情報は成果物外。 |
| 共通処理と既存利用者への影響 | [R08の経路・設定・DB対応表](stage03-design.md)でSQLの4直接経路、JS・MCP等の委譲、スキーマ、期限・解放を追跡。[T13の計画](stage04-test-plan.md)が旧設定を使う4製品の実接続回帰を扱う。 |

## 試験記録の読み方

以下は段階03までの各コミットでの結果である。段階04の配布候補に関する記録は[T01](stage04-t01.md)を参照。

| 試験の層 | 確認済みの事実 | 証拠が及ぶ範囲 |
| --- | --- | --- |
| 独立Goプローブ・実SQL Server | `63cd7f1` からCGO無効でビルド、`fe58944` で記録。暗号化接続・SELECT 1・別引数・6列・別セッションでRollback後0行。[段階02](stage02-results.md) | 固定ドライバ単独。R04も独立モジュールで少数と2,097〜2,101個のQuery/Execを逐次測定。 |
| Go単体と計測用ドライバ | R04の条件・境界・4DB回帰。R05は7経路×15ケース、読取り失敗・0行・Close・共有失敗、OFFSET/THROWの修正前後。R06は7経路で精密文字列、同梱入力例の正常／数値型／範囲外で対象SQL呼出し1／0／0、メタデータpanic後のエラー・Rows解放・後続成功。 | バインド・公開応答・Tx操作を観測。固定行の返却から実DBのCAST結果は判定できない。[R05試験](stage03-output.md) ／ [R06試験](stage03-types.md) |
| 設定読込後のSQL API・MCP | 一時 `api.json` でSQLだけのツール登録を拒否。通常SQL APIのHTTP応答と自動スキーマ、JSツールの両トランスポートの応答と明示スキーマを別々に照合。 | JSが呼ぶSQLのバインド・分類・エラー・先行書込みの取消しは計測用ドライバで確認。配布物・実SQL Serverでの比較はT12。 |
| 固定ドライバと模擬サーバー | TLS検証と物理接続予算、未応答、Rollback異常での物理接続再利用、通信断と送信前の比較。通信断模擬を15回反復、重複保存を意図した対照で失敗を検知。 | 実ドライバの通信・分類・プール動作を観測。実DBの確定行は別の試験で照合。[接続](stage03-connection.md) ／ [R03-02の修正](stage03-timeout.md#r03-02-review) ／ [切断](stage03-disconnect.md) |
| SQLite・DuckDB実接続 | `TestSQLServerConnectionSettings` の旧設定で両方へ接続。SQLiteファイルでTxの残存行や並行要求を照合。 | SQL Server風メタデータ・エラー番号を補う計測はSQL Server実機の証跡に含めない。MySQL・PostgreSQLを含む旧4DBの配布回帰は未実施。 |
| 製品関数を含む試験バイナリ・実SQL Server | R01〜03接続成功。R05の通常I/U/0件U/Dと直接OUTPUT・INTO。R06は[6群54列の観測](stage03-types-observations.md)と[代表13列の製品JSON](stage03-types.md)。R03取消しは4回目に全4ケース成功。R07はTx 5ケース、C01〜C08。D01〜D06のD02両経路を含む計6回の切断、回復・旧接続の破棄・表削除・InUse=0。 | Mac→SQL Server 17.0.5065.9。T07は別接続で正常時各2行・違反時0行、JSが例外を捕捉しても先行書込み0行を確認。D03・D04・D05は製品が失敗しても各1・1・2行が確定。全7経路の実機・全OSの実績には広げない。 |
| 配布物の起動・ビルド | macOS ARM64本体の生成と、設定不正時のHTTP・MCP子プロセスの受付前終了は確認済み。 | 完成した3 OSのZIPを展開し、起動・停止・再起動・実SQL Serverの主要操作まで照合した記録はない。 |

再現経緯も引き継ぐ。R03-02の先行3回は[初回・2回目・3回目・4回目](stage03-timeout.md#r03-live-timeout)を参照。初回の件数、2回目の事後状態が不一致になった直接原因は未確定。R07同時実行の実測バイナリは `fa97367`＋配布時の差分から作成し、後に `164fdff` の製品・試験・依存・スクリプトと内容一致を照合した。[実行元の照合](stage03-concurrency.md#t08-live-results)

**設計調査時点の全Go試験**　`850e047` が参照する `464b781` の準備時、`go test -count=1 -json ./...` は最上位371件成功、失敗0、19件スキップ（本体51.876秒）。11件は旧MCP 3・別管理OAuth資材5・VPS設定3、残り8件は明示実行の接続・OUTPUT・型観測・製品JSON・取消し・Tx・同時実行・通信断。他コミットの反復分を合計していない。関連競合検出は8件×3回成功、明示実DB用1件×3回スキップ。go vet、gofmt、差分検査、macOS ARM64の配布と同条件のビルドは成功。リンク対象12.3とオブジェクト13.0の警告が残った。[実行条件・件数](stage03-disconnect.md)

## 段階04への引継ぎ

T01〜T14は配布候補を使って実施する。通常SQL APIとJavaScript経由のMCP、SELECT射影に実配列を展開した際の無名列・JSONキー・値の保持を実DBと照合する。既存4DBの実接続回帰とWindows x64・Linux x64・macOS ARM64の配布物検証も残る。SQL Server正式対応の判定は未実施。[試験計画と環境表](stage04-test-plan.md)
