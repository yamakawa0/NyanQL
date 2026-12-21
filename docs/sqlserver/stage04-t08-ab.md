# 段階04 T08-Aの実DB補完とT08-BのSQL実行期限・回復

**試験準備とオフライン検証はChatGPTレビュー待ち。固定候補での実SQL Server試験は未実施（0回）・未判定。** 2026年12月21日の開始時、`feature/sqlserver` のHEAD・追跡先・リモート先端は `7869ac8a80b523887ec4c8cd2f5a27f65c91b467` で一致し、作業ツリーはクリーンだった。T07は指定環境で合格、T08-Aの既存準備は受理済み。T02-Bの保留と一時ログインの後始末、T08-C、T12のHTTP固有の確認は残件。T08全体・段階04全体は未判定、段階05は未着手。[Aの受理記録](stage04-t08.md#t08-a-accepted) ／ [段階04計画](stage04-test-plan.md)

## 要件と既存証跡

| 要件 | 受理済みの実測・今回再実行した内部計測 | 固定候補で追加する範囲 |
| --- | --- | --- |
| R07・T08　要求間分離・プール待機 | 段階03 C01〜C08は同一プール上限2での実同時実行。C07の待機中取消しで対象のQuery・Execは0。段階04のHTTPハンドラ計測は同一プールの物理接続・実引数・型・順序・先頭行・書込み成否を照合 | Aはstdioの逐次10要求。要求別の返却値・確定行・回復を確認。候補そのものへの同時要求は隔離したHTTP入口を用意できる場合のT12関連の追加確認 |
| R03・T08　明示取消し・短い親期限 | 段階03の実DBで複数SQL・共有JSの実行中取消し、単一SQLの親4秒を確認。段階04ではHTTP親contextを使う既存Go試験も実行 | stdioには親HTTP要求がない。追加入力やプロセス終了を取消しの実測に数えない |
| R03・T08　製品の30秒期限 | 段階03の単一SELECTは先頭行取得後、30.002秒でcontext終了、30.019秒で処理終了。制御ロック保持中に独立要求成功、直接SQLのTx深さ・状態は0、最後にInUse=0 | Bは共有JS Txで先行INSERT後にロック対象を読む。部分結果の抑止、先行行取消し、ロック保持中・解放後の正常要求を同じ候補で確認 |
| R07　ロールバック・通信断 | T07では制約違反・JS捕捉後に先行行なし。D01〜D06は切断位置・確定行・接続世代を観測 | 今回の取消し要因はSQL期限。切断試験はT08-Cに残す |

[同時実行C01〜C08](stage03-concurrency.md#t08-live-results) ／ [R03-02期限4ケース](stage03-timeout.md#r03-live-fourth-run) ／ [T07の固定候補実測](stage04-t07.md#t07-live-02) ／ [通信断D01〜D06](stage03-disconnect.md#disconnect-live-results)

## 試験対象・読み取り専用の事前診断

固定製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補はmacOS ARM64の `sqlserver-test-efb9386`、Go 1.27.4、go-mssqldb v1.12.0。固定ZIPは `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832`、展開本体は `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02`。追加資材一覧は15件、SHA-256は `b5b5bddaf6254aef803a75ab1152c0d1107bd09c4a8b2dd77f8ad831a6d51b57`。受理済みT08-Aの一覧14件とT07／T06／T05／T04／T03／T01の16／28／16／20／19／7件を参照する。実行時に再照合し、オフラインビルドした観測器のSHA-256も結果に保存する。[追加資材の一覧](../../tools/sqlserver-t08/live/assets.sha256) ／ [照合・SQL生成](../../tools/sqlserver-t08/live/suite.py)

後日のliveは1回でA→Bの順。既存SSHトンネルのMac側ループバック11433からVPS側ループバック1433へ接続する。観測器は専用CA・暗号化必須・証明書検証有効で1本の `sql.Conn` を専有する。固定候補は既定仕様の暗号化と専用CA・証明書検証有効、最大open/idleを1/1に設定する。liveでは読取り専用の事前診断をこの2本で行う。観測器だけを確認する独立したcheckも用意した。checkでは製品を起動せず、親子の両方で作表・認可・ロックを拒否する。観測器では接続確保・セッション初期設定・identity、製品ではMCP初期化、版、ツール一覧、identityを照合する。両方が専用DB `nyanql_sqlserver_test`、既存専用ログイン `nyanql_probe_login`、SQL Server 17.0.5065.9、Standard Developer Edition (64-bit)、互換性170に一致し、正で異なるSPIDを得てから作表する。製品のDMV参照権限がある場合だけ `encrypt_option=TRUE` を要求し、それ以外は `unobserved`。観測器は設定と接続成功を記録する範囲。[親実行器](../../tools/sqlserver-t08/live/run_live.py) ／ [専有観測器](../../tools/sqlserver-t08/live/observer/main.go)

製品1枠と観測1枠を全工程で共用する。観測器の最大open/idleは1/0で、専有中はプールへ返さない。製品要求が終了して枠を利用できても、アイドル物理接続は開いている場合がある。別診断接続を追加しない。観測器は終了時にConn返却・InUse=0、pool.Close・OpenConnections=0を検査する。候補の内部InUseや物理接続世代は外部から読めない。

## Aの要求別の固定期待値

観測器が128ビット乱数を含む実行固有のグローバル一時表 `items` と `gate` を、未存在確認と同一Tx内で作成・初期化する。コミットが確認できた2個のobject_idだけを登録する。候補の表参照SQLは、作表前は所有IDがNULL、作表後は同一文のOBJECT_ID条件に確認済みの値を入れた一時コピーを使う。Aは正式な `IN (/*ids*/1)` とlabelの両条件を用いる。左labelは「左・山田'O」、右は「右・佐藤'O」。初期6行は左10・11、右21・22・23・24。[読取りJS](../../tools/sqlserver-t08/read.js) ／ [検索SQL](../../tools/sqlserver-t08/lookup.sql) ／ [SQL Server書込みJS](../../tools/sqlserver-t08/live/write.js)

| 順 | 要求・入力 | 期待する応答と確定集合 |
| --- | --- | --- |
| 1・7 | left、要求ID 1、配列 [10] | 直接SQL・子APIとも10 |
| 2・8 | right、要求ID 2、配列 [23,21,22] | 両方21,22,23の順 |
| 3・9 | left_filter、要求ID 3、配列 [10,24] | 両方10 |
| 4・10 | right_filter、要求ID 4、配列 [23,21,22,11] | 両方21,22,23の順 |
| 5 | good、31・32をINSERT | 子API成功、内部件数は各1。正常一・正常二が加わり8行 |
| 6 | duplicate、41のINSERTを2回 | 1件目の内部件数1、2件目のJS例外が代表番号2627の完全一致、固定MCP共通エラー。41は存在せず、既存8行のキー・値が一致 |

全10要求でMCPのtextとstructuredContent、読取りではJSのlane、両経路の列・JSON型・値・行数・順序を照合する。エラーには固定形式の完全一致を要求する。各要求の前後20回、独立接続の `TOP (9)` で全行を照合し、9行目があれば不一致。7〜10は同一プロセスでの違反後の回復確認。異なる引数から同じ結果が得られるケースの実引数・返却順位の内部証拠はAのGo計測を参照する。

## Bの固定期待値と停止条件

| 順 | 候補の要求 | 必須の観測 |
| --- | --- | --- |
| 11 | before | 制御行のid=1、label=制御を1行取得 |
| 12 | nowait_before | ロック前はNOWAIT版でも同じ1行 |
| 13 | nowait | 観測器がgateの1行をXLOCK・ROWLOCK・HOLDLOCKで取得し、所有ID照合後にlabelを「保持中」に更新。直後の@@ROWCOUNT=1、同じ制御SPID、深さ・状態1、未確定の値を確認。候補はREADCOMMITTEDLOCK・NOWAITで代表番号1222の固定分類と共通エラーを返す |
| 14 | deadline | 同じJS Txでitemsに51をINSERTして件数1、深さ・状態1、正のSPID、@@LOCK_TIMEOUT=-1。対象SELECT直前に進捗を出し、NOWAITを外した同じ行の読取りが期限で失敗する。成功行・部分的成功応答は拒否 |
| 15 | recover | ロックを保持したまま別要求で状態をSELECT。共有Txなので深さ1・状態1、正で制御側と異なるSPID、@@LOCK_TIMEOUT=-1。製品を再起動せずに成功 |
| 16 | after | 制御SPID・未確定値・Txを再照合しROLLBACK、深さ・状態0。対象SELECTが元の「制御」を返す。別接続でitemsが既知8行に完全一致し、41・51の残存なし |

制御行と先行書込みを別の所有表に分けた。ロック保持中の回復要求は表を読まない。確定集合の照会はロック解放後、または異常停止後に安全に解放できた時点で行う。製品側の対象SELECTはREADCOMMITTEDLOCKで行バージョン読取りを避ける。競合はNOWAIT対照と制御側の同じ未確定更新で検証する。NOCOUNTの影響を受ける制御更新の件数通知には依存せず、同じバッチで@@ROWCOUNTを採取する。サーバー設定や権限を変更する操作はない。[期限試験のJS](../../tools/sqlserver-t08/live/deadline.js) ／ [対象SQL](../../tools/sqlserver-t08/live/target.sql) ／ [NOWAIT対照](../../tools/sqlserver-t08/live/nowait.sql)

固定製品の `sqlLifetime` は最初のSQLから共有Tx全体を30秒に制限する。実行・行読取り・CloseでGoの `errors.Is(context.DeadlineExceeded)` に一致する場合、`sqlJSException` が取消しオブジェクトをJSへ渡す。JSが型と固定の接頭辞・全文を照合して安全な分類だけを出す。deadlineは共通エラー、進捗 `prior-one → enter-target → sql-deadline`、要求の単調時計で29.5秒以上65秒未満、製品ログの対象開始から分類まで25秒以上をすべて要求する。25秒は前処理だけで予算を使ったケースを除く試験条件。30秒は取消し開始期限で、ドライバの取消し確認等が応答完了に加わり得る。[製品の期限・エラー伝播](../../main.go) ／ [Goでの原因と共有Txの照合](../../stage04_t08_deadline_test.go)

| 別の原因・観測限界 | 記録・判定 |
| --- | --- |
| 物理接続期限・プール空き待ち | 起動・接続先照合、Tx内のINSERTと状態取得、対象開始進捗を区別する。対象の読取り時は取得済みTxの同じ接続。開始進捗前の失敗は期限成功に数えない。待機取消し・SQL未送信はC07の内部証跡 |
| サーバーのロックタイムアウト・他のSQLエラー | 1222はNOWAIT対照でだけ期待する。その他の番号、固定の通信・接続期限・取消し分類、分類不能を区別し、deadlineの合格条件に含めない |
| 制御側期限・実行器の監視期限 | 制御命令は8秒を基本に、保持Txは独立した110秒期限。期限対象のMCP監視は65秒。観測器の段階、親子通信、要求の応答受信、製品強制終了・回収を別に記録する。制御解放失敗も停止条件 |
| 固定候補から確認できる境界 | 製品が伝えた期限原因・先行成功・対象開始・制御Tx・応答・確定集合・独立回復を対応付ける。サーバーのタスク待機履歴や全エラー、TDS Attention時刻、再送回数、物理接続の再利用は直接観測できない。SPID一致や経過時間だけでは判定しない |

## 異常時・後始末

初回の失敗で後続要求を停止し、送信前・不明・送信済み、検査可能な応答を受信したか、時刻と最初の理由を保持する。製品は正常時EOF・終了0、異常時は必要に応じ強制停止して回収する。可能なら観測器との同期・所有を確認し、制御Txを解放して独立接続で確定行を診断する。送信済み・送信不明の書込みを再送しない。観測器が拒否した場合や通信の同期が失われた場合は新しい試験命令を送らない。親のEOFでも観測器自身が後始末し、親が停止した場合の保持Txには110秒の自動取消しがある。

観測器は各所有表をロックしてobject_idを再照合し、DROPのコミット後に不存在とTx深さ0を検査する。作表途中で所有が不明なら存在照会だけを行う。後始末失敗・応答喪失時は未確認として最初の失敗と併記する。完了には両プロセスの正常終了・回収、後始末、秘密情報検査、一時資材削除が必要。証跡には固定分類、時刻、既知キーの存在判定、件数・一致判定だけを用い、応答原文・生ログ・接続文字列を転記しない。[制御通信](../../tools/sqlserver-t08/live/control.py) ／ [実行と保存](../../tools/sqlserver-t08/live/run_live.py)

## 今回のオフライン実測

| 環境・試験 | 実測結果 |
| --- | --- |
| Mac・Go 1.27.4 | 関連する既存期限・取消し・C01〜C08・HTTP分離と新規4試験は通常・race各3回成功。新規JS例外対照10条件、stdioの製品ディスパッチと仮想時計による30秒期限、観測器の正常／所有不一致／解放失敗／保持期限／EOF相当の後始末5条件、読取り専用モードでの認可・表操作拒否を検証。模擬TDSによる既存の行観測も単独で成功 |
| 期限・共有TxのGo計測 | 固定のJSを読み、Begin、先行Exec、RowsAffected(1)、状態Query、対象Query、Rollback。仮想30秒後にstdioツール実行失敗・成功本文なし。SQLiteの別接続で残存0、InUse=0、同じプールで回復。接続先・TDS待機は模擬 |
| Aの既存異常対照 | C01〜C08の異常注入6件、HTTP引数の5条件×両順序、SQLite検索5条件で、それぞれ所定の判定を確認 |
| Python 3.12.14 | T03〜T08既存72件、新規9件、計81件成功。合成制御では正常16要求、正常対照不一致・未競合・原因違い・部分成功・監視期限・回復失敗・解除失敗・所有不一致・残存行等で後続停止。無応答の子を強制停止・回収。診断応答の型・秘密値・同期、初回理由と後始末失敗の併記、中断原本も確認。Mac手順はBash・Zsh各9条件で、実行回数・事前停止・終了コードを模擬照合 |
| 固定Mac候補・一時SQLite | 受理済みAの10要求・20観測・最終8行が成功。追加資材の予行でもAの10要求・20観測、Bの5要求・5観測が成功。SQLiteの異なるSQLエラーを原因未確認に分類し、先行51が残らず、同じ子で次要求が成功。EOF終了0・回収・一時資材削除。Bの状態列は合成、ロックヒント・所有照合はSQLite用に一時コピーで調整 |
| 検査・試験中の修正 | Goの初回統合計測ではSQLite定数SELECTの列型が空で、対象Queryの前に停止した。試験用にINTメタデータを返す既存ドライバ部品を使い、固定JSと製品経路で期限まで到達した。模擬TDSはサンドボックスのbind制限で一度停止し、ローカル模擬のみを許可して成功。リンク時の既知のmacOS 13.0／12.3警告あり。go vet、gofmt、Python・JS・シェル構文、資材ハッシュを確認 |

[Goの追加計測](../../stage04_t08_deadline_test.go) ／ [観測器の単体試験](../../tools/sqlserver-t08/live/observer/main_test.go) ／ [合成回帰](../../tools/sqlserver-t08/live/test_live.py) ／ [SQLite予行](../../tools/sqlserver-t08/live/rehearse.py)

## 後日のMac実施手順

**今回は実行しない。ChatGPTが今回の準備を受理し、ユーザーが実施を決めた後に使用する。**

1. レビューで受理された40桁のコミットIDを用意する。固定候補の保管場所、専用CA、既存の専用ログイン、オフラインGoキャッシュ、既存SSHトンネルを使用する。他の試験は同時に実施しない。
2. 次のコマンドをMacのターミナルで1回実行する。Git 2.21対応のブランチ・HEAD・追跡先・未変更確認、版・資材・CA、SSHによるループバック待受の事前確認に続き、実行器が新しい結果保存先を表示する。
3. 非表示プロンプトに専用ログインの有効なパスワードを入力する。両セッションの読取り専用照合が成功すると、A・Bへ順に進む。途中で停止した場合も終了コードが表示される。実行器の起動前に停止した場合は結果原本は作成されない。

```bash
(
  cd /Users/tota/workspace/codex/NyanQL || exit 1
  printf 'レビューで受理された40桁のコミットIDを入力してください　'
  IFS= read -r t08_reviewed || exit 1
  /bin/bash tools/sqlserver-t08/live/run_mac.sh "$t08_reviewed"
)
```

4. 表示された `T08_exit` と `$HOME/NyanQL-stage04-efb9386/t08-live-*/result.json` の保存先を報告する。成功・失敗・中断・欠落を含む全実行を確認するまで再試験・手動削除は保留する。A・Bの合格判断には原本、対象版・ハッシュ、判定と時刻・後始末、既存の計測を合わせてレビューする。[Mac用の事前確認と1回の起動](../../tools/sqlserver-t08/live/run_mac.sh)


接続経路だけを先に診断する必要が生じた場合は、レビュー後の個別の実施判断で手順2の起動行の末尾に `check` を指定する（同じ `run_mac.sh "$t08_reviewed" check`）。結果は `t08-check-*/result.json` に分けて保存する。通常のliveは事前診断を内蔵するため、追加のcheckは必要ない。

オフライン検証を再現する場合は、Go 1.27.4・固定ドライバを含むオフラインキャッシュ、Python 3.12、固定候補を使い、リポジトリのルートで以下を実行する。

```bash
export GOWORK=off GOTOOLCHAIN=local GOPROXY=off
shasum -a 256 -c tools/sqlserver-t08/live/assets.sha256
go test -mod=readonly -count=3 -run '^TestT08(DeadlineJS|StdioDeadline|Controller|ReadOnly)$' . ./tools/sqlserver-t08/live/observer
go test -mod=readonly -race -count=3 -run '^TestT08(DeadlineJS|StdioDeadline|Controller|ReadOnly)$' . ./tools/sqlserver-t08/live/observer
python3 -E -s -B -m unittest discover -s tools/sqlserver-t08/live
python3 -E -s -B tools/sqlserver-t08/live/rehearse.py
```
