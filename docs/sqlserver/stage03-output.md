# 段階03　SQL Serverの更新結果とOUTPUT

**MCP試験の適用範囲（追加レビュー）**　R05のMCP更新・行結果の当時の計測では、SQLだけのAPIを設定検証を省略してツールの参照先にした。当時のMCP欄は、そのハンドラでの観測値を示す。配布設定では実在するJSを持つAPIを参照し、JSがSQLを呼び、ツールの返却形式を決める。[有効な設定での追試と要求別の証跡](stage03-design.md#r08-loaded-tools)

R05と、T05・T06のうち今回確認した項目を記録する。開始時の `feature/sqlserver` と追跡先はともに `31af687ca0c688133fd65d93cf1393e47105a7d3`。作業ツリーはクリーンだった。段階02、R04、R01・R02・R03の接続部分は受理済み。[12月3日の作成者回答](clarifications-2026-12-03.md)に従い、通常更新の件数を返す範囲は従来どおりとした。

**現在の状態　今回のR05実装範囲はChatGPTレビュー済み・受理。** `18043e9` でP2指摘が解消し、`5691eb9` のOUTPUT対応と合わせて受理された。R03全体、T01〜T14全体、7経路すべての実SQL Server試験、既存4DBすべての実接続回帰の合格を意味しない。修正前後の結果は後述のP2記録に示す。

## 対応する文と結果

[判定処理](../../internal/tsql/result.go)は、2Way SQLの条件処理・バインド後に[本体の各経路](../../main.go)から呼ぶ。スキーマ生成時も同じ判定を使う。引用とエスケープ、角括弧識別子、行コメント、入れ子のブロックコメント、括弧の深さを考慮し、最上位の主文・変更対象・SET代入・OUTPUTの位置を調べる。DBへのSQL文の書換えは追加していない。既存4DBは従来のSELECT・RETURNING判定を使う。

| 単一のSQL文 | 実行 | SQL APIの結果スキーマ |
| --- | --- | --- |
| SELECT、CTEに続くSELECT | Query | 最初のSELECTの列を持つ行の配列 |
| INSERT・UPDATE・DELETE、CTE付きの同じ更新 | Execし、RowsAffectedを取得 | 空オブジェクト |
| 直接OUTPUT | Queryし、最後まで行を読み取る | 直接返す列を持つ行の配列 |
| OUTPUT … INTOのみ | Execし、RowsAffectedを取得 | 空オブジェクト |
| OUTPUT … INTOの後に直接OUTPUT | Query | 後ろの直接OUTPUTの列を持つ行の配列 |

たとえば `UPDATE t SET n=1 OUTPUT deleted.n INTO #audit OUTPUT inserted.n AS [更新後] WHERE id=@p1` の結果列は `更新後` だけ。採番値も `OUTPUT inserted.id` の結果行から受け取る。複数行OUTPUTに行順の保証は置かない。[MicrosoftのOUTPUT構文と注意事項](https://learn.microsoft.com/en-us/sql/t-sql/queries/output-clause-transact-sql)

スキーマは単純な列、修飾列、式の明示的なAS別名、角括弧や二重引用符の識別子を扱う。ワイルドカード、重複した列名、別名のない計算式などでは、行はオブジェクトとし列名を限定しない。2Way SQLでOUTPUTやそのINTOの有無が変わり得る場合は、成功応答の外形だけを示し、`result` の型を限定しない。列のDB型に基づく変換は今回行っていない。

### 単一文の範囲とエラー

- 先頭・末尾の空セミコロン、`;WITH`、複数CTE、括弧内の式・副問合せ、INSERTのSELECT入力、UNION・UNION ALLなどの集合演算を扱う。
- ファイル内の途中のセミコロンや、独立したSELECT・INSERT・UPDATE・DELETE等が続く文は、セミコロンの省略時も実行前に拒否する。MERGE、ストアドプロシージャ・出力引数、動的SQL、DDL、SELECT INTO、変数へのSELECT代入、FOR XML・FOR JSONを対象にしていない。任意のT-SQLバッチを検証するパーサではない。SQL Serverの構文検査や権限制御の代用にはならない。複数のSQLは従来どおりAPI設定でファイルを分ける。
- Queryで列情報がない場合、行の途中・末尾や結果セットを進める際のエラー、想定外の追加結果セット、Closeの失敗はエラーとする。最初の行だけで成功を返さない。[固定ドライバのRows処理](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go#L884-L986)
- 複数ファイルやスクリプトの既存トランザクションでは、読取りに失敗した結果を返さず、先行書込みもロールバックする。JavaScriptで例外を捕捉した場合も同じ。共有トランザクション外の単一文は従来どおり自動コミットであり、実行後に検出したエラーで書込みの取消しは保証できない。トリガーによる追加出力を前提とするSQLも対象外。Execは追加の行を検査するインターフェースを持たない。

## 経路別の応答と自動試験

| 経路 | 通常更新のSQL結果 | 直接OUTPUT | 0行の直接OUTPUT |
| --- | --- | --- | --- |
| HTTP SQL API | `{}` | 成功応答の `result` に行の配列 | `[]` |
| JSON-RPC SQL API | `{}` | RPCの `result.result` に行の配列。内側の `status` は既存どおりHTTPステータスで伝える | `[]` |
| 内部SQL API・nyanCallMe | `{}` | 成功応答の `result` に行の配列 | `[]` |
| nyanRunSQL | `{"rowsAffected": n}` | 行の配列を直接返す | `null` |
| MCP HTTP・stdio | `{}` | ツール結果のテキストと `structuredContent` に従来のSQL API応答を格納 | SQL結果部分が `[]` |

[本体試験](../../main_test.go)の `TestR05Routes` では7経路×15ケースを実行した。計測用ドライバでQuery・Exec、RowsAffected、RowsのCloseを観測し、外側の応答、列名と値、0行時の応答も照合した。制約違反、行取得後の失敗、Closeエラー、追加結果セット、次結果取得失敗、列情報なし、複数文のケースでは、先行書込みの残存が0件であることを別のSQLite接続で確認した。`TestR05CaughtReadFailureRollsBack` では、nyanRunSQLとnyanCallMeの例外をスクリプトが捕捉した場合も確認した。7経路は計測用ドライバによる試験であり、実SQL Serverでの試験とは区別する。

`TestR05ClassificationAndSchema` はCTE・INSERT SELECT・集合演算・副問合せ、OUTPUTに似た識別子、条件の有効・無効と静的スキーマの違い、既存4DBのSELECT・RETURNING・通常更新の分類とスキーマを照合する。

## 専用DBでの再現手順

既存のSSHトンネル・専用DB・専用ログイン・検証用CAを使う。[実行スクリプト](../../tools/sqlserver-connection/run.sh)の第2引数に `output` を指定する。省略時は従来の読取り専用接続試験になる。バイナリと試験名を確認した後、パスワードは端末から非表示で入力する。引数や一時設定には保存しない。

リポジトリのルートから、Go 1.27.4、Xcode 13.3、CGO有効の環境で実行する。

```bash
(
  set -eu
  umask 077
  export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer CGO_ENABLED=1 GOWORK=off GOFLAGS=-mod=readonly
  out=$(mktemp -d /private/tmp/nyanql-output.XXXXXXXX)
  go build -trimpath -o "$out/nyanql" main.go
  go test -c -trimpath -o "$out/nyanql.test" .
  {
    git rev-parse HEAD
    shasum -a 256 main.go internal/tsql/result.go main_test.go go.mod go.sum tools/sqlserver-connection/run.sh
    go version -m "$out/nyanql"
    go version -m "$out/nyanql.test"
  } >"$out/build-info.txt"
  (cd "$out" && shasum -a 256 nyanql.test nyanql build-info.txt >bundle.sha256)
  /bin/bash tools/sqlserver-connection/run.sh "$out" output
)
```

`TestR05LiveOutput` は専用DBとログインを接続上で照合してから、1本の `sql.Conn` にローカル一時表2個を作る。CREATEは引数なしで実行し、更新対象と監査用の保存先にはINT IDENTITY・INT・NVARCHARだけを使う。保存先の検査を含む全操作と終了時のDROPを同じ物理接続で行う。失敗時も接続返却前に独立の期限でDROPを試みる。永続テーブルや権限を変更しない。[固定ドライバの一時表の制約](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/README.md#caveat-for-local-temporary-tables)

## 2026年12月10日の試験結果

**自動試験**　macOS 26.6 arm64、Go 1.27.4、Xcode 13.3、`CGO_ENABLED=1`、`GOWORK=off`、`GOFLAGS=-mod=readonly`。開始コミットの一時コピーに変更後の本体・内部パッケージ・試験を反映した。`go test -count=1 -v ./...` は最上位333件成功、失敗0件、13件スキップ（49.320秒）。従来の11件に、明示入力が必要な接続試験と今回の一時表試験を加えた数である。接続試験の再実行は不要とし、一時表試験だけを下記のとおり別途実行した。新規のGo試験とヘルパーはすべて `main_test.go` に置いた。

R05に絞った自動試験3件は通常実行・競合検出付き（`-race`、2.298秒）ともに成功。試験作成中にJSON-RPCの本文に `status` が含まれるとした期待値の誤りを検出し、既存仕様どおりHTTPステータスと本文の両方を検査するよう修正した。製品の応答仕様や既存試験は変更していない。リリースと同じ `main.go` からmacOS arm64本体をビルドし、`go vet ./...`、`go mod verify`、`go mod tidy -diff`、gofmt、スクリプトの構文、差分を確認した。GoオブジェクトのmacOS 13.0とリンク対象12.3の差に関する従来のリンク警告は残る。

**実SQL Server**　11:26:12〜11:26:13 JST（02:26:12〜02:26:13 UTC）、固定ドライバ `go-mssqldb v1.12.0`、`TestR05LiveOutput` は0.61秒、終了コード0。専用DB・ログインを確認したセッション63で、引数なしの一時表作成から2表の削除まで成功。設定はSSH転送 `127.0.0.1:11433`、暗号化・証明書検証有効。テスト用のINT・NVARCHARの結果に限って値と列名、生成スキーマを照合した。

| 項目 | 期待値と観測結果 |
| --- | --- |
| T05 通常更新 | INSERTで2件、UPDATEで1件、該当なしのUPDATEで0件、DELETEで1件。実行後のID・文字列の集合が各期待値に一致した。 |
| T05 制約違反 | UNIQUE違反を期待し、SQL Server番号2627を受け取った。失敗前後の行集合は同一。 |
| T06 直接OUTPUT | INSERTの2行で採番値4と5を取得し、DB内の名前とIDの組で照合。CTE UPDATEは更新後の1行、DELETEは該当なしの0行と削除前の1行を取得した。 |
| T06 OUTPUT INTOのみ | 製品経路はExecで1件。元表は更新後の値、保存先は更新前の値に一致。診断用に同じSQLをQueryでも実行し、列0・行0・追加結果なしを観測。診断用トランザクションはロールバックした。 |
| T06 両OUTPUT | UPDATEの後ろの直接OUTPUTは更新後の1行、INTOの保存先には更新前の値。直接結果の列は `id` とAS別名の `名前` で、生成スキーマと一致。 |

記録は実行前のビルド情報・実行後のマニフェストと照合した。試験バイナリのSHA-256は `8750ab645584e72833182bfa2a7342b8095d6867f816db544f3f42d7da8c7204`、本体は `6563b666e494d950eda5d6b635a18912c37c4131be9c1e258b64cc4cc2290a52`、ソースハッシュと依存版を含むビルド情報は `1d58bb1786311ae142b68ae988d4943c02ff69526660bd3623b0bbdcfdf6c1a6`。一時設定、CA、バイナリ、生ログはGitに含めない。

## P2レビュー指摘　列名・別名とOFFSET・THROWの区別

修正の開始コミットは `5691eb9f8bdb6a3f469961abd1f81a1bb85ae8f9`。開始時の `feature/sqlserver` とその追跡先は一致し、作業ツリーはクリーンだった。まず本体を変更せず、`TestR05ReviewIdentifiers` の4例を `prepareSQLExecution` と `generateSQLOutputSchemaFromSource` に通した。4件とも期待値との不一致を確認した。

| 再現SQLの要点 | 修正前の分類とスキーマ | 修正後の分類とスキーマ |
| --- | --- | --- |
| A　`SELECT offset FROM (VALUES (1)) AS t(offset)` | 実行前に拒否。結果の型・列は未確定。 | Query。必須列は `offset`。 |
| B　`SELECT 1 AS throw` | 実行前に拒否。結果の型・列は未確定。 | Query。必須列は `throw`。 |
| C　`SELECT t.n offset, t.id FROM (VALUES (7, 1)) AS t(n, id)` | Query。誤って `n` のみを必須とし、他の列を許可しなかった。 | Query。行はオブジェクトの配列で、列名を限定しない。実際の `offset` と `id` の組を許容する。 |
| D　`INSERT INTO #r05_review_items ([offset]) OUTPUT inserted.offset VALUES (/*value*/1)` | バインド単体は正常。その後の文判定で拒否し、結果の型・列は未確定。 | Query。必須列は `offset`。値23で `VALUES (@p1)` となり、引数は整数23が1個。 |

原因は、列一覧の終端候補に `OFFSET` を含め、後続文の判定で `THROW` を無条件に拒否していたこと。ページングを含むSELECTでは、最上位のFROMやORDER BYの位置で既に列一覧が終わる。OFFSETを終端候補から外しても後続の `OFFSET … FETCH` は列に入らない。ASなし別名には従来の保守的な列名推定を適用する。THROWを主文にしたSQLとセミコロンによる後続文は従来どおり拒否する。区切りがなくても、最上位の `THROW` に数値または変数とコンマが続く場合は引数付きの後続文として拒否する。`SELECT 1 throw` はASなし別名として受理する。

[MicrosoftのTSql160文法](https://github.com/microsoft/SqlScriptDOM/blob/main/SqlScriptDom/Parser/TSql/TSql160.g)の `offsetClause` と `throwStatement` は、どちらもその構文位置で識別子の綴りを照合する。[SQL Serverの予約語表](https://learn.microsoft.com/en-us/sql/t-sql/language-elements/reserved-keywords-transact-sql)と修正前のリストを照合した。列一覧終端の15語のうち予約語表にないのはOFFSET、後続文チェックの38語のうち該当するのはTHROWだけだった。[ORDER BYの構文](https://learn.microsoft.com/en-us/sql/t-sql/queries/select-order-by-clause-transact-sql)と[THROW文の区切りと引数](https://learn.microsoft.com/en-us/sql/t-sql/language-elements/throw-transact-sql)も確認した。

追加試験では、列名・表名・別名での使用、実際のページング、OUTPUT INTOと直接OUTPUTの併用、区切りの有無による後続文の拒否を確認した。代表経路はHTTP SQL APIを使用。SQL Server用の本体判定を有効にし、SQLiteに委譲する計測用ドライバで、Bの応答行 `{"throw":1}` と、Cと同じ射影の応答行 `{"offset":7,"id":1}` を取得した。各1回のQuery、実際の列名・値、ファイルから生成したスキーマへの応答全体の適合を確認した。後続のTHROWを含む要求はHTTP 400でドライバへの呼出し0回だった。

2026年12月10日、Go 1.27.4、Xcode 13.3（13E113）、macOS arm64、CGO有効で確認した。R05自動試験6件は通常・競合検出付きともに成功。既存7経路×15ケース、0行応答、結果読取り失敗時のロールバック、既存4DBの分類・スキーマ回帰を含む。開始コミットの一時コピーに変更後の分類コードと試験を反映した `go test -count=1 -v ./...` は最上位336件成功、失敗0件、スキップ13件、49.534秒。スキップは従来の11件と明示実行の実DB試験2件で、追加・変更はない。`go build -trimpath -o … main.go` はmacOS arm64の本体を生成した。従来のリンク対象バージョンの警告は残る。`go vet ./...`、gofmt、`git diff --check` も成功した。製品コードの変更はSQL Server専用の分類処理に限り、Goモジュールの依存、他DBのSQL、R06の型変換に変更はない。

今回SQL Server実機でA〜Dは実行していない。引き継ぐ認証情報は使用せず、パスワードの再入力も依頼していない。前節の専用DB実測は `5691eb9` の記録であり、今回再実行したものではない。接続試験・R04境界調査・永続テーブルや権限の変更は行っていない。

## 残課題

T05・T06のうち、7経路すべてを実SQL Serverに接続する試験、実サーバーから行取得後のエラーや想定外の追加結果を発生させる試験、他のエディション・版での再現は未実施。これらの経路と異常系は上記の計測用ドライバによる確認に限る。製品JSON変換、SQL実行全体の期限、既存4DBすべてを揃えた実接続回帰、配布環境の検証は後続。配布READMEの接続設定リンクは同じREADME内の「SQL Serverの接続設定と対応範囲」を指す。ZIPに含まれないファイルやネットワーク接続には依存しない。新しいタグやリリースは作成していない。R03全体、T04全体、T01〜T14全体の合格判定は行わない。
