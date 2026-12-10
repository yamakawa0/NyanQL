# 段階03　SQL Serverの型観測とJSON入出力仕様案

**R06の型観測・仕様案作成完了、製品JSON仕様の合意待ち、製品の型変換実装は未着手。** 2026年12月10日開始時のブランチは `feature/sqlserver`、HEADと追跡先 `origin/feature/sqlserver` はともに `18043e97cdfcdbc8d78985033df5251b7baf9b76`。作業ツリーはクリーンだった。

開発指示書 v1.0（配布PDF）のR06型対応表（p.5）を出発点とし、[12月3日の作成者回答](clarifications-2026-12-03.md)を優先した。今回受理されたのは [R05の実装とP2修正](stage03-output.md)。以下の「推奨」はR06のレビュー案であり、現在の製品がこのJSONを返すという意味ではない。

## 専用SQL Serverで確認した事実

**6群54列すべてが期待値と一致。** [列別の実測表](stage03-types-observations.md)に、宣言型、列名、DB型名、推奨Scan型、長さ、精度・scale、NULL可能性と各情報の有無、実際のGo型、値・NULL・照合結果を示す。ソースと各CASTの入力は [本体試験の `TestR06LiveTypes`・`r06TypeGroups`](../../main_test.go) にある。

| 実行条件 | 記録 |
| --- | --- |
| 実行日時・結果 | 2026-12-10 12:11:22 JST（03:11:22 UTC）開始・終了。1回起動、0.35秒、終了コード0 |
| 専用接続 | 既存SSHトンネルの `127.0.0.1:11433`、専用DB `nyanql_sqlserver_test`、専用ログイン `nyanql_probe_login`。TLS暗号化、既存CAでの証明書検証。パスワードは端末で非表示入力し子プロセスにのみ渡した |
| 製品版・環境 | `SERVERPROPERTY` による `17.0.5065.9`、`Standard Developer Edition (64-bit)`。クライアントはmacOS 26.6 arm64、Go 1.27.4、go-mssqldb v1.12.0、Xcode 13.3、CGO有効 |
| SQLと期限 | 接続開始・Pingに30秒、取得と調査には合計50秒、各型群に8秒、試験プロセスに90秒の上限。1本の物理接続でDB名・ログイン・版を照合し、整数11列、十進数8列、近似数と真偽5列、文字列13列、日時12列、バイナリとGUID 5列の順に各1回SELECT。追加行・追加結果・読取り終了も検査 |
| 入力と記録 | 列ごとに `CAST(@pN AS 型) AS [列名]`。精密数値を含む通常値はGoの文字列引数、SQL NULLと所定のバイナリ定数のみSQLリテラル。UNION・書込み・一時表・権限変更は使用しなかった。整数・十進数の診断は文字列、バイト列はコピー後の長さと16進、浮動小数点は64ビットのビット列も記録 |

開始コミットに観測試験を追加した時点の `main_test.go` のSHA-256は `df171a1805db42ca1f3672a63ed8eba5b82c5b3a46aba4d8bdabd93927729c2a`。最終ファイルではその末尾に接続不要の試験・ヘルパーを追記した。実行バイナリのSHA-256は `164e927588022cb8c84a90cff9b32e0f6863d5696f1e41abd7be498169036169`、ビルド情報は `231431cf2b70bdeef29b54575e8f36022d5c92269b5afdb08898471f565cde7b`。実行に使用したマニフェストとの一致を確認した。再現時は[接続試験のビルド手順](stage03-connection.md)で新しい作業ツリー外ディレクトリに試験バイナリとマニフェストを作り、最後のコマンドを `/bin/bash tools/sqlserver-connection/run.sh "$out" types` とする。`run.*` の中に時刻・版・終了状態・列別の照合記録ができる。CA、秘密、生ログ、バイナリはGitの対象外。

[段階02の実測](stage02-results.md)から引き継ぐのは、BIGINTの最小・最大（符号付き64ビット整数）、DECIMAL(38,18)の正の38桁と末尾0、DATETIMEOFFSET(7)の `+09:00` と小数秒7桁、非対称な既知GUID、先頭0を含むVARBINARY `00ff80`。今回はこれらの試験を再実行していない。

### 実測から区別できたこと

- TINYINTの両端は0・255、SMALLINTは−32768・32767、INTは−2147483648・2147483647。いずれも非NULLのGo型は `int64`。BIGINT文字列の `9007199254740993` は実サーバーのCAST後も一致した。
- NUMERIC宣言もDB型名は `DECIMAL`。DECIMAL／NUMERICではprecision・scaleを取得でき、負数と末尾0、scale=0の整数、ゼロとNULLを区別できた。MONEY／SMALLMONEYの `DecimalSize()` は情報未提供だが、実値のASCII桁列には小数4桁があった。
- REALの `0.1` は `float64(0.10000000149011612)`。FLOAT(53)の `0.1` とはビット列が異なる。BITのfalseとNULL、空文字とNULL、空のVARBINARYとNULL、ゼロGUIDとNULLも区別できた。
- NVARCHARで日本語、補助平面の漢字・絵文字、引用符を保持。CHAR／NCHARでは末尾の補完空白も値の一部だった。MAXはVARCHARで8,001文字、NVARCHARで4,001文字の全文が一致。ドライバが返したMAXの `Length()` は実データ長でも安全なメモリ確保量でもない。非Unicode型の日本語は照合順序・コードページ依存で、別照合順序との比較はしていない。
- DATETIMEの入力 `.005` は `.007`、SMALLDATETIMEの `03:04:30` は `03:05:00`、DATETIME2(0)の `05.8` 秒は `06` 秒、DATETIME2(3)の `.1239` は `.124`。TIME・DATETIME2・DATETIMEOFFSETの `DecimalSize()` は `(0,s,true)`。観測した `s=0,3,7` は有効な桁数。DATETIMEOFFSETの正・負・ゼロの分単位オフセットは、日付と現地時刻とともに保持された。

### 固定ドライバのソースで確認したこと

[値の読取り・列メタデータ](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/types.go)では、DECIMALを符号・整数部のバイト列・scaleから組み立て、MONEY系を4桁にスケーリングする。DATETIMEOFFSETはオフセット分を使って現地時刻と固定ゾーンを構成する。[引数検査](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql_go19.go)と[引数エンコード](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go)では、通常のGo文字列はNVARCHAR、int64は8バイト整数、float64は8バイト浮動小数点になる。既に失った十進の桁を補う処理はない。[UniqueIdentifier.Scan](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/uniqueidentifier.go)は16バイトをコピーし、先頭から4・2・2バイトの各区間を反転する。`String()` は大文字なので、下記の小文字表記には正規化が必要。この説明は現行の接続設定と固定ドライバについてのもの。

## 推奨するJSON出力契約

すべての対応型で **SQL NULLはJSONリテラル `null`** とする。以下のGo型は非NULL値。メタデータ欄の `s` は宣言scale。「未提供」は `ok=false` の意味。数値の大きさやデータの中身で同一DB型のJSON型を切り替えない。

| SQL Server型 | 実測Go型・主要メタデータ | 推奨JSON型・例 | NULL以外の境界・根拠 |
| --- | --- | --- | --- |
| TINYINT / SMALLINT / INT | 各DB型名、int64 | 整数 `255`、`-32768`、`-2147483648` | いずれも安全な整数範囲。0は数値 `0` |
| BIGINT | BIGINT、int64 | 十進整数文字列 `"9223372036854775807"` | 小さな値も `"0"` や `"1"`。JSの安全整数境界をまたいでも型が安定する |
| DECIMAL(p,s) / NUMERIC(p,s) | DECIMAL、[]byteのASCII、precision・scaleあり | 十進文字列 `"-12345678901234567890.123456789012345670"`、`"-12.3400"` | 小数部は正確にs桁、s=0なら点なし。ゼロも `"0.000"`。精度38まで浮動小数点を経由しない |
| MONEY / SMALLMONEY | 各DB型名、[]byteのASCII、precision・scale未提供 | 十進文字列 `"-123456.7800"`、`"0.0100"` | 型で4桁を決定。ゼロは `"0.0000"` |
| FLOAT / REAL | FLOAT(53)・REALを実測、両方float64 | 有限のJSON数値 `0.1`、`0.10000000149011612` | Scanした値をGoの標準JSON数値表記で表す。REALを元の十進入力へ丸め直さない。FLOAT(n)の他のnは未実測 |
| BIT | BIT、bool | 真偽値 `true` または `false` | falseを省略しない |
| VARCHAR(n/MAX) / NVARCHAR(n/MAX) | VARCHAR/NVARCHAR、string、長さあり | 文字列 `"O'Reilly"`、`"山田𠮷😀"`、`"{\"a\":1}"` | `""`、`"null"`、`"[1]"` は文字列。埋め込まれたJSONを解釈しない。MAXも同じ |
| CHAR(n) / NCHAR(n) | CHAR/NCHAR、string、長さあり | 文字列 `"ab   "`、`"山   "` | 空白をtrimしない。空の入力に対してもDBから返った補完後の値を保持 |
| DATE | DATE、time.Time、scale未提供 | 日付文字列 `"2026-01-02"` | 日付だけを取り出す |
| TIME(s) | TIME、time.Time、sあり | 時刻文字列 `"03:04:05"`、`"03:04:05.120"`、`"03:04:05.1234560"` | s=0では小数点なし。年・日付・オフセットを加えない |
| SMALLDATETIME | SMALLDATETIME、time.Time、scale未提供 | 現地日時文字列 `"2026-01-02T03:05:00"` | 分に丸められた保存値の秒まで表示、小数部なし |
| DATETIME | DATETIME、time.Time、scale未提供 | 現地日時文字列 `"2026-01-02T03:04:05.007"` | 旧型の保存値をミリ秒3桁で表示し、整数秒も `.000` |
| DATETIME2(s) | DATETIME2、time.Time、sあり | 現地日時文字列 `"2026-01-02T03:04:05.1234500"` | s桁固定。オフセットを付加せずUTCへ変換しない |
| DATETIMEOFFSET(s) | DATETIMEOFFSET、time.Time、sあり | オフセット付き文字列 `"2026-01-02T23:04:05.120-03:30"`、`"2026-01-02T03:04:05.1234500+00:00"` | 日付、現地時刻、元オフセットを保持。正は `+05:45` の形、ゼロも `+00:00` に統一。s桁固定 |
| BINARY(n) / VARBINARY(n/MAX) | BINARY/VARBINARY、[]byte。n指定の長さあり。MAXは今回未実測 | 標準Base64文字列（必要な `=` 付き、改行なし）。`00ff80` → `"AP+A"`、`00ff0000` → `"AP8AAA=="` | バイナリの空値は `""`、NULLは `null`。固定長の補完0も含める |
| UNIQUEIDENTIFIER | UNIQUEIDENTIFIER、[]byte（非NULLは16バイト） | 小文字の8-4-4-4-12形式 `"00112233-4455-6677-8899-aabbccddeeff"` | 上記のバイト順で復元。ゼロは `"00000000-0000-0000-0000-000000000000"`。生バイトの単純な16進化は不可 |

**合意を求める選択。** BIGINTと固定小数を文字列にすることでクライアントと中継JSで精度を維持する。十進数はDB列のscaleを契約とし、入力した余分な表記自体の保存は約束しない。日時はSQL Serverが保存・返却した値の各成分を使い、Goの `RFC3339Nano` 一律変換による末尾0の脱落を避ける。UTCオフセットの出力は `Z` と混在させず `+00:00` に統一する。いずれも具体例は上表のとおり。型ごとの精度・丸めについては[SQL Serverの精度とscale](https://learn.microsoft.com/en-us/sql/t-sql/data-types/precision-scale-and-length-transact-sql)、[DATETIME](https://learn.microsoft.com/en-us/sql/t-sql/data-types/datetime-transact-sql)、[DATETIMEOFFSET](https://learn.microsoft.com/en-us/sql/t-sql/data-types/datetimeoffset-transact-sql)も参照。

**未知型・情報不足の推奨。** 行を出す前に列型と必須メタデータを確認する。DECIMALは有効なp・s（1≦p≦38、0≦s≦p）、TIME系の可変小数秒は0〜7の有効なsを要する。たとえばTIMEでscale未提供なら `"03:04:05"` と推測せず結果全体をエラーにする。一方、MONEYではscale未提供が実測どおりであり、型定義の4桁を使う。長さ・Nullableの未提供だけでは失敗にせず、値のnilを個別に扱う。対応型でも不正な桁列、想定外のGo型、不正なGUID長、非有限数、サイズ超過は既存の結果読取りエラー経路へ渡す。部分成功や値の文字列化で続行しない。エラーには原因種別・列番号までで足りる。例は「列2の小数秒精度を取得できません」。SQL本文・値を応答やログへ出さない。

対象は上表の型。SQL Server 2025のネイティブJSON、sql_variant、空間型、hierarchyid、XML、旧LOB、rowversion、ユーザー定義型などには今回の契約を自動適用しない。未対応列は明示エラーを推奨する。利用者が型の意味を決められる場合はSQLで対応型へ明示CASTする。ドライバが基底型しか公開しない型はDB型名だけでは識別できないため、識別を保証せず別途調査する。

## 入力精度と検証の境界

**推奨する公開入力。** BIGINT・DECIMAL・NUMERIC・MONEY・SMALLMONEYには符号付きの十進**文字列**を要求する。空文字・空白・桁区切り・指数・先頭のプラスを認めず、整数部を必須とする。例は下記のとおり。小数部は宣言scaleまで、短い場合はDBのCASTで補う（`"1.2"` → DECIMAL(6,3)の出力 `"1.200"`）。過剰な桁や型の範囲外は拒否を推奨する。BIGINTは−9223372036854775808〜9223372036854775807。固定小数は整数部の有効桁数・小数桁数を別々に検査し、MONEY系は固有の上下限も検査する。桁数確認や比較をJavaScript Numberに変換して行わない。SQL NULLを許すかは個々の入力契約で決める。

入力例とそれに対応するSQLは次のとおり。実際に送るSQLには `@p1` 等が入り、桁列・符号は別引数に残る。サンプルの引用符付き既定値は入力スキーマの生成にも効く。

```json
{"value":"9007199254740993"}
```

```sql
SELECT CAST(/*value*/'0' AS BIGINT) AS value;
```

```json
{"i53":"9007199254740993","i64":"9223372036854775807","amount":"12345678901234567890.123456789012345670"}
```

```sql
SELECT CAST(/*i53*/'0' AS BIGINT) AS i53,
       CAST(/*i64*/'0' AS BIGINT) AS i64,
       CAST(/*amount*/'0' AS DECIMAL(38,18)) AS amount;
```

### 経路別の確認

[計測試験 `TestR06InputPrecision`](../../main_test.go) は、上の3項目を各ハンドラ、スキーマ生成、2Way SQL、`database/sql` に通した。計測用ドライバは固定版の `mssql.Conn.CheckNamedValue` で引数を検査した後、QueryContextのSQL、引数の順番・Go型・値を照合する。DBで結果を計算しないため、この7経路の試験を実SQL Server経由の往復とは数えない。

| 入口 | 最初に精度が決まる処理 | 実測したドライバ引数と、生成入力スキーマの適用 |
| --- | --- | --- |
| HTTP SQL API（JSON本文） | `collectRequestParams` が `map[string]interface{}` に `json.Unmarshal` | 引用符ありは3つともstring、数値は3つとも丸め済みfloat64。SQLから生成したstringスキーマだけでは拒否しない。別ケースの明示的な `ParamCheck` は数値をDB呼出し0回で拒否し、文字列を通した |
| JSON-RPC SQL API | `handleJSONRPCWithSnapshot` が `JSONRPCRequest.Params` のmapにUnmarshal | HTTPと同じ。生成スキーマでの自動拒否なし。APIに設定したCheckは実行可能 |
| 内部SQL API | `executeSQLAPIInExecution` は呼出し元のGoのmapを受け取り、ここでは再デコードしない | 通常のJSONデコード後のmapはHTTPと同じ。対照としてGo側で組み立てたint64最大値・2⁵³+1・十進文字列は型・値が正確なまま届いた。直接この関数を呼ぶとAPIのCheckも自動実行しない |
| JS `nyanRunSQL()` | JS式の評価で数値リテラルがNumberになり、引数オブジェクトの `call.Argument(1).Export()` をGoのmapへ | 文字列は一致。今回の大きな数値リテラルは3つとも丸め済みfloat64で到達。SQLファイルの直接呼出しにAPI用のスキーマ検証・Checkはない |
| JS `nyanCallMe()` | JS式の評価後 `call.Argument(0).Export()`。対象APIの呼出しがmapを複製 | 今回の3値はnyanRunSQLと同じ。対象APIのCheckは利用可能。呼出し元ですでにNumberになった桁は戻らない |
| MCP HTTP | `handleMCPToolCall` が `tools/call.params.arguments` をmapにUnmarshal。次に入力スキーマを検証 | stringスキーマでは文字列一致、数値はDB呼出し0回で入力エラー。既定値を数値にした別SQLで数値スキーマに変更すると、同じ数値が丸め済みfloat64で到達 |
| MCP stdio | `handleMCPStdioMessage` が同じargumentsをmapにUnmarshalし、`executeMCPToolForStdio` で入力スキーマを検証 | HTTPトランスポートと同じ3条件を別に確認。外側のRPC IDの取扱いは業務引数の数値精度を保証しない |

数値スキーマの対照では `/*i53*/0`、`/*i64*/0`、`/*amount*/0.1` を使った。いずれのSQLも展開後は同じ3つのCAST。JS経路は各値をスクリプトのリテラルとして評価した。HTTPの単一クエリ・フォーム値に素の十進桁列を入れた場合は文字列のまま（コード確認）。配列・JSONオブジェクト風のフォーム値には別の解析がある。

| 入力した桁列 | JSON文字列／JS文字列で届いた値 | JSON数値／JS数値で届いたbinary64の正確な整数値 |
| --- | --- | --- |
| `9007199254740993` | `"9007199254740993"` | `9007199254740992` |
| `9223372036854775807` | `"9223372036854775807"` | `9223372036854775808`（BIGINTの上限外） |
| `12345678901234567890.123456789012345670` | `"12345678901234567890.123456789012345670"` | `12345678901234567168`（小数部も喪失） |

**現在できる検証と不足。** MCPでは `/*value*/'0'` から生成する `type: "string"` で数値を拒否できる。通常の必須プレースホルダーではキーも必須となり、このスキーマはnullも拒否する。NULL許容や精度・書式を宣言するなら対象APIの明示スキーマを用意する。HTTP・JSON-RPC・内部APIディスパッチなどでは、`Check`（`ParamCheck` 指定が優先）の実行コードで `typeof nyanAllParams.value === "string"` を確かめ、桁の書式・範囲を検査して初めて強制できる。静的な `nyanInputSchema` を置くだけではCheckの実行時判定の代わりにならない。

直接の `nyanRunSQL` は呼出し側のJSで検証できるが、個別のCheckの未設定や内部直呼びまで含めた製品保証には追加変更が要る。推奨は**まずAPI単位で文字列契約を明記**し、全入口で強制する要件が採択された場合だけ、対象SQLと精密数値パラメータを明示登録し、共通バインド前に非文字列・範囲外を拒否すること。SQLのCASTから全パラメータ型を推論しない。既存4DBのデコーダ、UseNumber、JS Numberの意味は変更しない。検証に到達した時点での丸め済み数値を文字列に直して受理しない。

### その他の入力についての推奨案

- TINYINT・SMALLINT・INTは範囲内のJSON整数、FLOAT・REALは有限のJSON数値、BITはJSON真偽値。文字型はJSON文字列を使う。日本語・補助平面文字にはNVARCHAR/NCHARを選び、固定長の空白はDB側の型に従う。SQL NULLを許す入力ではJSONの `null` を使い、`""` や文字列 `"null"` で代用しない。
- 日付と時刻は上の型別書式の文字列を別引数に渡し明示CASTする。DATEとTIMEはそれぞれ日付・時刻だけ。DATETIME2などのオフセットなし日時にゾーンを付けない。DATETIMEOFFSETだけは分単位オフセットを要求する。ゼロの入力は `Z` も `+00:00` に正規化して受ける案とし、出力は後者に固定する。保存時の丸めを望まないAPIは入力桁数をCheckで制限する。汎用の日付パーサによるUTC変換は行わない。
- GUIDはハイフン位置が正しい36文字の16進文字列で大小を受け、検査後 `CAST(/*id*/'00000000-0000-0000-0000-000000000000' AS UNIQUEIDENTIFIER)` する。バイナリの公開入力は出力と同じ標準Base64を推奨する。例の `"AP+A"` は3バイト `00ff80`、`""` は0バイト、`null` はSQL NULL。SQLでそのまま文字列をVARBINARYへCASTしてもBase64復号にはならない。型付きバイナリ入力を製品で提供する場合に限り、対象引数を明示し長さ制限とBase64検証・復号後に `[]byte` をバインドする。これは後続判断であり、今回の製品に暗黙の復号はない。

## 既存4DBの回帰基準と静的スキーマ

[`TestR06ExistingDBJSON`](../../main_test.go) はMySQL・PostgreSQL・SQLite・DuckDBの各 `dbType` で同じ計測行を実際の `RowsToJSON` に通す。既存のバイト列に限る推定は、先頭が `{` または `[`、あるいは列全体が `null` に等しく、かつ有効なJSONの場合だけ働く。製品変更後も次の値・型を保つ。

| Scan値の例 | 現行4DBで要求するJSON値 |
| --- | --- |
| バイト列の `{"a":1}`、`[1]`、`null` | オブジェクト、配列、JSON null |
| 通常のバイト列 `ab`、`{broken`、先頭空白付き ` [1]`、`0`、`false` | それぞれ元の文字列。先頭空白を除去しない |
| 空バイト列、無効なUTF-8の1バイト `ff` | `""`、`"�"`（従来のJSONエンコード結果） |
| Goのstringで `{"a":1}`、`[1]`、`null` | いずれもJSON文字列。パースしない |
| Goのnil、空文字、整数0、false | `null`、`""`、`0`、`false` |

4製品を揃えた実接続試験ではない。SQL Serverのバイナリ・十進の `[]byte` にこの既存推定を適用すると型の意味を失う。

静的出力は `generateSQLOutputSchemaFromSource` で確実な別名だけを必須キーにし、値のスキーマは `{}`。列不明時は追加プロパティを許す。`TestR06ProposedValuesFitSchema` で明示別名とワイルドカード双方の応答スキーマに、BIGINTや十進の文字列、日時、Base64、GUID、JSONに見える文字列、数値、false、空文字、nullの例を通した。値の提案と矛盾はなく、静的生成にSQL式の型推定を追加する必要はない。これは値の型をスキーマが強制することや、製品変換の実装済みを意味しない。型を公開したいAPIは個別の出力スキーマを明示する。

## 仕様合意後の最小変更と検証

1. 本体の `RowsToJSON` のSQL Server分岐で1結果につき一度だけ `ColumnTypes()` を取得する。列メタデータを検証し、行ごとにSQL Server専用の値変換を呼ぶ。4DBのバイト列推定、共通の行組立・JSON生成、件数・サイズ制限、空結果の外形、APIとJSの返し分けは維持する。出力長はBase64化、エスケープ、時刻の固定桁を含む最終JSONで確認する。MAX宣言長からの大きな先行確保を避ける。
2. 型別表で境界値、scale=0と情報欠落、固定桁、日時の丸め・元オフセット、非対称GUID、空とNULL、Base64の可逆性を試験する。未知型・不正メタデータ・異なるScan型・不正長・結果上限直前と超過を含め、読取りエラーが各経路に伝わり、共有トランザクションで先行書込みがコミットされないことを確認する。
3. R05の経路試験にSQL Serverの型付き行を加える。HTTP・JSON-RPC・内部API・JS・MCP双方で精密文字列を維持し、MCPのtextとstructuredContentで値が一致すること、明示スキーマの検証、0行・通常更新が従来どおりであることを確認する。公開入力は前述の文字列＋CASTを基本とし、強制箇所の拡大・バイナリ入力補助は合意の範囲に限る。
4. 上記の4DB基準と既存の全試験で共通部分を保護する。7経路すべての実SQL Server試験、既存4DBすべての実接続回帰、別エディション・別版・各種照合順序での検証は未実施。R03全体、T09〜T13全体、T01〜T14全体の合格判定は行っていない。

## 今回の自動検証

ソース外の一時コピーで、Go 1.27.4・Xcode 13.3・CGO有効・Go Modules読み取り専用の `go test -count=1 -v ./...` を実行。最上位339件成功、失敗0件、14件スキップ、49.306秒。スキップは従来の旧MCP・別管理資材・VPS設定関係11件と、明示実行のSQL Server試験3件。今回の型観測だけは別に専用DBで成功した。接続試験、R04境界調査、R05実DB試験は再実行していない。

新しい接続不要の試験3件は通常実行と `-race` の両方で成功。`go vet ./...` と `go build -trimpath -o … main.go` も成功し、macOS arm64の実行形式を確認した。対象macOS 12.3とGoオブジェクト13.0の差に関する既存のリンク警告は残る。gofmt、シェル構文、差分の空白、文書のローカルリンクを確認し、観測表54列を実行記録に照合した。製品コード・本体の依存・共通デコーダに変更はない。
