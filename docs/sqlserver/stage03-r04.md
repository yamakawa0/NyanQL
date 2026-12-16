# 段階03　R04のパラメータ変換と引数数上限

**MCP試験の適用範囲（追加レビュー）**　R04のMCP引数上限の当時の計測では、SQLだけのAPIを設定検証を省略してツールの参照先にした。当時のMCP欄は、そのハンドラでの観測値を示す。配布設定では実在するJSを持つAPIを参照し、JSがSQLを呼び、ツールの返却形式を決める。[有効な設定での追試と要求別の証跡](stage03-design.md#r08-loaded-tools)

**今回の判定**　固定ドライバ v1.12.0 による通常SQLの実効上限は、1回の実行につき利用者引数 **2,098件**。本体では2Way SQLの条件処理・配列展開後にこの上限を適用し、2,099件以上のSQLをドライバに渡す前に拒否する。コミット `ff6c90bc9a886b615f1c90d917d62ffab095a43e` のR04実装・試験記録はChatGPTレビュー済み・修正要求なしで受理された。R04単独の時点では本体接続は未実装であり、後続の[接続実装と試験](stage03-connection.md)で扱う。

作業開始時の `feature/sqlserver` と `origin/feature/sqlserver` の追跡参照はともに `fe58944c71fbe4dd6ed38f8ee760cd630d58175a`。作業ツリーに変更はなかった。[段階02](stage02-results.md)はレビュー済み・合格。指示書 v1.0 のR04には[2026年12月3日の作成者回答](clarifications-2026-12-03.md)を優先し、従来の `IN (/*ids*/1)` を使う。

## 専用DBでの境界試験

2026年12月10日 10:21:41〜10:21:45 JST（01:21:41〜01:21:45 UTC）。macOS 26.6 (25G72) ARM64、Go 1.27.4、`github.com/microsoft/go-mssqldb v1.12.0`。段階02と同じSSH転送先 `127.0.0.1:11433`、専用DB `nyanql_sqlserver_test`、専用ログインを使用した。暗号化と専用CAによる証明書検証は有効。

- [境界試験のソースとSQL](../../tools/sqlserver-probe/boundary.go)を、[独立モジュールの固定依存](../../tools/sqlserver-probe/go.mod)でビルドした。ビルド条件は `GOWORK=off CGO_ENABLED=0 go build -mod=readonly -trimpath`。ビルド時の `vcs.revision` は開始コミット、`vcs.modified=true`。実行対象の識別には下表のSHA-256を用いた。[再現手順](../../tools/sqlserver-probe/README.md#段階03の読み取り専用境界試験)
- ケースごとに1接続を確保し、対象DB名を照合して `SERVERPROPERTY('Edition')` と `SERVERPROPERTY('ProductVersion')` を取得した。同じ接続で境界SQLを実行した。全12ケースで **Standard Developer Edition (64-bit)、17.0.5065.9** と一致した。
- 各件数 N に対し `SELECT 1 WHERE N IN (@p1,…,@pN)` を生成した。比較左辺の N は試験件数の整数リテラル。各記号を1回ずつ記述し、Goの `int64` 値1〜Nを別引数として渡した。QueryContextは1行・値1・行読取り完了を照合し、ExecContextは同じSELECTの実行終了を確認した。ユーザーテーブル・データ・権限への変更はない。

| 利用者引数 | RPC引数（本文・型宣言を含む） | QueryContextの終了状態・SQL Server番号 | ExecContextの終了状態・SQL Server番号 |
| ---: | ---: | --- | --- |
| 1 | 3 | 成功、番号なし | 成功、番号なし |
| 2,097 | 2,099 | 成功、番号なし | 成功、番号なし |
| 2,098 | 2,100 | 成功、番号なし | 成功、番号なし |
| 2,099 | 2,101 | SQL失敗、8003 | SQL失敗、8003 |
| 2,100 | 2,102 | SQL失敗、8003 | SQL失敗、8003 |
| 2,101 | 2,103 | SQL失敗、8003 | SQL失敗、8003 |

**調査は終了コード0で完了。SQLの実行は6件成功、6件失敗。** 拒否はすべて[SQL Serverエラー8003（過剰な引数）](https://learn.microsoft.com/en-us/sql/relational-databases/errors-events/database-engine-events-and-errors-8000-to-8999?view=sql-server-ver17)だった。時間切れ・認証・証明書・構文エラーは観測していない。標準エラーは0バイト。

| 照合した対象 | SHA-256 |
| --- | --- |
| 独立プローブの `main.go` | `147151ae58310426d522e551c3fcc5236f97137636a14e0a4ab51176423c5af4` |
| 境界試験の `boundary.go` | `fb962afe714967791ba1e560441d677dd2f4a4a13a7130118a7e28c2cc8fa425` |
| 実行バイナリ | `f4be03d7a75d7e5984baa5f06f9bc05061e53a347494d533a68d441028bab3a3` |
| ソース・依存版を含むビルド記録 | `aec2d06fd5f2b9095e481fc074830b1a03350902ef44441b2925da84fd117d00` |

各ログに対応する実行単位は `run.Mu48wS6P`。バイナリ・ビルド記録・ログは作業ツリー外に保存した。

## なぜ2,098件を採用するか

[SQL Serverの最大容量](https://learn.microsoft.com/en-us/sql/sql-server/maximum-capacity-specifications-for-sql-server)にある2,100件はストアドプロシージャ1つのパラメータ数である。[sp_executesqlの仕様](https://learn.microsoft.com/en-us/sql/relational-databases/system-stored-procedures/sp-executesql-transact-sql)にはSQL本文とパラメータ定義に続いて利用者の値を渡す形式がある。固定版の[通常SQLの送信処理](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go#L583-L610)は `makeRPCParams(args, false)` を呼び、[RPC引数の確保](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go#L693-L699)で利用者引数に2を足す。実測でも2,098件は両経路で通り、1件増やすと両経路で8003になった。このため本体のガード値を2,098件とした。

## 本体の変更と検証

- [変換・実行処理](../../main.go)は内部の `dbType == "sqlserver"` で各SQLの先頭を `@p1` とし、値は別引数で渡す。未指定・明示NULLは各1件、同名の反復は出現ごとに数える。空配列は `IN (NULL)`、無効なIFブロックは引数0件。上限超過が判明した配列は展開せず、最後まで必要件数を数え、エラー時には空のSQLとnil引数を返す。
- HTTPは400、JSON-RPCは `-32602`、JavaScriptは例外、内部SQL APIはエラーを返す。MCPは既存のツールエラー応答を維持する。エラー本文には上限と必要な総数だけを含め、SQL本文や引数値は含めない。
- [本体試験](../../main_test.go)の `TestSQLServerParameterConversion` と `TestSQLServerParameterBoundary` で、作成者例、配列0・1・複数、反復、欠落・NULL、条件の有無、入力スキーマを照合した。文字列・コメント・角括弧識別子中の記法を保持し、識別子の `]]` と `$` に続く正規のパラメータも処理できる。2,097・2,098・2,099件と、配列・単一値の合算を検証した。
- `TestSQLServerParameterLimitAcrossRoutes` はSQL Server用の変換を通し、Query・Execの呼び出しを記録するSQLiteドライバで実行した。HTTP、JSON-RPC、内部SQL API、nyanRunSQL、nyanCallMe、MCP HTTP・stdioの7経路でSELECTとINSERTの両方を試験した。各ケースでドライバに届いたのは先行の2,098引数のINSERTだけで、別接続での残存行は0件だった。JavaScriptは例外をcatchして成功を返してもROLLBACKされた。対照として、各2,098引数のINSERTを2回続けた正常系では2行がコミットされた。
- `TestR04ExistingDialects` はMySQL・PostgreSQL・SQLite・DuckDBの変換SQLと引数の型・値・順序を照合した。スライスの反復と単一値を合わせた2,106件が既存の記号で展開され、SQL Server用の上限がかからなかった。

## Go試験の実行結果

開始コミットを作業ツリー外に展開し、最終版の `main.go` と `main_test.go` をコピーして内容の一致を確認した。本体はGo 1.27.4、`CGO_ENABLED=1`、`GOFLAGS=-mod=readonly`、`DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer` で実行した。

| 対象 | 結果 |
| --- | --- |
| R04の新規4試験と関連する既存4試験 | 最上位8件成功、失敗・スキップなし |
| 本体全体 `go test -count=1 -v ./...` | 終了0、47.206秒。最上位323件成功、11件スキップ、0件失敗 |
| 独立モジュール | `-mod=readonly` のビルド、`go vet ./...`、`go mod verify`、`gofmt -l`、実行スクリプトの `bash -n` を確認 |

スキップは段階01からある旧MCP関連3件、別管理のOAuth運用資材5件、VPS設定3件。新しいスキップはない。Goオブジェクトの対象macOS 13.0とリンク先12.3の警告は前回と同じ。依存取得時はサンドボックス内のGoプロキシが拒否されたため、許可された取得経路を使い、依存の版と試験条件は変更していない。

段階02の通常プローブは引数なしで従来の検査を行う。接続設定・ダイヤラ・通常試験の期限（30秒）・SQL・照合条件を維持したため、通常の実DB試験と模擬無応答試験は再実行していない。

## 検証範囲の外

実DBでの実効上限はこの製品版・エディションとドライバ版の通常SQLで確認した。他版・他エディション、ストアドプロシージャの直接呼び出し、テーブル値パラメータなどの別経路は未確認。既存4DBすべてを揃えた実接続回帰、本体の配布物からSQL Serverへの接続・起動・実行、Windows・Linuxの配布検証は実施していない。製品の接続設定名、OUTPUT判定、R06の製品JSON変換は後続。T04全体およびT01〜T14全体の合格判定は行わない。
