# 段階04 T13-C-1　MySQL既存互換性

**C-1の試験準備・単体試験・オフライン検証はChatGPTレビュー受理済み。** 2026年12月24日、macOS 26.6 ARM64、Go 1.27.4（CGO有効）。通常・raceのそれぞれで基準版と固定製品の各76要求を照合し、固定期待値との不一致、版間差異はともに0件。12月24日にユーザーが専用環境での実比較を承認。初回実比較は基準版のC02-bindで停止。修正資材の再レビュー受理後、[第2回実MySQL比較](stage04-t13-mysql-live.md#t13-c2-second-live)で両版各76要求・確定行の一致を確認した。単体試験及び実DB試験はChatGPT総合レビュー待ち。[初回失敗記録](stage04-t13-mysql-live.md#t13-c2-first-live)。A・Bは指定範囲で合格、C全体・T13全体・段階04全体は未判定。[段階04試験計画](stage04-test-plan.md) ／ [T13-A](stage04-t13.md) ／ [T13-Bの総合レビュー](stage04-t13-postgres.md#t13-b-approved)

## 両版の製品処理とドライバ

基準は `f92cf355f44ee687e35422d23a89cde369c69414`（v1.0.25）、固定製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`（sqlserver-test-efb9386）。両版のmain.go、go.mod、go.sumを照合した。MySQLの依存はともにgo-sql-driver/mysql v1.8.1で検証値も一致した。各Gitオブジェクトから一時テストバイナリを別々にビルドした。保管済み基準版本体、候補本体とZIPのSHA-256は[T13-Aの同一性表](stage04-t13.md)の値と一致した。[基準版](https://github.com/yamakawa0/NyanQL/blob/f92cf355f44ee687e35422d23a89cde369c69414/main.go) ／ [固定製品](https://github.com/yamakawa0/NyanQL/blob/efb9386a678aeb4180381e5455aa9d9f6e10e0a8/main.go)

| 観点 | 製品ソース・固定ドライバから確認した契約 | 今回の計測と実DBに残す確認 |
| --- | --- | --- |
| 旧設定と接続 | 両版ともDBType=mysql、DBHost、文字列DBPort、DBUser、DBPassword、DBNameを使い、TCPのホスト・ポートとDB名を組み立てる。DSNにオプションを追加しない。接続プールは最大使用数・アイドル数・有効期間の既存設定を使用。 | 各版の専用子で製品connectDBを呼び、固定ドライバのDialフックで合成ループバック宛ての選択1回を確認してOS接続前に停止した。業務試験は最大1接続、各要求直後InUse=0。 |
| バインドとTx | MySQLは位置順の `?` と別引数を使う。従来の2Way条件と配列展開、引用文字列・識別子・コメントの処理を通る。ドライバ既定はinterpolateParams=false、multiStatements=false。 | SQL全文・別引数の個数、型、順序、値をドライバ境界で照合。複数SQLは個々の呼出しが同じTxに入ることを検査。実ドライバのprepareやプロトコル上の送信回数は未計測。 |
| 参照と更新 | 参照はQueryとRowsToJSON、通常DMLはExecとRowsAffected。clientFoundRows=falseの既定ではUPDATEは実際に変更した行を数える。 | 同値の既存行と存在しない行を別要求にした。各要求の変換SQL・戻り件数・直後の行集合が一致。MySQLのUPDATE件数規則はSQLite委譲時に模擬した。 |
| 列型・日時 | ColumnTypesのDatabaseTypeName・ScanTypeはフィールド型、フラグ、文字集合に依存する。nullable整数のScanTypeはsql.NullInt64、日時はsql.NullTimeになり得る。parseTime=falseの場合、日付・日時の取得値はバイト列。loc既定UTCとサーバーのsession time_zoneは別の設定。 | 21列の合成driver.Valueから共通JSON変換までを照合した。実サーバーのColumnTypes、Scan先のGo型、TIMESTAMPのセッション変換は後日同じ種データで採取する。 |
| 文字集合・認証 | charset、collation、TLS、サーバータイムゾーンをDSNで明示していない。v1.8.1は照合順序の指定が空ならhandshakeでutf8mb4_general_ciを選ぶ。AllowNativePasswords既定trueはクライアント側の許容設定。 | 実効照合順序、文字集合、SQLモード、実際の認証プラグイン・接続条件は未観測。既存サービスの認証設定は調査対象外。 |

固定ドライバのdsn.go、packets.go、fields.go、errors.goを確認した。例えばDOUBLEの取得値はfloat64、符号付き整数はint64、DECIMAL・BIT・日時・文字列・バイナリの代表値は[]byteとなる。製品の既存4DB共通変換はバイト列の内容に応じて文字列またはJSONとして公開する。MySQLの主キー違反には番号とSQLStateを持つMySQLErrorを使う。今回の型行と拒否はこの境界で合成した。[ドライバの設定](https://github.com/go-sql-driver/mysql/blob/v1.8.1/README.md) ／ [パケットと取得型](https://github.com/go-sql-driver/mysql/blob/v1.8.1/packets.go) ／ [列メタデータ](https://github.com/go-sql-driver/mysql/blob/v1.8.1/fields.go)

## ケース別の固定期待値と実測

両版は別々の一時SQLiteで同じ13群を開始する。初期行は1／日本語、2／山田。製品の設定構造・API定義、JS、SQL変換、応答生成、MCP stdioを使用する。各応答を親へ返す直前に、その要求で実行されたSQLとTx・解放の全順序を固定計画と照合する。親はMCPの両表現、更新ログ・原因・JS進捗、別の読取り専用接続が取得した確定行全件を照合してから次を送る。1版ずつ固定期待を満たした結果を、版間でも照合する。[固定ケース・引数・期待する呼出し](../../tools/sqlserver-t13-mysql/mysql_plan.py) ／ [共通ケース](../../tools/sqlserver-t13/plan.py) ／ [MySQL用SQL](../../tools/sqlserver-t13-mysql/mysql.json) ／ [実際のJS経路](../../tools/sqlserver-t13-mysql/entry.js)

| ケース | 固定期待値と判定根拠 | 基準版／固定製品 |
| --- | --- | ---: |
| C01 接続・再起動 | 両MCP経路で合成DB名・版・セッション番号を照合。別起動でキー10の追加後の全3行を再取得。各起動で製品版・プロトコル版・tools/listのスキーマも一致。 | 4／4一致 |
| C02 2Way | 日本語・引用符を含む同一文字列と数値37を文字列、数値、同じ文字列の順でバインド。NULL・未指定はnil。空文字・0・falseは別引数。INの空／単一／複数／重複で0／1／2／1行、条件採用／除外で1／2行。二重バッククォートを含む列名と引用内・コメント内の擬似引数を保持。 | 22／22一致 |
| C03 参照 | 全2行、JOINで相手のラベル2行、COUNT=2・SUM=3、サブクエリで山田、CTEでID 2、LPADで文字列002。SUMは符号付きへ明示変換。0行時はC02で子APIのresult=[]と直接呼出しのnullを確認。 | 12／12一致 |
| C04 更新 | 各経路でINSERT 1、UPDATE 1、同値UPDATE 0、不在UPDATE 0、重複拒否、回復INSERT 1、DELETE 1、不在DELETE 0。子APIのresult={}と件数ログ、直接呼出しの整数rowsAffected、全行のキー・値を照合。 | 16／16一致 |
| C05 型 | 21列を両経路で取得。下表のGo型と公開値を照合。 | 2／2一致 |
| C06 Tx | 複数SQLと共有JSで31・32をCommit。後続の重複、JSの明示例外、例外捕捉の4拒否では先行31が残らず初期2行を維持。各直後の独立要求で60を保存。 | 10／10一致 |
| C07 API | schema必須のrouteを除くと引数拒否、Begin・Query・Execすべて0。直後の正常SELECTで初期2行。子APIと直接SQLはC01〜06でも使用。HTTP Recorderの1要求では文字列引数37、Query 1、公開JSON・出力スキーマ・接続返却が一致（76要求の外数）。 | 2／2一致 |
| C08 出力上限 | 最大1行に対して0行・1行を許可し、2行で固定の行数原因と共通エラー。最大10バイトに対してコンパクトJSONの9バイト・10バイトを許可し、19バイトで固定のサイズ原因と共通エラー。各拒否に部分結果はなく、直後のキー2取得成功。 | 8／8一致 |

Aの68要求を出発点に、空文字・0・falseの組、MySQL引用の組、同値更新をそれぞれ両経路に追加し、行数・バイト数の境界内対照を各1件追加した。これで76要求となる。PostgreSQLのRETURNINGは計画に含めない。例えばINの入力が2,1なら変換後は `WHERE id IN (?,?) ORDER BY id`、別引数は2,1、結果は主キー順の1,2。同値更新では `UPDATE items SET label=? WHERE id=?` に更新、10の順に渡し、不在更新では対象外、90となる。全SQL・引数型・順序と公開期待値は上記の固定計画から要求ごとに再構成できる。

| C05の列 | 注入したGo値と両製品の公開結果 |
| --- | --- |
| txt、empty_text、missing、fixed_text | VARCHARの「猫🌸」と空文字、NULL、CHARの「A」。バイト列は文字列、nilはJSON null。 |
| n、whole、fraction、amount | int64の−2と9007199254740991、float64の1.25はJSON数値。DECIMAL(24,4)のバイト列は文字列 `1234567890123456.2500` で末尾0を保持。 |
| bit_col、flag | BIT(1)の1バイトはU+0001の文字列。BOOLEAN相当の整数1はJSON数値1。 |
| day、clock、stamp、zoned | DATE・TIMEはそれぞれ文字列 `2026-01-02`、`03:04:05`。DATETIME・TIMESTAMPは `2026-01-02 03:04:05`。UTCオフセットの付与は期待しない。 |
| raw_fixed、raw_var、raw_blob、empty_blob | BINARY(2)はAと末尾NUL、VARBINARYは1バイトのNUL、BLOBはab、長さ0のBLOBは空文字として公開。NULLと区別した。 |
| json_text、json_blob、doc | オブジェクト表記のTEXTとBLOBは両方とも同じJSONオブジェクト、JSON列の配列表記は整数1を含む配列。文字列風の列名だけでは公開型を決められない。 |

## 実行結果と判定器の対照

| 計測単位（版別・各モード） | 固定期待 | 基準版 | 固定製品 |
| --- | ---: | ---: | ---: |
| 群／stdio起動／業務要求 | 13／23／76 | 13／23／76 | 13／23／76 |
| 正常／期待拒否／回復（正常の内数） | 67／9／9 | 67／9／9 | 67／9／9 |
| 要求後の全行照合／使用中接続 | 76／常に0 | 76／常に0 | 76／常に0 |
| Query／Rows.Close／Exec | 49／49／31 | 49／49／31 | 49／49／31 |
| 成功ExecのRowsAffected 1件／0件、違反Exec | 20／6／5 | 20／6／5 | 20／6／5 |
| Begin／Commit／Rollback | 75／67／8 | 75／67／8 | 75／67／8 |

通常とraceで同じ結果を得た。各モードで製品ソース由来の46子がEOF・終了0、強制終了0、回収済み。専用SQLite・一時バイナリを含む作業領域を削除した。実MySQLの実行回数は0。ツールの入力スキーマによる業務実行前の拒否1件はTxを開始しない。DB起因として扱うのはSQLiteの主キー重複を固定の模擬1062／23000に対応付けた条件だけで、JSの明示例外や上限は別の原因として照合した。LPADはドライバ境界で変換前の全文を計測してからSQLiteのprintfに委譲した。MySQLのidentity、型行、同値更新、エラーのサーバー表記は実DBで再確認を要する。

- Goの `TestT13MySQLTraceGate` は実際の応答書込み口で、正常では1応答を親へ渡し、SQL省略・重複・逆順、型・値違い、件数違い、Rows未解放、Tx外の計8対照では出力0を確認した。両版の通常・raceで成功した。
- PythonのC-1回帰6件は記号・別引数・順序、型付きバイト列、更新対象の存在、DECIMAL末尾0、JSON型・NULL・空値、原因・部分結果、Rollback後の残存、Commit欠落、回復失敗、同じ誤応答を両版から受ける場合を検査する。後始末の合成失敗では元の失敗理由を保持し、別に後始末未確認を報告した。[異常対照](../../tools/sqlserver-t13-mysql/test_mysql.py)
- 業務送信から応答までの追跡、先行・断片応答、期限、原因ログと更新ログの帰属は、T10・T11・T13-Aの親実行器を再利用した。別プロセスとのパイプ、未完了行、期限超過、後続停止、書込み再送防止、回収の既存対照も再実行した。関連PythonはT10 stdio 8、T11レビュー8、T12-A 10・射影14・隔離12、T13-A 9・B-1 6・B-2模擬25、C-1 6の計98件。失敗・スキップ0。
- 現行ツリーの関連Go 14試験を通常・raceで実行し、全件成功。R04既存方言、R05分類、R06既存DBのJSON、R07 Tx、R08 SQL API、T12検査SQL、T13のSQLite・HTTP Recorder・PostgreSQL模擬宛先・MySQLの対照を含む。go vet、gofmt、Python・JS・JSON構文、ローカルリンクと差分の空白検査を行った。
- 準備中のGoビルドは既定のCommandLineToolsパス欠落で停止した。既設XcodeをプロセスのDEVELOPER_DIRに指定。続いてHTTP試験のヘルパーへstringを渡したためコンパイルで停止し、実際の引数型に合わせてバイト列に修正した。いずれも業務比較の開始前。最終の通常・raceではリンカーのmacOS配備対象版の警告（13.0／12.3）が出たが、macOS 26.6でビルド・実行・終了に成功した。他のmacOSでの動作は未確認。

[親実行器](../../tools/sqlserver-t13-mysql/compare_mysql.py)をGo 1.27.4、CGO、既存モジュールキャッシュ、GOPROXY=offで `python3 -B tools/sqlserver-t13-mysql/compare_mysql.py` と同コマンドの `--race` で実行する。[C-1受理時の資材一覧](https://github.com/yamakawa0/NyanQL/blob/399aae968ec4fc94cd8a6c2bec061ad209687f1c/tools/sqlserver-t13-mysql/assets.sha256)は8エントリー、当時の一覧SHA-256は `19c22504d5e99b276ee911e8a8b7eb09f0bc9d6659d7df65c8412cca79f3dd3f`。既存17一覧267エントリー、A受理時11件とB-2旧7件も照合した。過去一覧のmain_test.goはその一覧時点のGitオブジェクトを使用した。[Go計測器と試験](../../main_test.go)

C02-bindは初回実MySQL比較後に列別名と経路別の固定入力を訂正した。上記のC-1受理時の実測を保持し、修正後の両版の通常・race計測、現行一覧のハッシュを[T13-C2-01・02の修正と再検証](stage04-t13-mysql-live.md#t13-c2-retry-prep)に記録した。

## C-1時点の環境候補の比較

一般ユーザーで既設の実行ファイル・導入先・共有資材を確認した。Homebrewのmysql、mysqld、mysqladminは8.3.0（keg 8.3.0_1、arm64）。既定設定を読まない版表示と配布資材の確認まで行い、文字集合定義と英語メッセージ資材が存在した。専用インスタンスの初期化・起動・認証は未検証。一時領域に使うボリュームの作業中の空きは約3.5〜4 GiBで変動する。

| 優先順位・方式 | 現在の証跡 | 費用・影響・成立条件 |
| --- | --- | --- |
| 1　開発Macの既設MySQL 8.3.0 | 実行・管理資材を確認。Mach-Oの固定候補から専用ループバックTCPで接続する設計。 | 新規導入・追加費用なしが見込める。MacのCPU・メモリ・ディスクを一時使用する。容量・ポート・待受範囲・停止削除の実証とユーザー承認が条件。 |
| 2　Macの既設コンテナと取得済みイメージ | 通常の探索範囲でDocker、Podman、Colima等の利用可能なCLI・標準ソケット・アプリを確認できなかった。ローカルイメージの有無は未確認。 | エンジンと適合する既取得MySQLイメージを確認できた場合に再検討。ループバックだけへのポート公開・専用ボリューム・資源余裕が必要。 |
| 3　既存の隔離環境 | Windows 11 Home x64等の実機での導入・経路は未確認。標準探索範囲でMariaDB実行資材も確認できず。 | ユーザー作業と固定Mac候補からの隔離経路が増える。MariaDB単独の結果はMySQLの正式判定に算入しない。メモリ2GBの既存VPSはSQL Server等が稼働するため同居を前提にしない。 |
| 4　追加導入 | MySQL新規導入、コンテナエンジン・イメージ取得とも今回の対象外。 | ダウンロード・容量・保守負担、費用の有無、別承認を要する。既設方式を優先する。 |

### 承認後に検証する専用インスタンス

1. 試験単位で所有する0700の新規ルートにdata、tmp、ログ、ソケット、PID、認証ファイルを分離し、排他・空き容量・上限時間・必要メモリを確認する。版・所有者・実パス・既存データとの非重複を確認できた領域だけを初期化する。既存サービス管理機能を使わず、今回起動した直系子のPIDを追跡する。[MySQLの複数インスタンス](https://dev.mysql.com/doc/refman/8.4/en/multiple-servers.html)
2. 専用ホームと明示的な最小環境で実行する。サーバーは引数先頭の `--no-defaults` と専用データ領域を使用。クライアントのログインパスも含め、既存設定・環境・認証ファイルを継承しないことを事前に検証する。専用ボリュームを使う場合も既存dataをマウントしない。
3. クラシックプロトコルのTCPを127.0.0.1だけに制限し、非既定ポート候補55432を実行直前に照合する。競合時は開始前に停止。X Pluginを明示的に無効にし、管理用TCPやIPv6を含む想定外の待受けがないことを専用PIDの全待受けで確認する。管理用Unixソケット・ロックファイルも専用ルート内に置く。8.4の設計資料に対応するオプション・実効値を、採用する8.3.0で事前確認する。[X Pluginの無効化](https://dev.mysql.com/doc/refman/8.4/en/x-plugin-disabling.html)
4. 管理ロールで専用DB・InnoDB表を作り、製品は必要なSELECT・DMLだけ、独立観測はSELECTだけの専用非管理者を使用する。各資格情報はその回限りとし、実行引数・ログ・結果原本へ記録しない。最初の書込み前にサーバーUUID・版・ポート・DB・CURRENT_USER、専用データ領域・所有PIDの対応、両接続の正で異なるCONNECTION_IDを照合する。各版・群に独立した初期状態を用意する。[予定する表と種データ](../../tools/sqlserver-t13-mysql/seed.sql)
5. mysql側の実効認証方式、engine、文字集合・照合順序、sql_mode、time_zone、日時精度を記録する。UTCなど同じセッション条件を両版に適用し、基準版で同値更新、1062／23000と実際のエラー表記、CTE・LPAD、21列のDatabaseTypeName・ScanType・取得Go型と公開JSONを照合する。想定外なら証跡を保存し、原因評価を先に行う。配布本体の業務応答・確定行と、独立ドライバでの計測を別々に記録する。
6. 所有・識別・同期・期限のどれかが未確認なら後続要求を止め、書込みを再送しない。管理接続は専用PID・UUID・データ領域を再照合し、所有が確定したサーバーを正常停止・回収する。待受けとソケットの解放、専用資格情報・ディレクトリの削除と不存在を検証する。所有や停止が未確認なら残存の可能性と最初の理由を残し、既存サービス・既存表を操作しない。

この比較の後、2026年12月24日にユーザーが既設8.3.0方式を選定し、MySQL専用の実施範囲を明示的に承認した。初回は基準版のC01-versionが一致し、C02-bindの想定外のエラーで停止した。第2回は両版・両経路とも同じ固定文字列とJSON数値37を取得し、C01〜C08を完走した。[初回失敗記録](stage04-t13-mysql-live.md#t13-c2-first-live) ／ [第2回実MySQL比較](stage04-t13-mysql-live.md#t13-c2-second-live)。[承認の範囲と実施手順](stage04-t13-mysql-live.md)
