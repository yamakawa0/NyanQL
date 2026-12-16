# 段階04 T03　参照SQL（R04・R05）

**試験資材作成・オフライン検証済み、ChatGPTレビュー待ち。T03実DB試験は未実施・未判定。** 作業開始時の `feature/sqlserver` は `f1f4971a447f8f83b89fbda9859209843c305180`。T02の認証失敗・回復は実施条件確認待ちで、T03の準備と独立している。[段階04の試験計画](stage04-test-plan.md)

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

## 実行制御とオフラインでの実測

[実行器](../../tools/sqlserver-t03/t03.py)は起動前に候補・本体と資材を照合する。実DBモードは `127.0.0.1:11433`、`nyanql_sqlserver_test`、既存の `nyanql_probe_login` に固定した。T02用の一時ログインは使わない。専用CA、暗号化必須、証明書検証有効、最大・アイドル接続数2。パスワードは対話端末で非表示入力し、製品子プロセスにだけ環境変数で渡す。候補版・MCP版・ツール一覧を照合し、T01の接続情報ツールとT02の判定器でDB名・元ログイン名・製品情報・暗号化の観測範囲を確認する。接続情報照合に失敗した場合は試験SQLを開始しない。

stdioは要求ごとにIDとフレームを検査し、stdout・stderrを同時に回収する。固定製品のSQL Server接続・実行期限は各30秒、実行器は起動時のinitializeと以後の各応答を45秒、EOF・自然終了を8秒で監視する。EOF終了0、余分な応答なし、起動・停止ログと版の一致まで確認する。異常時は生存中の子を終了・回収し、一時ディレクトリを削除する。結果は毎回新しい所有者専用ディレクトリに保存する。

| オフライン検証 | 実測・判定 |
| --- | --- |
| [合成回帰試験](../../tools/sqlserver-t03/test_t03.py) | 6テスト全件成功。固定期待値の受理、列名・値・型（整数1とtrue、nullと空文字を含む）・件数・順序の違い、0件をnull・オブジェクト等で返す異常を検出。破損資材の拒否、実DB用と予行用の設定・SQLの区別も確認。 |
| 接続・通信異常と保存 | 実接続を模したstdio補助子で、接続先不一致、応答欠落、不正JSON・ID、ツールエラー、起動失敗、終了9、監視時間超過を検出。異常後の停止、子回収と一時資材削除を確認。合成秘密値を応答・ログに混入すると失敗し、端末・結果JSON・一時設定・製品の引数への記録は0。成功・失敗の結果が別々に残ることも確認。 |
| 固定配布候補の予行 | 2026年12月17日 05:29:30.432〜05:29:30.582 JST、macOS 26.6 ARM64。PID 42119。7種類＋07の対照の8応答が表の値・型・順序に一致。件数は実行順に3、3、2、1、1、2、2、0。ログ検査成功、EOF終了0、強制終了なし、子回収・一時資材削除済み。 |
| 最終予行の記録 | システム一時ディレクトリの `t03-offline-gh6bc7a6/result.json`、SHA-256 `0172ba1c936a57cd346a9830a33d2e1cfd93a1eb8181fa6eeb96aab6fd96ab35`。開発中の予行2回も別ディレクトリに保存した。 |

配布候補の予行はMac内の一時DuckDBで実行した。01〜05と07（対照を含む）は実DB用と同じSQLファイルを使用。06のみ一時ファイルでTOP (2)を末尾のLIMIT 2に置き換え、同順位の順序と返却値を照合した。SQL ServerでのTOPの解釈、固定ドライバによるバインドと型変換、実DBの接続先・TLSはT03では未検証。SQL Serverへの送信、外部へのHTTP待受、VPS操作は行っていない。

## レビュー後にユーザーが実施する手順

現時点では準備内容のChatGPTレビュー待ち。以下は後日の手順。Macのリポジトリルートで、レビュー済みのHEADとクリーンな作業ツリー、保管先の候補を確認する。既存のCodex同梱Python（3.11以降、cryptographyあり）を使う。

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
