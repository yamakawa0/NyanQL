# 段階04 T07　トランザクション

**固定候補のT07実DB試験は2回。初回は観測側の照合で失敗し、再試験ではB・Cの14要求と前後28観測が期待どおりに完了した。T07全体は単体試験・実DB試験のChatGPT総合レビュー待ち。** T07-P2-01と試験準備、読み取り専用checkの結果と初回失敗の追加調査は受理済み。[実DB初回](#t07-live-01) ／ [追加調査とcheck](#t07-check-01) ／ [実DB再試験](#t07-live-02)

初回準備の開始時のブランチは `feature/sqlserver`。HEAD・追跡先・リモート先端は `3723a44d02fce64a68010950b8e9cfaef7208c5b` で一致し、作業ツリーはクリーンだった。リポジトリの規約ファイルは `agent.md`。今回の指示に従い、T06資材一覧が参照する `main_test.go` を保全し、追加Go試験を `stage04_t07_test.go` に置いた。

開発指示書v1.0のR07・T07、8.2の専用DB・専用ログイン・合成データの条件、第9章の「2件目のNOT NULL違反で先行書込みも取り消す」試験例を適用した。更新件数の扱いは12月3日の作成者回答に従う。2つのINSERTの成否、トランザクションの境界、別接続が見る確定状態を照合する。[作成者回答](clarifications-2026-12-03.md) ／ [段階04計画](stage04-test-plan.md) ／ [T06の総合レビュー](stage04-t06.md#t06-accepted)

## 経路とトランザクションの管理主体

| 経路 | 入口と管理主体 | 今回と後日の確認範囲 |
| --- | --- | --- |
| A　SQL APIの直接実行 | 固定設定の `pair` にSQLを2ファイル登録。HTTPの `handleRequestWithSnapshot` は複数ファイルを検出して自らBegin、最後にCommit、途中失敗ではRollbackする。内部APIの `executeSQLAPIInExecution` も `execution == nil && len(sqlFiles) > 1` のとき自身でTxを開始する | 実設定をロードし、HTTPハンドラを `httptest.NewRecorder` で5要求、別に `callNyanAPIInExecution(..., nil)` で5要求計測。ポートは不要。段階03の実DB証跡は内部APIの直接実行を補う |
| B　JS → nyanCallMe → 複数SQL API | MCPツール `transaction` のJSが `pair` を呼ぶ。子APIは親の `sqlExecution` を引き継ぐ。1件目のExecで共有Txを開始し、子から戻った後に親JSが確定する | 同一の設定・JS・SQLでGo計測、固定候補のSQLite予行を実施。実DB再試験でも同じstdio入口で確認 |
| C　JS → nyanRunSQL × 2 | 1回のJS内で2ファイルを順に実行。初回Execで接続を専有し、共有Txを遅延開始する。例外を伝播するケースと、JS内で捕捉して成功値を返そうとするケースを用意 | Bと同じ。各Execの件数、JSの到達点、失敗後の確定行を照合 |

B・Cともに `sqlExecution.fail` が最初の失敗を保持する。JSが例外を捕捉しても所有者の `commit` は保持した失敗を返し、`close` がRollbackと接続返却を行う。固定候補のMCP設定検証ではツールの参照先にJSが必要で、通常JSのnyanCallMeは親の共有Txを渡す。このstdio試験でAの固定候補実測は得られない。Aは上記のGoハンドラ・内部API計測と段階03の独立観測を組み合わせる。固定候補のHTTP入口そのものは未確認で、公開経路を扱うT12の際に対象範囲を確認する。[固定製品と同じ実装](../../main.go) ／ [T07のGo計測](../../stage04_t07_test.go) ／ [実設定](../../tools/sqlserver-t07/api.json)

## ケースと固定期待値

両ファイルは同じ実行固有表へのINSERT。1件目はキー・値を別引数で挿入し、2件目は値に `NULLIF` を適用する。NOT NULLケースも通常の文字列を渡し、SQLを実行した時点でNULLになる。主キー違反では同一Txの1件目と同じキーを2件目に指定する。手動Tx文や補償DELETEは使用しない。[1件目のSQL](../../tools/sqlserver-t07/sql/first.sql) ／ [2件目のSQL](../../tools/sqlserver-t07/sql/second.sql) ／ [固定入力JS](../../tools/sqlserver-t07/cases.js) ／ [固定期待値](../../tools/sqlserver-t07/expected.json)

表のキーに経路の接頭辞を付ける（例：Bの `1a` は `b1a`）。1件目の値は `first-N`、2件目は `second-N`。Nは順番1〜7。Aの2通りの計測はそれぞれ別の接頭辞で順1〜5を実行し、B・Cは順1〜7を連続して実行する。各要求の送信前・応答後に別接続から表全体のキーと値を固定期待値と比較する。

| 順・ケース | 対応ID | 1件目／2件目のキーと条件 | 期待応答と確定状態 | SQLite予行の操作後行数 B／C |
| --- | --- | --- | --- | --- |
| 1 commit | T07-01 | 1a／1b | 正常、指定の2行が増える | 2／10 |
| 2 not_null | T07-02 | 2a／2b。2件目に文字列 `t07-null` | 要求失敗、2a・2bとも0行。順1の行と値を維持 | 2／10 |
| 3 recover_null | T07-05 | 3a／3b | 次の正常要求が2行を保存。失敗キーは不在 | 4／12 |
| 4 duplicate | T07-03 | 4a／4a。異なる値で主キー重複 | 要求失敗、4aは0行。以前の確定行は不変 | 4／12 |
| 5 recover_duplicate | T07-05 | 5a／5b | 次の正常要求が2行を保存。4aは不在 | 6／14 |
| 6 caught | T07-04 | 6a／6a。JSが例外を捕捉し正常値を返そうとする | 要求全体が失敗、6aは0行、部分成功なし | 6／14 |
| 7 recover_caught | T07-05 | 7a／7b | 次の正常要求が2行を保存。6aは不在 | 8／16 |

### 1件目の成功と2件目への到達

- **Go計測**　実SQLiteを包むドライバでSQL Server方言を使用し、各物理接続とBeginに識別子を付ける。各要求でBegin → Exec成功 → RowsAffected(1) → 同じ接続・Txで2件目のExecを各1回確認。正常時はRowsAffected(1) → Commit、違反時はSQLiteのNOT NULLまたはPRIMARY KEYの拡張エラー → Rollbackを照合する。SQL、2つの別引数の型・順序・値、余分なExec・Queryがないこと、処理後のInUse=0と確定行を検査する。
- **固定候補のB**　各成功INSERTに対応する `pair` のDEBUGイベントを、ファイル・件数1・順序まで検査する。失敗ケースでは1件目のイベントに続き、JSが例外の型・全文で照合した経路B・DB種別・期待制約の識別値を要求する。JSは例外本文を出力せず再送出する。これにより1件目の実行前や2件目のファイル読込み時の失敗も除外できる。`caught` だけは外側のcatchで捕捉し、正常値を返そうとしたことを固定識別値で確認する。
- **固定候補のC**　1件目の直接戻り値が `rowsAffected === 1` の時だけ `first-one` を記録し、2件目の呼出し直前に `enter-second` を記録する。2件目の呼出しが投げた例外をJSで分類して再送出し、経路C・DB種別・期待制約の識別値を要求する。`caught` では捕捉識別値も必須。正常時のMCP結果には各件数1を要求する。呼出し直前の識別値はDB受信回数の実測ではない。
- **共通判定**　同じ製品プロセスで各失敗直後の回復を照合する。固定MCP共通エラーは真偽値trueの `isError`、所定のtextブロック1個の完全一致を要求する。正常時はtextとstructuredContentのJSON型・値を照合する。進捗、応答、確定行のいずれかが違えば停止する。実DB用JSは固定製品が公開した代表番号だけを照合する。DB内部のTx ID、DB側の実行回数、ドライバの詳細エラー列は観測対象外。[実行器と判定処理](../../tools/sqlserver-t07/t07.py)

## 段階03の証跡を利用する範囲

`ae593bf8a8568a6c186c079aa884dfe870e201aa` の `TestR07LiveTransaction` で、複数SQLの直接実行と共有JSの正常各1件・重複各1件・共有JS捕捉1件が受理された。観測SPID 59、製品SPID 60、10回のINSERTで同一セッション内の引数を照合。異常では1件目成功・2件目で主キー違反2627・先行書込み0行、確定済み正常4行の維持、接続返却とDROPを確認している。[段階03実DBの5ケース](stage03-transaction.md#r07-live-results)

固定製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` までの差分を `git diff ae593bf efb9386 -- main.go internal go.mod go.sum` で確認した。Tx所有・開始・失敗保持・Commit／Rollback・接続解放と両JS呼出しに差分はない。SQLに関わる変更は2Wayプレースホルダ判定の共通化とテンプレートの出力スキーマ解析にあり、今回使うSQLの変換・引数・実行回数は固定製品のGo計測で再確認した。go.mod・go.sumに差分はなく、両バイナリはmacOS ARM64、CGO有効、Go 1.27.4、go-mssqldb v1.12.0。段階03は試験バイナリ、段階04は固定ZIPの製品であり、Bの入れ子の複数SQL、2件目のNOT NULL、各違反直後の新要求、配布物と実DBでのMCP応答・独立観測は新たな確認範囲とする。

## 初回準備コミット57a8690でのMac単体試験・オフライン検証

2026年12月20日、macOS 26.6 ARM64、Go 1.27.4、go-mssqldb v1.12.0、Python 3.12.14（観測側SQLite 3.53.1）。固定候補は `sqlserver-test-efb9386`。DBへの追加接続は行わず、予行は作業用SQLiteと独立した観測接続を使用した。

| 検証 | 実測・判定 |
| --- | --- |
| Go計測 | AのHTTP／共有実行なし各5件、B・C各7件、合計24要求が通常・raceとも成功。各実行でBegin 24、Exec 48、RowsAffected 38、Commit 14、Rollback 10。先行INSERT成功、2件目の制約種別、独立接続での前後48観測、再送なし・接続解放を確認 |
| 関連Go回帰 | T04〜T07、R05の実行経路・読取り失敗、R07の計画・番号、共有Txの捕捉・入れ子・接続返却を含む本体13試験とT05観測器の所有試験が通常・raceで成功。初回は既存R03の模擬TDSがサンドボックスのループバックbind制限で両方失敗。ループバックが使用できる環境で同じ選択を再実行して成功。リンク時のmacOS対象版13.0／12.3警告は従来どおり |
| 観測器 | T07観測器を保存済みGo・依存でオフラインビルド。最終ソースでの一時バイナリのSHA-256は `a1d421f958f188a301fe6cae5f518764f220649827636da9cc37ed98b1024a51`。後日の実行器はその実行時のハッシュを別途保存する。T05の合成ドライバ試験を一時コピーし、表名・操作対象をT07に合わせ、所有表削除、既存同名、ID差替え、作成確定不明、削除後残存の5条件を通常・raceで照合 |
| Python | T07の9試験と既存T03／T04／T05／T06の6／4／24／15試験が成功。最初のSQLに届かないエラー、先行行または両行の残存、捕捉後の誤成功、対象外行変更、回復失敗、二重実行の進捗、送信不明、通信断、時間切れ、観測・所有・後始末失敗、秘密混入を検出。後続停止・再送禁止・元の失敗理由と診断の分離を確認 |
| 固定候補のSQLite予行 | 下記3回とも終了0。同じPIDでB→Cの計14要求、正常8応答（直後の回復6件を含む）、想定共通エラー6応答、前後28観測が期待どおり。最終16行の全キーと値、秘密情報検査、EOF・終了0・強制終了なし・回収、所有表と作業資材の削除を確認 |
| 静的検査 | go vet、gofmt、Python・JS構文、資材のSHA-256、文書リンク、差分を確認。Mac用コマンドはBash・Zshで構文を確認し、実行部を模擬して各4条件（終了0／異常終了／不正長／コミット不一致）の終了表示を照合した。SQLiteはSQL ServerのSPID、TLS、グローバル一時表、サーバーエラー番号の実測を含まない |

| SQLite予行の実行順（JST） | 製品PID | 保管した原本・SHA-256 |
| --- | --- | --- |
| 1　23:37:18.329〜23:37:18.551 | 76311 | `t07-offline-0zyosww2/result.json` ／ `3f4a625d3cdd8527a169fce15cff6b2d69134971b95673c7bc6ed977fa77b861` |
| 2　23:38:45.615〜23:38:45.771 | 76599 | `t07-offline-ie2ny4pu/result.json` ／ `97d9770131658da9b74109585f8d88b4354f4e965c49ee6834cd579720076ae8` |
| 3　23:45:26.441〜23:45:26.697 | 77122 | `t07-offline-0hwh6235/result.json` ／ `d87adb93ec16d8a99661485f859a68e56bdc1e7d5b5fb284d155d92a945d1d41` |

初回予行後に、Bの2件目に対するExec失敗の識別と、失敗キーの存在／不存在を原本で確認できるよう判定を強化した。2回目はこの強化後、3回目は進捗の出所（Bの製品ログ／CのJS識別値）の取り違えも拒否する最終資材で成功。両回ともBの3失敗すべてに `first-one` と `pair-exec-error` が順にあり、B・Cの捕捉時には `caught` が続いた。SQLiteの予行に失敗・中断はなかった。

## T07-P2-01　2件目の制約違反を識別する修正

開始時は `feature/sqlserver` のHEAD・追跡先・リモート先端が `57a869079e45e19f33515092e4a91383267aa072` で一致し、作業ツリーはクリーンだった。ChatGPTはT06の指定環境での合格記録とT06-D01の記録訂正を受理した。T07の経路分担、2件目の失敗と回復、独立観測、表の所有と後始末、過去証跡の利用範囲は妥当と判断した。今回の修正はT07の原因判定を対象とする。

**修正前の再現。** Bは1件目の成功後、APIのExec失敗を示す接頭辞だけを検査した。Cは1件目の成功と2件目の呼出し直前までを検査した。どちらも、共通MCPエラーとロールバック後の行集合が合えば、2件目の失敗原因を取り違えたまま次の書込みへ進んだ。修正前の `cases.js`・`t07.py` に模擬MCP製品と独立SQLite観測接続を組み合わせ、14要求のうち毎回1件だけ原因を差し替えた。

| 差し替えた原因 | 対象 | 修正前 | 修正後 |
| --- | --- | --- | --- |
| デッドロック相当1205 | B・Cの各3件 | 6/6で誤って完了 | 6/6で対象要求にて停止 |
| 期待番号515と2627の入替え | 同上 | 6/6で誤って完了 | 6/6で停止 |
| 代表番号3621のみ | 同上 | 6/6で誤って完了 | 6/6で停止 |
| 代表番号なし | 同上 | 6/6で誤って完了 | 6/6で停止 |
| 2件目のSQLファイル読込み失敗 | Cの3件 | 3/3で誤って完了 | 3/3で停止 |

修正前は27回すべてで14要求・28観測・最終16行まで進んだ。修正後は27回すべてで共通MCP応答を受信しても `cause_match=false`、最初の失敗理由と最上位の理由は「期待する制約違反を確認できない」。後続要求・再送は0回。子プロセスの回収後に操作前と同じ全行が残っていることを別接続で観測し、後始末を確認した。これは合成試験による判定器の再現である。[合成試験](../../tools/sqlserver-t07/test_causes.py) ／ [模擬製品](../../tools/sqlserver-t07/cause_peer.js)

### 固定製品がJSに公開する原因と照合方法

`efb9386` の `sqlDriverError` はSQL Serverドライバの代表番号を取り出し、`sqlServerExecutionError.Error()` は固定文「SQL ServerのSQL実行に失敗しました」に、取得できた番号だけを「（エラー番号515）」等の形式で付ける。`sqlJSException` は通常の実行エラーを接頭辞付きのプリミティブ文字列に変換する。キャンセル・期限超過には専用オブジェクトがある。JSは厳密等価で型と全文を照合し、例外の文字列化や部分一致を行わない。[固定製品と同じ実装](../../main.go) ／ [R03-01の情報保護仕様](stage03-errors.md)

| 経路 | JSで照合する接頭辞（末尾の空白を含む） | 原因を確認する前提 |
| --- | --- | --- |
| B | `failed to execute SQL statement for API pair: ` | `executeSQLAPIInExecution` がExec失敗を包み、nyanCallMeが親の失敗を保持してJSへ伝播。1件目の成功イベントの後に経路Bの原因分類が1回必要 |
| C | `error executing SQL query: ` | `nyanRunSQLHandlerWithExecer` のExec失敗が2件目の呼出しから伝播。1件目の更新件数1、2件目への到達、経路Cの原因分類が順に各1回必要 |

実DB用原本では `not_null` の期待番号は515、`duplicate` と `caught` は2627。SQLite予行では、実行器が一時コピーに今回の所有表名を固定し、接頭辞に続く `NOT NULL constraint failed: <所有表>.label` または `UNIQUE constraint failed: <所有表>.id` の全文と照合する。MCPの引数は経路とケースの2項目。実行器側でもDB種別・経路・期待原因・進捗の個数と順序を検査する。例外本文を出力せず、固定の原因分類だけを記録して元の例外を再送出する。`caught` は外側で捕捉して成功値を返そうとするが、要求全体の共通エラーと先行行の取消しを引き続き要求する。

段階03の `r07Trace.record` はドライバ境界で代表2627、または代表3621かつ `mssql.Error.All` に2627がある場合に主キー違反と識別した。`r07ProductNumber` は製品側の型付き番号または固定文中の番号を取得する。T07の公開JSには詳細列が渡らない。代表3621、番号なし、期待と異なる番号では原因を確認できず停止する。後日の実DBでこの条件に該当したら、取得済みの進捗・確定行と段階03の証跡・下記Go計測を突き合わせる。その回固有の詳細番号を必要とする場合は別途レビューしたドライバ境界の計測が必要となる。[段階03の実測](stage03-transaction.md#r07-live-results) ／ [R07計測コード](../../main_test.go)

### 再検証の結果

| 実施者・対象 | 結果 |
| --- | --- |
| ChatGPTによる初回準備の独立レビュー | Linux x86_64・Python 3.12.16。差分14ファイル、T07／T06／T05／T04／T03／T01の10／28／16／20／19／7資材一致。T07の9試験と既存49試験が成功。実JS・実行器・模擬製品・SQLiteで14要求、28観測、最終16行を確認し、部分確定とJS捕捉後の誤成功を拒否した。Go、Mac候補、実SQL Serverは未実行 |
| Codex・MacのGo計測 | 実SQLiteが起こした2件目の拡張エラーを計測ドライバで記録し、同じ位置で固定ドライバ型の合成515／2627を返した。固定製品の処理と実JSを通したAの各5要求・B/C各7要求が成功。さらにB/Cの捕捉ケースで代表3621・1205・番号なし・515を各1回注入し、実際の重複を示す詳細2627があってもJSは公開された分類だけを出した。計8件とも2件目でRollbackし、既存行を維持。代表515はNOT NULLに分類され、重複を期待するPython側で拒否する。段階04の実SQL Serverが返す代表番号は未観測 |
| Codex・MacのPython回帰 | T07の13試験とT03〜T06の6・4・24・15試験が成功。新しい4試験は両DB種別の正常対照2通り、上記27通り、その他の失敗18通り、DB種別・所有表・列の取り違え16通り。先行SQL失敗、変換失敗、数字を含む無関係な例外、例外オブジェクト、期限超過、取消し、接続不良、秘密入り例外、経路の取り違えを拒否。合成製品は受けた要求とSQL呼出し順を照合し、例外本文をログ・原本・端末に残さないことを検査。既存試験で進捗の欠落・重複・誤順序、部分確定、誤成功も検出 |
| Codex・固定Mac ARM64候補のSQLite予行 | 2026年12月21日 01:32:16.876〜01:32:17.005 JST、PID 79597。原因判定の修正後に1回目を実施し、終了0。14要求中、正常8応答（回復6件を含む）、想定共通エラー6応答。6件とも経路・SQLite制約の照合に成功。独立接続の前後28観測で全キー・値が一致し最終16行。privacy=PASS、EOF・終了0・強制終了なし・回収、所有表の後始末と一時資材削除を確認。`t07-offline-j5ew327x/result.json`、SHA-256 `378a884d897d4410b29cc736a6e478dcf358ed70b72899b889180c983ca18ff8` |

合成回帰のNode.js探索を追加した最終資材で、同日01:34:36.711〜01:34:36.840 JSTに固定候補のSQLite予行を再実施した。PID 80336、終了0、14要求（正常8・想定エラー6）、6件の原因一致、回復6件、28観測、最終16行、秘密情報検査・EOF・回収・後始末の各判定は1回目と一致した。原本は `t07-offline-jc6sqhmv/result.json`、SHA-256 `6d0a178692abc555c0095c53b6192749a439c33a86455b2ef570bb321aee0da3`。今回の予行は成功2回、失敗・中断0回。この準備コミットまでの段階04のT07実DB実行は0回。

GoはT07計32要求を含む関連13試験が通常・raceで成功した。go vet、gofmt、Python・JS構文、文書リンク、T07／T06／T05／T04／T03／T01の資材12／28／16／20／19／7件と固定ZIP・本体を照合した。リンク時には既知のmacOS対象版13.0／12.3の警告が出た。Goの一時キャッシュの一部が消失していたため、Go 1.27.4と既存依存を公式プロキシから別の一時キャッシュに復元した。復元後は go mod verify とT07観測器のオフラインビルドが成功した。再現用の模擬製品では、作業パスにmacOSの別名があるため、製品と同じ設定ファイル基準でSQLファイル名を記録した。Pythonの合成回帰はPATH上のNode.jsで `node:sqlite` が使えるかを検査し、使えない場合はMacのCodex同梱版も検査する（今回はv24.22.3）。固定候補のSQLite予行はNode.jsを使用しない。

## 試験準備のChatGPT再レビュー

ChatGPTは `0c706421e96c918502a85a191e7a10cd4cad5671` の差分10ファイルと先端を確認し、T07-P2-01の修正とT07試験準備を追加修正要求なしで受理した。製品コード・依存・既定設定に変更はなかった。

- Linux x86_64、Python 3.12.16、Node.js v24.24.0で独立検証。T07／T06／T05／T04／T03／T01の12／28／16／20／19／7資材のSHA-256が一致し、T07の13試験と既存49試験がすべて成功した。
- 同じ独立の模擬MCP製品とSQLiteで27通りを再比較した。修正前は27件すべて誤通過。修正後は全件が期待原因未確認として当該要求で止まり、後続停止、再送なし、停止後の確定行維持を確認した。正常対照は14要求・28観測・最終16行が一致した。
- JS例外の正しい形式12件を識別し、不正形式240件をすべて原因未確認に分類した。Mac実行コマンドはBash・Zshとも構文と模擬動作各7条件を確認した。

上記はChatGPT独自の検証結果。MacでのGo計測・固定候補のSQLite予行は前節のCodex記録である。今回のMac実DB試験の実施者はユーザーで、ChatGPTの準備レビューにはMac結果原本の確認、固定候補・Go試験・実SQL Serverの実行は含まれない。

<a id="t07-live-01"></a>

## ユーザー実施のMac実DB初回　観測側の接続先照合で失敗

**実行1回、成功0・失敗1・中断0・結果欠落0。** `$HOME/NyanQL-stage04-efb9386/t07-live-*` の全ディレクトリを調べ、該当は下記1件だった。結果確認開始時の `feature/sqlserver` のHEAD・追跡先・リモート先端は受理コミット `0c706421e96c918502a85a191e7a10cd4cad5671` で一致し、作業ツリーはクリーンだった。

| 実行順・原本 | 実行日時（JST） | 原本と端末の結果 |
| --- | --- | --- |
| 1　`t07-live-qc3zudrz/result.json` | 2026年12月21日 01:52:18.467〜01:52:39.123（全体20.656秒） | `test=T07`、`mode=live`、`status=FAIL`、`phase=観測側の接続先照合`、`reason=環境・通信・観測・後始末`。ユーザー報告 `T07_exit=1` と実行器の失敗時の戻り値が一致 |

### 対象と証跡の同一性

macOS 26.6、arm64。原本の製品コミットは `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補識別値は `sqlserver-test-efb9386`。製品起動前に記録する固定値であり、今回のMCP初期化で得た値はない。観測器についてはビルド時にGo 1.27.4、実行ファイルのビルド情報でgo-mssqldb v1.12.0を照合した後に版とハッシュを保存する。

| 対象 | SHA-256 | 照合範囲 |
| --- | --- | --- |
| 結果原本 | `92c5a803c5149d0f8dbb5a9b9f007d1c5bc663e24251a214a07ca99588b68524` | 保存ファイルから今回算出 |
| 固定ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` | 原本・固定値・現在の保管ファイルが一致 |
| 展開本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` | 同上 |
| T07一覧（12件） | `17cbc4b3561366b44f3ee593c85c29499762997c37968c93a3dc049fd519582c` | 受理値・原本・現在の一覧が一致、各ファイルも一致 |
| T06一覧（28件） | `7ae9a0c2944f4bbdf85da354851d2d128dde219d47370bd0d0c7850d480aaecc` | 原本・現在の一覧・各ファイルを照合 |
| T05一覧（16件） | `81c623b9742a6cb5cd25774ac3e454188e3611ee2044585fa3d67004145d041e` | 同上 |
| T04一覧（20件） | `a58d17b256762da4c5baa6d84ef90f6154813536f76110d8a909d5d704d3c238` | 同上 |
| T03一覧（19件） | `9fbd6c2a20884063974e87bad81476a16596c0615d33b7f2bc7b477d98ccc746` | 同上 |
| T01参照7件の照合元 `bundle.sha256` | `3f8a9dbd9d43d27b09a54c4abe76dfd1a9673f71f8cd5813d09dda1447deeaea` | 現在の一覧値。T03一覧の参照と一致し、T01の参照7ファイルも一致 |
| 一時観測器バイナリ | `7288baa9be97f3f5bb9ec132bf2d6e0bbf149dc8cf12f46858eb1352a5e96a24` | 実行時の記録。一時資材削除済みのため現在のバイナリとの再照合は対象外 |

### 停止位置と原因の切り分け

1. **観測器の起動まで到達。** 実行器は専用CAの読込みと観測器起動後、観測側の `identity` を最初に要求する。原本はこの段階で終了し、照合成功時に保存する `observer_reference_match` と `observer_session` がない。観測器の終了コードは1で回収済み。要求の書込みが子に届いたか、接続が成立したか、照会がSQL Serverに届いたかは記録されていない。[実行器](../../tools/sqlserver-t07/t07.py) ／ [観測器](../../tools/sqlserver-t07/observer/main.go)
2. **接続条件と実測。** 観測器は専用DB・既存専用ログイン、暗号化必須、専用CAと証明書検証有効を設定する。期待するSQL Serverは17.0.5065.9、Standard Developer Edition (64-bit)、互換性170。DB・ログイン・製品情報の一致、TLS接続成功、両SPIDとその相違はいずれも未確認。`encrypt_option` の直接観測はない。製品起動、MCP初期化、ツール一覧、製品側接続先照合にも到達していない。
3. **確定できた失敗理由。** 最初に失敗した親側の処理は観測側の照合で、保存された理由は上記の総称だけ。操作別の `first_failure` はない。観測器はDB接続の確保やセッション初期設定に失敗すると、コマンド応答を返す前に終了1となる。その場合、親はパイプ切断・EOF等を今回と同じ総称に分類し得る。親子間の応答読取り異常も候補となる。一方、観測器が通常どおり照合不一致を `ok=false` で返し親が受け取れば「観測器が拒否・所有未確認」、親の応答期限切れなら「時間上限」と別に記録される。後始末欄の「未確認」は最初の理由を上書きしない。[観測器との通信](../../tools/sqlserver-t05/observe.py) ／ [失敗理由の分類](../../tools/sqlserver-t05/t05.py)
4. **原因未確定。** 観測器の通信開始・初期設定・照合の各到達点は保存されず、標準エラーは親が破棄する。経路の到達性、TLS、認証、セッション初期設定、親子間通信のどこで失敗したかを今回の証跡から特定できない。全体20.656秒には起動準備・入力・終了処理も含まれる。T06で受理済みの観測器とT07の接続初期化・照合コードは同じだが、今回の接続成功の証拠にはならない。製品のトランザクション処理とT07-P2-01の原因判定はこの実行で呼ばれていない。

### B・Cの14要求と確定行

観測側の照合成功が製品起動の前提である。原本は `runs=[]`、`objects={}`。下表の番号は予定順で、全14要求が**未送信・応答なし**。各要求の開始・終了時刻、1件目の成功、2件目の結果、進捗識別値、`cause_match`、操作前後の実測件数、対象キーの存否、既存行の値はいずれも記録なし。予定順に到達していないため、停止した個別ケースはない。

| ケース | B順／C順 | 期待する2件目・応答 | 期待行数 前→後 B／C | 今回の実測 |
| --- | --- | --- | --- | --- |
| commit | 1／8 | 正常、2行確定 | 0→2／8→10 | 両経路とも未送信 |
| not_null | 2／9 | 515に対応する分類、共通エラー、先行行の取消し | 2→2／10→10 | 同上 |
| recover_null | 3／10 | 違反直後の正常応答、2行確定 | 2→4／10→12 | 同上 |
| duplicate | 4／11 | 2627に対応する分類、共通エラー、先行行の取消し | 4→4／12→12 | 同上 |
| recover_duplicate | 5／12 | 違反直後の正常応答、2行確定 | 4→6／12→14 | 同上 |
| caught | 6／13 | 2627に対応する分類とJS捕捉、共通エラー、先行行の取消し | 6→6／14→14 | 同上 |
| recover_caught | 7／14 | 捕捉直後の正常応答、2行確定 | 6→8／14→16 | 同上 |

期待は正常8応答（回復6件を含む）・想定共通エラー6応答。実際の製品応答、操作前後の28観測、停止後の独立行観測はいずれも0件。最終16行の全キー・値、先行行の取消しと既存行の維持は判定不能。515・2627はJSが製品の公開した代表番号を照合するための期待値で、今回はJSの分類もドライバ原文・詳細列も観測されていない。3621の記録もない。Aの直接実行の証跡は段階03の実DBと段階04のGo計測に限る。

### 終了・後始末と次の判断

製品は未起動のためPID・EOF・製品終了コード・強制終了・回収の各欄はない。`observer_exit=1`、`observer_reaped=true`、`cleanup=未確認`、`fixtures_removed=true`。認可・作表要求は未送信で、所有表のobject_id登録、DROP・不存在のDB実測はない。作業ディレクトリの削除は確認済み。`privacy=未確認` は製品の正常終了時に付けるPASSに到達していないことを示す。

追加切り分けでは、当該時刻に既にある接続経路・サーバー側の運用記録に、接続到達やログインの成否が残っていれば、その有無と時刻だけを照合できる。観測器の診断を改善する場合は、接続確保・セッション初期設定・接続先照合・応答通信のどこで停止したかを固定分類で親へ渡し、秘密値やドライバ原文を保存せずに区別する案をChatGPTの判断に付す。今回の作業は原本照合と文書化まで。再実行・追加接続・表操作は行っていない。

<a id="t07-check"></a>

## 初回失敗記録の受理と観測器の診断改善

ChatGPTは `ba45ee0882a0a504d29dc1facc750a73c3f42884` の初回失敗記録と原因調査を追加修正要求なしで受理した。GitHubの文書3件と先端、T07／T06／T05／T04／T03／T01の12／28／16／20／19／7資材の一致、T06・T07観測器の当時の `run()`・`identity()` の文字列一致を確認した。Linuxで旧Remoteの要求・終了処理と失敗分類を使い、下表の8条件を独立検証した。ChatGPTによるMac原本の確認、Go試験や実SQL Server接続の再実行は含まれない。

今回の改善開始時は `feature/sqlserver` のHEAD・追跡先・リモート先端が上記コミットで一致し、作業ツリーはクリーンだった。初回の実測は1回中1回失敗、製品未起動・作表前、14要求未送信、確定行観測0回のまま。新しい診断情報はその原本には存在しない。

### 次回の記録で分かること

旧観測器はDB接続やセッション初期設定で停止すると、親に理由を返す前に終了1となった。親でもパイプやJSONの異常が同じ理由にまとまった。T07専用の改修では、要求・応答に使う標準入出力とは別に、親が作成した匿名の一時ファイルを子に継承する。観測器は固定の段階・状態・原因と起動からの経過マイクロ秒だけを書き、親は回収後に語彙・型・時刻順・サイズを検査する。標準エラーは破棄し、入力値、ドライバ原文、接続情報、DBの実値を診断欄に転記しない。[Go観測器](../../tools/sqlserver-t07/observer/main.go) ／ [原因分類](../../tools/sqlserver-t07/observer/diagnostics.go) ／ [親側の通信と検査](../../tools/sqlserver-t07/remote_t07.py)

| 原本の項目 | 読み方 |
| --- | --- |
| `started`・`ended`、`observer_launch_started` | 前者はビルドや非表示入力待ちを含む全体、後者は親が子を起動し始めた時刻。子のDB接続所要時間は下記の `connect` の開始・終了の差で読む |
| `observer_events` | 子が確認した順に、起動、引数・環境の検証、接続設定生成、sql.Open、接続確保、セッション初期設定、identity受信、照合SQL、比較、応答送信、後始末、接続・プール解放を記録する。通常試験では独立セッションの認可、作表、行観測も記録する。開始記録だけで止まった段階の成否・所要時間は未確定 |
| `observer_first_failure` | 子が通知できた最初の失敗段階・固定原因。専用CA読込み、TCP拒否、ネットワーク、期限、TLS、認証18456、DBアクセス（4060・916）、セッション初期設定、照合SQL、DB・ログイン・版・Edition・互換性・SPIDの不一致等を区別する。親でのCA読込み失敗は子起動前の `phase` と `reason` に残る |
| `observer_first_io_failure` | 親が観測した最初の要求、送信状態、通信上の理由。送信前の子終了は未送信、書込み時の切断は送達不明、書込み完了後のEOF・不正JSON・不正構造・明示拒否・応答待ち期限超過は送信済み。送信済みだけでは子の受信は未確認 |
| `reason`・`observer_cleanup_io`・`observer_cleanup_failure` | 実行器の最初の停止理由と、後始末時に判明した問題を個別に記録する。通信の同期を失った場合は別要求を送らず、EOFと子の回収へ進む。正常時は各必須段階の開始・終了順、後始末応答、子の正常終了も照合する |

接続設定生成やsql.Openの成功は、TCP・TLS・認証成功を示さない。分類にはエラーの型・チェーン、公開番号、固定ドライバの既知のTLSエラー形式を使う。18456でパスワード誤りを特定することはできない。番号を含むだけの任意の文字列、詳細が失われた接続エラーは分類不能のまま扱う。観測器の起動前に終了した場合や診断が壊れていた場合は、親で確認できた送信状態・終了コードと、有効な範囲の記録までを使う。

### Macでのオフライン検証

同じ模擬子に対する旧Remoteと新しいT07 Remoteの実測を示す。親の送信前終了は子の終了を待って再現した。実環境では子と親の順序により、同じ子の早期終了でも親は送信時切断や応答EOFを観測し得る。

| 合成条件 | 修正前 | 修正後 |
| --- | --- | --- |
| 要求受信前に終了1 | 環境・通信・観測・後始末 | 送信前に観測器終了。子に固定診断があれば接続段階・原因も取得 |
| 要求受信後に応答せず終了1 | 同上 | 応答EOF・送信済み |
| 不正JSONを返して終了1 | 同上 | 不正JSON・送信済み |
| ok欠落 | 観測器同期不明 | 応答構造不正 |
| 親の期限超過 | 時間上限 | 応答期限超過 |
| 明示的なok=false | 観測器が拒否・所有未確認 | 観測器が明示的に拒否。子の照合失敗分類を別途保持 |
| reference_match=false | 観測側照合 | 観測側照合不一致 |
| 正常な照合 | 正常 | 正常。後始末・解放・回収まで確認 |

- **Go計測**　合成ドライバで接続・初期設定・照合SQLを計数し、成功と各失敗、照合値ごとの不一致、同一SPID、禁止コマンド、応答送信失敗と解放順を通常・raceで確認した。checkで許すSQLは接続内の初期設定とidentity照会だけ。固定ドライバのコネクタが初回接続で `driver.ErrBadConn` を返す合成条件でも、物理接続試行は1回。書込みSQLは0回。Goの通常・raceで本体のT07・R07・R03・共有トランザクションの関連6試験も成功した。
- **親子通信**　模擬子とPython実行器でcheckの保存先、送受信、期限、診断欠落・余分なフィールド・秘密を含む不正通知の拒否、最初の失敗と後始末失敗の分離、回収を検証した。CA読込み失敗ではパスワード入力も子起動も0回。別に、Go観測器の実処理に合成ドライバを渡してPython親とつなぎ、正常照合とエディション不一致で各26イベントを取得した。初期の試験で、模擬接続とコネクタのCloseの二重計数、模擬端末の非対話判定を訂正した。応答送信時のEPIPEが汎用ネットワーク分類に入ることも検出し、応答パイプ切断に分類して後始末・解放順を再検証した。
- **既存回帰**　T07 Pythonは既存13件＋新規4件、T03〜T06は6／4／24／15件、計66件が成功。T07-P2-01の27通りは各対象要求で停止。固定候補のSQLite予行は今回4回とも終了0。各回B/C合計14要求、正常8応答（回復6件を含む）、想定制約違反6応答、別接続の前後28観測と最終16行のキー・値、秘密情報検査、EOF・回収・後始末が一致した。最終資材での原本は `t07-offline-xzxh0znc/result.json`、2026年12月21日14:06:59.942〜14:07:00.056 JST、PID 2641、SHA-256 `2028bc678383f53f9429f60265ee685dcba42eb960595c0573649f1399da86a1`。先行3回は順に `t07-offline-xrluzw2q`、`t07-offline-3h8hs2vl`、`t07-offline-4yk1mvi_`。
- **資材**　T07一覧は16件、SHA-256 `426efb792824ebc03e9c6878e47e543be69c90ba54bd72cc8e8c6df766a75c39`。既存一覧28／16／20／19件、T01参照7件、固定ZIP・本体、初回失敗原本も照合した。Go 1.27.4、go-mssqldb v1.12.0で観測器をオフラインビルドし、引数なし・接続なしの子から入力検証の停止診断を回収した。この一時ビルドのSHA-256は `f81d1e1ce3b9ff3d57470bec3c62b1856136160880f4b3758cec637b3af16ce5`。後日のcheckではその実行時の値を記録する。go vet、gofmt、Python構文、リンク、差分を確認した。後述の診断コマンドはBash・Zshそれぞれで構文と、実行部を模擬した6条件の終了表示・呼出し回数を検証した。

<a id="t07-check-01"></a>

## 診断改善の受理とユーザー実施のcheck結果

**トンネル再接続後の読み取り専用診断は1回成功。check実施時点のトランザクション実DB試験は実施1回・成功0・失敗1。** 結果確認開始時の `feature/sqlserver` のHEAD、追跡先、リモート先端は `fd13e7799a33be20f049002635838df027da8900` で一致し、作業ツリーはクリーンだった。

### ChatGPTレビューの受理範囲

ChatGPTは `ba45ee0` から `fd13e77` までの変更10ファイルとリモート先端を確認し、観測器の診断改善と読み取り専用checkの準備を修正要求なしで受理した。

- T07／T06／T05／T04／T03／T01の16／28／16／20／19／7件、計106件の参照資材のSHA-256が一致。LinuxでPython回帰66件が成功した。
- 独自検証で、不正な接続先照合応答17件、不正な診断記録・終了状態10件、正常イベントの欠落・重複52件をすべて拒否した。模擬した接続失敗6分類を保持した。
- checkで製品を起動せず、親子双方で表操作を禁止する実装を確認した。Mac用コマンドの模擬検証はBash・Zshで各7条件。ChatGPTはGo試験の再実行、Mac配布候補の起動、実SQL Serverへの接続を行っていない。前節のMac上のオフライン検証はCodex、以下の実環境での調査・診断はユーザーが実施した。

### 実DB初回の追加調査

| ユーザーが調べた対象 | 確認した事実 |
| --- | --- |
| SQL Serverサービス | 調査時は `ActiveState=active`、`SubState=running`、`NRestarts=0`。稼働状態に入った日時は2026年12月18日 06:03:37 JST |
| SQL Serverエラーログ | 指定時間帯について7件を調べ、検索条件に一致した行は0件 |
| SSHトンネルとMacの待受け | T06からT07初回まで同じトンネルを再接続せず使用していた。後日の確認で、接続リセットと送信切断を経てトンネルが終了していた。その確認時点でMacに対象ポートのTCP待受けは見つからなかった |

**ChatGPTの評価ではSSHトンネル切断が初回失敗の最有力原因。** 接続経路が失われていた事後の観測は、初回が観測側の接続先照合で止まったことと整合する。ただし切断時刻は不明で、初回試験時点に待受けが既に消失していたかは確定できない。ログの検索結果だけでは認証失敗やTLS失敗も除外できない。

初回live原本 `t07-live-qc3zudrz/result.json` のSHA-256を再確認し、受理済み記録の `92c5a803c5149d0f8dbb5a9b9f007d1c5bc663e24251a214a07ca99588b68524` と一致した。観測器終了1・回収済み、製品未起動、作表前・14要求未送信、確定行観測0、後始末・privacy未確認、一時資材削除済みの判定を維持する。[初回原本の照合記録](#t07-live-01)

### 再接続後のcheck原本と照合結果

全 `t07-check-*` ディレクトリを調べ、**実行1回、成功1・失敗0・中断0・原本欠落0**。唯一の原本は `t07-check-kwfc63d5/result.json`。ユーザーがトンネルを再接続した後、2026年12月21日 14:16:27.480〜14:16:37.307 JSTに実施した（全体9.827秒）。親が観測器の起動を始めたのは14:16:36.497 JST。原本は `test=T07`、`mode=check`、macOS 26.6 arm64、固定製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補識別値 `sqlserver-test-efb9386`、観測器ビルド時のGo 1.27.4・go-mssqldb v1.12.0を記録している。

| 対象 | SHA-256・照合結果 |
| --- | --- |
| check結果原本 | `33d89f821a57805152b58dfa40ea2f3b6137f9a72bb7960179028c2f6b4cb67a`（保存ファイルから算出） |
| 固定ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832`。原本・受理値・現在の保管ファイルが一致 |
| 展開本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02`。同じ3点が一致 |
| T07資材16件 | 一覧 `426efb792824ebc03e9c6878e47e543be69c90ba54bd72cc8e8c6df766a75c39`。原本・受理値・現在の一覧と各ファイルが一致。T06〜T03は原本の4一覧値と現在の一覧・参照ファイルを、T01の7件は参照元の固定一覧と照合した |
| 一時観測器 | `c19cc31ba24fc338c73f1bf5ad78f93f416c0fe14a6f45e3e0178d3ad71dfeb7`。今回のビルドで原本に記録された値。予行時の一時ビルドとは値が異なる。実行ファイルは削除済みのため今回の値の再計算はできない |

**観測SPIDは61。** `observer_reference_match=true`。観測器が照合SQLの結果を使い、専用DB・既存専用ログイン、SQL Server 17.0.5065.9、Standard Developer Edition (64-bit)、互換性レベル170との一致を確認した。原本には一致判定とSPIDが保存され、照合SQLの応答原文は保存されない。専用CA、暗号化必須、証明書検証有効の設定で接続が成立した。`encrypt_option` の直接観測はない。[観測器の接続設定と照合処理](../../tools/sqlserver-t07/observer/main.go)

原本の `observer_events` 全26件は受理済み実行器のcheck成功順と一致し、`observer_trace_valid=true`。次表の時刻は子の単調時計による経過µs。範囲は `start → ok`、単独の値は `ok` イベントを表す。[順序判定](../../tools/sqlserver-t07/remote_t07.py)

| 順 | 段階 | 経過µs |
| --- | --- | ---: |
| 1 | startup | 0 |
| 2–3 | validate | 219 → 300 |
| 4–5 | config | 308 → 331 |
| 6–7 | open | 338 → 880 |
| 8–9 | connect | 911 → 182175 |
| 10–11 | session_setup | 182991 → 193891 |
| 12 | identity_received | 194258 |
| 13–14 | identity_sql | 194285 → 287207 |
| 15–16 | identity_validate | 287299 → 287315 |
| 17–18 | respond（照合応答） | 287336 → 287446 |
| 19–20 | cleanup | 288223 → 288299 |
| 21–22 | respond（後始末応答） | 288308 → 288324 |
| 23–24 | conn_release | 288331 → 288342 |
| 25–26 | pool_release | 288347 → 288485 |

接続確保は181.264 ms、セッション初期設定は10.900 ms、照合SQLは92.922 msで成功した。`observer_first_failure`、`observer_first_io_failure`、`observer_cleanup_io`、`observer_cleanup_failure`、最上位の `reason` はすべて原本に存在しない。`observer_exit=0`、`observer_reaped=true`、`status=completed`、`phase=完了`、`cleanup=確認済み`、`privacy=PASS`、`fixtures_removed=true`。ユーザー報告の `T07_check_exit=0` と一致した。

`runs=[]`、`objects={}`。checkの実行経路および記録されたイベントから、製品起動・MCP初期化、作表許可、DDL・データ更新、トランザクション要求の実行はない。後始末では観測接続とプールの解放を確認した。**再接続後の診断時点に、観測器から専用DBへ到達して照合できた**ことが今回の結論である。初回の切断時刻とトランザクションの成否はこの診断から確定できない。この診断結果と初回失敗の追加調査をChatGPTが受理した。

### 読み取り専用checkのレビュー結果

ChatGPTは `5f4bc98` のリモート先端との一致、`fd13e77` からの差分が文書3件のみで初回失敗の記録節が完全一致すること、参照資材計106件のSHA-256を確認した。LinuxでT07のPython回帰17件が成功。記録された26イベントの順序と時間（接続確保181.264 ms、初期設定10.900 ms、照合SQL 92.922 ms、全体9.827秒）を検算した。模擬liveでは正常146イベントを受理し、欠落・重複292通りを拒否。再試験用MacコマンドをBash・Zsh各11条件で模擬検証した。

checkの結果原本を保管ファイルと照合したのはMac上のCodex、実行したのはユーザーである。上記の独立レビューにGo試験の再実行、Mac配布候補の起動、実SQL Serverへの接続は含まれない。初回失敗の追加調査はここで終了とし、同じ現象が再発した場合は新しい観測器の診断記録を用いる。SSH切断が最有力で、初回時点の切断を示す時刻は得られていない。

### T07-D01（P3）　読み取り専用checkの手順の訂正

旧版はコミットを対話入力する例をユーザーの実施手順としていた。当時の案内は診断改善コミット `fd13e7799a33be20f049002635838df027da8900` を事前に固定し、各確認段階を表示して、SSHのローカル待受けを確認した後にcheckを1回呼び出す方式だった。以下は**当時の実施条件に合わせた再現用コマンド**。結果原本には端末入力原文と個々の事前確認の出力がなく、実際の入力原文は確認できていない。原本とユーザー報告で確認できた実行結果は前節のとおり。

```bash
(
  set +e
  (
    set -eu
    cd /Users/tota/workspace/codex/NyanQL
    set -o pipefail
    t07_reviewed=fd13e7799a33be20f049002635838df027da8900
    printf '%s\n' 'ブランチ・コミット・追跡先・作業ツリーの確認'
    test "$(git rev-parse --abbrev-ref HEAD)" = feature/sqlserver
    test "$(git rev-parse --abbrev-ref --symbolic-full-name '@{u}')" = origin/feature/sqlserver
    t07_changes=$(git status --porcelain)
    test -z "$t07_changes"
    test "$(git rev-parse HEAD)" = "$t07_reviewed"
    test "$(git rev-parse origin/feature/sqlserver)" = "$t07_reviewed"
    t07_python="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
    t07_cache=/private/tmp/nyanql-t07-go.WAnSJckb
    export GOMODCACHE="$t07_cache/modules" GOCACHE="$t07_cache/gocache"
    t07_gobin="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin"
    export PATH="$t07_gobin:$PATH" GOTOOLCHAIN=local GOWORK=off GOPROXY=off
    export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
    printf '%s\n' 'Pythonの確認'
    test -x "$t07_python"
    "$t07_python" --version
    printf '%s\n' 'Goの版とキャッシュの確認'
    test -x "$t07_gobin/go"
    test -d "$GOCACHE"
    test -w "$GOCACHE"
    test "$(go version)" = "go version go1.27.4 darwin/arm64"
    printf '%s\n' '固定ドライバと観測器の依存の確認'
    test "$(go list -mod=readonly -m github.com/microsoft/go-mssqldb)" = "github.com/microsoft/go-mssqldb v1.12.0"
    go list -mod=readonly -deps ./tools/sqlserver-t07/observer >/dev/null
    printf '%s\n' '専用CAの確認'
    test -r "$HOME/.config/nyanql-probe/ca.pem"
    test -s "$HOME/.config/nyanql-probe/ca.pem"
    printf '%s\n' '試験資材の確認'
    printf '%s  %s\n' 426efb792824ebc03e9c6878e47e543be69c90ba54bd72cc8e8c6df766a75c39 tools/sqlserver-t07/assets.sha256 | shasum -a 256 -c -
    shasum -a 256 -c tools/sqlserver-t07/assets.sha256
    printf '%s\n' 'SSHのローカル待受けの確認'
    lsof -nP -a -c ssh -iTCP@127.0.0.1:11433 -sTCP:LISTEN |
      awk '$1 == "ssh" && $(NF-1) == "127.0.0.1:11433" && $NF == "(LISTEN)" {ok=1} END {exit !ok}'
    printf '%s\n' '読み取り専用checkの実行'
    "$t07_python" -E -s -B tools/sqlserver-t07/t07.py check
  )
  t07_check_rc=$?
  printf 'T07_check_exit=%s\n' "$t07_check_rc"
  exit "$t07_check_rc"
)
```

保存先は `$HOME/NyanQL-stage04-efb9386/t07-check-*/result.json`。事前確認で停止して原本がない場合も、端末の終了表示を記録する。成功時は `mode=check`、接続先一致、正の観測SPID、診断順序、後始末、接続解放、観測器終了0・回収、`status=completed` と終了0を照合する。失敗時は最初の原因と通信・後始末の各欄を残す。いずれも `runs=[]`、`objects={}` で、T07の実DB試験件数・成功判定には加えない。当時の運用状況に関するユーザーの追加調査は上記の実測記録に併記した。

## 初回liveの実施条件と再現用コマンド

初回は既存のSSHトンネル、専用CA・専用DB・既存試験ログインを利用する想定だった。以下は初回の受理済み準備コミットと当時の資材に合わせた再現用コマンドである。端末に実際に入力されたコマンドや当時の待受け状態は確認できていない。原本が示す到達点は観測側の接続先照合まで。[初回の失敗記録](#t07-live-01)

| 対象 | 照合用SHA-256 |
| --- | --- |
| 固定ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
| 展開本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` |
| [T07資材一覧](../../tools/sqlserver-t07/assets.sha256) | `17cbc4b3561366b44f3ee593c85c29499762997c37968c93a3dc049fd519582c` |

再現例では初回のコミットと当時のT07資材12件の一覧を固定し、末尾で終了コードを表示する。

```bash
(
  set +e
  (
    set -eu
    cd /Users/tota/workspace/codex/NyanQL
    t07_reviewed=0c706421e96c918502a85a191e7a10cd4cad5671
    test "$(git rev-parse --abbrev-ref HEAD)" = feature/sqlserver
    test -z "$(git status --porcelain)"
    test "$(git rev-parse HEAD)" = "$t07_reviewed"
    test "$(git rev-parse origin/feature/sqlserver)" = "$t07_reviewed"
    t07_python="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3"
    t07_cache=/private/tmp/nyanql-t07-go.WAnSJckb
    export GOMODCACHE="$t07_cache/modules" GOCACHE="$t07_cache/gocache"
    t07_gobin="$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin"
    export PATH="$t07_gobin:$PATH" GOTOOLCHAIN=local GOPROXY=off GOWORK=off
    export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer
    test -x "$t07_python"
    "$t07_python" --version
    test -x "$t07_gobin/go"
    test "$(go version)" = "go version go1.27.4 darwin/arm64"
    test "$(go list -mod=readonly -m github.com/microsoft/go-mssqldb)" = "github.com/microsoft/go-mssqldb v1.12.0"
    test -r "$HOME/.config/nyanql-probe/ca.pem"
    test -s "$HOME/.config/nyanql-probe/ca.pem"
    printf '%s  %s\n' 17cbc4b3561366b44f3ee593c85c29499762997c37968c93a3dc049fd519582c tools/sqlserver-t07/assets.sha256 | shasum -a 256 -c -
    shasum -a 256 -c tools/sqlserver-t07/assets.sha256
    "$t07_python" -E -s -B tools/sqlserver-t07/t07.py live
  )
  t07_rc=$?
  printf 'T07_exit=%s\n' "$t07_rc"
  exit "$t07_rc"
)
```

### 接続・停止・証跡

1. 製品・観測器とも専用CA、暗号化必須、証明書検証有効、接続枠1。双方で専用DB・ログイン、SQL Server 17.0.5065.9、Standard Developer Edition (64-bit)、互換性170を照合する。候補識別、ツール一覧、正で異なる両SPIDが一致条件を満たした後に作表を許可する。製品側のDMV参照権限がない場合は `encrypt_option=unobserved`。観測器は同項目を直接照会しない。
2. 観測器は128ビット乱数の固有表名で、未存在を確認してグローバル一時表を作成し、コミット成功後にobject_idを所有登録する。各要求の前後にREAD COMMITTEDの別接続から、所有IDを照合してキー順に最大17行を読む。合格時は最大16行で全件が確定する。17行に達した場合は件数を確定できず、未取得キーの不存在も判定しない。[実DB観測器](../../tools/sqlserver-t07/observer/main.go)
3. 各MCP要求の期限は45秒。最初の不一致・通信異常・時間切れ・割込みで後続更新を停止する。送信済み／不明で事後観測が欠けた場合は製品回収後・DROP前に独立接続で診断し、観測時点・成否を保存する。書込みは再送しない。正常時はEOF、終了0、強制終了なしを確認。観測器は所有表をロックしてIDを再照合し、DROPをコミットしてOBJECT_IDがNULLかつトランザクション深さ0を確認する。各所有操作には8秒の期限があり、後始末応答と観測器終了0を必要とする。
4. `$HOME/NyanQL-stage04-efb9386/t07-live-*/result.json` を全ディレクトリ分確認し、原本のパスと端末の `T07_exit` を報告する。各原本で `mode=live`、版・ハッシュ、SPID、所有ID、14操作の送受信・進捗・前後28観測、失敗想定6件の `cause_match=true` と期待する経路別SQL Server固定分類、`status=completed`、`phase=完了`、`privacy=PASS`、終了コード・回収、`cleanup=確認済み`、`fixtures_removed=true` を照合する。秘密値、応答原文、生ログ、任意のDB値は保存しない。失敗・中断・原本欠落・後始末未確認は実行順に残し、保存先と最後の段階を報告する。状態不明の表の削除や再試験は行わず、元の失敗理由と観測済みの範囲を確認する。

<a id="t07-live-02"></a>

## 固定配布候補による実DB再試験

**再試験は成功。正常8応答（回復6件を含む）、原因を確認した想定制約違反6応答、前後28観測、最終16行の全キー・値が期待どおりだった。** 結果確認の開始時点で `feature/sqlserver` のHEAD・追跡先 `origin/feature/sqlserver`・リモート先端は `5f4bc984b57016a55625e5fd95de3a8387e5db01` で一致し、作業ツリーはクリーンだった。

### 実施順と再試験用コマンドの条件

全 `t07-live-*` を照合した。実DB試験は**2回、成功1・失敗1・中断0・原本欠落0**。表は2026年12月21日（JST）の実施順。読み取り専用checkは独立した診断1回で、SQLite予行・合成試験とともにliveの集計から除外した。

| 順 | 保存ディレクトリ（各原本は `result.json`） | 開始〜終了（JST） | 結果とユーザー報告の終了コード |
| --- | --- | --- | --- |
| live 1 | `t07-live-qc3zudrz` | 01:52:18.467〜01:52:39.123 | 失敗・終了1。観測側の接続先照合で停止し、製品未起動、14要求未送信 |
| check（別集計） | `t07-check-kwfc63d5` | 14:16:27.480〜14:16:37.307 | 成功・終了0。観測SPID 61で接続を確認 |
| live 2 | `t07-live-ds56vntz` | 14:33:00.686〜14:33:12.962 | 成功・`T07_exit=0`。12.276秒で14要求と後始末を完了 |

再試験用に案内されたコマンドの条件と、保存された証拠を次のように区別する（T07-D01）。

| 再試験前に案内された条件 | 今回確認できた事実 |
| --- | --- |
| `feature/sqlserver` のクリーンな作業ツリーでコミット `5f4bc98` を固定し、診断改善後のT07資材一覧を照合 | 結果確認開始時のGit状態は上記のとおり。実行時の原本には資材・製品のハッシュと候補識別値がある。シェルへの入力原文は原本に含まれない |
| `lsof` で `ssh` の `127.0.0.1:11433` 待受けを確認し、初回以外の `t07-live-*` がない場合だけliveを1回実行 | 事前確認時のコマンド出力は原本の記録対象外。現存するlive原本は初回と今回の2件で、再試験時には製品・観測器の双方で接続先照合が成功した |

### 配布候補、接続先と作表許可

原本は `test=T07`、`mode=live`、macOS 26.6 arm64、固定製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補識別値 `sqlserver-test-efb9386`。観測器はGo 1.27.4でビルドし、実行器がビルド情報のgo-mssqldb v1.12.0を照合した。製品側でも起動ログのGo版と候補識別値、MCP初期化の候補識別値を照合した。[実行器](../../tools/sqlserver-t07/t07.py)

| SHA-256の対象 | 値 | 照合範囲 |
| --- | --- | --- |
| 再試験原本 | `4f161eba3db35ac78dd14de870f32b505bcb89e4b20e0fbf62c8def5b20417f7` | 今回、保存ファイルから算出 |
| 初回失敗原本 | `92c5a803c5149d0f8dbb5a9b9f007d1c5bc663e24251a214a07ca99588b68524` | 初回の記録値と再計算値が一致 |
| 固定ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` | 受理値・再試験原本・現在の保管ファイルが一致 |
| 展開本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` | 同上 |
| T07資材一覧（16件） | `426efb792824ebc03e9c6878e47e543be69c90ba54bd72cc8e8c6df766a75c39` | 同上。各資材も一致 |
| 一時観測器 | `8dfccd3b91abd332fa1bd96fcc411ef02b7959abd05eecc19b5c19ee35dd4c23` | 再試験時にビルドしたバイナリの記録値。一時資材は削除済みで再計算不可 |

T06／T05／T04／T03の一覧値は再試験原本と現行ファイルで一致。各一覧の28／16／20／19件と、固定一覧から参照するT01の7件も照合した。T07を含め計106件が一致した。[T07資材一覧](../../tools/sqlserver-t07/assets.sha256) ／ [既存一覧のSHA-256](#t07-live-01)

| 照合項目 | 再試験の結果 |
| --- | --- |
| 製品起動とMCP | 製品PID 4631。`initialized=true`、`tools_list=true`。固定候補のMCP初期化・ツール一覧検査を通過 |
| 両接続の照合 | 製品SPID 55、観測SPID 51。いずれも正で異なる。製品側 `target_match=true` と版・Edition・互換性の `reference_matches` 全3件、観測側 `observer_reference_match=true`。専用DB・既存専用ログイン、SQL Server 17.0.5065.9、Standard Developer Edition (64-bit)、互換性レベル170に双方が一致 |
| TLS | 製品・観測器とも専用CA、暗号化必須、証明書検証有効の構成で接続に成功。製品側の原本は `encrypt_option=unobserved`。観測側はこの値を照会しないため、両セッションともDMVの暗号化状態の直接実測はない |
| 作表の許可と所有 | 接続先照合後、異なるSPIDを確認して観測器が作表を許可。`independence` 成功後の `create` 成功と `objects.items=1365579903` を確認した |

### B・C各7要求の送受信と独立観測

全14要求が `send_state=送信済み`、`response_received=true`、`response_match=true`。表の進捗・時刻・確定行数・各キーの判定は保存原本から照合した。行数は独立接続で観測した「操作前→操作後」で、各行とも固定期待値と一致する。各経路の順1・3・5・7は2行確定、順2・4・6は1件目も取り消されるのが期待値である。[固定ケース](../../tools/sqlserver-t07/expected.json)

| 順 | 経路 / 要求 | 開始〜終了（JST） | 1件目 / 2件目のキー | 保存された進捗（順序どおり） | 確定行数 | 応答と対象キーの判定 |
| ---: | --- | --- | --- | --- | --- | --- |
| 1 | B / commit | 14:33:11.821〜14:33:11.905 | b1a / b1b | `first-one`、`second-one` | 0→2 | 正常応答一致、両キーの値一致 |
| 2 | B / not_null | 14:33:11.905〜14:33:11.991 | b2a / b2b | `first-one`、`b-sqlserver-not-null` | 2→2 | 期待した共通エラー・515分類一致、両キーなし |
| 3 | B / recover_null | 14:33:11.992〜14:33:12.072 | b3a / b3b | `first-one`、`second-one` | 2→4 | 正常応答一致、両キーの値一致 |
| 4 | B / duplicate | 14:33:12.072〜14:33:12.134 | b4a / b4a | `first-one`、`b-sqlserver-primary-key` | 4→4 | 期待した共通エラー・2627分類一致、同一キー残存なし |
| 5 | B / recover_duplicate | 14:33:12.134〜14:33:12.200 | b5a / b5b | `first-one`、`second-one` | 4→6 | 正常応答一致、両キーの値一致 |
| 6 | B / caught | 14:33:12.200〜14:33:12.271 | b6a / b6a | `first-one`、`b-sqlserver-primary-key`、`caught` | 6→6 | 期待した共通エラー・2627分類一致、同一キー残存なし |
| 7 | B / recover_caught | 14:33:12.271〜14:33:12.345 | b7a / b7b | `first-one`、`second-one` | 6→8 | 正常応答一致、両キーの値一致 |
| 8 | C / commit | 14:33:12.345〜14:33:12.421 | c1a / c1b | `first-one`、`enter-second` | 8→10 | 正常応答一致、両キーの値一致 |
| 9 | C / not_null | 14:33:12.421〜14:33:12.496 | c2a / c2b | `first-one`、`enter-second`、`c-sqlserver-not-null` | 10→10 | 期待した共通エラー・515分類一致、両キーなし |
| 10 | C / recover_null | 14:33:12.496〜14:33:12.570 | c3a / c3b | `first-one`、`enter-second` | 10→12 | 正常応答一致、両キーの値一致 |
| 11 | C / duplicate | 14:33:12.570〜14:33:12.648 | c4a / c4a | `first-one`、`enter-second`、`c-sqlserver-primary-key` | 12→12 | 期待した共通エラー・2627分類一致、同一キー残存なし |
| 12 | C / recover_duplicate | 14:33:12.648〜14:33:12.726 | c5a / c5b | `first-one`、`enter-second` | 12→14 | 正常応答一致、両キーの値一致 |
| 13 | C / caught | 14:33:12.726〜14:33:12.808 | c6a / c6a | `first-one`、`enter-second`、`c-sqlserver-primary-key`、`caught` | 14→14 | 期待した共通エラー・2627分類一致、同一キー残存なし |
| 14 | C / recover_caught | 14:33:12.808〜14:33:12.884 | c7a / c7b | `first-one`、`enter-second` | 14→16 | 正常応答一致、両キーの値一致 |

Bは `nyanCallMe` で複数SQL APIを呼ぶ。実行器は該当SQLの内部更新件数1を `first-one`、正常時の2件目を `second-one` として記録し、正常応答の `success=true`、`status=200`、`result={}` を照合した。Cは同一JS内の2回の `nyanRunSQL` で、1件目の件数1と2件目の呼出し直前を `first-one`、`enter-second` で記録し、正常応答の `first=1`、`second=1` を照合した。正常時のMCP text・structuredContentの型を含む一致は受信時の検査である。[固定JS](../../tools/sqlserver-t07/cases.js) ／ [応答の検査](../../tools/sqlserver-t02/b_output.py)

想定違反6件はすべて固定MCP共通エラーに一致し、`cause_match=true`。固定JSが経路別の接頭辞を含む例外全文を照合し、製品がJSへ伝えた代表番号515に対応するNOT NULL分類2件、2627に対応する主キー分類4件を記録した。両経路の `caught` は例外捕捉まで到達し、JSが成功値を返そうとしても要求全体は失敗した。全6件で先行行が残らず、直後の回復要求は同一製品プロセスで各2行を確定した。原因未確認や代表3621のみのケースはない。

28回の観測はすべて `observed=true`、`exact=true`。各要求で事前の `matches_before` と事後の `matches_after` が真で、対象外の既存行も値を維持し、想定外の行・重複キーは0。取得上限17行に対して最大16行だった。最終観測では、B・Cそれぞれの `1a/1b`、`3a/3b`、`5a/5b`、`7a/7b`（接頭辞 `b` または `c`）の計16キーが存在し、固定値 `first-N`、`second-N` にすべて一致した。

原本には応答の一致判定、固定分類、進捗、行数、キー別の存在・値一致が残る。今回の照合ではそれらを固定期待値と突き合わせた。MCP応答原文、SQL本文・引数、DBの返却値原文、サーバー内部の全エラー番号やSQL実行回数は原本から直接検証できない。Aの直接実行は段階03の実DB証跡と段階04のGo計測の範囲である。[段階03の証跡](stage03-transaction.md#r07-live-results)

### 観測器の診断、終了・後始末

`observer_events` 全146件の順序・内容がlive用 `completed_trace` の期待列と一致し、`observer_trace_valid=true`。順に、起動、入力検証、設定、open、接続確保、セッション初期設定、identity受領・SQL・検証・応答、独立接続確認・応答、作表・応答、28回の行観測・各応答、後始末・応答、接続解放、プール解放。起動とidentity受領は各 `ok`、他は各 `start → ok`。観測器の `observer_first_failure`、`observer_first_io_failure`、`observer_cleanup_io`、`observer_cleanup_failure` と最上位の `reason` はすべて原本に存在しない。[診断順序の判定](../../tools/sqlserver-t07/remote_t07.py)

`status=completed`、`phase=完了`、`privacy=PASS`。製品はEOFで正常終了し、`exit_code=0`、`forced=false`、`reaped=true`。観測器も `observer_exit=0`、`observer_reaped=true`。接続・プール解放後に正常終了した。観測器の強制終了専用フラグは原本にない。所有表の削除処理はロック下でobject_idを再照合し、DROPのコミット後に `OBJECT_ID` がNULLかつ `@@TRANCOUNT=0` を確認して成功を返す。原本の所有ID、後始末イベントと応答、`cleanup=確認済み` からこの判定の通過を確認した。削除SQLの応答原文は保存されていない。`fixtures_removed=true`。これらの完了条件はユーザー報告の `T07_exit=0` と整合した。[観測器の所有確認と削除](../../tools/sqlserver-t07/observer/main.go)

T06は指定環境で合格。T07の固定候補による実DB再試験は成功し、T07全体は単体試験・実DB試験のChatGPT総合レビュー待ち。T02-BのB03・B04・失敗時と回復時のB05、一時ログインと対応DBユーザーの後始末は保留。段階04全体は進行中・未判定、段階05は未着手。
