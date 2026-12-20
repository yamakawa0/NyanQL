# 段階04 T04　2Way SQL（R04）

**T04は試験資材作成・単体試験・オフライン検証完了、ChatGPTレビュー待ち。T04の実DB試験は未実施・未判定。** 開発指示書v1.0第5章・第9章と[2026年12月3日の作成者回答](clarifications-2026-12-03.md)に従い、既存の2Way SQLが条件展開後に正しい記号と別引数になり、配布候補の内部SQL APIから期待行を返すことを検査する。[段階04試験計画](stage04-test-plan.md)

準備開始時の `feature/sqlserver` のHEAD・追跡先 `origin/feature/sqlserver` は `9bdb5a84c7db4f6aa97498e8b8dfeb37363bfee4`、作業ツリーはクリーン。固定製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、候補版は `sqlserver-test-efb9386`。製品Goソース、既存Go試験、go.mod、go.sumを固定コミットと照合し、差分0件。追加したGoファイルは試験専用である。

## 検証経路と証跡の範囲

| 区分 | 実行と観測 | 判定範囲 |
| --- | --- | --- |
| A　Go単体・計測（実施済み） | Go 1.27.4。SQL Server方言で、配布用と同じapi.jsonを製品の設定ローダーで読み、初期化済みMCP stdio → 実在するJS → nyanCallMe → 内部SQL APIを通す。36件のケース名・引数生成規則を配布候補と共有し、変換前後のSQL、Query/Exec回数、ドライバが受けた各引数の型・値・順序を独立した期待値で照合。 | 計測用ドライバが固定行を返す。SQLの抽出結果はB、SQL Serverでの実行はCで確認する。段階03初期の設定検証を省略したMCP試験は今回の配布経路の根拠に含めない。 |
| B　固定候補のDuckDB予行（実施済み） | Macで同じJS・APIを本体のMCP stdioから実行し、一時DuckDB上で合成データを検索。36件のSQL応答を固定JSONと照合。 | DuckDBの方言とドライバによる結果。06に方言差があり、08では2,099件も実行する。SQL Serverの上限・記号生成はA、SQL Serverとの実接続・TLSはCで確認する。 |
| C　固定候補の実SQL Server（後日ユーザーが実施） | 専用CA、暗号化必須、証明書検証有効、既存試験ログインで起動し、接続先を先に照合。正常33応答と上限超過を想定した3応答、各失敗直後の正常要求、EOF終了を同一プロセスで検査する。 | 実サーバー上の行・型・順序、引用識別子、境界値と回復を確認する。外部から観測できない変換SQL・引数・失敗原因はAの同一資材の証跡に対応付けてレビューする。 |

[設定](../../tools/sqlserver-t04/api.json)は `two_way` だけをSQL試験用ツールとして公開し、[JS](../../tools/sqlserver-t04/cases.js)がケース名から呼出先と合成入力を決める。実DBモードではT03と同じ接続先照合ツールを先頭に追加する。全SQLはSELECTとVALUESだけで完結する。HTTP待受、恒久表、データ準備用のDDL・DML・権限追加は不要。

## 入力と合格条件

次表の `@pN` はSQL Serverで期待する変換結果。SQLの全文は[13個のテンプレート](../../tools/sqlserver-t04/sql)、36ケースの期待JSON（列名・型・行順を含む）は[固定期待値](../../tools/sqlserver-t04/expected.json)、変換SQLとドライバ引数は[Go計測試験](../../stage04_t04_test.go)に記載した。上限超過の3件では、期待値ファイルの `rows` をDuckDB用、`live_limit` をSQL Server用として使う。

| ケース（要求R04） | 入力、変換SQLと別引数の期待 | 配布候補で期待する結果 |
| --- | --- | --- |
| T04-01 基本・2件 | 単一id=47は `CAST(@p1 AS INTEGER)`。混在はid=71、name=山田、flag=trueの順に `@p1,@p2,@p3`。両SQLとも連番が1から始まる。 | `{"id":47}` と `{"id":71,"name":"山田","flag_value":1}` が各1行。Go計測では整数・文字列・真偽値を別引数のまま検査。 |
| T04-02 反復・1件 | 同じ配列[20,10]を2回、lo=10を2回、hi=25を1回。IN、下限、IN、上限、下限の各出現順で記号1〜7、引数は20,10,10,20,10,25,10。 | id 10,20の2行。 |
| T04-03 IN・4件 | 正式記法は `IN (/*ids*/1)`。配列は空、[20]、[10,20]、[20,20,30]。空は `IN (NULL)` でnameが@p1。作成者例は `IN (@p1,@p2) AND …name = @p3`、引数10,20,山田。重複も各1引数。 | 名前は山田。順に空配列、id 20、id 10と20、id 20。作成者例のdbo.customersを含む原文は既存Go試験で直接照合し、配布試験は同条件のVALUESを使う。 |
| T04-04 条件・6件 | BEGIN内のIFでINの先頭ANDと下限の先頭ORを処理。両採用([10],30)は@p1,@p2、片方なら@p1、両除外ならWHERE・引数なし。隣接回帰ではIF展開後の `/*v*/"sample"` はv指定時だけ@p1。 | 両採用でid 10,30、片方で20または30、両除外で10,20,30。隣接回帰のchosenは指定時「chosen」、省略時は元列の「fallback」。 |
| T04-05 NULL・未指定・5件 | null／省略は@p1,@p2にnilを2回、空文字は空文字を2回。いずれもIFの `v != null` は不成立。数値0とfalseは各1引数でIF成立。IS NULLとCASTを使う。 | (text_value,is_null,included)はnull／省略が(null,1,0)、空文字が("",0,0)。数値0とfalseの(bound_value,included)は(0,1)。Goでは元の整数とboolを区別する。 |
| T04-06 引用・コメント・1件 | 文字列内の二重の単一引用符、二重引用識別子のエスケープ、角括弧の `]]`、行・ブロック・入れ子コメント内の疑似パラメータと疑似指令を保持。real=37だけが@p1。 | (literal_value,quoted_value,bracket_value,bound_value)は `("a'/*fake*/1 /*BEGIN*/",11,22,37)`。実DB用の角括弧と入れ子コメントはAで変換済み、実DBでの解釈はCに残る。 |
| T04-07 入力文字列・6件 | 山田、O'Brien、amount = total、/*note*/、@p17、unknownを順に検索。いずれもWHEREは `d.name = @p1`、引数は元文字列1個。VALUES側に非一致行も置く。 | 最初の5件は順にid 1,2,3,4,5が各1行。unknownは空配列。入力値はSQLの定数データとは別にバインドする。 |
| T04-08 境界・11件 | 1〜Nの昇順配列。通常IN、常に単一値を加えるSQL、IF採用時だけ単一値を加えるSQLで、各SQLの上限2,098件を検査する。 | 次表の境界・回復条件を適用する。 |

### 境界ケースの実行順

合成行のidは1、1,049、2,097、2,098、2,099、2,100。成功時には先頭・途中・末尾の実在行と、配列に入らない行の除外を照合する。下限指定時は別引数2で先頭の1を除外する。Goでは2,098件まで全記号と全引数を検査し、末尾だけの欠落や順番違いも失敗にする。

| 順 | JSケース（08-） | 配列数＋単一値数 | SQL Serverでの期待 | DuckDBでの期待id（昇順） |
| ---: | --- | ---: | --- | --- |
| 1 | 2097 | 2097＋0 | 正常3行 | 1,1049,2097 |
| 2 | 2098 | 2098＋0 | 正常4行 | 1,1049,2097,2098 |
| 3 | over-array | 2099＋0 | 上限超過を想定 | 1,1049,2097,2098,2099 |
| 4 | recover-array | 2098＋0 | 同じSQLで回復、4行 | 1,1049,2097,2098 |
| 5 | extra | 2097＋1 | 正常2行 | 1049,2097 |
| 6 | over-extra | 2098＋1 | 上限超過を想定 | 1049,2097,2098 |
| 7 | recover-extra | 2097＋1 | 同じSQLで回復、2行 | 1049,2097 |
| 8 | exclude | 2098＋0 | 条件除外、正常4行 | 1,1049,2097,2098 |
| 9 | include-control | 2097＋1 | 条件採用、正常2行 | 1049,2097 |
| 10 | over-if | 2098＋1 | 条件採用、上限超過を想定 | 1049,2097,2098 |
| 11 | recover-if | 2098＋0 | 条件除外で回復、4行 | 1,1049,2097,2098 |

Aの3拒否では原因が「SQL Serverのパラメータ数が上限2098件を超えています（必要2099件）」と完全一致し、変換SQLは空、引数はnil。エラー本文にSQLや入力値は含まれなかった。同じJS・引数を通す実設定の計測では各回Query=0、Exec=0。各拒否直後に同一セッションで正常なQueryが1回届いた。

Cの実行器は全要求のJSON-RPC版とIDを照合する。上限ケースに限り、エラー結果のキーが `isError` と `content` だけで、真偽値true、textブロック1個、固定文 `Tool execution failed` と完全一致することを確認する。結果には「共通エラー応答一致」「配布候補単独では未確定」を残す。DB側の構文エラー等も同じ文言になり得るため、その応答単独から原因を判定できない。接続先、同じSQLでの正常対照、超過時の応答、直後の回復、EOF終了とAの原因・呼出し数を合わせて評価する。接続失敗、時間切れ、入力スキーマ拒否、ID・フレーム不一致、予期しない正常／異常応答、回復失敗、異常終了は停止条件。原本の `completed` は手順完了を表し、T04全体の判定はレビューで行う。

## オフラインの実測と判定

2026年12月20日、macOS 26.6 ARM64、Go 1.27.4、go-mssqldb v1.12.0。Goは既存のローカルモジュールを使用した。最初に参照した旧キャッシュはツールチェーン本体が欠けていたため、同じ版の保存済みキャッシュで試験を実行した。

| 観測 | 結果 |
| --- | --- |
| 既存Go試験 | 指定8件すべて成功。`TestSQLServerParameterConversion`（01〜06、作者原文）、`TestSQLServerParameterBoundary`（03・04・08）、`TestSQLServerParameterLimitAcrossRoutes`（08の既存経路）、`TestR04ExistingDialects`（既存4DB）、`TestR08SQLServerConditionalSchema`・`TestR08ConditionalParameterBoundary`（04・条件付き上限／隣接回帰）、`TestR08LoadedSQLAPI`・`TestR08LoadedMCPTools`（実設定、応答・拒否・回復）。 |
| 追加Go試験 | `TestT04LoadedBindings` の36ケースすべて成功。正常33件は各Query=1・Exec=0、上限超過3件は各0回。`TestT04FollowingParameter` は6種の字句直後の正規パラメータを検査。最終の通常・競合検出付き実行は各10試験成功、失敗・スキップ0。 |
| 合成判定器・実行制御 | [Python回帰試験](../../tools/sqlserver-t04/test_t04.py)4件すべて成功。列・値・型（trueと1、falseと0）、順序・件数、null・空文字・空配列、MCP二表現の相違、共通エラーの形・文言を検査。模擬子で接続先不一致、異常終了、期限超過、ID不一致、スキーマエラー、秘密値混入、回復失敗を検出し、後続停止・子回収・一時資材削除を確認。過去結果の上書きなし。 |
| 固定配布候補の最終予行 | 16:45:52.605〜16:45:53.399 JST、PID 63637。MCP初期化、ツール一覧、36応答すべてが期待どおり。EOF終了コード0、強制終了なし、子回収・一時資材削除済み、秘密情報検査PASS。原本はシステム一時ディレクトリの `t04-offline-bw14dl7p/result.json`、SHA-256 `1a7b254d9c743d3111cd2a2ef2e55bd7f1d08b50a98455b7a7e4bacfcc2b8e3d`。 |

初回DuckDB予行は06のbound_valueのJSON型不一致で停止し、診断実行でも期待37に対してnullを確認した。固定コードの2WayスキャナーはSQL Server方言で入れ子コメント全体を読み、DuckDB方言では最初の閉じ記号までを読む。予行では06の一時コピーで角括弧を二重引用識別子にし、入れ子コメントを通常コメントにした。また、正規の引数の射影に明示的なINTEGERへのCASTを置き、両方言で数値の返却型を固定した。実DB用SQLには元の角括弧・入れ子コメントを保持した。行の期待値は変更していない。修正後のDuckDB予行は開発時・最終版とも36件成功。

初回の合成回帰では、T03の成功応答用検査がMCPの平文エラーまでJSONとして解析し、最初の上限ケースで停止した。T04の上限ケース専用に平文の厳密な照合を追加した。修正後は3回の共通エラーと各直後の回復を含めて完走し、異常系は指定した段階で停止した。製品とT01〜T03の資材には変更を加えていない。

## 資材の同一性

| 対象 | SHA-256 |
| --- | --- |
| macOS ARM64候補ZIP | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
| 展開済み本体 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` |
| [T04資材一覧（20件）](../../tools/sqlserver-t04/assets.sha256) | `a58d17b256762da4c5baa6d84ef90f6154813536f76110d8a909d5d704d3c238` |
| [再利用するT03一覧（19件）](../../tools/sqlserver-t03/assets.sha256) | `9fbd6c2a20884063974e87bad81476a16596c0615d33b7f2bc7b477d98ccc746` |

[実行器](../../tools/sqlserver-t04/t04.py)は起動前に候補と両一覧を照合する。T03から再利用するのはstdioのフレーム・期限監視、JSON結果比較、接続先・ログ・秘密情報の検査、結果保存である。正常時にはtextとstructuredContent、内部SQL APIの成功・数値ステータス200、列名・型・値・件数・行順の一致が必要。

## レビュー後にMacで実施する手順

1. T04準備のレビュー後、実DB試験の実施が決まった時点でユーザーが対話端末を使う。レビュー済みのコミットと作業ツリー、固定候補・一覧を確認する。

   ```bash
   cd /Users/tota/workspace/codex/NyanQL
   git status --short --branch && git rev-parse HEAD
   shasum -a 256 tools/sqlserver-t04/assets.sha256 tools/sqlserver-t03/assets.sha256
   shasum -a 256 -c tools/sqlserver-t04/assets.sha256
   (cd tools && shasum -a 256 -c sqlserver-t03/assets.sha256)
   (cd "$HOME/NyanQL-stage04-efb9386" && shasum -a 256 NyanQL_macos-arm64.zip extracted/release_package/NyanQL)
   ```

2. 実DBにはT03と同じ許可済みの接続経路、専用CA、既存試験ログインを用意する。実行器の接続先はループバックの11433番、DBは `nyanql_sqlserver_test`、ログインは `nyanql_probe_login`、CAは `$HOME/.config/nyanql-probe/ca.pem`、証明書検証有効、最大・アイドル各2接続。一時ログインや管理者への切替はない。Mac上で次を1回実行し、非表示プロンプトに入力する。

   ```bash
   "$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t04/t04.py live
   printf 'T04_exit=%s\n' "$?"
   ```

3. 実行器が冒頭に表示する `$HOME/NyanQL-stage04-efb9386/t04-live-*/result.json` のパスと終了コードを伝える。成功・失敗・中断ごとに新しい保存先を使う。起動／各応答の期限は45秒、EOFから正常終了は8秒。想定外の応答・停止・中断は、取得できた結果と停止段階を報告し、原因確認まで再実行を保留する。資格情報、CA、接続文字列、生ログは送付不要。

オフラインだけを再現する場合はリポジトリルートで次を実行する。DuckDBモードは実資格情報を読まず、端末にシステム一時ディレクトリの結果パスを表示する。

```bash
"$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t04/test_t04.py -v
"$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/python/bin/python3" -E -s -B tools/sqlserver-t04/t04.py offline
```

Go 1.27.4と固定依存が利用できる環境では、同じルートから次のコマンドでAを再現できる。

```bash
go test -mod=readonly -count=1 -run '^Test(T04(LoadedBindings|FollowingParameter)|SQLServerParameter(Conversion|Boundary|LimitAcrossRoutes)|R04ExistingDialects|R08(SQLServerConditionalSchema|LoadedSQLAPI|LoadedMCPTools|ConditionalParameterBoundary))$' .
```

**残件**　指定環境でのT04実DB結果とレビュー。T02-BのB03・B04、失敗時・回復時のB05は引き続き未承認・未実施。一時ログインと対応DBユーザーの後始末は試験終了または見送り後。T02全体・T04全体・段階04全体は未判定。
