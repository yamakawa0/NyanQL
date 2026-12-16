# 段階03　SQL Serverの型観測・JSON出力契約と製品試験

**MCP試験の適用範囲（追加レビュー）**　R06のMCP入力・出力およびメタデータ異常の当時の計測では、SQLだけのAPIを設定検証を省略してツールの参照先にした。当時のMCP欄は、そのハンドラでの観測値を示す。配布設定では実在するJSを持つAPIを参照し、JSがSQLを呼び、ツールの返却形式を決める。[有効な設定での追試と要求別の証跡](stage03-design.md#r08-loaded-tools)

**R06出力変換はChatGPTレビュー済み・受理。同梱する精密数値入力例の7経路検証と保証範囲の記録（`b806e27`）もChatGPTレビュー済み・受理。段階03のR06は下記の保証範囲で受理済み。** ChatGPTは `4f6121c` の再レビューで[P2-01](#r06-p2-01)の解消を確認し、`699fdb8` の型別JSON出力変換と合わせて今回の出力実装範囲を正式に受理した。[同梱入力例の経路別結果](#r06-precise-input-routes)を末尾に記録する。

<a id="precise-input-contract"></a>
## 精密入力の保証範囲（2026年12月10日確定）

同日、ユーザーから、提案していた入力方針をドキュメント作成者が了承したとの共有があった。段階03のR06製品実装と同梱例の検証（`b729c45`、`699fdb8`、`4f6121c`、`b806e27`）はこの範囲でChatGPTレビュー済み・受理。以降の調査時点の提案・確認事項は履歴として残す。

- BIGINT・DECIMAL・NUMERIC等には十進文字列を渡し、必要に応じてSQL側で明示CASTする。精度を保証するAPIの作成者は既存のparamCheck等で非文字列、書式不正、範囲外、小数桁超過を拒否する。
- MCPは文字列スキーマと対象APIのparamCheckを併用する。`nyanCallMe()` は呼出し先のチェックを利用する。`nyanRunSQL()` の直接呼出しは呼出し元JSが検証し、低水準の内部SQL関数も呼出し側が適切な値を渡す。
- 引用符のないJSON数値は精度保証外。一度丸められた数値を文字列にしても元の桁は回復しない。全入口で一律に強制せず、共通デコーダ・JSの数値処理・既存4DBの入出力を変更しない。CASTからの型推論や精密引数の登録機構も導入しない。

T09の実SQL Serverでの精密入出力総合試験、T10〜T13等の未実施項目は引き続き残る。

## 調査・実装時点の記録

出力変換実装の開始時点で `feature/sqlserver` のHEADと追跡先 `origin/feature/sqlserver` は `b729c45d863a336a2b39d8b380ed9bc45eeee69f` で一致し、作業ツリーはクリーンだった。このコミットの型観測・仕様案・入力精度調査はChatGPTレビュー済み・受理。以下の出力表が製品契約として採用された。この時点では全入口での精密入力の強制は未決であり、R06全体、T09〜T13全体、T01〜T14全体の合格判定はしない。

前回の調査開始コミットは `18043e97cdfcdbc8d78985033df5251b7baf9b76`。開発指示書 v1.0（配布PDF）のR06型対応表（p.5）と[12月3日の作成者回答](clarifications-2026-12-03.md)に基づく。先行する[R05の実装とP2修正](stage03-output.md)の受理状態に変更はない。

## 前回調査で専用SQL Serverから得たScan値

**6群54列すべてが期待値と一致。** [列別の実測表](stage03-types-observations.md)に、宣言型、列名、DB型名、推奨Scan型、長さ、精度・scale、NULL可能性と各情報の有無、実際のGo型、値・NULL・照合結果を示す。ソースと各CASTの入力は [本体試験の `TestR06LiveTypes`・`r06TypeGroups`](../../main_test.go) にある。

| 実行条件 | 記録 |
| --- | --- |
| 実行日時・結果 | 2026-12-10 12:11:22 JST（03:11:22 UTC）開始・終了。1回起動、0.35秒、終了コード0 |
| 専用接続 | 既存SSHトンネルの `127.0.0.1:11433`、専用DB `nyanql_sqlserver_test`、専用ログイン `nyanql_probe_login`。TLS暗号化、既存CAでの証明書検証。パスワードは端末で非表示入力し子プロセスにのみ渡した |
| 製品版・環境 | `SERVERPROPERTY` による `17.0.5065.9`、`Standard Developer Edition (64-bit)`。クライアントはmacOS 26.6 arm64、Go 1.27.4、go-mssqldb v1.12.0、Xcode 13.3、CGO有効 |
| SQLと期限 | 接続開始・Pingに30秒、取得と調査には合計50秒、各型群に8秒、試験プロセスに90秒の上限。1本の物理接続でDB名・ログイン・版を照合し、整数11列、十進数8列、近似数と真偽5列、文字列13列、日時12列、バイナリとGUID 5列の順に各1回SELECT。追加行・追加結果・読取り終了も検査 |
| 入力と記録 | 列ごとに `CAST(@pN AS 型) AS [列名]`。精密数値を含む通常値はGoの文字列引数、SQL NULLと所定のバイナリ定数のみSQLリテラル。UNION・書込み・一時表・権限変更は使用しなかった。整数・十進数の診断は文字列、バイト列はコピー後の長さと16進、浮動小数点は64ビットのビット列も記録 |

開始コミットに観測試験を追加した時点の `main_test.go` のSHA-256は `df171a1805db42ca1f3672a63ed8eba5b82c5b3a46aba4d8bdabd93927729c2a`。調査コミットではその末尾に接続不要の試験・ヘルパーを追記した。実行バイナリのSHA-256は `164e927588022cb8c84a90cff9b32e0f6863d5696f1e41abd7be498169036169`、ビルド情報は `231431cf2b70bdeef29b54575e8f36022d5c92269b5afdb08898471f565cde7b`。実行に使用したマニフェストとの一致を確認した。再現時は[接続試験のビルド手順](stage03-connection.md)で新しい作業ツリー外ディレクトリに試験バイナリとマニフェストを作り、最後のコマンドを `/bin/bash tools/sqlserver-connection/run.sh "$out" types` とする。`run.*` の中に時刻・版・終了状態・列別の照合記録ができる。CA、秘密、生ログ、バイナリはGitの対象外。

[段階02の実測](stage02-results.md)から引き継ぐのは、BIGINTの最小・最大（符号付き64ビット整数）、DECIMAL(38,18)の正の38桁と末尾0、DATETIMEOFFSET(7)の `+09:00` と小数秒7桁、非対称な既知GUID、先頭0を含むVARBINARY `00ff80`。今回はこれらの試験を再実行していない。

### 実測から区別できたこと

- TINYINTの両端は0・255、SMALLINTは−32768・32767、INTは−2147483648・2147483647。いずれも非NULLのGo型は `int64`。BIGINT文字列の `9007199254740993` は実サーバーのCAST後も一致した。
- NUMERIC宣言もDB型名は `DECIMAL`。DECIMAL／NUMERICではprecision・scaleを取得でき、負数と末尾0、scale=0の整数、ゼロとNULLを区別できた。MONEY／SMALLMONEYの `DecimalSize()` は情報未提供だが、実値のASCII桁列には小数4桁があった。
- REALの `0.1` は `float64(0.10000000149011612)`。FLOAT(53)の `0.1` とはビット列が異なる。BITのfalseとNULL、空文字とNULL、空のVARBINARYとNULL、ゼロGUIDとNULLも区別できた。
- NVARCHARで日本語、補助平面の漢字・絵文字、引用符を保持。CHAR／NCHARでは末尾の補完空白も値の一部だった。MAXはVARCHARで8,001文字、NVARCHARで4,001文字の全文が一致。ドライバが返したMAXの `Length()` は実データ長でも安全なメモリ確保量でもない。非Unicode型の日本語は照合順序・コードページ依存で、別照合順序との比較はしていない。
- DATETIMEの入力 `.005` は `.007`、SMALLDATETIMEの `03:04:30` は `03:05:00`、DATETIME2(0)の `05.8` 秒は `06` 秒、DATETIME2(3)の `.1239` は `.124`。TIME・DATETIME2・DATETIMEOFFSETの `DecimalSize()` は `(0,s,true)`。観測した `s=0,3,7` は有効な桁数。DATETIMEOFFSETの正・負・ゼロの分単位オフセットは、日付と現地時刻とともに保持された。

### 固定ドライバのソースで確認したこと

[値の読取り・列メタデータ](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/types.go)では、DECIMALを符号・整数部のバイト列・scaleから組み立て、MONEY系を4桁にスケーリングする。DATETIMEOFFSETはオフセット分を使って現地時刻と固定ゾーンを構成する。[引数検査](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql_go19.go)と[引数エンコード](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go)では、通常のGo文字列はNVARCHAR、int64は8バイト整数、float64は8バイト浮動小数点になる。既に失った十進の桁を補う処理はない。[UniqueIdentifier.Scan](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/uniqueidentifier.go)は16バイトをコピーし、先頭から4・2・2バイトの各区間を反転する。`String()` は大文字なので、下記の小文字表記には正規化が必要。この説明は現行の接続設定と固定ドライバについてのもの。

## 合意したJSON出力契約

すべての対応型で **SQL NULLはJSONリテラル `null`** とする。以下のGo型は非NULL値。メタデータ欄の `s` はドライバが結果列に公開するscale。「未提供」は `ok=false` の意味。数値の大きさやデータの中身で同一DB型のJSON型を切り替えない。

| SQL Server型 | 実測Go型・主要メタデータ | 製品のJSON型・例 | NULL以外の境界・根拠 |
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

**採用理由。** BIGINTと固定小数を文字列にすることでクライアントと中継JSで精度を維持する。十進数はDB列のscaleを契約とし、入力した余分な表記自体の保存は約束しない。日時はSQL Serverが保存・返却した値の各成分を使い、Goの `RFC3339Nano` 一律変換による末尾0の脱落を避ける。UTCオフセットの出力は `Z` と混在させず `+00:00` に統一する。いずれも具体例は上表のとおり。型ごとの精度・丸めについては[SQL Serverの精度とscale](https://learn.microsoft.com/en-us/sql/t-sql/data-types/precision-scale-and-length-transact-sql)、[DATETIME](https://learn.microsoft.com/en-us/sql/t-sql/data-types/datetime-transact-sql)、[DATETIMEOFFSET](https://learn.microsoft.com/en-us/sql/t-sql/data-types/datetimeoffset-transact-sql)も参照。

**未知型・情報不足の扱い。** 行を出す前に列型と必須メタデータを確認する。DECIMALは有効なp・s（1≦p≦38、0≦s≦p）、TIME系の可変小数秒は0〜7の有効なsを要する。たとえばTIMEでscale未提供なら `"03:04:05"` と推測せず結果全体をエラーにする。一方、MONEYではscale未提供が実測どおりであり、型定義の4桁を使う。長さ・Nullableの未提供だけでは失敗にせず、値のnilを個別に扱う。対応型でも不正な桁列、想定外のGo型、不正なGUID長、非有限数、サイズ超過は既存の結果読取りエラー経路へ渡す。部分成功や値の文字列化で続行しない。型定義・値の変換エラーには原因種別と1始まりの列番号を付ける。例えば、列2でTIMEのscaleが未提供なら、列番号と小数秒精度のエラーを返す。SQL本文・値を応答やログへ出さない。

対象は上表の型。SQL Server 2025のネイティブJSON、sql_variant、空間型、hierarchyid、XML、旧LOB、rowversion、ユーザー定義型などには今回の契約を自動適用しない。ドライバが未対応のDB型名を返した時点で明示エラーとする。利用者が型の意味を決められる場合はSQLで対応型へ明示CASTする。ドライバが基底型しか公開しない型はDB型名だけでは識別できないため、元の型の識別・意味は保証せず、公開された基底型で変換する。SQL解析やカタログ照会は行わない。

## 入力精度と検証の境界

**精密数値を公開するAPIの基本契約。** BIGINT・DECIMAL・NUMERIC・MONEY・SMALLMONEYには符号付きの十進**文字列**を要求する。空文字・空白・桁区切り・指数・先頭のプラスを認めず、整数部を必須とする。例は下記のとおり。小数部は宣言scaleまで、短い場合はDBのCASTで補う（`"1.2"` → DECIMAL(6,3)の出力 `"1.200"`）。過剰な桁や型の範囲外は拒否を推奨する。BIGINTは−9223372036854775808〜9223372036854775807。固定小数は整数部の有効桁数・小数桁数を別々に検査し、MONEY系は固有の上下限も検査する。桁数確認や比較をJavaScript Numberに変換して行わない。SQL NULLを許すかは個々の入力契約で決める。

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

数値入力の丸めは現行コードの診断結果であり、将来も維持すべき製品仕様ではない。[配布README](../../README.md#sqlserver-json)に、文字列を検証するAPIの設定・リクエスト・結果と、直接JSから実行する場合の検証例を掲載した。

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

直接の `nyanRunSQL` は呼出し側のJSで検証できるが、個別のCheckの未設定や内部直呼びまで含めた製品保証には追加変更が要る。調査時の提案は**まずAPI単位で文字列契約を明記**し、全入口で強制する要件が採択された場合だけ、対象SQLと精密数値パラメータを明示登録し、共通バインド前に非文字列・範囲外を拒否すること。SQLのCASTから全パラメータ型を推論しない。既存4DBのデコーダ、UseNumber、JS Numberの意味は変更しない。検証に到達した時点での丸め済み数値を文字列に直して受理しない。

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

静的出力は `generateSQLOutputSchemaFromSource` で確実な別名だけを必須キーにし、値のスキーマは `{}`。列不明時は追加プロパティを許す。`TestR06ProposedValuesFitSchema` で明示別名とワイルドカード双方の応答スキーマに、BIGINTや十進の文字列、日時、Base64、GUID、JSONに見える文字列、数値、false、空文字、nullの例を通した。値の提案と矛盾はなく、静的生成にSQL式の型推定を追加する必要はない。このスキーマは値の型を強制しない。製品による実際の変換は後述の試験で独立に確認する。型を公開したいAPIは個別の出力スキーマを明示する。

## 調査コミット b729c45 の検証記録

ソース外の一時コピーで、Go 1.27.4・Xcode 13.3・CGO有効・Go Modules読み取り専用の `go test -count=1 -v ./...` を実行。最上位339件成功、失敗0件、14件スキップ、49.306秒。スキップは従来の旧MCP・別管理資材・VPS設定関係11件と、明示実行のSQL Server試験3件。今回の型観測だけは別に専用DBで成功した。接続試験、R04境界調査、R05実DB試験は再実行していない。

新しい接続不要の試験3件は通常実行と `-race` の両方で成功。`go vet ./...` と `go build -trimpath -o … main.go` も成功し、macOS arm64の実行形式を確認した。対象macOS 12.3とGoオブジェクト13.0の差に関する既存のリンク警告は残る。gofmt、シェル構文、差分の空白、文書のローカルリンクを確認し、観測表54列を実行記録に照合した。製品コード・本体の依存・共通デコーダに変更はない。

## 製品の型変換とAPI例

[本体のRowsToJSON](../../main.go)がSQL Serverの結果セットの先頭で一度だけ `ColumnTypes()` を取得し、[列ごとの変換処理](../../internal/sqlserverjson/column.go)を行の走査前に選ぶ。SQL本文、宣言元の列・表、Length、Nullable、ScanTypeから型を推測しない。固定小数はドライバのASCII表現の符号・桁・小数点・precision・scaleを検査する。precision=scaleで整数部が0のケースも扱う。MONEY系はDB型名から4桁とする。日時の表示形式は列ごとに決め、受け取った現地成分を使う。SQL NULLの判定はScan値のnilだけで行う。

SQL Serverで変換した値を行マップへ直接格納し、4DBのバイト列推定には渡さない。共通のJSONエンコードでエスケープ後の最終サイズを検査する。Base64は残りサイズから符号化可能な入力長も先に検査する。エラーは既存の結果読取り失敗の経路に伝え、部分行を返さない。共有トランザクションでは捕捉された例外も失敗として扱う。0行応答と通常更新の経路別の外形は[R05](stage03-output.md)のままである。

[同梱SQL](../../sql/sqlserver/precise_values.sql)と[同梱ParamCheck](../../javascript/sqlserver/precise_check.js)は、BIGINTとDECIMAL(38,18)の読み取り専用API例。JSのNumber・parseFloatを介さず、整数の符号・桁数・同じ長さでの辞書順と、固定小数の整数部・小数部の桁数で検査する。`nyanRunSQL` の直接呼出しや内部SQL実行関数を含む全入口への強制は行っていない。共通デコーダ、SQLのCASTからの型推論、精密パラメータの登録機構は変更していない。バイナリ入力の自動復号も対象外。

## 出力実装の試験

[本体の試験](../../main_test.go)の `TestR06JSONValues` は段階02・54列の観測を根拠に、ドライバが返すGo型と列情報を与え、製品の `RowsToJSON` を介したJSONの型・値を照合する。BIGINT両端、38桁十進、precision=scale、TIMEの7桁目、正負・ゼロオフセット、ゼロ時刻・ゼロGUID、非対称GUID、バイナリ復号、空とNULLを含む。`TestR06JSONErrorsAndLimits` は0行とNULLのみの行での未知型・メタデータ不足、2行目の変換失敗時の部分結果破棄、最終JSONサイズと行数上限を確認した。

`TestR06JSONAcrossRoutes` ではHTTP、JSON-RPC、内部SQL API、nyanRunSQL、nyanCallMe、MCP HTTP・stdioの7経路で精密文字列を照合し、MCPのtextとstructuredContentも比較。R05の経路試験を拡張し、変換失敗時のエラー伝播と先行書込みのロールバックを別接続から確認した。nyanRunSQL・nyanCallMeの例外をJSが捕捉した場合も含む。`TestR06PreciseAPIExample` は配布するSQL・JSを読み込み、正負の境界・桁超過・JSON数値・不正書式のHTTP応答とDBに渡る引数を検査した。これらは計測用ドライバを使用する。既存4DBは上記の回帰基準と自動試験により確認し、4製品を揃えた実接続回帰とは扱わない。

**自動試験とビルド。** 2026年12月10日、前回と同じmacOS arm64、Go 1.27.4、Xcode 13.3、CGO有効、Go Modules読み取り専用で実行した。開始コミットの一時コピーへ変更済みソースと配布例を反映した `go test -count=1 -v ./...` は最上位343件成功、失敗0件、15件スキップ（49.668秒）。従来の11件と明示実行のSQL Server試験4件がスキップ対象。このうち新しい製品JSON試験だけを次のとおり別途実行した。R05・R06・引数上限の関連試験は `-race` でも最上位14件成功、失敗0件、明示実DB試験3件スキップ（2.602秒）。`go vet ./...`、gofmt、シェル構文、差分検査、配布と同じ `main.go` 指定のビルドが成功した。成果物はMach-O arm64。Goオブジェクトの対象macOS 13.0とリンク対象12.3の差による従来の警告は残る。

### 代表値の実SQL Server → 製品JSON

| 確認 | 実結果 |
| --- | --- |
| 実行条件 | 2026-12-10 13:33:48 JST（04:33:48 UTC）、0.21秒、終了コード0。バージョン `17.0.5065.9`、Standard Developer Edition (64-bit)、go-mssqldb v1.12.0 |
| 接続とSQL | 既存SSHトンネル、専用DB・ログイン、既存CA・証明書検証を使用。30秒上限の起動後、20秒のcontextで同じ物理接続上のDB名・ログイン・製品版を確認し、代表値のSELECTを1回実行。永続・一時オブジェクトの作成、書込み、権限変更なし |
| 製品出力 | 1行13列のJSON型と値がすべて期待どおり。BIGINT最大値、末尾0のDECIMAL(38,18)、SMALLMONEYの `"0.0100"`、非対称GUIDの小文字表記、BINARYの補完込み `"AP8AAA=="`、空バイナリとNULL、DATEの `"0001-01-01"`、TIMEの `"00:00:00.0000001"`、負・ゼロのオフセット、日時のNULL、JSON風Unicode文字列 |
| 実行物との対応 | `TestR06LiveJSON` のSQL・別引数・期待JSONは[本体試験](../../main_test.go)に収録。試験バイナリSHA-256 `2bde6f088afaab9cec309f94ce29e8a82935f8e8789966904499822a09d7dcc1`、ビルド情報 `280329b504df0af20cac5c84bcde9ffa6ee1ebbbd7f57f17da59fb631100d8b6`。実行時の `main.go` は `3b1afbad88185a9130f7b9bbb01bdbe41ae99a001f8299ddb6547551657e67b6`、`internal/sqlserverjson/column.go` は `fde54211a97540681d6770ae9c4628ec08fc60e732ee98990636a35054fa2f7a`。最終製品ソースおよび当該試験関数の内容との一致を確認した |

再現する場合は[接続試験の準備手順](stage03-connection.md)と同じ環境で作業ツリー外にバイナリとマニフェストを作る。ビルド情報の対象ソースには `internal/sqlserverjson/column.go` と `internal/tsql/result.go` も加える。最後はリポジトリのルートから `/bin/bash tools/sqlserver-connection/run.sh "$out" json` を実行する。パスワードは端末の非表示入力のみ。従来の接続、R04境界、R05実DB、54列の生値観測は再実行していない。代表値の製品変換は上記の1環境での確認であり、7経路すべての実SQL Server試験、既存4DBすべての実接続回帰、他の製品版・配布OSでの検証は未実施。

<a id="r06-p2-01"></a>
## P2-01　独自CLR UDTの列メタデータ取得

修正開始時の `feature/sqlserver` のHEADと追跡先 `origin/feature/sqlserver` は `699fdb83ca6849c19dec8e91868ee79762cbf745` で一致し、作業ツリーはクリーンだった。

**原因。** [Go 1.27.4のdatabase/sql](https://github.com/golang/go/blob/go1.27.4/src/database/sql/sql.go#L3297-L3324)は `Rows.ColumnTypes()` で、結果列ごとにドライバの任意のメタデータ取得メソッドを呼ぶ。製品が列長を参照しなくても、[go-mssqldb v1.12.0のColumnTypeLength](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go#L1012-L1014)から[型別の長さ取得](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/types.go#L1586-L1598)へ進む。ここで独自CLR UDTの型名を含むpanicが発生し得る。行の走査前、かつ `sqlserverjson.Plan` より前なので、0行でも従来の未知型エラーには到達しない。内部SQL APIでは直後の `rows.Close()` が飛び、MCP stdioでは要求ループまでpanicが伝わり得た。

**修正。** [本体](../../main.go)のSQL Server分岐から `sqlServerColumnTypes` を呼び、`rows.ColumnTypes()` の呼び出しだけでpanicを捕捉する。部分メタデータとpanic値を捨てて固定エラーを返し、計画作成や行変換に進まない。通常の `ColumnTypes()` のエラーはそのまま返す。型名・列名・SQL・値を新しいエラーやログへ書き出さない。Rowsの解放、トランザクションの失敗伝播、既存4DBの処理には変更を加えていない。

**対象の区別。** 別名型をドライバが対応する基底型として公開し、列情報を取得できた場合は、その基底型の契約を使う。列情報の取得に成功して未対応の型名が返れば従来の列番号付きエラーになる。今回の独自CLR UDTの事例は列情報の取得自体が失敗するケースであり、CLR UDTの値変換や型の識別を追加したものではない。

| [計測用ドライバによる試験](../../main_test.go) | 結果 |
| --- | --- |
| 修正前の0行・2列 | 製品コードを `699fdb8` のままにして試験を先に追加。1列目の情報を取得した後、2列目の `ColumnTypeLength` で非公開型名を模した文字列を含むpanicを発生させた。`RowsToJSON` の外に伝播し `go test` は終了コード1。実DBにUDTを作成していない |
| 修正後の同じ0行 | 返却JSONはnil、エラーは「SQL Serverの結果列情報を取得できません」のみ。閉じたRowsに対する通常の `ColumnTypes()` エラーも保持 |
| 内部SQL API | 結果本体はnil。失敗時にドライバのRowsが1回閉じられ、プールの使用中接続は0。接続上限1の同じプールで2秒の期限を付けた後続SQL要求が成功した |
| MCP stdio | 同じ `serveMCPStdio` ループで初期化後に同じツールを2回実行。1回目は `result.isError=true`・`Tool execution failed`、2回目は正常な1行を返した。各Rowsは1回ずつ解放され、応答・デバッグレベルのサービスログに試験用の非公開型名は含まれなかった |
| 互換性・共有トランザクション | 通常の対応型・未知型の既存試験と、4DBのバイト列出力試験を実行。4DBではメタデータが失敗し得る計測ドライバでも従来のJSONを返した。R05・R06既存試験で読取りエラーの伝播と、JSで例外を捕捉した場合の先行書込みのロールバックを再確認 |

2026年12月10日、macOS 26.6 arm64・Go 1.27.4・Xcode 13.3・CGO有効・Go Modules読み取り専用で検証。開始コミットの一時コピーに修正後の製品コードと試験を反映した。全体の `go test -count=1 -v ./...` は最上位345件成功、失敗0件、従来と同じ15件スキップ（49.460秒）。スキップは既存の環境・別管理資材に関する11件と、明示実行するSQL Server試験4件。関連するR05・R06試験の `-race` は8件成功、失敗・スキップ0件（2.235秒）。`go vet ./...`、gofmt、`git diff --check`、配布と同じ `main.go` を指定した本体ビルドは成功した。生成物はMach-O arm64。Goオブジェクトの対象macOS 13.0とリンク対象12.3の差による従来の警告は残る。

今回は実SQL Serverを使用していない。CLR UDTの導入・DDL・権限変更は行わず、接続試験、段階02のプローブ、R04境界調査、R05のOUTPUT、R06の54列観測と13列JSON試験も再実行していない。このP2試験の時点では入力保証範囲を作成者に確認中であり、R06全体・T09〜T13全体の合格判定は行わない。

<a id="r06-precise-input-routes"></a>
## 同梱の精密数値入力例を経路別に検証

2026年12月10日、`feature/sqlserver` のHEADと追跡先 `origin/feature/sqlserver` が `4f6121cdc5f78ddc6ec6a0d5912c28dda4424f21` で一致し、作業ツリーがクリーンな状態から開始した。入力の検証には[配布するチェック関数](../../javascript/sqlserver/precise_check.js)と[配布するSQL](../../sql/sqlserver/precise_values.sql)をそのまま使用した。製品、配布例、依存関係に変更はない。

### 計測した入力とドライバ境界

| ケース | id | amount |
| --- | --- | --- |
| 正常な精密文字列 | `"9223372036854775807"` | `"12345678901234567890.123456789012345670"` |
| 数値型 | `9007199254740993`（引用符なし） | `"1.2"` |
| 範囲外文字列 | `"9223372036854775808"` | `"1.2"` |

[本体のGo試験](../../main_test.go)の `TestR06PreciseAPIExample` は既存のHTTP試験を継承した。負側のBIGINT境界、DECIMALの小数19桁、空白、不正な書式等は引き続きここだけで検証する。`TestR06PreciseAPIExampleRoutes` では、他の6経路に上の3ケースを適用した。JSON内の数値は元の桁列でハンドラに渡し、内部ディスパッチとJSには同じJSONから通常のデコードで得たmapを渡した。

正常な全ケースで、展開後のSQLは `SELECT CAST(@p1 AS BIGINT) AS id, CAST(@p2 AS DECIMAL(38,18)) AS amount;`（空白を正規化）。固定ドライバの `CheckNamedValue` を通った別引数2個は順にGoのstringで、桁と末尾0まで入力と一致した。結果は全経路とも、正常例のid・amountと同じ2つの文字列を持つ1行だった。**引数と返却値は独立の照合**である。計測用ドライバは入力を計算に使わず、BIGINTの最大値とDECIMAL(38,18)のASCII桁列を固定行として返す。確認できたのはバインド、製品の型変換、各応答への中継であり、今回SQL ServerがCASTした結果ではない。

### 経路ごとの結果と保証範囲

表の「チェック拒否本文」は `{"success":false,"status":400,"error":"id または amount の書式・範囲が不正です"}`。呼出し回数は対象SQLのQueryを **正常／数値型／範囲外文字列** の順に表す。Execは全経路・全ケースで0回。数値型を丸めた後に文字列化して通過したケースはない。

| 実行経路 | 検証箇所 | 正常な精密文字列 | 数値型 | 範囲外文字列 | Query回数 | 本体が行うこと | API・JS作成者が行うこと |
| --- | --- | --- | --- | --- | --- | --- | --- |
| HTTP SQL API | 対象APIの `paramCheck` | HTTP 200、`result` に1行 | HTTP 400、チェック拒否本文 | HTTP 400、同じ拒否本文 | 1／0／0 | 設定されたチェックをSQLの前に実行し、拒否時はその応答を返す | 対象APIにチェックを設定し文字列・範囲・小数桁を検査する |
| JSON-RPC SQL API | メソッドに対応するAPIの `paramCheck` | 成功応答の `result.result` に1行 | `-32602 Invalid params`、`error.data.checkResult` に拒否本文 | 同じコード、同じ拒否本文 | 1／0／0 | チェックの拒否を対応する要求IDのRPCエラーで返す | メソッドのAPIにチェックを設定する |
| 内部APIディスパッチ | `executeAPIWithSnapshot` から `executeAPIInExecution` が対象APIのチェックを実行 | `CheckRejected=false`、Status 200、本文に1行 | `CheckRejected=true`、Status 400、拒否本文 | 同じ拒否フラグ・ステータス・本文 | 1／0／0 | API定義を解決し、チェックの拒否を実行結果として返す | チェックを設定したAPIをディスパッチ経由で呼ぶ |
| `nyanCallMe()` | 呼び先APIの `paramCheck` | JSの戻り値の `result` に1行 | 例外を投げずチェック拒否本文をオブジェクトで返す | 同じ拒否オブジェクト | 1／0／0 | 呼び先APIのチェック結果をJSに返す | 呼び先にチェックを設定し、呼出し元は `success` を確認する |
| MCP HTTP | SQLから生成した文字列スキーマ、次に対象APIの `paramCheck` | text内のJSONとstructuredContentの双方に同じ1行 | スキーマによるツールエラー | スキーマ適合後、チェック拒否のツールエラー | 1／0／0 | 引数のスキーマ検証とAPIディスパッチを行い、ツールの結果として返す | 文字列を許すスキーマを用意し、対象APIに範囲・桁数のチェックを設定する |
| MCP stdio | 初期化済みの `tools/call` ハンドラでスキーマ検証、次に対象APIの `paramCheck` | text内のJSONとstructuredContentの双方に同じ1行 | スキーマによるツールエラー | スキーマ適合後、チェック拒否のツールエラー | 1／0／0 | stdioの要求IDに対応するツール結果を返す | HTTPと同じスキーマと対象APIのチェックを用意する |
| `nyanRunSQL()` 直接呼出し | 呼出し元JSが `validPreciseValues` を明示実行 | JSの戻り値は1行の配列 | 呼出し元の `Error("精密数値の入力が不正です")` | 同じJS例外 | 1／0／0 | JSがSQL呼出しに到達した場合にバインド・実行する。対象APIのチェックは自動適用しない | **呼出し元JSに検証を実装した場合の保証**。同梱関数で判定し、失敗ならSQLの前で止める |

MCPでは、解決したスキーマの生成元がSQLで、`id` と `amount` がともにstringであることを照合した。数値型のケースは `isError=true`、textが `Tool arguments did not match the input schema` で、structuredContentはない。範囲外文字列は同じスキーマを通過し、`isError=true` のtext内のJSONとstructuredContentが両方ともチェック拒否本文に一致した。いずれもJSON-RPCプロトコルエラーではない。MCP HTTPの外側は3ケースともHTTP 200だった。

直接のJS試験は[配布READMEの例](../../README.md#sqlserver-json)に従い、同梱JSの関数宣言だけを読み出して呼出し元にコピーした。API用の末尾の判定式は実行していない。別の検証ロジックを試験用に書き直していない。

### 実測の範囲と当時の確認事項

上表は計測用ドライバと製品ハンドラを通した試験結果。HTTPはインメモリ要求、MCP stdioは初期化済み状態のメッセージ処理を使った。[本体ソース](../../main.go)で確認した処理順は、ディスパッチがAPI定義からチェックを選び、その成功後に内部SQL実行へ進むこと、直接の `executeSQLAPIInExecution` にはチェックを選ぶ処理がないこと。`TestR06InputPrecision` はこの低水準関数へ渡した型・値を測る既存の診断試験で、今回のディスパッチ試験とは対象が異なる。同じ診断試験で観測した数値の丸めを、将来維持する製品契約にはしない。

既存機能で保証できるのは、チェックを設定した個々のAPI、または検証を明示したJSでの拒否と桁の保持まで。**未設定のAPIや直接呼出しを含めて製品全体で強制するか、どの型・入口を保証するかは当時の確認事項**だった。その保証を採る場合は、識別する対象と検証箇所を決めて製品変更が必要になる。今回、新しい入力制御は導入していない。新たな製品不具合は見つからなかった。R06全体およびT09〜T13全体は合格扱いにしない。

**試験結果。** macOS arm64、Go 1.27.4、Xcode 13.3、CGO有効、Go Modules読み取り専用で、開始コミットの一時コピーに最終版の `main_test.go` を反映した。追加・関連試験は最上位5件成功（1.166秒）、入力診断・出力中継・同梱例の `-race` は4件成功（2.161秒）。全体の `go test -count=1 -v ./...` は346件成功、失敗0件、従来どおり15件スキップ（49.128秒）。スキップは環境・別管理資材に関する11件と明示実行のSQL Server試験4件。gofmtと `git diff --check` も確認した。試験バイナリのリンク時には従来の対象macOSバージョン差の警告が出た。

今回の変更は試験と進捗文書のみ。製品バイナリの再ビルド、SQL Serverへの接続、SSHトンネルの利用、パスワード入力、VPSの変更、過去の実DB試験の再実行は行っていない。
