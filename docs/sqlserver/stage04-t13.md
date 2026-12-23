# 段階04 T13　既存DBの回帰試験

**T13全体はChatGPT総合レビュー済み・指定Mac環境と検証範囲で合格。** 開発指示書第10章のT13・R08を基に、正式比較の4DB計564要求を固定期待値と照合した。段階04は進行中・未判定、段階05は未着手。[T13-Dの評価と原本再集計](#t13-d-evaluation) ／ [Aの合格](#t13-a-accepted) ／ [Bの合格](stage04-t13-postgres.md#t13-b-approved) ／ [Cの合格](stage04-t13-mysql-live.md#t13-c-approved) ／ [段階04試験計画](stage04-test-plan.md)

<a id="t13-final"></a>

## ChatGPT総合レビューの判定

ChatGPTは `947fcb8be8b17213a57809642f403ca0fc07ee1d` のT13-DとT13-C-D01の訂正を受理した。macOS 26.6 ARM64・Go 1.27.4・CGO有効で、基準版v1.0.25（`f92cf355f44ee687e35422d23a89cde369c69414`）と固定候補sqlserver-test-efb9386（製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`）を比較した結果が対象。下表のSQLite 3.50.3、DuckDB v1.4.2、PostgreSQL 14.12、MySQL 8.3.0の合計は564要求、正常492（直後回復72を含む）、期待拒否72。各版282要求、両版計104群・184製品起動、同一DB内の版間差異0件。SQLite・PostgreSQL・MySQLの要求直後428観測に加え、製品停止後にSQLiteで46回、DuckDBで46回観測した。SQLite・DuckDBは修正後の正式再比較、MySQLは第2回を採用し、先行する原本は履歴として保存している。

ChatGPTはGitHubの試験記録とCodexによるMacの原本照合報告を評価した。Linuxで固定ケースを再集計し、282件の期待状態を再構成、正常・異常の合成対照を各282件検証した。T13資材5一覧47エントリーとローカルリンク222件を確認した。Python回帰77件はMac専用一時領域をLinuxの専用領域に読み替え、MySQL管理試験の模擬Unixソケット生成制限にはソケット属性の一時ノードを使って成功した。MacのGit管理外原本の直接取得・実DB比較の再実行はこの独立検証の対象外。Windowsの実ファイル操作は[T14](stage04-t14.md#t14-windows)へ引き継ぐ。

<a id="t13-d-evaluation"></a>

## T13-D　既存4DBの旧版互換性試験の総合評価

**評価結果。** 開発指示書第10章T13が求める従来設定での起動・接続、2Way SQL、参照更新、型、トランザクション、APIについて、4DBとも同じDBの基準版と固定候補の間に差異はなかった。R08の設計とR04〜R07の契約に対応する証跡を下表にまとめた。T13-A・B・Cの合格範囲は指定Mac環境と収録したケースに限る。ChatGPTはT13-Dの評価を受理し、T13全体をこの範囲で合格と判定した。[段階04試験計画のT13・R08](stage04-test-plan.md) ／ [段階03のR08設計評価](stage03-design.md) ／ [12月3日の作成者回答](clarifications-2026-12-03.md)

### 正式原本からの再集計

Macに保存された3原本から群・起動・個々の要求を読み、各DBの固定定義を展開して順番に突き合わせた。ケースID、経路、送信・応答受信、公開値のJSON型と順序、固定拒否、原因・先行進捗、該当する更新件数、観測時点ごとの全確定行が一致した。回復は同じ起動内で拒否の直後に成功した要求を数えた。DB名やロール・接続IDを返すB01・C01は、起動ごとの専用DB・接続情報を先に照合し、その一致を版間比較に使用した。A・B・Cの固定定義は各比較時のGitオブジェクトともバイト単位で一致した。[A固定定義](../../tools/sqlserver-t13/plan.py) ／ [B固定定義](../../tools/sqlserver-t13-postgres/pg_offline.py) ／ [C固定定義](../../tools/sqlserver-t13-mysql/mysql_plan.py)

| DB・エンジン | 各版の固定期待（要求／正常／拒否／回復） | 基準版の実測 | 固定候補の実測 | 両版計 | 版間差異 |
| --- | --- | --- | --- | --- | ---: |
| SQLite 3.50.3 | 68／59／9／9 | 68／59／9／9 | 68／59／9／9 | 136／118／18／18 | 0 |
| DuckDB v1.4.2 | 68／59／9／9 | 68／59／9／9 | 68／59／9／9 | 136／118／18／18 | 0 |
| PostgreSQL 14.12 | 70／61／9／9 | 70／61／9／9 | 70／61／9／9 | 140／122／18／18 | 0 |
| MySQL 8.3.0 | 76／67／9／9 | 76／67／9／9 | 76／67／9／9 | 152／134／18／18 | 0 |
| **4DB計** | **282／246／36／36** | **282／246／36／36** | **282／246／36／36** | **564／492／72／72** | **0** |

回復72件は正常492件の内数。各DB・各版13群・23起動、各版52群・92起動、合計104群・184製品起動。MCP初期化・通知・ツール一覧、B・C各46件の業務前接続照合、独立ドライバ計測、Recorder、予行、初回履歴は業務要求の外数とした。

| 固定ケース（1版当たり、両版とも期待＝実測） | 01 接続 | 02 2Way | 03 参照 | 04 更新 | 05 型 | 06 Tx | 07 API | 08 上限 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| SQLite・DuckDB（各DB） | 4 | 18 | 12 | 14 | 2 | 10 | 2 | 6 |
| PostgreSQL | 4 | 18 | 12 | 16 | 2 | 10 | 2 | 6 |
| MySQL | 4 | 22 | 12 | 16 | 2 | 10 | 2 | 8 |
| うち期待拒否（全DB共通） | 0 | 0 | 0 | 2 | 0 | 4 | 1 | 2 |

PostgreSQLの04は両経路のRETURNINGを各1件含む。MySQLは02でスカラー値・引用識別子、04で同値更新、08で上限未満の行数・サイズを追加した。この固定ケースの違いがDB別要求数の差をすべて説明する。

| 保存原本（ローカルのディレクトリ名、各result.json） | 今回再計算したSHA-256 | 集計上の扱い |
| --- | --- | --- |
| A初回 `t13-a-comparison-RvKETGUK` | `689f720bac7b2cc2b9584dc328bb040b7a71f706b11456e043238e27ca9bc48a` | 正常終了した旧記録を保持。加算対象外 |
| A修正後 `t13-a-comparison-37MVMsAK` | `44cdf933636f4b391fa98e492917ee32f793b561a38760d3520597918a5d3ab8` | SQLite・DuckDBの正式再比較272要求 |
| B `t13-b-live-mvzhr6d1` | `0fd7a4155add626911f4037f1de488b715cb8121b6e0720c51d237eba290cda7` | PostgreSQL正式比較140要求 |
| C初回 `t13-c-live-8qtirpb1` | `555dd87453002b35d7ad28927f44bd1deb582f7463ab162ca63961e1e735dec8` | 基準版C02-bindで失敗。加算対象外 |
| C第2回 `t13-c-live-044588c1c4c226a3` | `dc20d9023cfa13110f05bd3024e36e2a95b7b578382514ed80a1db7e0c9fe0f9` | MySQL正式比較152要求 |

### 比較対象とR08・T13の充足状況

4DBともmacOS 26.6 ARM64、Go 1.27.4、CGO有効の同じ2本を比較した。基準版v1.0.25は `f92cf355f44ee687e35422d23a89cde369c69414` からビルドし、候補sqlserver-test-efb9386は固定製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` の配布ZIP展開本体を使用した。3正式原本の両本体のハッシュは下記の同一性表と一致。B・C原本のZIPハッシュもAの受理済み記録と一致する。Aの組み込み2DB、B・CのネットワークDBとも、両本体の対応ドライバの版・モジュールハッシュは同じだった。[本体・ビルド条件の同一性表](#t13-binaries)

| 評価項目 | 4DBの実DB・固定候補で確認した内容 | 計測・模擬による補完と確認範囲 |
| --- | --- | --- |
| 旧設定・再起動（R08-01・04、01） | SQLite・DuckDBは相対／絶対DBNameで同じ群のファイルを再度開いた。PostgreSQLは既存形式の専用Unixソケット、MySQLは専用ループバックに接続。全DBで子API・直接SQLが製品再起動後に初期行と追加済みID 10を取得。B・Cは専用アカウントと独立観測接続も照合。 | 設定値sqlite／duckdb／postgres／mysqlを維持し、SQLiteの登録名はsqlite3。SQL Server専用の設定を追加する必要がなかった。[R08の接続・設定](stage03-design.md) |
| 引数・2Way SQL（R08-02、02） | 引用符・日本語入り文字列の反復、整数37、NULL／未指定、INの空・単一・複数・重複、条件採用／除外で、固定キー・値・行順が両経路で一致。 | 変換器の既存4方言試験で2,106引数の記号・順序を確認。SQLite・DuckDB・MySQLは `?`、PostgreSQLは `$1,$2,…`。B-1・C-1はドライバ境界でSQL全文と別引数の型・値・順序も計測。実DBの応答だけから送信SQL全文や推論型OIDを復元していない。[R04](stage03-r04.md) ／ [B-1](stage04-t13-postgres.md) ／ [C-1](stage04-t13-mysql.md) |
| 参照と更新（R08-03、03・04） | SELECT・JOIN各2行の値と順序、件数2・合計3、サブクエリ・CTE、各方言による文字列 `002` が一致。INSERT・UPDATE・DELETEは1件、不在更新・削除は0件。既存キーの重複を拒否し、直後に別キーを保存。子の更新結果は空オブジェクトで件数は更新ログ、直接経路はJSON整数rowsAffected。 | SQLiteはprintf、他3DBは各方言のlpad。PostgreSQLのRETURNINGは返却行と確定行を照合。MySQLは同値更新0と不在更新0を対象キーの存在で区別。独立ドライバの重複はPostgreSQL 23505、MySQL 1062／23000。[Aの参照・更新ケース](#t13-a-queries) ／ [B実測](stage04-t13-postgres.md#t13-b2-live-1) ／ [C実測](stage04-t13-mysql-live.md#t13-c2-second-live) |
| トランザクション（06） | 複数SQL・共有JSで正常時は31・32の両行を確定。後続の重複、明示例外、例外捕捉では要求全体が失敗し、先行31は独立読取りで不存在。直後の正常要求で60を保存。DuckDBは下記の停止後観測で確認。 | 先行成功の更新ログまたはJS進捗、期待原因、公開応答、確定行を組み合わせた。B-1は各版Query 45／Exec 29、C-1はQuery 49／Exec 31／Rows解放49／Begin 75／Commit 67／Rollback 8。これらはオフライン内部計測。実製品の内部呼出し回数、再送回数、サーバー内部のRollback完了時刻は未観測。[B総合判定](stage04-t13-postgres.md#t13-b-approved) ／ [C総合判定](stage04-t13-mysql-live.md#t13-c-approved) |
| API・公開JSON・上限（07・08） | 両本体のMCP stdio→JS→子SQL API／直接SQLで照合。正常時はMCPのtextとstructuredContentが一致。空集合は子のresultが空配列、直接はnull。入力不備は所定のスキーマ拒否。1行／10バイトの境界で成功、超過時は原因が一致し部分結果なし、直後の取得が成功。 | 通常HTTPはAで両ソースのRecorder各DB8要求（実ファイル）、B-1はRETURNING、C-1は引数付きQueryを各版1要求（計測ドライバ）。設定・応答・出力スキーマ・接続返却を照合した。パイプ・模擬製品の先行応答、部分結果、原因違い等は判定器の異常対照。配布候補の外部HTTP到達性・実同時要求はT12に残る。[Aの実測・Recorder](#t13-a-review) ／ [B-1](stage04-t13-postgres.md) ／ [C-1](stage04-t13-mysql.md) ／ [T12](stage04-t12.md) |

**型と公開JSON（05）。** DBごとの独立した期待で判定した。全DBで日本語・空文字・NULL・整数・日時・バイナリ・JSONを含む固定行の公開値が両版で一致した。

| DB・ドライバ | 実DBでの型・精度・空値の代表例 |
| --- | --- |
| SQLite 3.50.3／go-sqlite3 v1.14.29 | 19列。DECIMAL(8,2)は数値1.25、TIMESTAMPはUTC文字列。空BLOBは空文字列、JSON風BLOBはオブジェクト等、同じ字面のTEXTは文字列。[Aの型別実測](#t13-a-types) |
| DuckDB v1.4.2／duckdb-go/v2 v2.5.2 | 19列。同じ精密値はWidth=8・Scale=2・Value=125のオブジェクト。TIMESTAMP、空・JSON風BLOBとTEXTは各固定期待に一致。SQLiteとのDECIMALの形式差は両版で共通。[Aの型別実測](#t13-a-types) |
| PostgreSQL 14.12／lib/pq v1.10.9 | 14列。NUMERICは末尾0を含む文字列 `1.2500`、TIMESTAMPTZはUTC。JSON風BYTEAはオブジェクト、同じTEXTは文字列、JSON／JSONBは配列／オブジェクト。[Bの列メタデータ・Scan値・公開値](stage04-t13-postgres.md#t13-b2-live-1) |
| MySQL 8.3.0／go-sql-driver/mysql v1.8.1 | 21列。DECIMALは文字列 `1234567890123456.2500`、DATETIME／TIMESTAMPはUTC設定下の空白区切り文字列。固定長・可変長のNUL、空BLOB・NULLを区別し、JSONを含むTEXT・BLOBはいずれもオブジェクト。[Cの独立ドライバと公開値](stage04-t13-mysql-live.md#t13-c2-second-live) |

### 観測時点、終了、引継ぎ

| DB（両版合計） | 確定行と独立性 | 終了・保護 |
| --- | --- | --- |
| SQLite | Pythonの読取り専用接続で136要求直後に全行照合。さらにGo観測器で製品停止後46回照合。Python観測側はSQLite 3.53.1。 | SQLite・DuckDB計92起動すべてEOF・終了0・強制終了なし・回収済み。群別一時領域52個を削除。原本は固定値・判定を保存する形式で、Aには独立したprivacy最終欄がない。[A受理](#t13-a-accepted) |
| DuckDB | ファイル占有を考慮し、製品回収後に読取り専用で46回照合。複数要求を同一PIDで続ける区間の各要求直後・未確定中の行集合は未観測。拒否と回復は別キーを用いた。 | 各群の初期状態と停止後の状態を照合。SQLite・DuckDBの初期観測は両版各DB計26回ずつで、業務要求の外数。[A正式再比較](#t13-a-review) |
| PostgreSQL | 製品とは別の専用読取り接続で140要求直後に全行照合。独立ドライバの14列・制約違反・Rollback確認は別枠。 | 製品46、観測器26、独立計測器2、管理子543を回収。接続・プール解放、専用クラスタの所有・停止・削除と認証資材削除を確認。privacy=PASS、cleanup=確認済み。[B実測](stage04-t13-postgres.md#t13-b2-live-1) |
| MySQL | 製品接続IDと異なる専用読取り接続で152要求直後に全行照合。製品PID・送信元ポート・接続ID・要求固有ロックを起動ごとに照合。 | 第2回は製品46、観測器26、独立計測器2、管理子446を回収。専用サーバー所有再照合、停止・ポート解放、認証資材・領域削除を確認。privacy=PASS、cleanup=確認済み。初回のprivacy=未確認を保持。[C総合判定](stage04-t13-mysql-live.md#t13-c-approved) |

要求直後の確定行照合はSQLite 136＋PostgreSQL 140＋MySQL 152＝428回。DuckDBの46回とSQLiteの追加46回は製品停止後の観測。観測器側のrows応答も再計数した。PostgreSQLの168回は業務直後140＋群の初期状態26＋独立ドライバ計測後2、MySQLの180回は152＋26＋2で、すべて応答受信・検査済みだった。T13-C-D01で計画表のMySQL欄をC-2実比較・総合合格まで訂正した。今回の作業は保存原本の再集計と評価であり、新しい実DB実行は0回。

T02-Bの保留項目、T12の隔離実証・固定候補HTTP・実同時要求・T12-C、T14のWindows実機（A-03のファイル操作を含む）等は各試験に引き継ぐ。製品Goソースの1ファイル化の要否・時期は保留。段階04全体は進行中・未判定、段階05は未着手。[T12の残件](stage04-t12.md) ／ [段階04試験計画](stage04-test-plan.md)

<a id="t13-binaries"></a>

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

**初回正式比較**　04:45:04.561〜04:45:12.995 JST（8.434秒、事前の資材検証を除く）。終了0。原本はローカル保管先の `t13-a-comparison-RvKETGUK/result.json`。SHA-256は `689f720bac7b2cc2b9584dc328bb040b7a71f706b11456e043238e27ca9bc48a`。独立観測用Goテストバイナリは `4efee7fbc7ff604ad9f831b1a875f1c87dea3dd4f94546e5dfab951b3edac291`。[初回のT13資材一覧](https://github.com/yamakawa0/NyanQL/blob/9951fa91b807bea3cb4fc4e498af2ef2e51babaf/tools/sqlserver-t13/assets.sha256)の9件と一覧SHA-256 `405df3f43f13ee6c114972f4657fa3f7ba9d67923d5102f7a19086a4f8b1d5c1`、既存14一覧239エントリーを照合した。過去のmain_test.goは各一覧の受理時点のGitオブジェクトを使用した。

| DB・実測エンジン | 版 | 新規DB／製品起動 | MCP業務要求 | 正常／期待拒否／直後の回復（正常の内数） | 事前期待値・確定行 | 同じDBでの版間差 |
| --- | --- | ---: | ---: | ---: | --- | ---: |
| SQLite 3.50.3 | 基準版 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |
| SQLite 3.50.3 | 固定候補 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |
| DuckDB v1.4.2 | 基準版 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |
| DuckDB v1.4.2 | 固定候補 | 13／23 | 68 | 59／9／9 | 全件一致 | 0 |

4組で計272要求、正常236・期待拒否36。比較単位は同じDB・ケース・経路。原本に要求順、送信状態、応答受信、照合済みの合成値、PID、各起動のEOF・終了コード・回収、確定行を記録した。各版でPID、実行時刻、一時ファイル絶対パス、実行ファイルの版識別・ハッシュは個別に扱う。業務結果・列名・配列順・JSON型・更新件数はそのまま比較した。生成した各SQL、JS、api.jsonのハッシュは対応する両版の群で一致。config.jsonのハッシュは起動別に記録した。

<a id="t13-a-queries"></a>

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

<a id="t13-a-types"></a>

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

<a id="t13-a-review"></a>

## レビュー指摘と修正後の正式再比較

### 初回コミットに対するChatGPTの独立検証

`9951fa91b807bea3cb4fc4e498af2ef2e51babaf` の試験構成、比較する2版、DB別の型の期待値と試験範囲、T12-HTTP-01・02の受理記録に追加の修正要求はなかった。ChatGPTはLinux環境でGitHubの変更14ファイル、T13資材9件と既存239エントリーのハッシュ、文書リンク187件を確認した。Python回帰43件が成功し、固定応答は両DBで正常118件・期待拒否18件を受理、異常610件を拒否した。SQLite 3.55.0で68要求に対応する行集合も照合した。Macの初回原本、Mac固定候補、Go通常・race、DuckDB実機はこの独立検証の対象外だった。

### T13-A-01（P2）更新ログをどの要求・SQLの実績と認めるか

旧判定器はSQLファイル名から拡張子を除いた名前と更新件数だけを比較していた。送信境界で先行ログを調べる処理もJSの進捗ログだけが対象だった。そのため、対象外行のUPDATE／DELETEで実際のSQLを省略しても、先行ログと空の正常応答で通過できた。

Macで子APIの `A04-update-zero` と `A04-delete-zero` を使い、模擬製品と実行器を実OSパイプで接続した。一時SQLiteの確定行と、模擬製品が受信した完全な業務要求の履歴を突き合わせた。先行ログの注入を別の匿名パイプで同期し、対象要求と後続INSERTを区別した。[模擬製品](../../tools/sqlserver-t13/mutation_peer.py)／[恒久回帰試験](../../tools/sqlserver-t13/test_mutation_log.py)

| 対照 | 修正前のMac実測 | 修正後のMac実測 |
| --- | --- | --- |
| OSパイプに到着済み／親バッファに保有する先行ログ（2操作×2） | 4件誤受理、後続INSERTまで受信 | 4件とも対象未送信・応答未受信で停止。対象・後続とも受信0 |
| 別API、別ディレクトリの同名SQL、拡張子.txt、API欠落、INFO（2操作×5） | 10件誤受理、後続INSERTまで受信 | 10件とも対象だけ送信済み・応答受信。ログ照合で停止、後続・再送0 |
| 両DBの18更新イベントでAPI・ディレクトリ・水準を個別変更 | 54件すべて誤受理 | 54件すべて拒否 |
| 正しい0件更新・0件削除と後続INSERT | 2条件とも正常 | 2条件とも正常。子が対象と後続を各1回受信 |

追加のパイプ対照は、各操作で要求途中、直前の業務要求との間、初期化、一覧、EOFにログを注入した計10件。すべて帰属不明で停止した。途中送信の2件は送信状態「不明」・応答未受信で、模擬子が受信した完全な対象要求は0。要求間では直前の正常要求だけ、初期化・一覧では業務要求0、EOFでは既に完了した2要求だけを受信した。パイプ対照は正常2・異常24の計26件で、子の回収・作業領域削除も照合した。固定イベントの回帰では、両DBの正常な16ケースのイベント列（計18更新イベント）を受理し、整数を真偽値・浮動小数・文字列に置換した54条件と、失敗する2文目の成功ログが混入する2条件を拒否した。

T13専用Sessionは、既存の秘密情報検査とJS先行ログ検出を通し、更新イベントが親バッファに残っている時、送信前のstderr読取り時、要求全体の送信完了前、業務要求外で検出した時に失敗を記録する。送信済みの要求ではAPI、一時作業領域内のSQL絶対パスと拡張子、DEBUG、整数型の件数、イベント数・順序を検査する。複数SQLの `pair` は `insert_one.sql`・`second.sql` を区別する。保存するのは照合済みのAPI名・ファイル名・件数。直接SQLは公開応答の `rowsAffected` を照合する。これらは親が観測した送受信順を示し、製品・ドライバ内部の正確な実行時刻や再送回数は計測していない。[判定器](../../tools/sqlserver-t13/compare.py)

### T13-A-02（P3）SQLiteのGo観測接続

go-sqlite3 v1.14.29は `file:` で始まらないDSNのクエリ部を除去してSQLiteに渡す。旧観測器の通常パスに付けた `?mode=ro` は読取り専用を強制しなかった。ChatGPTのLinux上のC API比較（SQLite 3.46.1）では通常パスの `sqlite3_db_readonly` は0で書込み成功、URIでは1で書込み拒否だった。Macでは実際の固定Goドライバで主DBへの書込み結果を測った。[固定ドライバのソース](https://github.com/mattn/go-sqlite3/blob/v1.14.29/sqlite3.go)／[SQLiteのURI仕様](https://www.sqlite.org/uri.html)

| Macの対照 | 結果 |
| --- | --- |
| 修正前のGo観測器が開いた接続、一時コピーで測定 | SELECT成功、使い捨て主DBへのUPDATEが1行成功し、変更値を再読取り。初回正式比較自体にこの書込みを行った証跡はない |
| 修正後、通常のファイル名と「日本語 空白#値?100%.db」 | 各ファイルを新規作成し、値30、31をそれぞれ正しく読取り。観測接続の主DBへのUPDATEは各1回とも `SQLITE_READONLY`（8）。別接続から件数1・元の値を再確認 |
| 不存在・再初期化・通常ファイル以外 | 2パスとも不存在のreadで作成0、既存DBのseedは拒否。ディレクトリのreadも拒否し、最終ファイルは指定した2個のみ |

SQLiteのseedとreadで `net/url.URL` によりパスをエスケープし、それぞれ `file:` URIの `mode=rwc` と `mode=ro` を使用する。主DBへの書込み対照は専用Go試験の使い捨てDBで実施した。正式比較ではGo観測器のreadはSELECTのみ。要求直後のSQLiteのPython観測接続と、DuckDBの `access_mode=read_only` は従来どおり。[Go観測器と回帰試験](../../main_test.go)

### 修正後の正式比較と回帰結果（Codex、Mac）

2026年12月23日 05:06:37.012〜05:06:45.117 JST、8.105秒（事前の資材照合を除く）、終了0。macOS 26.6 ARM64、Go 1.27.4。上表のビルド情報とSHA-256が一致する保管済み基準版を再利用し、固定ZIP・展開済み本体を再照合した。新しい観測器のSHA-256は `8eafc53cfa5ad29f2afced36b7c27aee1c5ef70c7166348c96b244e164f47963`。[正式再比較時のT13資材一覧](https://github.com/yamakawa0/NyanQL/blob/1803966a6609eab2df0ef36c252b8699c413c1e0/tools/sqlserver-t13/assets.sha256)は11件、SHA-256は `6f27a99923e4ca9ae854066a76a211e43badf3bff8fba2c6b3cf2e0f0b48aa92`。初回9資材と過去14一覧239エントリーを各時点のGitオブジェクトで照合した。

| DB | 版 | 群／起動／要求 | 正常／期待拒否／直後の回復（正常の内数） | 確定行・版間の相違 |
| --- | --- | ---: | ---: | ---: |
| SQLite 3.50.3 | 基準版 | 13／23／68 | 59／9／9 | 0 |
| SQLite 3.50.3 | 固定候補 | 13／23／68 | 59／9／9 | 0 |
| DuckDB v1.4.2 | 基準版 | 13／23／68 | 59／9／9 | 0 |
| DuckDB v1.4.2 | 固定候補 | 13／23／68 | 59／9／9 | 0 |

計272要求すべて送信済み・応答受信。正常236、期待拒否36、同一プロセスでの直後の回復36。各組9件の更新イベントを厳密照合した。4組とも初期13群・EOF後23回の全行を照合し、SQLiteでは各版68要求の直後にも照合した。直接・子のCRUD（0件を含む）、複数SQL・共有JSの成功・Rollback・回復、両DBの型別結果が事前期待値と一致した。全92起動がEOF・終了0・強制終了なし・回収済み、作業ディレクトリ52件を削除した。

新原本は `t13-a-comparison-37MVMsAK/result.json`、SHA-256は `44cdf933636f4b391fa98e492917ee32f793b561a38760d3520597918a5d3ab8`。初回原本は上記の保存先・SHA-256のまま。旧形式のイベント名・件数と新形式の対応を取って全272要求を再照合した。要求順、公開応答、進捗、確定行は初回とも一致した。

Go通常・raceは各15トップレベル（上記14件と `TestT13SQLiteReadOnly`）、サブテスト込み各74件成功。基準版に同じHTTP Recorder試験を適用し、通常・raceとも両DBで成功。PythonはT12-A 10件、T12-D射影14件、隔離確認器12件、T13 9件、計45件成功。正式検証の失敗・スキップは0。リンク時には初回と同じmacOSターゲット13.0／12.3の警告が出た。実行を確認した環境は26.6 ARM64。go vet、gofmt、Python・JS構文、変更3文書のローカルリンク119件（うちアンカー73件）、資材ハッシュ、差分を確認した。

この再比較を提出した時点ではT13-AはChatGPT再レビュー待ちだった。段階03・T08〜T11の指定範囲の合格、T12-Aと既存のT12オフライン証跡の受理を継続する。この時点でT13-B・C・Dは未実施。T02-Bは保留、T12の隔離・固定候補HTTP・実同時要求は未実施。T12-D、T12、T13全体、段階04全体は未判定、段階05は未着手。

<a id="t13-a-accepted"></a>

## T13-Aの総合合格とWindows向けの追加修正

ChatGPTは `1803966a6609eab2df0ef36c252b8699c413c1e0` のT13-A-01・02を追加修正要求なしで受理した。総合合格の範囲はmacOS 26.6 ARM64、Go 1.27.4・CGO有効、基準版 `f92cf35` と固定製品 `efb9386` の候補 `sqlserver-test-efb9386`、SQLite 3.50.3とDuckDB v1.4.2。正式再比較272要求の正常236応答に拒否直後の回復36件を含む。期待拒否36応答、92起動すべてEOF・終了コード0・回収済み、強制終了0、52作業ディレクトリ削除、版間差異0。今回も初回原本と再比較原本のSHA-256を再計算し、上記の2記録と一致した。

ChatGPTのLinux独立検証では、GitHub変更9ファイル、旧9資材・再比較時11資材・既存14一覧239エントリーのハッシュ、文書リンク119件（アンカー73件）を確認した。Python回帰45件、更新ログ試験の追加3反復が成功。実OSパイプと模擬製品では、修正前に通過した14異常を修正後にすべて拒否し、正常2条件を受理した。固定正常118応答・期待拒否18応答を受理し、属性・型・欠落・重複・順序など384異常を拒否。LinuxのSQLite 3.55.0では3種類のファイルURIでSELECT成功、主DBのUPDATEをSQLITE_READONLYで拒否、保存値維持を確認した。Mac原本・固定候補の現物確認、Go通常・race、DuckDB実機の再実行はこのLinuxレビューの対象外。

### T13-A-03　SQLite観測URIと実ファイル名

Go 1.27.4の `net/url.URL.String` にドライブ文字で始まるPathをそのまま渡した旧処理をMacで再現すると、`C:\Temp\fixture.db` が `file://C:/Temp/fixture.db?mode=ro` になり、ドライブがauthorityに入る。試験用URI生成で英字ドライブの絶対パスだけを `/C:/Temp/fixture.db` に正規化してからURLを生成した。通常の読取りは `file:///C:/Temp/fixture.db?mode=ro`、新規作成は同じパスの `mode=rwc`。GoのURLエスケープによりパスの記号と問い合わせ部分を分離する。[SQLiteのURI仕様](https://www.sqlite.org/uri.html) ／ [Windowsの予約文字](https://learn.microsoft.com/en-us/windows/win32/fileio/naming-a-file)

| Mac上で行った照合 | 実測 |
| --- | --- |
| ドライブ絶対パス2種、Unix絶対パス2種 × ro・rwc | 8条件すべてでfileスキーム、空のauthority、復元パス、エスケープ済みパス、空のfragment、modeが一致。日本語・空白・記号とUnixの `/:` ディレクトリを含む。 |
| 通常名、日本語・空白・#・%を含む名前、さらに?を含む名前 | 3実ファイルを作成し、独立接続で1行の値30・31・32を読取り。各UPDATEがSQLiteコード8で拒否され、各元値を再確認。既存ファイル再初期化、ディレクトリの読取りを拒否。不在ファイルの読取りで新規DB作成0。 |
| SQLite・DuckDBの観測とHTTP Recorder | 関連Go通常・race成功。DuckDBの観測方式とMacの正式比較に使用したパスのURIは従来どおり。正式比較272要求は再実行していない。 |

Windowsでは通常名と日本語・空白・#・%の実ファイル試験を残し、禁止文字「?」を含むファイル名だけを対象外とした。Mac上のURI構造の合格と、未実施のWindows実機でのファイル操作は別の証跡である。A-03の修正はChatGPTが受理した。Windows実機確認はT14へ引き継ぐ。現在のA資材11件の一覧SHA-256は `2bdae459cf3fad0aa6573a3efef5b8ff5dd298ddf6a6d841f1d762d5c350f7a5`。受理済み11件は `1803966` のGitオブジェクトで照合できる。[現在の資材一覧](../../tools/sqlserver-t13/assets.sha256)

PostgreSQLは各版の正常61応答（回復9件を含む）、期待拒否9応答、各要求直後の確定行が固定期待値と一致し、総合レビューで指定範囲合格。MySQLは各版76要求のオフライン計測を完了した。C-1はChatGPTレビュー受理済み。ユーザーは既設8.3.0の専用一時インスタンスの利用と後始末を承認した。初回は基準版の2要求目で停止し、停止後の独立読取りは初期2行と一致した。第2回は両版ともC01〜C08を完了し、版間差異は0件。[初回失敗記録](stage04-t13-mysql-live.md#t13-c2-first-live) ／ [第2回実MySQL比較](stage04-t13-mysql-live.md#t13-c2-second-live)。T02-B、T12の隔離実証・固定候補HTTP・実同時要求、製品Goソースの1ファイル化は保留。T13-Dの総合評価は[4DB比較](#t13-d-evaluation)に記録した。段階05は未着手。[Bの総合レビュー](stage04-t13-postgres.md#t13-b-approved) ／ [C-1の実測](stage04-t13-mysql.md)
