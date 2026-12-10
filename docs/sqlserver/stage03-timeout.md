# 段階03　SQL ServerのSQL実行期限・キャンセル（R03-02）

**SQL実行期限・キャンセル処理を実装・ChatGPTレビュー待ち。** 2026年12月10日、開始時の `feature/sqlserver` と追跡先 `origin/feature/sqlserver` は `8de78aa236175b75a603024fddb16bee98243c20` で一致し、作業ツリーはクリーンだった。[R03-01の受理](stage03-errors.md)と[R06精密入力の確定方針](stage03-types.md#precise-input-contract)を先に `db0c6ac` で記録した。

## 何に期限がかかるか

SQL Server専用の初期設計値は30秒（`sqlServerExecutionTimeout`）。PDF・作成者による秒数の指定ではない。公開設定項目は追加していない。既存の[新規物理接続の期限](stage03-connection.md)はTCPからログイン・Pingまでの30秒。SQL予算内で新規接続が必要なら、SQL側の残り時間と物理接続側の両方が効く。プールが空くまでの既存の待ち時間、HTTPサーバーの読書き・アイドル期限、OAuth・scheduleのJS期限も個別に維持する。

| 経路・所有者 | 変更前 | 変更後 |
| --- | --- | --- |
| HTTP SQL・JSON-RPC SQL | 単一はDBのQuery／Exec、複数はBeginとTx。親要求の取消しと共通のSQL期限がなかった | `r.Context()` から期限を作り、最初の接続取得からQueryContext／ExecContext、Rowsの読取りと解放まで適用。単一は自動コミット。複数はBeginTxから終了まで同一の期限・Tx |
| 内部SQL API・MCP HTTP | 内部の直接SQLは同じDB／Tx経路。MCPの要求contextは本文に届かなかった | MCP HTTPは要求contextをディスパッチへ渡す。独立した呼出しは上と同じ。子APIは親JSの共有Txを使用 |
| 通常JS・`nyanRunSQL`・`nyanCallMe` | scriptは最初のSQLでConnを取得しTxを開始。親JSのcontextと最大30秒のプール空き待ちはあったが、SQL専用の期限はなかった | 最初のSQLでSQL専用contextを作り、親・子・孫、結果読取り、確定に共用。各SQLで時計を戻さない。SQLを一度も使わなければ接続もSQLタイマーも作らない |
| paramCheck・outCheck・Push | 最上位のチェック、Push先は本体と独立し、一部の経路で要求contextが途切れていた | 最上位チェック内の直接SQLは呼出しごとの自動コミット。子のチェックは共有Tx。最上位の本体・前後チェック・Push先の境界は従来どおり。保留したPushは共有Txが成功して接続を返した後に、親要求のもとで独立して実行 |
| MCP stdio・schedule | stdioの通常ツールはHTTP要求を持たない。scheduleにはジョブのJS期限がある場合とない場合があった | HTTPの親がなくてもSQLを使えば同じSQL期限。scheduleの `runtime.timeout=0` でもSQLには適用。stdioに新しいキャンセル通知は追加していない |
| MCP OAuth | 制限付きVMのチェック・本体・出力チェックが各自のJS期限・Txを所有 | SQL Serverでは元のHTTP要求を継承し、各段階のJS期限と最初のSQLからの期限の短い方が効く。許可SQLリスト、能力制限、段階別の確定は維持 |

[本体](../../main.go)の `sqlLifetime` は独立した直接実行または共有実行に属する。単一SQLの読込み・事前解析ではまだSQLタイマーを作らない。複数SQLがBeginTxに進んだ後は、ファイル間の時間も共通予算に含む。SQL期限はJS全体の割込み期限として設定しない。既存4DBでは従来のJS期限・共有Txの親contextを保ち、SQL Server用のタイマーを作らない。

## 取消し・確定・再実行

- 親の期限が短ければそちらを引き継ぎ、途中取消しもSQLへ伝える。期限後の新規SQLを止め、行取得・Close・更新件数・確定時のエラーを確認する。部分行を成功応答に使わない。[R03-01](stage03-errors.md)によるドライバ原文の保護を維持し、内部では `errors.Is` で `context.Canceled` と `context.DeadlineExceeded` を区別できる。親のSQL予算切れを単独の接続障害として報告しない。
- 共有TxはBeginTxのcontextに従って未確定ならロールバックする。例外をJSが捕捉しても失敗は共有実行に残り、保留したPushを送らない。SQLの完了後に同期JSが続く間に期限切れになった場合も確定しない。専有した `sql.Conn` は、その要求の取消しを監視して返却する。正常時は監視を解除し、後続要求や別接続を閉じない。自動コミット済みの変更や完了したCOMMITは戻せない。
- 固定版 `go-mssqldb v1.12.0` の `mssql.go` ではBeginTxのcontextを `transactionCtx` に保存し、Commit・Rollbackの要求と応答処理にも使用する。`token.go` は通常の応答待ちで取消しを検知するとTDS Attentionを送り、応答を読み進めて確認を待つ。確認待ちには別の5秒のcontextを使い、追加応答を読む分岐では新たな5秒を使う。Rollbackの応答読取りでは再度のAttentionを抑止する。確認に失敗した場合のStreamError等は固定ドライバの接続可否判定に従う。
- **30秒は取消しを開始する期限で、応答完了の上限ではない。** 同期的な送受信、取消し確認、資源解放やJSの同期処理には追加の時間がかかり得る。SQLを別goroutineに残して呼出し元だけを成功・終了させる処理は追加していない。COMMIT送信と通信断が競合した場合、アプリケーションだけでは実際の確定結果を断定できない。
- 送信前に使用不能と判明した接続は、ドライバが `driver.ErrBadConn` を返し得る。また送信段階の `checkBadConn(..., true)` は接続不良・再試行設定に応じて `RetryableError` を返す。`error.go` のこの型は `errors.Is(err, driver.ErrBadConn)` に一致するため、DBレベルでは `database/sql` が再試行し得る。送信後の通常の応答処理には `checkBadConn(..., false)` が使われる。製品独自の再送はしない。通常更新のExecと直接OUTPUTのQueryはいずれも書込みになり得る。切断時にサーバーがどこまで処理したかは、固定ドライバの模擬だけでは保証できない。

## 自動試験で確認した範囲

[main_test.go](../../main_test.go)の計測用ドライバで操作・context・SQL呼出し回数を記録した。保存・取消しの判定にはローカル一時SQLiteの別接続を使った。SQLの期限試験ではGo標準の `testing/synctest` で時刻を進め、本番定数を変更せずに検証した。待機には試験側の終了期限も設けた。

| 対象 | 観測結果 |
| --- | --- |
| 正常実行 | SELECT、通常更新、直接OUTPUTが成功。複数SQLと共有JSの先行書込みが期限内に確定。SQLなしJSはタイマー・接続とも未使用 |
| 待ちと行読取り | 上限1のプール待ち、Begin、Query、Exec、直接OUTPUT、1行取得後のNextを個別に停止。期限超過を識別し、部分結果なし。Rowsが閉じられ、同じプールで次の要求が成功 |
| 期限の単位 | 複数SQLの途中で時間を進めてもBeginと2件目の期限は同じ。短い親期限が優先され、事前取消しではドライバ呼出し0回 |
| 要求の途中取消し | HTTP、JSON-RPC、MCP HTTP、最上位の前後チェック、親JSから子・孫API、Pushで、ドライバに到達してから親を取消し。HTTP 500、RPC `-32603`、MCPの `isError=true` など各経路の失敗形式を維持 |
| 共有Tx・並行実行 | JSが孫のSQL例外を捕捉しても書込みは残らず、期限後のSQLと保留Pushは未実行。成功したSQLの後、JS所有者が終了する前に期限が切れてもROLLBACK・接続返却され、同じ上限1のプールで次の要求が成功。上限2の並行試験では短い要求が切れた後も別要求が成功 |
| バックグラウンド・JS例外 | stdio・scheduleにHTTPと独立したSQL期限がある。単独のチェックJSから直接SQL／子APIを呼ぶ場合も、タイムアウトを内部で識別できる |
| 書込みと既存4DB | 通常更新・直接OUTPUTで送信後の応答途絶を模擬すると各1回で失敗。R03-01の既存試験で接続不良時の標準再試行とTx内での非再実行も確認。4つのdbTypeの直接SQL・共有SQLに新しい期限なし |

## 検証結果と残件

Go 1.27.4・Xcode 13.3・macOS arm64・CGO有効・Go Modules読み取り専用。作業ツリー外の隔離コピーで実DB設定を外して実行した。件数は最上位の試験単位。

| 検証 | 結果 |
| --- | --- |
| R03、R04〜R06、接続期限、OAuth・scheduleのJS期限、制限付きVM、共有Tx・Push等の関連試験 | 54件成功、失敗0、明示実行の実DB用4件スキップ（21.163秒） |
| 同じ範囲の競合検出付き試験 | 54件成功、失敗0、同じ4件スキップ（22.808秒）。競合の報告なし |
| 全体の `go test -count=1 -json ./...` | 359件成功、失敗0、15件スキップ（本体49.404秒）。従来の環境・別管理資材等の11件と実DB用4件 |
| `go vet ./...`、gofmt、差分検査、macOS ARM64ビルド | 成功。配布と同じ `main.go` 指定でMach-O arm64を生成。対象macOS 13.0とリンク対象12.3の警告は、変更前の本体と同じ1件 |

実SQL Server、SSH・VPSは使用していない。サーバー側の実際のAttention受信・確認遅延、通信断とCOMMITが競合した場合の保存結果、破損した物理接続の破棄・再接続、実環境での同時実行はT07・T08の残件。既存4DBをすべて揃えた実接続回帰、Windows・Linuxのビルド、T09の精密入出力総合試験、T10〜T13等の未実施項目もこの結果に含めない。R03・R07・段階03・T01〜T14全体の合格判定は行っていない。
