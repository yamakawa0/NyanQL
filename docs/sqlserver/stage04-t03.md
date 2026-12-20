# 段階04 T03　参照SQL（R04・R05）

**T03は指定環境で合格。ChatGPTは実DB試験記録を修正要求なしで受理した。** 試験準備はChatGPTが修正要求なしで受理した。準備開始時の `feature/sqlserver` は `f1f4971a447f8f83b89fbda9859209843c305180`。T02の認証失敗・回復は実施条件確認待ちで、T03の準備と独立している。[段階04の試験計画](stage04-test-plan.md)

## 配布候補と検証経路

製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、版は `sqlserver-test-efb9386`。T01と同じmacOS ARM64候補（Go 1.27.4、go-mssqldb v1.12.0）を使用する。保管先は `$HOME/NyanQL-stage04-efb9386/`。

| 照合対象 | SHA-256 |
| --- | --- |
| NyanQL_macos-arm64.zip | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
| extracted/release_package/NyanQL | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` |
| [試験資材のSHA-256一覧](../../tools/sqlserver-t03/assets.sha256) | `9fbd6c2a20884063974e87bad81476a16596c0615d33b7f2bc7b477d98ccc746` |

固定製品のHTTP起動処理は待受アドレスを `fmt.Sprintf(":%d", config.Port)` で組み立てる。製品設定でループバック限定の待受を指定できないため、T03は配布本体を `--mcp-server t03` で起動する。stdio分岐はHTTP待受の前に終了する。プロセス専用ディレクトリに、この試験に必要なAPI、SQL、JS、設定だけを配置する。製品の既定設定や既存APIの認証・アクセス制御は変更しない。[製品の起動・内部API実装](../../main.go)

MCPツールは固定引数で `nyanCallMe({api: "sql_t03_…", …})` を呼び、対応するSQLファイルを持つNyanQLの内部SQL APIの応答をそのまま返す。本体は `executeAPIInExecution` → `executeSQLAPIInExecution` でSQLを分類・実行し、行をJSONにする。実行器はMCPのテキスト・構造化応答の一致を検査し、その中のSQL API応答 `{"success":true,"status":200,"result":[…]}` を照合する。今回の対象はこのSQL API応答とSQL実行経路。HTTPの待受、HTTPステータスやヘッダー、HTTP認証は測定対象外。[既存の経路別検証](stage03-design.md)

## 合成データ・SQL・期待値

全IDの関連要求はR04（SQL準備・実行、07の固定パラメータ）とR05（行を返す文の判定とJSON結果）。顧客の `(id, name)` は `(1, 山田), (2, 佐藤), (3, 鈴木)`。注文の `(id, customer_id, amount)` は `(101, 1, 10), (102, 1, 20), (103, 2, 20)`。各SQLが必要な関係だけをVALUES派生表で定義する。投入順は意図的にID順と異なる。WITHで始まるのは05だけ。全SQLが読取り専用で、既存表、データ準備用DDL・DML、権限追加は不要。

各行の列名と型は下表の左から記載した順。JSONオブジェクト内のキー順は不問、余分・欠落したキーは失敗。結果配列内の行順は固定する。数値は今回のSQLの整数値として厳密に照合し、真偽値・文字列に変換しない。完全な期待JSONは手書きの[固定期待値](../../tools/sqlserver-t03/expected.json)に収録している。

| ID・実行SQL | 検証する内容 | 期待する列名（JSON型） | 期待する件数・行順・値 |
| --- | --- | --- | --- |
| [T03-01](../../tools/sqlserver-t03/sql/t03_01.sql) | 単純SELECT、別名、SQL NULL | customer_id（数値）、customer_name（文字列）、note_code（null） | 顧客ID昇順に3行。`(1,"山田",null), (2,"佐藤",null), (3,"鈴木",null)` |
| [T03-02](../../tools/sqlserver-t03/sql/t03_02.sql) | 2表のINNER JOIN | order_id（数値）、customer_name（文字列）、amount（数値） | 注文ID昇順に3行。`(101,"山田",10), (102,"山田",20), (103,"佐藤",20)` |
| [T03-03](../../tools/sqlserver-t03/sql/t03_03.sql) | 顧客別のGROUP BY・SUM | customer_name（文字列）、total_amount（数値） | 顧客ID昇順に2行。`("山田",30), ("佐藤",20)` |
| [T03-04](../../tools/sqlserver-t03/sql/t03_04.sql) | 相関サブクエリのNOT EXISTSで注文のない顧客を抽出 | customer_id（数値）、customer_name（文字列） | 顧客ID昇順に1行。`(3,"鈴木")` |
| [T03-05](../../tools/sqlserver-t03/sql/t03_05.sql) | WITHで注文数を集計し、外側のSELECTで複数注文の顧客を抽出 | customer_id（数値）、order_count（数値） | 顧客ID昇順に1行。`(1,2)` |
| [T03-06](../../tools/sqlserver-t03/sql/t03_06.sql) | SQL ServerのTOP (2)。同額時の第2ソートキーを検査 | order_id（数値）、amount（数値） | 金額降順、注文ID昇順に2行。`(102,20), (103,20)` |
| [T03-07](../../tools/sqlserver-t03/sql/t03_07.sql) | 同じSQLに閾値を渡し、対照の後に0件を検査 | order_id（数値）、amount（数値） | 対照 `minimum=19` は注文ID昇順に `(102,20), (103,20)`。本試験 `minimum=20` は0行、`result=[]`。空配列には列情報がないため、射影は対照の2行で確認する。 |

全IDについて、成功フラグ、ステータス、配列、列名、JSON型、値、件数、行順がすべて固定期待値と一致することが合格条件。実DB時には最初の試験SQLに進む前に、同じ起動で接続先を1回照合する。最初の失敗で後続を止め、ケースID・時刻・失敗段階・固定の分類、期待件数と取得できた実件数、子の終了状態を記録する。応答原文・実データやドライバのエラー原文は転記しない。

## 実行制御とCodexによるMacでのオフライン予行

[実行器](../../tools/sqlserver-t03/t03.py)は起動前に候補・本体と資材を照合する。実DBモードは `127.0.0.1:11433`、`nyanql_sqlserver_test`、既存の `nyanql_probe_login` に固定した。T02用の一時ログインは使わない。専用CA、暗号化必須、証明書検証有効、最大・アイドル接続数2。パスワードは対話端末で非表示入力し、製品子プロセスにだけ環境変数で渡す。候補版・MCP版・ツール一覧を照合し、T01の接続情報ツールとT02の判定器でDB名・元ログイン名・製品情報・暗号化の観測範囲を確認する。接続情報照合に失敗した場合は試験SQLを開始しない。

stdioは要求ごとにIDとフレームを検査し、stdout・stderrを同時に回収する。固定製品のSQL Server接続・実行期限は各30秒、実行器は起動時のinitializeと以後の各応答を45秒、EOF・自然終了を8秒で監視する。EOF終了0、余分な応答なし、起動・停止ログと版の一致まで確認する。異常時は生存中の子を終了・回収し、一時ディレクトリを削除する。結果は毎回新しい所有者専用ディレクトリに保存する。

| オフライン検証 | 実測・判定 |
| --- | --- |
| [合成回帰試験](../../tools/sqlserver-t03/test_t03.py) | 6テスト全件成功。固定期待値の受理、列名・値・型（整数1とtrue、nullと空文字を含む）・件数・順序の違い、0件をnull・オブジェクト等で返す異常を検出。破損資材の拒否、実DB用と予行用の設定・SQLの区別も確認。 |
| 接続・通信異常と保存 | 実接続を模したstdio補助子で、接続先不一致、応答欠落、不正JSON・ID、ツールエラー、起動失敗、終了9、監視時間超過を検出。異常後の停止、子回収と一時資材削除を確認。合成秘密値を応答・ログに混入すると失敗し、端末・結果JSON・一時設定・製品の引数への記録は0。成功・失敗の結果が別々に残ることも確認。 |
| 固定配布候補の予行 | 2026年12月17日 05:29:30.432〜05:29:30.582 JST、macOS 26.6 ARM64。PID 42119。7種類＋07の対照の8応答が表の値・型・順序に一致。件数は実行順に3、3、2、1、1、2、2、0。ログ検査成功、EOF終了0、強制終了なし、子回収・一時資材削除済み。 |
| 最終予行の記録 | システム一時ディレクトリの `t03-offline-gh6bc7a6/result.json`、SHA-256 `0172ba1c936a57cd346a9830a33d2e1cfd93a1eb8181fa6eeb96aab6fd96ab35`。開発中の予行2回も別ディレクトリに保存した。 |

配布候補の予行はMac内の一時DuckDBで実行した。01〜05と07（対照を含む）は実DB用と同じSQLファイルを使用。06のみ一時ファイルでTOP (2)を末尾のLIMIT 2に置き換え、同順位の順序と返却値を照合した。この予行で確認したのはDuckDBでの動作まで。SQL ServerでのTOPとパラメータ付き検索、実DBの接続条件は後述のユーザー実施結果に記録した。

## 試験準備に対するChatGPTレビュー

ChatGPTは `f9659c29a01a2cf00d679bfb84a3982eebedbbed` のGitHub差分と固定製品のソースを確認し、修正要求なしで受理した。対象にはT02-Bの正常接続試験の受理記録、一時ログイン・DBユーザーの準備と権限確認、認証失敗・回復の保留条件を含む。T03では仕様、SQL 7種類と正常対照1件、固定期待値、実行器の秘密情報保護・異常終了処理、固定配布候補と一時DuckDBでのMac予行を受理した。HTTPサーバーを起動せずにMCP stdioから `nyanCallMe` で内部SQL APIを呼ぶ構成はT03の目的に適合する。HTTP固有の検証はT12に残る。

| ChatGPTの独立検証（Linux x86_64、Python 3.12.16） | 結果 |
| --- | --- |
| SHA-256 | T03の試験資材19/19件、T01から参照する資材7/7件が一致 |
| 判定器 | 既存の合成回帰試験6/6件が成功。独自の正常応答19/19件を受理し、異常応答963/963件を拒否 |
| SQLの期待値 | SQLite向けに構文を調整して8/8件が一致 |

Mac配布候補の予行は前節のCodexによる実測。ChatGPTによる配布候補の実行・実SQL Serverへの接続は行われていない。

<a id="t03-live"></a>

## ユーザーによる実DB試験とCodexの原本照合

2026年12月20日 14:48:25.921〜14:49:12.903 JST。macOS 26.6 ARM64、`mode=live`、PID 61483。原本は `$HOME/NyanQL-stage04-efb9386/t03-live-rzv_ps_s/result.json`、SHA-256は `643a9f4a4e971b8c11a09bbb1be120791f944a871a435b072e1fe21da747b80b`。保管先の `t03-live-*` はこの1ディレクトリで、保存結果は成功1回・失敗0回・中断0回。ユーザー報告の実行器終了コードは `T03_exit=0`。

原本の製品コミットと版は上記の `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` と `sqlserver-test-efb9386` に一致した。Codexは候補ZIP・展開済み本体のSHA-256を再計算し、原本・T01の固定一覧・本書冒頭の値と照合した。試験資材一覧のSHA-256も原本と一致し、一覧内の19件を現在のファイルと照合した。一覧・全19件はレビュー済みの `f9659c2` と同一。T01参照資材7件もT01の固定一覧と一致した。

| 実行順・ケース | 開始（JST） | 終了（JST） | 期待件数 | 実件数（原本） | 判定 |
| --- | --- | --- | ---: | ---: | --- |
| 1　接続先照合（connection_info） | 14:49:12.396 | 14:49:12.537 | 1 | 件数欄なし | PASS。判定器は接続情報1行を要求 |
| 2　T03-01 単純SELECT | 14:49:12.537 | 14:49:12.587 | 3 | 3 | PASS |
| 3　T03-02 INNER JOIN | 14:49:12.587 | 14:49:12.636 | 3 | 3 | PASS |
| 4　T03-03 集計 | 14:49:12.636 | 14:49:12.690 | 2 | 2 | PASS |
| 5　T03-04 サブクエリ | 14:49:12.690 | 14:49:12.729 | 1 | 1 | PASS |
| 6　T03-05 WITH | 14:49:12.729 | 14:49:12.777 | 1 | 1 | PASS |
| 7　T03-06 TOP (2) | 14:49:12.777 | 14:49:12.824 | 2 | 2 | PASS |
| 8　T03-07 正常対照（minimum=19） | 14:49:12.824 | 14:49:12.861 | 2 | 2 | PASS |
| 9　T03-07 0件検索（minimum=20） | 14:49:12.861 | 14:49:12.894 | 0 | 0 | PASS |

- **接続先と暗号化**　原本に `target_match=true`、`reference_matches` の3項目すべてに `true` が残る。判定器の比較先は専用DB `nyanql_sqlserver_test`、元ログイン `nyanql_probe_login`、SQL Server 17.0.5065.9、Standard Developer Edition (64-bit)、互換性レベル170。実行器は専用CAの読込みを確認して製品に指定し、固定製品は暗号化必須、証明書検証有効で接続する。この条件で接続・照合が成功した。DMV参照権限の検査が0の経路を通り、原本は `encrypt_option=unobserved`。暗号化のセッション値は直接観測していない。
- **MCP**　実行器は `initialize` でプロトコル版 `2025-11-25`、サーバー名 `t03`、候補版、tools機能を照合し、初期化通知後に `tools/list` の9件の名称と件数を確認する。いずれも成功した場合だけ上表の9回の `tools/call` に進む。原本では全9回がPASS。初期化・一覧応答の原文や個別時刻は保存対象外。
- **SQL応答**　各PASSは、実行時にMCPのtextをJSONとして読み、structuredContentと型を含めて一致し、SQL APIの成功・数値ステータス200・結果配列を検査したことを示す。8応答の列名、整数・文字列・null、値、件数、行順は前掲の固定期待値と一致。01のNULLはJSONの `null`、07は正常対照で同じ射影の2行を確認し、本試験で `[]` を確認した。06はハッシュ照合済みの `SELECT TOP (2)` をliveモードでそのまま使い、同額2行の注文ID順まで判定した。`LIMIT 2` への置換はDuckDB予行だけで行う。Codexが直接照合できたのは原本の時刻・件数・判定と固定資材であり、実行時の応答原文・返却行・送信SQL本文は保存されていない。[MCP応答・接続先の判定器](../../tools/sqlserver-t02/b_output.py)
- **終了と後始末**　原本は `status=PASS`、`phase=完了`、`privacy=PASS`。EOFで停止し、製品の終了コード0、強制終了なし、子プロセス回収、一時資材削除を確認した。秘密情報検査は実行器が受け取った応答・標準エラーと保存結果の範囲。今回Codexは実DB試験を再実行していない。

**判定**　指定環境でT03（R04・R05）の全ケースが成功し、下記の最終レビューで合格となった。T02-BのB03・B04・失敗時および回復時のB05は未承認・未実施。一時ログインと対応DBユーザーの後始末は試験終了または見送り後に行う。T02-B全体・T02全体・段階04全体は未判定。[T02の保留条件](stage04-t02.md)

## 実DB結果のChatGPT最終レビュー

ChatGPTは `9bdb5a84c7db4f6aa97498e8b8dfeb37363bfee4` を修正要求なしで受理した。合格範囲は **macOS 26.6 ARM64、製品 `efb9386`、候補 `sqlserver-test-efb9386`、Go 1.27.4、go-mssqldb v1.12.0、SQL Server 17.0.5065.9 Standard Developer Edition (64-bit)、互換性170、MCP stdio → nyanCallMe → 内部SQL API** の組合せ。単純SELECT、JOIN、集計、サブクエリ、WITH、TOP、0件検索とその正常対照の8応答すべてが合格した。

ChatGPTはGitHubの実差分が文書3件に限られることを確認した。Linux x86_64・Python 3.12.16でT03資材19件、T01参照資材7件のSHA-256を照合し、前回取得分と共通の23ファイルがバイト単位で一致した。合成回帰6件を再実行して全件成功。接続先照合を含む9ケースの実行順・時刻・件数・判定、liveでの `TOP (2)`、正常対照・0件検索の引数19・20も記録と実装で照合した。

配布候補を実SQL Serverで実行したのはユーザーで、Macの結果原本を確認したのはCodex。ChatGPTの独立確認にはMacの原本の直接確認、候補の実行、実DB接続を含まない。`encrypt_option` の直接観測は未実施。HTTP固有の確認はT12に残る。

## 実施手順の記録

以下は受理済みの手順。今回の実DB試験は完了し、追加実行は不要。Macのリポジトリルートで、レビュー済みのHEADとクリーンな作業ツリー、保管先の候補を確認する。既存のCodex同梱Python（3.11以降、cryptographyあり）を使う。

```bash
git status --short --branch && git rev-parse HEAD
(cd tools && shasum -a 256 -c sqlserver-t03/assets.sha256)
(cd "$HOME/NyanQL-stage04-efb9386" && shasum -a 256 NyanQL_macos-arm64.zip extracted/release_package/NyanQL)
```

オフライン検証の再現用コマンドは次の2行。実DB資格情報は不要。

```bash
"$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t03/test_t03.py
"$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t03/t03.py offline
```

T03実DB試験の実施が決まった後、ユーザーが許可された接続経路、読み取り可能な専用CA `$HOME/.config/nyanql-probe/ca.pem`、既存試験ログインの有効な資格情報を用意する。Macの対話端末で次の1行を実行し、非表示プロンプトに入力する。期待結果は接続先照合1件と試験SQLの8応答の成功、正常終了0。

```bash
"$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t03/t03.py live
```

端末に表示された `$HOME/NyanQL-stage04-efb9386/t03-live-*/result.json` のパスと終了コードをCodexへ伝える。失敗・中断時はその結果と停止段階を伝え、原因確認まで再実行を保留する。パスワード、証明書、生ログの送付は不要。
