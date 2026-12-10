# 段階03　SQL ServerのSQL実行期限・キャンセル（R03-02）

**R03-02のレビュー指摘対応・ChatGPT再レビュー待ち。** 初回実装 `359aa93` の基本設計は妥当と評価された。[今回の修正前後の検証](#r03-02-review)を下に記す。初回作業は `8de78aa` から開始した。[R03-01の受理](stage03-errors.md)と[R06精密入力の確定方針](stage03-types.md#precise-input-contract)の記録 `db0c6ac` はChatGPTレビュー済み・受理。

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

## 初回実装（359aa93）の検証結果と残件

Go 1.27.4・Xcode 13.3・macOS arm64・CGO有効・Go Modules読み取り専用。作業ツリー外の隔離コピーで実DB設定を外して実行した。件数は最上位の試験単位。

| 検証 | 結果 |
| --- | --- |
| R03、R04〜R06、接続期限、OAuth・scheduleのJS期限、制限付きVM、共有Tx・Push等の関連試験 | 54件成功、失敗0、明示実行の実DB用4件スキップ（21.163秒） |
| 同じ範囲の競合検出付き試験 | 54件成功、失敗0、同じ4件スキップ（22.808秒）。競合の報告なし |
| 全体の `go test -count=1 -json ./...` | 359件成功、失敗0、15件スキップ（本体49.404秒）。従来の環境・別管理資材等の11件と実DB用4件 |
| `go vet ./...`、gofmt、差分検査、macOS ARM64ビルド | 成功。配布と同じ `main.go` 指定でMach-O arm64を生成。対象macOS 13.0とリンク対象12.3の警告は、変更前の本体と同じ1件 |

実SQL Server、SSH・VPSは使用していない。サーバー側の実際のAttention受信・確認遅延、通信断とCOMMITが競合した場合の保存結果、破損した物理接続の破棄・再接続、実環境での同時実行はT07・T08の残件。既存4DBをすべて揃えた実接続回帰、Windows・Linuxのビルド、T09の精密入出力総合試験、T10〜T13等の未実施項目もこの結果に含めない。R03・R07・段階03・T01〜T14全体の合格判定は行っていない。

<a id="r03-02-review"></a>
## 359aa93に対するレビュー指摘

2026年12月10日、開始時の `feature/sqlserver` のHEADと追跡先 `origin/feature/sqlserver` は `359aa93964c961faf78455964b6cae0e3aff8b27` で一致し、作業ツリーに変更はなかった。以下の修正前の欄は、このコミットの製品コードと追加した試験で得た結果である。

### R03-02-01（P1候補）　ROLLBACK応答と物理接続の再利用

親要求を明示的に取り消すと、ROLLBACKの完了応答をまだ送っていない時点で、旧物理接続を別要求が取得できた。固定ドライバを使った模擬通信で確認した。実SQL Serverで障害を観測したという意味ではない。

**固定ソースで確認したこと**

- go-mssqldb v1.12.0 の `mssql.go` では、`BeginTx` のcontextを `transactionCtx` に保存する。`Rollback` は要求を送信し、同じcontextで `simpleProcessResp` を呼ぶ。`token.go` の `noAttn` 分岐は取消し済みなら応答の完了前でもcontextのエラーを返し得る。
- `checkBadConn` は `net.Error` の接続を無効にする。`context.DeadlineExceeded` はこれに該当するが、`context.Canceled` は該当しない。固定ドライバの `IsValid` は `connectionGood` を返す。`mssql_go110.go` の `ResetSession` は、製品の設定では次の要求にリセットを指定する。先行ROLLBACKの完了確認は行わない。
- Go 1.27.4 の `database/sql/sql.go` では `beginDC` が `SessionResetter` と `Validator` の有無を確認する。両方を持つ接続では `Tx.awaitDone` と `Tx.rollback` が取消しだけを理由に一律破棄しない。`DB.putConn` は返却時に `Validator.IsValid` を確認する。専有した `sql.Conn` では、その所有者からプールに返却するときにこの確認が働く。
- 固定ドライバはROLLBACK応答のENVCHANGE処理でトランザクション識別子を更新する。次の応答読取りを始める `startResponseReader` は前の `readDone` を待つが、次の要求は送信側で先に識別子を参照する。従って読取り待ちだけでは、接続を渡す時点の安全性を保証できない。

**製品の変更**

SQL Serverのコネクタで各物理接続とそこから開始するTxを包む。ドライバのRollbackがエラーを返した場合だけ、当該接続の `IsValid` をfalseにする。正常なROLLBACK・COMMITは従来どおりで、他の物理接続やプール全体には作用しない。応答を待つ処理、独自の再送、SQL・Txの戻り値から `ErrBadConn` への変換は追加していない。

`*mssql.Conn` のPing、Prepare／PrepareContext、CheckNamedValue、ResetSessionは委譲する。Begin／BeginTxは同じ接続から得たドライバTxを返却時の判定のために包み、Commitは委譲する。固定版の接続自体はQueryerContext／ExecerContextを実装しない。準備済み文 `*mssql.Stmt` のQueryContext／ExecContextを使う経路は変えていない。SQL Server以外のコネクタには適用しない。

**模擬通信の実測**

`TestR03PhysicalTransactionReuse` はGo 1.27.4の実プール（最大・アイドル各1）、製品コネクタ、固定ドライバ、127.0.0.1のTLS・TDS模擬サーバーを使用した。通常の複数SQLのTxと共有JSのTxそれぞれで、非ゼロの識別子で開始し、先行SELECTを完了した。取消し時はROLLBACK要求を観測し、応答を保留した。新規接続は貸出し前にPingを完了するため、後続SQLを送る前にサーバー側の接続番号を識別できる。

| 終了条件（各2経路） | 修正前の後続要求 | 修正後の後続要求 |
| --- | --- | --- |
| 正常COMMIT | 接続1を再利用、SELECT成功 | 同左 |
| 正常ROLLBACK（応答あり） | 接続1を再利用、SELECT成功 | 同左 |
| 親の明示取消し | 応答保留中に接続1を取得。試験をそこで失敗とし、旧接続への後続SQLは送らなかった | 保留中に接続2でSELECT成功。保留解除後に接続1の終了を観測し、接続2で再度SELECT成功 |
| SQL期限の超過（親は継続） | 応答保留中に接続2でSELECT成功。保留解除後も成功 | 同左 |

共有JSでは、修正後の後続要求は元のJS所有者による明示的な終了処理を待たずに成功した。実通信の期限超過ケースでは、試験側で実行オブジェクトのSQL専用contextに350ミリ秒の期限を与えた。親が生存中にSQL側だけが期限切れになることを確認した。製品の30秒と起算点は既存の仮想時刻試験で検証した。識別子が古いまま送信された事例、旧接続に後続SQLを送った場合の実際の読取り停止、状態更新のデータ競合は観測していない。旧接続の再貸出しを確認したことと、これらの二次的な影響の実証は区別する。

### R03-02-02（P2）　共有JSでBeginTxに失敗した場合

`sqlExecution.begin` は取得済みの専有Connの解放を所有者の終了まで遅らせていた。Go標準の `Conn.closemuRUnlockCondReleaseConn` は `ErrBadConn` 以外の開始エラーでは専有Connを返却しない。修正後はSQL Serverでの開始失敗時にその場でConnを閉じ、失敗を共有実行に記録する。この場合の解放コールバック・監視は登録しない。既に閉じたConnに対するCloseで物理接続が二重解放されることはない。

`TestR03SharedBeginFailure` は計測用ドライバ・プール上限1で、所有者の `close` 前に使用中の接続数と、独立した1秒期限のSELECTを確認した。

| BeginTxの結果 | 修正前のInUse／別要求 | 修正後のInUse／別要求 |
| --- | --- | --- |
| 通常エラー・明示取消し・SQL期限超過 | 各1／SELECTはプール待ちで期限超過 | 各0／SELECT成功 |
| 接続不良（ErrBadConn） | 0／SELECT成功。ただし解放コールバックが残留 | 0／SELECT成功、解放コールバックなし |

修正後は4ケースとも同じ共有実行での再度のSQL・COMMITが失敗し、Beginは1回だけだった。所有者の終了後もInUseは0だった。

### R03-02-03（P3）　トップレベルのチェックのgetter

固定Goja `v0.0.0-20261031103838-cf2ff0ec0b31` の `Exception.Unwrap`（`runtime.go`）はGoErrorに包まれたGoのerrorを対象とする。製品がSQLの取消し用に生成する例外はその形式ではない。従来はVM実行時のエラーでは原因を復元していたが、戻り値をExportする際に初めて実行されるgetterの例外は、そのままラップしていた。

SQL Serverのチェック・スクリプトのExportにも、VM実行時と同じ原因復元を適用した。製品が生成した取消し例外と型付きの割込みだけを内部のcontextエラーに戻す。文字列一致では判定せず、任意のJS例外オブジェクトをログ用のエラーチェーンに加えない。既存4DBは従来のExport例外チェーンを維持する。

| 計測用ドライバでの確認 | 修正前 | 修正後 |
| --- | --- | --- |
| paramCheck／outCheck × getter内のnyanRunSQL／nyanCallMe × 明示取消し／期限超過 | 8ケースともQueryに1回到達し失敗。対応する原因を `errors.Is` で識別できたのは0/8 | 同じ8ケースでQuery各1回、識別8/8。チェック結果は500、部分本文なし |
| HTTPの前後チェックのgetter内で取消し | 従来のエラー応答 | HTTP 500、`success=false`、結果なし |
| 業務例外のメッセージが `context canceled` と一致 | SQL取消しとは別の業務例外 | SQL Server・既存4DBともSQL取消しと判定しない |

### 再レビューに渡す検証結果

Go 1.27.4、Xcode 13.3、macOS arm64、CGO有効、Go Modules読み取り専用。作業ツリー外に開始コミットを展開し、修正前は試験のみ、修正後は製品コードと試験を差し替えた。実DBの設定は渡していない。件数はサブテストを除く。

| 検証 | 結果 |
| --- | --- |
| 修正前の個別試験 | 3指摘に対応する3件で、通常実行・競合検出付きとも期待したアサーションが失敗。競合検出器の報告はなし |
| 修正後の個別試験 | 物理接続・共有Begin失敗・getterの取消し・業務例外の4件を通常と `-race` で各5回実行し、それぞれ延べ20件成功、失敗0 |
| 関連試験（競合検出付き） | 接続、R03〜R06、共有Tx、Push、OAuth、schedule、getter等で88件成功、失敗0、9件スキップ（27.074秒）。競合の報告なし |
| 全体の `go test -count=1 -json ./...` | 363件成功、失敗0、15件スキップ（本体50.696秒）。従来の環境・別管理資材等11件と、明示実行のSQL Server実DB試験4件 |
| 静的検査・ビルド | `go vet ./...`、gofmt、`git diff --check` は問題なし。配布と同じ `main.go` 指定でMach-O arm64を生成。対象macOS 13.0とリンク対象12.3の差による既知の警告1件 |

3指摘に対する製品変更はSQL Serverに限定した。既存4DBのコネクタ・エラー応答・公開仕様は変更していない。実SQL Serverへの接続、SSH・VPS、既存4DB全製品の実接続回帰は実施していない。実SQL Serverでの取消し確認、通信断時の確定結果・回復（T07・T08）、T09等の総合試験は残る。R03-02は再レビュー待ちで、R03・R07・段階03・T01〜T14全体の合格を示すものではない。
