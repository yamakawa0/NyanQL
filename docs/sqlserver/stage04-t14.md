# 段階04 T14-A　配布候補の既存証跡と3 OSの試験計画

**T14-Aは準備・既存証跡評価完了、ChatGPTレビュー待ち。** macOS ARM64は固定配布物で実施済みの主要試験を判定材料として提出する。Windows x64とLinux x64は配布候補・実行証跡とも未取得。各OSとT14全体は未判定。開発指示書第10章R01・T14、第10.1節の3 OS表、第11章の提出条件に従い、判定単位を「展開した候補 × 実行OS・CPU × 実SQL Server版・認証条件」とする。[段階04試験計画](stage04-test-plan.md)

| 実行OS | ビルドと配布物 | 実SQL Serverと主要試験 | レビューに提出できる範囲 |
| --- | --- | --- | --- |
| macOS 26.6 ARM64 | 固定コミットからGo 1.27.4・CGO有効で作成したZIPと本体が現存 | Ubuntu 24.04.4 LTS x86_64上の17.0.5065.9 Standard Developer Edition (64-bit)、互換性170、SQL認証。起動・再起動、参照・更新・型・Rollbackと独立観測あり | 下表の同一候補・同一環境でR01の主要項目に実測あり。Macの合否判定を依頼する |
| Windows x64 | 既設Windows 11 Homeが実行先の第一候補。PE x64候補のビルド先未確定 | 同じ専用サーバー・DB・ログインを計画。経路、証明書検証、展開・実行はいずれも未確認 | 実機での環境確認後、OS固有ZIPと全代表ケースの実測が必要 |
| Linux x64 | x86_64のビルド先と実行先はともに未確定。ELF x86-64候補なし | 同じ専用サーバーを計画。Linuxクライアントからの接続・主要ケースは未実施 | 許可済み実行先のABI・依存・負荷・経路を確認後、同じ手順で実測する |

SQL Server 2022、他のエディション・認証方式、顧客必須の版・構成は証跡の範囲外。Mac IntelとLinux ARM64も未評価。正式な対応表は各組合せの実機証跡と責任者の承認後に作成する。

<a id="t14-package"></a>

## 固定候補と現在の製品の照合

固定製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、組込み版は `sqlserver-test-efb9386`。今回の開発基準は `947fcb8be8b17213a57809642f403ca0fc07ee1d`。T01は空のビルド先に固定製品を展開し、Go 1.27.4、Xcode 13.3・Apple clang 13.1.6・SDK 12.3、`CGO_ENABLED=1`、`GOOS=darwin GOARCH=arm64`、releaseモードで `main.go` をビルドした。版は `-X main.buildVersion=sqlserver-test-efb9386` で付与した。対象13.0／12.3の既知のリンク警告を含む。[T01のビルド条件と配布記録](stage04-t01.md)

| 読取り照合 | T14-Aで確認した結果 |
| --- | --- |
| 固定ZIP | SHA-256 `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832`。CRC照合成功。36ファイル・11ディレクトリエントリ。 |
| 本体 | ZIP内・展開済み・ビルド時保管本体のSHA-256はいずれも `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02`。Mach-O 64-bit arm64。組込み情報はGo 1.27.4、darwin/arm64、CGO=1、固定版識別値、go-mssqldb v1.12.0と一致。 |
| 動的依存 | `otool -L` でCoreFoundation、Security、libresolv.9、libc++.1、libSystem.B。T01はSQL Server用ODBC追加なしで実接続。今回の既定の開発者ディレクトリではotoolの呼出しに失敗したが、T01と同じ既設Xcodeをそのプロセスの `DEVELOPER_DIR` に指定して照合できた。 |
| 同梱ファイル | ZIP内と展開先は全件一致。本体以外の35件は固定Gitオブジェクトとバイト一致。`README.md`・`LICENSE.md`・`SQLSERVER-LICENSES.txt`・`config.json`・`api.json`・`stamps.db`、`javascript/` 10件・`logs/` 1件・`sql/` 16件・`ssl/` 2件。現在の配布対象と突き合わせて追加・欠落0件。 |
| 現在までの変更 | 製品Goソース3件、go.mod・go.sum、build.sh・release.ymlのGitオブジェクト一致。実行時の設定、SQL、JS、DB、同梱SSL資材、ライセンス通知も一致。35件中34件が現在のGitと一致し、差分1件は配布READMEのWHERE IN配列、一意な列名と可変射影の説明。配布対象外の差分は開発文書25件、試験ツール275件、ルートのGo試験7件。 |

READMEだけを差し替えた将来のZIPでも、別の配布物として全件一覧・両ハッシュ・権限・通知・展開後起動を再照合し、既存本体・実行資材と一致すれば機能実測を参照できる。SQL・JS・設定・同梱DBが変われば利用経路と確定行を再試験する。製品・依存・ビルド条件・対象OSが変わる場合は新しい本体としてビルド情報、動的依存と下記主要試験を取得する。既存の3ファイル構成を維持し、1ファイル化の要否・時期は保留。

<a id="t14-mac"></a>

## Macの実DB原本とR01の対応

表の各行は上記ZIPの展開本体、macOS 26.6 ARM64、同じ専用SQL Serverを使用した受理済みのMCP stdio実測。原本内のZIP・本体識別値および原本自体のSHA-256を保存ファイルと受理記録に照合した。固定期待値・SQL・JSは各リンク先にある。公開行の全内容、精度・JSON型などは受信時の検査であり、原本から再確認した結果には件数・一致判定・終了状態等が含まれる。

| 証跡 | 主要機能、固定期待値と実測・判定 | 結果原本のSHA-256 |
| --- | --- | --- |
| [T01](stage04-t01.md) | 展開本体から専用DB・ログイン・サーバー製品情報を照合。`SELECT 1 AS ok` は数値1の1行。PID 31619と31620で各1回成功、各EOF終了0・強制なし。再起動時もSPID 73。専用CA、暗号化必須・証明書検証有効。DMV権限がなくencrypt_optionは未実測。 | `938d7f8cb1ae76047790902c7a01c05895ef0e8f3e0f99d62ac412e1b3f96c49` |
| [T03](stage04-t03.md#t03-live) | 接続照合＋参照8要求。WHEREの引数minimum=19で(102,20),(103,20)、20で0件。件数・固定行順が一致。 | `643a9f4a4e971b8c11a09bbb1be120791f944a871a435b072e1fe21da747b80b` |
| [T04](stage04-t04.md#t04-live) | 2Way SQLのIN配列、条件展開、別引数境界。接続照合＋36件、正常33、2,099引数を与えた3件は期待共通エラー、直後の3要求成功。内部原因・Query回数はGo計測で補う。 | `7ccdf5972541580e4fabc05e8654855c807b31f457c7dc9318d3abcd45c77642` |
| [T05](stage04-t05.md#t05-live) | A・B各8操作。INSERT 2、UPDATE 1／0、重複拒否、回復1、DELETE 1／0／1。各経路の確定行数2,2,2,2,2,1,1,0と対象外行が一致。 | `e5213bb2fadeaaa1c5499ad589c04ad0a7a80a271f6e5c292c8301f1a3a824ac` |
| [T06](stage04-t06.md#t06-live) | INSERT・UPDATE・DELETEのOUTPUT、OUTPUT INTOと採番IDを元表・退避表に照合。例：K1の旧「山田」→新「更新」、同じID。正常28・期待エラー2、操作前後120観測、両経路末尾で両表空。 | `9a9454d6e04aa758663118e76b9ea692d717615c778091425d6729294b3df1da` |
| [T07再試験](stage04-t07.md#t07-live-02) | B・C各7要求、Commitで2行、2文目のNOT NULL／主キー違反後に先行行は不在。期待エラー6件は経路と原因が一致、直後の回復6件を含む正常8件。別接続28観測、最終16行一致。初回は観測器の接続先照合で停止。 | `4f161eba3db35ac78dd14de870f32b505bcb89e4b20e0fbf62c8def5b20417f7` |
| [T08-A・B](stage04-t08-ab.md#t08-ab-live-01) | 10＋6要求。ロック待ち拒否は1222分類、期限時は30.0328秒で固定エラー、回復成功、先行41・51不在で最終8行維持。stdioは逐次実行。 | `15bee187f1b43e73fbed5e347486f975da11a7f063e83c25fe535baf98963a6e` |
| [T08-C第4回](stage04-t08-c.md#t08-c-live-04) | 対象3切断・独立回復3・計4接続世代。未確定201・202は残らず、応答喪失時に確定済みの501/11・501/22は各1行。最終3行一致。過去3回の失敗を保持。 | `8c00587ab29c6f0408c5072f0345ec4202b4095b6a6d6e6314aa19d92cb009d1` |
| [T09](stage04-t09.md#t09-live) | BIGINT・DECIMAL(38,18)を文字列で保存・キー再取得、末尾0と小数第18位まで照合。180要求、正常126・期待拒否54、最終24行一致。 | `23972a565b2cae88569ab8e2b76c3266d5abadae8708863f6787234f95384a57` |
| [T10](stage04-t10.md#t10-live) | 日本語・SQL NULL・固定長・日時の型と値を照合。各43ケースを2経路で保存・再取得。172要求、初期を含む173観測、最終86行・全20列一致。 | `74bd1ca140eacc5c2ae1353783cb13eae25c6a44e724e07abb9be80991121d20` |
| [T11](stage04-t11.md#t11-live) | VARBINARYのBase64復元、GUIDのバイト順・正規表記、行数・サイズ上限。60要求、正常52（回復8含む）、期待拒否8。2製品ともEOF終了・回収。 | `51f5c42cf1bce54012205893bb8f98e0252e725440862f8ea7c85433d481a1aa` |

この11原本に加え、T02-B正常接続、T07初回、T08-Cの先行3回、T12-D射影、T13-Aの2回・Bの1回・Cの2回を合わせて計22原本のハッシュを照合した。T12-D射影は専用Go試験バイナリ、T13は旧4DB比較。Go計測のQuery・Exec回数、HTTP Recorder、SQLite・DuckDB予行、模擬TDSの送信回数は個別の補足証跡である。SQL Server内部の実行回数、Rollback完了時刻、物理接続再利用は公開応答・SPIDだけから確定できない。

同じ候補・同じ組合せで各主要項目が既に観測されており、Macの追加実DB試験は提案しない。T01の旧起動設定はプール上限2。後続の更新・型試験は製品1＋独立観測1の実績を使う。顧客指定の別サーバー版・認証方式が新たに必須となれば、その組合せについて接続・主要ケースを追加する。T02-Bの失敗認証、T12-Bの隔離実証、T12-C・T12-Dの固定候補HTTP／実同時要求は別試験の残件である。

## OS別のビルド・引渡し条件

3 OS共通で固定製品のGitオブジェクトを使い、Go 1.27.4、CGO=1、`main.go`、固定版のldflags、go.mod/go.sumを記録する。Windowsは `GOOS=windows GOARCH=amd64`、Linuxは `GOOS=linux GOARCH=amd64`。固定Go・依存キャッシュを使い、T01と同じく `GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOFLAGS=-mod=readonly` を指定する。go-mssqldb v1.12.0のほか、同じ本体に入るgo-sqlite3 v1.14.29、duckdb-go/v2 v2.5.2とプラットフォーム別bindings v0.1.23、mysql v1.8.1、lib/pq v1.10.9も固定する。ビルド環境では対象用C/C++コンパイラ・リンカと適合するネイティブライブラリが必要。実行環境では本体の依存DLL・共有ライブラリの解決と、追加SQL Server用ODBCを導入せずに実接続できることを別々に確認する。[go.mod](../../go.mod) ／ [GoのCGO・クロスコンパイラの仕様](https://pkg.go.dev/cmd/cgo)

[build.sh](../../build.sh)のMac・Windows行は有効、Linux行はコメント。Windows行のCCはMinGW-w64を指定するが、ツールの存在、C++側のABI、固定版の組込み、ZIP作成を保証しない。途中失敗後も末尾のechoまで進み得る。[release.yml](../../.github/workflows/release.yml)はGo版をgo.modから読み、3 OSのlatestランナーでCGOを有効化し、タグ名を組込み、Windowsではzipを追加導入し、最後に公開Releaseを作成する。T14のCI案は既に許可された**Releaseを公開せずに試験用ZIPを作れるビルド枠**を条件とする。ソース読取り・成果物受渡しに必要な権限、runnerのOS・実CPU・イメージと残り無料枠を事前照合する。[GitHubホストランナーの仕様](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)

各OSで固定Gitから同じ35ファイルと対象本体を梱包する。出力ZIP名・OS・CPUと本体・全同梱物のSHA-256、ライセンス、ツール版、ビルド警告、実行権限を一覧化し、空の専用領域に移送・展開して再照合する。実行先でビルドツールが不要な場合はビルド情報と依存表を同送する。Macは対象Mach-O、WindowsはPE32+ AMD64のインポートDLL、LinuxはELF64 x86-64のインタプリタ・NEEDED・要求GLIBC/GLIBCXX版を確認する。試験用CA・資格情報・DB設定・観測器は配布ZIPとは別に用意する。

<a id="t14-windows"></a>

### Windows x64

既存実測はWindows 11 Home 26H2、ビルド26300、x64 CPU、PowerShell 5.1、可視RAM 13 GiB、空き85 GiB。OS自体のアーキテクチャ、ユーザー領域での実行許可、ツールの使用可否、実DB経路は未確認。全案の実行先にこのノートを優先する。Pro、Hyper-V、ローカルSQL Serverは不要。[T12-B-1のユーザー実測](stage04-t12-environment.md#b1-windows)

| ビルド方法 | 成立条件・利点 | 不足時の判断 |
| --- | --- | --- |
| 実機でネイティブ | Go 1.27.4、windows/amd64、x64向けMinGW-w64 GCC/G++等の適合する組、キャッシュ・空き領域・通常権限が既にあれば第一候補。ビルド・実行の差を小さくできる。 | ツール名だけではターゲットとABIを確定できない。新規導入が必要なら次案を優先。 |
| 既設Windowsビルド機／許可済みCI → 実機 | PC側は専用領域への展開・実行権限だけで候補を起動できる。必要に応じて同ターゲットの観測器・SQLite確認用試験バイナリも移送。 | 利用権、無料枠、提供元、候補のハッシュとランタイムDLLの可用性が条件。CIで生成したことだけでは実機の証跡にならない。 |
| 開発Macからクロス → 実機 | 一致するWindows x64用CC・CXX、ライブラリ／ヘッダ、Go Modules、PE依存の照合が必要。 | 過去にMinGW不足で失敗。今回も標準の探索経路に対象gcc/g++は見つからない。追加導入が必要な場合は保留。 |

レビュー後の最初のユーザー作業は、次のブロックを通常権限のWindows PowerShell 5.1へ貼り付け、出力行だけを共有すること。OSカーネルのPEヘッダを読取り、ツールはPATH上の実行ファイルのメタデータだけを調べる。WindowsAppsの別名、版不明、PATH上で未発見、照会失敗を区別する。端末名・実パス等の表示、ネットワーク照会、ツール起動は不要。OS=x64かつ必要な候補・権限がそろうまで実機試験は保留する。アプリ実行ポリシー、Pythonの実働、コンパイラの対象、SSH経路・CAは別途確認する。

```powershell
& {
  $ErrorActionPreference = 'Stop'
  $arch = 'unknown'
  $reader = $null
  try {
    $sys = if ([Environment]::Is64BitOperatingSystem -and ![Environment]::Is64BitProcess) { 'Sysnative' } else { 'System32' }
    $reader = [IO.BinaryReader]::new([IO.File]::OpenRead((Join-Path $env:SystemRoot "$sys\ntoskrnl.exe")))
    if ($reader.ReadUInt16() -eq 0x5A4D) {
      $reader.BaseStream.Position = 60
      $offset = $reader.ReadUInt32()
      $reader.BaseStream.Position = $offset
      if ($reader.ReadUInt32() -eq 0x4550) {
        $arch = switch ($reader.ReadUInt16()) { 0x8664 {'x64'} 0xAA64 {'arm64'} 0x014C {'x86'} default {'unknown'} }
      }
    }
  } catch { $arch = 'unknown' } finally { if ($null -ne $reader) { $reader.Dispose() } }
  "OS=$arch PowerShell=$($PSVersionTable.PSVersion.Major).$($PSVersionTable.PSVersion.Minor)"
  foreach ($n in 'go','gcc','g++','clang','clang++','python','python3','py','ssh') {
    try {
      $c = Get-Command "$n.exe" -CommandType Application | Select-Object -First 1
      $state = 'found-version-unknown'
      if ($c.Path -match '\\WindowsApps\\') { $state = 'alias-unverified' }
      elseif ($c.FileVersionInfo.ProductVersion -match '^(?:go)?([0-9]+(?:\.[0-9]+){1,3})(?:$|[ +,(-])') { $state = 'found-' + $Matches[1] }
    } catch [System.Management.Automation.CommandNotFoundException] { $state = 'not-on-PATH' } catch { $state = 'unknown' }
    "$n=$state"
  }
}
```

**T13-A-03の引継ぎ。** 既存の `TestT13SQLiteURI` と `TestT13SQLiteReadOnly`をWindows向けCGOビルドし、同PCの一時ドライブ領域で実行する。通常名、日本語・空白・`#`・`%`入りの実ファイルが対象。`?`はWindowsのファイル名から除く。`file:///C:/…`のauthority・fragmentは空、デコードしたパスとmodeを照合する。`rwc`で作った各DBの1行（通常名30、記号入り31）を別の`ro`接続で読み、UPDATEがSQLiteコード8で拒否され元値を保持すること、不在をroで開いて新規作成しないこと、誤ったパス／既存DB再初期化を拒否することを確認する。全ハンドルを閉じ今回作った一時領域を削除する。Go試験バイナリによるWindowsファイル操作として記録する。[A-03のMac実測・Windows引継ぎ](stage04-t13.md#t13-a-accepted)

<a id="t14-linux"></a>

### Linux x64

| ビルド先 → 実行先（優先条件） | CPU・依存・費用 | 接続、影響、必要な権限 |
| --- | --- | --- |
| 既設Linux x64 → 同じ分離済み実機 | 第一候補。Go 1.27.4、CGO、既設gcc/g++、glibc・libstdc++、容量と無償利用枠を確認。 | 通常ユーザーが専用領域を使用でき、DBへの許可済み経路とTLS照合名があればよい。該当ホストは未確定。 |
| 許可済みLinux x64 CI → 既設実行機 | クライアント機に開発環境を導入せず済む。ランナー版を固定し、実行機が満たすglibc世代でビルドする。 | ZIP・ハッシュ・依存表だけを受け渡す。CIにDB秘密情報を渡す必要はない。既存利用権・追加費用0・実行機の確保は未確認。 |
| 別のx64環境でビルド → 既存DB用VPSで実行 | Ubuntu 24.04.4 LTS x86_64、3コア・RAM約2 GB・Swap約2 GB。サービス同居のためビルドには使用しない計画。 | 候補配置・通常権限の専用領域・空きメモリ／ディスク・負荷を管理者と確認。DBサービスへの影響、メモリ逼迫、経路／証明書名不一致なら停止。作業後は所有物だけ削除。実行許可・リソース枠は未確定。 |
| 既設の無償Linux x64 VM／WSL2 → 同ゲスト | 既に運用中で許可があり、x86_64・ELF・依存・DB経路が成立する場合の代案。 | ゲストのOS・版と仮想化条件を明記。Windowsネイティブの試験は別に必要。新規VMを前提にしない。 |

MacのLinux用muslクロス行を有効化するだけでは、DuckDBのLinux用bindingsとlibc・C++ ABIの適合やUbuntu実機での動作は未確認のまま。各案とも、SQL Serverと既存サービスに変更を加える必要が生じた時点で、別の既設クライアントを再検討する。候補・観測器・一時領域の用意は所有者の通常権限を想定。新規導入、管理者作業、有料枠が必要な案は対象・費用・代案を提示して判断を待つ。

<a id="t14-cases"></a>

## 3 OS共通の代表試験（実施計画）

各OSの展開ディレクトリにある本体をMCP stdioで起動し、試験専用設定・資材は作業コピーを使う。専用CA、暗号化必須、証明書検証有効、試験DB・既存専用ログイン・製品1接続＋独立観測1接続を使用する。非公開の接続経路はクライアントごとに承認・準備し、接続先名が証明書に適合することを確認する。Macのloopbackを他OSからそのまま使用できる前提を置かない。SQL Server版・Edition・互換性・DB／ログイン一致、両SPIDが正で異なることを確認**してから**DDLを許可する。取得可能なら両接続のencrypt_option=TRUEを要求し、既知の参照権限不足は設定・接続成功と区別して未観測と記す。FALSE・未知の接続異常は停止する。

| 実施順・資材 | 操作 | 合格に必要な観測 |
| --- | --- | --- |
| 1　[T01](../../tools/sqlserver-t01) | ZIP／本体を照合し起動。initialize→initialized→tools/list、接続先照合、`SELECT 1 AS ok`。 | 識別値・プロトコル・ツール・入力が一致し、整数1の1行。PIDを記録し、EOF終了0、強制なし・回収。同じ展開物を再起動し別PIDでも同じ結果。 |
| 2　[T03-07](../../tools/sqlserver-t03/sql/t03_07.sql) | 同じ2Way SQLに整数19、20を順に渡す。 | `order_id,amount`が(102,20),(103,20)の順、次は空配列。余分な列・行、型違いは失敗。 |
| 3　[T05のCRUD](../../tools/sqlserver-t05/expected.json) | 空の所有表でB経路の8操作を順に実施。 | INSERT 2、UPDATE 1・0、重複拒否、直後回復1、DELETE 1・0・1。各応答と別接続の全行を固定期待値に照合。10/山田、20/O'Brienで開始し、更新後は10/更新、拒否後は30不在、最後は空。 |
| 4　[T07の共有Tx](../../tools/sqlserver-t07/expected.json) | 別の空の所有表でBのcommit→not_null→recover_null。同じ製品で続ける。 | 2行確定、次の要求の1文目成功と2文目515相当の固定分類・MCP共通エラー・cause_match、b2a・b2bとも不在、直後回復でb3a・b3bが確定。前後全行を照合し0→2→2→4、元の2行と値を維持。 |
| 5　[T09精密値](../../tools/sqlserver-t09/cases.json) | N02をB経路で同梱例のSELECT、キー202で保存・再取得する。 | BIGINT `-9223372036854775807`、DECIMAL `-12345678901234567890.123456789012345670` をJSON文字列として全文照合。別接続で同じ主キーと十進桁列を確認。 |
| 6　[T10文字・NULL・日時](../../tools/sqlserver-t10/cases.json) | 専用表でBのC01、C07、C39を保存・各キーで再取得する。 | 201は「山田𠮷😀」、207はSQL NULL → JSON null、239は`2026-11-30T15:55:00.1234567+09:00`。キーと全列を独立接続で照合し、末尾桁・時差・文字列型を保持。 |
| 7　[T11バイナリ・GUID](../../tools/sqlserver-t11/vectors.json) | A01のVARBINARYとB01のGUIDをそれぞれ読む。 | `AP+A`を復号すると3バイト00FF80、GUIDは`00112233-4455-6677-8899-aabbccddeeff`。DB側の長さ・16進値も固定値と照合。 |
| 8　終了・後始末 | 先のPIDを含む全製品の終了、所有表・観測器・一時資材を照合。 | EOF・終了0・強制なし・回収。同期・所有object_id・Tx安全状態を再照合し、所有表のみ削除・Commit後に不存在を確認。専有接続解放・プール終了・観測器回収・一時資材削除、privacy=PASS、cleanup=確認済み。 |

行集合は新規の試験専用表ごとに初期0行を確認し、各書込み・拒否・回復直後に独立接続で列・キー・値・件数を照合する。経路間で表や製品設定が異なる場合は各組の終了を回収してから次を起動する。T07の失敗と回復は同じPID内で連続させる。各ケースに原本の識別子、開始・終了、ケース／経路／要求ID、送信状態（未送信・不明・送信済み）と応答受信、固定期待・実測判定、独立観測、初回失敗・後始末を記録する。MCP両表現の型・値、期待エラーの形式・原因進捗を受信時に照合し、秘密値・応答原文は収録しない。

ハッシュ・スキーマ・接続先不一致、期限超過、応答異常、観測同期喪失、確定行相違では該当要求で停止する。送信不明／済みの書込みは再送せず、予期しない失敗の後は回復要求にも進まない。必要な停止後読取りは同期・所有・Tx状態が確認できる場合に独立接続で1回だけ行う。所有・同期が未確認なら追加SQLを抑止し、残存可能性と処理済み範囲を保存する。初回失敗とcleanupを別々に記録してプロセス・ローカル資材を回収する。

### T14-Aで実施したオフライン検証

- T01のZIP・展開本体・試験用ファイルの11エントリーを保管先で再計算。T03〜T11（T08はA・A/B・Cの3一覧）の11資材一覧は対象の実行記録と一致し、計200エントリーを当時のGitオブジェクトで照合した。対象原本は本節とMacの対応表に示した範囲で全件一致。
- T05・T07の操作順と固定行、T09・T10・T11の代表型・値は固定定義と照合した。Windows確認手順は、PE形式7条件（x64・ARM64・x86・未知値・短い入力・途中欠落・署名不一致）と製品版の抽出6条件をMac上のPythonで模擬照合した。PowerShell実行環境はMacの探索経路に見つからず、PowerShell 5.1での構文・実動作はWindows実機確認まで未検証。今回の追加導入・追加費用はない。

**次工程。** レビュー後、Windowsの読取り結果とLinuxの既設枠を確認し、ビルド先と実行先を選ぶ。実行前に各OSのパイプI/O、期限、EOF・子回収、パス、実行権限と独立観測器を合成対照で確認する。Mac用シェルやDarwin固有のパイプ監視を未検証のOSに流用しない。代表ケース用の起動・判定資材と候補を固定した段階で実行条件を提出する。今回の実機実行・新規ビルドは0件。T14全体、段階04全体は未判定、段階05は未着手。
