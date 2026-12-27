# 段階04 T14-B・C　Windows／WSL2実行先と試験専用ビルドの準備

**B-1・C-1の実行先選定および外部ビルドの方式設計は受理済み。B-2・C-2の指摘2件、試験資材・オフライン検証もChatGPT再レビュー受理。** 公開範囲の再承認後、初回runでWindows x64・Linux x64の両候補を生成し、取得・照合・保全した。ChatGPTはB-2・C-2の実ビルドと配布候補の同一性確認を追加修正要求なしで受理した。B-3・C-3の受取・展開・同一性はユーザー実機で合格。B-4・C-4は準備とMac予行まで完了し、レビュー待ち。[B-3・C-3の実機結果](stage04-t14-handoff.md#receive-pass) ／ [B-4・C-4の起動試験](stage04-t14-startup.md) ／ [Windows版SQL Serverの追加計画](stage04-t14-d.md)　実機の起動・実DB比較は未実施。[実ビルド結果・原本・受渡し用SHA-256](stage04-t14-build-run-52155787343.md) ／ [Macの合格条件・3 OSの代表試験](stage04-t14.md)

初回準備開始時の `yamakawa0/NyanQL` のHEAD、追跡先 `origin/feature/sqlserver`、Git送信用SSHで取得したリモート先端はすべて `667e1cb63c3d17aebd0074b691671328d276d805`。作業ツリーはクリーン。デフォルトブランチはmain。開発指示書v1.0第9〜11章、[開発フロー](README.md)、[agent.md](../../agent.md)、[試験計画](stage04-test-plan.md)、[build.sh](../../build.sh)、[release.yml](../../.github/workflows/release.yml)、[T01の配布記録](stage04-t01.md)を基準にした。

<a id="hosts"></a>

## 実行先を選んだ根拠

**B-1　ユーザー所有のWindows 11 HomeノートをWindows x64の実行先に選定。** ユーザーが通常権限で確認した。26H2、build 26300、PowerShell 5.1、表示上の物理メモリ約13 GiB。システムドライブの空き約85 GiBは以前の観測値。OSカーネルのPEヘッダーからMachineを読みOS=x64を確認した。実行コマンドでは前回案のMachineの分岐を数値のif比較にし、MinGW-w64の2名称を追加した。

| Windowsでの検索結果 | 対象 |
| --- | --- |
| not-on-PATH | go、gcc、g++、x86_64-w64-mingw32-gcc、x86_64-w64-mingw32-g++、clang、clang++、py |
| alias-unverified | python、python3 |
| found-version-unknown | ssh |

PATH外のインストール状況、Python・SSHの実働と版、候補の展開・実行権限、実DB経路は未確認。新しい開発環境を導入せず、外部ビルド後に受け渡す方法を優先する。

**C-1　同じノートの既設WSL2・登録名 `Ubuntu` をLinux x64の実行先に選定。** 日常運用中のLinuxは既存VPS以外にないとのユーザー回答。WSL一覧の観測時点で既定の `Ubuntu-18.04` はStopped／VERSION 1、`Ubuntu` はStopped／VERSION 2。ユーザーが後者の登録名を明示して実行した結果は次のとおり。既定環境はそのまま維持し、WSL1の変換は不要。

| WSL2 Ubuntuでの観測 | ユーザーの実測 |
| --- | --- |
| OS・CPU | PRETTY_NAME="Ubuntu 24.04.2 LTS"、VERSION_ID="24.04"、ID=ubuntu、arch=x86_64、kernel=6.6.87.2-microsoft-standard-WSL2、cpus=8 |
| ABI | getconf GNU_LIBC_VERSION → glibc 2.39。ldconfig -pのx86-64用libstdc++.so.6はlibstdcxx_x64=listed |
| メモリ（kB） | MemTotal=7035100、MemAvailable=6509380、SwapTotal=2097152、SwapFree=2097152 |
| ホーム | user=nonroot、home_access=yes、home_free=976750M。アクセス権とdfによる確認。約953.86 GiBはWSL2仮想ディスク側の表示値。Windows側の空きは別に確認する |
| command -v | go、gcc、g++、clang、clang++はnot-found。python3、ssh、unzipはfound。検索先は `/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/bin:/usr/local/go/bin:/snap/bin` |
| 正常終了 | WSL_probe_exit=0。ファイル作成、製品起動、GLIBCXXの要求版充足、Python・SSHの実働、DB接続は未確認 |

Linuxも外部ビルドを優先する。WSL2で得る合否の適用範囲はこのゲスト・カーネル・利用した経路まで。DBホストのUbuntu 24.04.4 LTSや通常のLinuxサーバー上での製品実行には別の証跡が要る。

## 準備時のビルド選択肢とGitHubの利用条件

| 方法 | 費用・作業量 | 取得可能な人・既存環境への影響 |
| --- | --- | --- |
| 公開forkの標準GitHub-hosted runner（第一候補） | 公開リポジトリの標準Windows／Linuxの計算利用は無料。対象ラベルを直接指定し、稼働枠、保存条件、費用発生の有無を有効化前に所有者が確認。2ジョブを同じ手順で再現できる | GitHubにサインインし公開リポジトリを読める第三者もArtifactを取得可能。試験ビルドの複製・再配布が可能になる。端末へのGo・コンパイラ導入は不要 |
| 利用可能な非公開のビルド機・CI | 既設のネイティブx64機、利用権、OS・ツール・保管枠を確認。非公開GitHub-hosted枠は契約・使用量に依存し、超過は課金または停止。既設専用機なら容量・維持作業が必要。具体的な枠は未確認 | アクセス制御した利用者だけにZIPと証跡を渡せる。公開Artifactを許容しない場合の第一代案。ビルド元・検査・ハッシュは同条件。テンプレートのリポジトリ条件は承認した送信先に合わせて再レビュー |
| 同ノートのWindows／WSL2へローカル開発環境を追加 | Go 1.27.4、各ABI用GCC/G++・リンカ・依存キャッシュが必要。導入・検証・削除の作業量とディスク使用が最大。空き・利用条件・権限を確認 | ローカル限定で受渡し可能。PATH、WSLパッケージ、ストレージ等に影響。追加導入や費用が必要なら、対象と見積りを提示して別途判断する |

2026-12-28 JSTにGitHubの公開情報を確認した。公開APIでprivate=false、fork=true、parent=NyanQL/NyanQL、default_branch=main。Actions権限APIの匿名読取りはHTTP 401。この方式設計時点では、forkのActions有効状態、許可Action、ジョブを起動できる利用者、管理権限、Artifact上限・使用量・予算は未確認だった。 Git送信の権限とActionsの管理権限は個別に確認する。forkは既定でワークフロー無効。公開forkから親へのPRでは通常のsecretの非引継ぎ・読取トークン・必要に応じた実行承認がある。本案はfork自身への限定push。利用時に所有者がSettings → ActionsとBillingを確認し、変更が要る場合は別工程とする。[対象リポジトリ](https://github.com/yamakawa0/NyanQL) ／ [forkのイベント](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows) ／ [リポジトリのActions設定](https://docs.github.com/en/repositories/managing-your-repositorys-settings-and-features/enabling-features-for-your-repository/managing-github-actions-settings-for-a-repository)

標準ランナーとlarger runnerの料金は別で、後者は公開リポジトリでも課金対象。非公開等で保存枠が適用される場合、Artifactのプラン例はFree 500 MB、Pro 1 GB、Team 2 GBでPackagesと共有し、使用量は時間単位で積算される。2件の実ZIPサイズ・契約・余力は未測定。Artifactの保存は既定90日、公開では1〜90日で組織等の上限に従う。本案は各OSで内側ZIPと照合記録だけを1日保存し、ログの保存期間は別管理。取得にはサインイン・read、手動削除にはwriteが必要。期限切れ・削除後も取得済みの第三者コピーは回収できない。[利用条件](https://docs.github.com/en/actions/concepts/billing-and-usage) ／ [料金と保存枠](https://docs.github.com/en/billing/concepts/product-billing/github-actions) ／ [取得権限](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/download-workflow-artifacts) ／ [保存期間](https://docs.github.com/en/organizations/managing-organization-settings/configuring-the-retention-period-for-github-actions-artifacts-and-logs-in-your-organization) ／ [削除](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/remove-workflow-artifacts)

Actions cacheはArtifactと別の枠。既定10 GB/リポジトリ、通常7日未アクセスで削除、既定上限超過時には古いものから退避・削除される。上限を引き上げて10 GB超を使用すると追加課金の対象。本案はsetup-goのcache=false、cache Actionなし。Goのモジュール・ビルドキャッシュはジョブの一時領域に限定し、次回へ保存しない。ランナーに固定Goがなければsetup-goが取得する。取得不能時は失敗として残す。[依存キャッシュの制限](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching)

固定製品の35同梱物は公開Gitの原本と同一で、追跡済みの `ssl/localhost.key`・証明書と `config.json` の既定認証値も含む。公開Artifactは、未判定の実行可能バイナリをこれらと一緒に第三者に配れる状態にする。所有者は今回、追加費用なし・標準2ランナー・Artifact保存1日の条件でこの公開範囲を承認した。[初回の実施条件と結果](#first-build) 無断で同梱物を抜くと候補の同一性が崩れる。公開を許容しない場合は非公開の受渡しを選ぶ。試験用CA・パスワード・SSH鍵・顧客データ・独立観測器をCIに渡す用途はない。[T01の同梱物に関する記録](stage04-t01.md)

## 起動案とビルドの境界

[テンプレート](../../tools/sqlserver-t14/build.yml.template)は実行対象外の場所にある。既存の正式Releaseは `v*.*.*` タグ用でcontents: write。本案はcontents: readだけで、両checkoutともpersist-credentials=false。checkoutに必要なGitHubのジョブトークンとArtifactサービスの実行時権限を使い、追加secret・環境secretは参照しない。

| 後日の起動案 | 起動条件と後始末 |
| --- | --- |
| 限定push（第一候補） | レビュー済み資材から作る専用ブランチ `test/sqlserver-t14-efb9386` にだけ、テンプレートを `.github/workflows/sqlserver-t14.yml` として置く。承認後のそのブランチへのpushが起点。イベントはpushの単一branchesだけ。ジョブでも対象リポジトリ・push・完全ref・削除イベント除外を照合。feature/sqlserver、main、別ブランチ、PR、タグは対象外。対象ブランチへの追加pushごとに再起動するので、受渡し完了後はSHA・run ID・ログ・ハッシュを保全し、Artifact削除・専用ブランチ削除を行う。ブランチ削除だけでArtifactは消えない。main変更・マージは不要 |
| workflow_dispatch | 手動起動には対象ワークフローがデフォルトブランチmainに存在し、実行者にwrite権限が必要。featureや専用ブランチにファイルを置くだけでは条件を満たさない。mainへの追加と後日の削除を伴うため今回は採用しない。別の非公開リポジトリであれば、そのデフォルトブランチとアクセス方針で別設計する |

方式設計時点では起動・設定変更・ブランチ作成は0件。[ブランチ・タグのフィルター](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow) ／ [手動実行の前提](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/manually-run-a-workflow)

実行資材はpushイベントのSHAをplanとしてcheckout、製品は別のproductに `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` をcheckoutし、両HEADを個別検査する。外部ActionはすべてGitHubのactions提供。公式タグをgit ls-remoteで解決し、その完全SHAのaction.ymlで利用する入力を確認した。参照はテンプレート内でも完全SHAに固定した。[checkout v6.0.2](https://github.com/actions/checkout/blob/de0fac2e4500dabe0009e67214ff5f5447ce83dd/action.yml) ／ [setup-go v6.5.0](https://github.com/actions/setup-go/blob/924ae3a1cded613372ab5595356fb5720e22ba16/action.yml) ／ [upload-artifact v6.0.0](https://github.com/actions/upload-artifact/blob/b7c566a772e6b6bfb58ed0dc250532a479d7789f/action.yml)

公式runner-imagesのWindows Server 2025イメージ `20261213.363.1` はgcc 15.2.0、GNU Binutils 2.46、Python 3.12.10を掲載。Ubuntu 24.04イメージ `20261129.29.1` はGNU C++ 12.4.0/13.3.0/14.2.0、binutils 2.42、Python 3.12.3を掲載。ラベルはOS系列・x64を指定するもので、イメージ更新後は実ジョブの版・PATH・容量が変わり得る。windows-2025はビルド用Server、展開・起動先はHome。ubuntu-24.04はビルド用VM、展開・起動先はWSL2。[Windowsの固定版一覧](https://github.com/actions/runner-images/blob/21e90020d532b119cd1785586e036ba5e1e6f539/images/windows/Windows2025-Readme.md) ／ [Ubuntuの固定版一覧](https://github.com/actions/runner-images/blob/21e90020d532b119cd1785586e036ba5e1e6f539/images/ubuntu/Ubuntu2404-Readme.md)

### 固定ソースからの生成と検査

1. [ビルド補助](../../tools/sqlserver-t14/build.py)はGit blobから新規領域にgo.mod、go.sum、main.go、internalの製品ソースを復元する。Gitの改行変換に依存しない。固定go.modのSHA-256は `94df5e68757c7f5a3df188a49447a3dfbe9cb86765c81382e1eeebb4318e8bae`、go.sumは `f301a973887ed2620b97733f53c8c68cb6418c59dfed4b5e857eb783fced5319`。
2. Go実版1.27.4、ターゲット＝ホストのwindows/amd64またはlinux/amd64、CGO_ENABLED=1、GIN_MODE=release、GOTOOLCHAIN=local、GOWORK=off、GOFLAGS=-mod=readonlyを検査する。gcc・g++それぞれの実版と-dumpmachine（Windowsはx86_64-w64-mingw32、Linuxはx86_64 GNU/Linux）、gccが指すldの版を記録する。WindowsのMSVC系、32ビット、Linuxのmuslはこの構成の対象外。
3. ジョブ専用キャッシュに公式Go proxy経由で `go list -deps ... main.go` の対象依存を取得。選択したgo-mssqldb v1.12.0、go-sqlite3 v1.14.29、duckdb-go/v2 v2.5.2、OS別bindings v0.1.23、mysql v1.8.1、lib/pq v1.10.9を照合する。go.sum照合とsum.golang.orgを有効にして取得し、go mod verifyとgo.mod/go.sumのバイト一致後にGOPROXY=off、GOSUMDB=offで `go build -ldflags "-X main.buildVersion=sqlserver-test-efb9386" -o <本体> main.go`。終了コード、成功時の警告を含む出力、生成後のソース一致を確認する。失敗時はジョブログで止まり、当該OSのアップロードは走らない。
4. go version -m -jsonで実Go・対象・CGO・ldflags、組込み依存の版とh1を固定go.sumに照合する。WindowsはPE32+・AMD64とobjdump -pのDLL名、LinuxはELF64 little-endian x86-64とreadelf -lW/-dW/-VWのインタプリタ・NEEDED・version needsを記録する。ビルドイメージにDBやODBCが存在しても、実行先の前提には加えない。
5. 固定版DuckDBのWindows用静的bindingsはlibduckdb_staticと拡張、ws2_32・wsock32・rstrtmgr・libstdc++・libm、--static等を指定。MinGW-w64のインポートライブラリ・C++ ABIとのリンク成功と、実PEのインポート・実機ロードまで確認する。Linux用静的bindingsはjemalloc拡張、libstdc++・libm・libdl等を指定。DuckDBアーカイブを静的に使っても最終ELFのランタイム依存は別途検査する。実DLL・共有ライブラリ一覧と要求GLIBC・GLIBCXX（該当するCXXABIも含む）は候補生成後に確定する。[Windowsの固定cgo指示](https://github.com/duckdb/duckdb-go-bindings/blob/v0.1.23/windows-amd64/cgo_static.go) ／ [Linuxの固定cgo指示](https://github.com/duckdb/duckdb-go-bindings/blob/v0.1.23/linux-amd64/cgo_static.go)
6. productのGit blobだけからT01と同じ35ファイルを取得。対象OSの本体 `NyanQL.exe`／`NyanQL` と合わせ、`release_package/` 以下に36ファイルと11明示ディレクトリを格納する。READMEも固定版。UnixモードはT01と同じディレクトリ・本体0700、他0600。読み戻して全エントリ名・重複・ディレクトリ・種類とモード・CRC・全バイトのSHA-256を検査する。生成本体と、対象OSの固定パスから読み戻した本体のSHA-256が一致してから受渡しディレクトリを作る。
7. 各OSで `NyanQL_windows-amd64.zip`／`NyanQL_linux-amd64.zip`、manifest.json（ZIP・本体・全36ファイルのSHA-256・ディレクトリ一覧）、build.json（両SHA・UTC・実行OS/CPU・イメージ・run・Go/CC/CXX/ld・依存・警告・組込み版・動的依存）だけをArtifactに渡す。GitHubの外側のArtifactと内側の製品ZIPのハッシュは別。各ジョブ末尾の3ファイルのダイジェストを承認対象のrun・attempt・開発SHAと対応付け、取得物とは別経路で保管する。片方が失敗ならそのOSは失敗、両OSの準備成功には数えない。

## 受渡しと実行試験の設計

Macで外側Artifactとジョブログ由来の3件を照合・保全した。WindowsノートへはUSBでOS別の内側3ファイルと受取検査器を渡す。実行先では各4件を別経路の固定値と照合してから展開する。下表は展開・依存確認の設計。貼付け用手順は[USB受渡しの8ファイルと実機受取手順](stage04-t14-handoff.md)を使用する。

| 実行先 | 展開・依存の確認 |
| --- | --- |
| Windows PowerShell 5.1 | 受取ディレクトリで3ファイルに `Get-FileHash -Algorithm SHA256 -LiteralPath <対象>`。照合後に[受取用PowerShell](../../tools/sqlserver-t14/receive.ps1)へ `-ManifestSHA256 <承認済み値> -Destination <新規パス>` を渡す。固定製品・版・ZIPを照合しExpand-Archiveで展開、Get-ChildItem -Force -RecurseとGet-FileHashで36ファイル・11ディレクトリを再検査する。binary_sha256・files内の固定パス・展開本体の3値を照合する。WindowsではUnixモードを判定しない。PE Machine=8664h、Optional Header=20Bh、build.jsonのインポートを照合。各DLLについてOSのAPIセット／システムDLL、必要ならMinGWランタイムとその推移的依存を区別し、通常ユーザー環境で解決・起動を実測する。ランナー固有PATHからのDLL、実行ポリシー、欠落等で起動不能なら記録して止める。未承認のDLL追加・実行制限解除はこの候補の試験に含めない |
| WSL2 Ubuntu | Windows受取時の3ハッシュを記録し、`wsl.exe -d Ubuntu` を明示する。非rootのLinuxホームに `umask 077` で新規作業領域を作り、/mnt/c等から3ファイルの**コピー**を受け取り、Linux側で `sha256sum -c <別に保管した3件の一覧>`。承認済みmanifestのzip_sha256も同じ内側ZIPの再計算値と照合する。新規空ディレクトリへ `unzip -q NyanQL_linux-amd64.zip -d <展開先>` 後、[check_tree.py](../../tools/sqlserver-t14/check_tree.py)にmanifest.jsonと展開先を渡す。本体SHAの3値・全36件と11ディレクトリの一覧・種別を照合する。全11ディレクトリと本体は0700、他35件は0600を要求し、`test -x <展開先>/release_package/NyanQL`。過不足・特殊ビットとも失敗として記録し、自動chmodは行わない。ホームのマウント・noexecと実行可否も確認する |
| WSL2のABI | ビルド記録のインタプリタの存在とNEEDEDの解決を照合。ハッシュ確認済み本体で `ldd -v` を用い、不明ライブラリ・version not foundは停止。利用可能なら `readelf -VW` で本体の要求と解決済みlibc/libstdc++.so.6が定義するGLIBC_*・GLIBCXX_*・CXXABI_*の各版を照合する。実機にreadelfがない場合はビルド時の記録と実機ローダーの版解決を突き合わせる。glibc 2.39やldconfigの登録名だけでは合格にしない |

**MCP stdioと短い予行。** 受理済み[代表8段階と固定期待値](stage04-t14.md#t14-cases)を両OSにそのまま適用する。Windows側で実Pythonが確認できない場合、PowerShell 5.1/.NETのSystem.Diagnostics.Processまたは別途レビューするWindows用試験ヘルパーを使う。UseShellExecute=false、標準3ストリームをリダイレクトし、UTF-8（BOMなし）の1行JSONと改行を明示して書込み・Flushする。stdoutとstderrを別々に非同期で読み続ける。出力待ちの同期ReadLineやWindowsのパイプに対するPOSIX selectには依存しない。ID・応答数・末尾余剰・不正UTF-8/JSONを検査し、壁時計変更の影響を受けない要求期限と起動全体の期限を適用する。子の標準入力を閉じてEOFを渡し、例としてT01は1起動100秒・EOF後8秒を上限に終了0を待つ。両読取りの終端・PID回収後にだけ再起動する。期限時は自分が起動した子を終了・回収し、強制終了や回収不能は失敗に記録する。試験ヘルパー自身の権限や実行可否も実測する。

WSL2はLinux側でPython 3の実働・パイプ・EOF・期限・終了回収を確認する。両OSで、合成子による正常応答、遅延／無応答、stderrの大量出力、中途EOF・不正行・余分な応答、強制回収の対照を先に通す。実行器・独立観測器、DB用設定・CAは製品ZIPの外で個別に固定し、設定の展開パス・ハッシュと版を原本に残す。T13-A-03は別のWindows用Go試験バイナリとする。A-03修正を含む `3aecab62906b255ab3266e1cbdb17dc02a2e4d4e` でテストパッケージを `go test -c -o t13-a03.test.exe .` としてビルドする計画。固定製品のビルドツリーにテストソースを混ぜない。移送後にSHA、試験版・対象CPUを照合し、`-test.v -test.run '^(TestT13SQLiteURI|TestT13SQLiteReadOnly)$'` で両試験名・各PASS・終了0を要求する。通常名・日本語/空白/#/%入りの実ファイル、ro/rwc・元値30/31・拒否コード8・不足時の非作成・全ハンドル回収を記録する。[Windows実ファイルの期待値](stage04-t13.md#t13-a-accepted)

**接続と原本。** 承認後にWindowsのssh実体・版・利用権・ホスト鍵確認・ローカル転送先を通常権限で確かめる。WSL2の127.0.0.1とWindowsの転送待受は共有されると仮定せず、WSL側で許可された独自経路と認証手段、または明示承認済みの到達経路を確認する。秘密鍵の移送や待受範囲の拡大を前提にしない。認証用秘密は端末で非表示入力し、専用CAの由来・指紋・読み取りとTLSサーバー名を各OSで確認する。暗号化必須・証明書検証有効、SQL Server認証、追加SQL Server用ODBCなし。同じ専用DB・ログイン・版／Edition／互換性とSPIDを照合する。独立観測器と製品のプールは各1、同時に最大2接続。Windows／WSL2は順に実施する。

代表ケースごとに期待・実測・配布／資材のSHA・実OS/CPU・DB条件・時刻・PID／SPID・応答ID・送受信状態・確定行・EOF/回収・privacy/cleanupを各OSの非公開結果ファイルに保存する。失敗も初回原本としてSHA-256を記録し、後の再試験と区別する。接続先・所有object_id・同期・Tx安全状態を確認できた場合だけ今回の所有表を削除し、Commit後の不存在を確認する。所有不明または送信不明なら書込みの再送・追加SQLを抑え、残存可能性を報告する。製品・独立観測器・トンネルのうち試験が所有するプロセスを回収し、証跡保全後に所有する作業コピーだけを片付ける。[代表ケースの停止・後始末条件](stage04-t14.md#t14-cases)

## 初回準備時のMac上のオフライン検証記録（ca54345）

開発用macOS 26.6 ARM64、Python 3.12.4、既設Ruby/Psychとunzipで `python3 -B tools/sqlserver-t14/test_offline.py` を実行。5試験群すべて成功。Git blob、ZIP作成・CRC読戻し・実ファイル展開・SHA-256・子の終了コードはMac上の実処理。ランナーOS、Go/ネイティブツールの出力と160バイトのPE/ELFヘッダーは合成対照。[検証コード](../../tools/sqlserver-t14/test_offline.py) ／ [資材のSHA-256一覧](../../tools/sqlserver-t14/assets.sha256)

| 対照 | 期待値 | 実測値 |
| --- | --- | --- |
| YAML、起動条件、Release分離 | 専用push 1条件、削除除外、2標準runner、contents: read。feature・main・他branch・タグ・PRの試験ジョブ0 | YAMLを解析しイベント、完全ref、リポジトリ条件、権限、全5ステップ・Action固定値、アップロードの3パス、失敗無視なしを静的照合。既存workflows配下は固定製品と同じrelease.yml 1件。そのタグ条件のみ。GitHubイベントの実配送は未検証 |
| SHAとGo環境 | efb9386受理、667e1cb拒否。両OSでGo 1.27.4・CGO=1・amd64受理 | 一致。不一致はproduct SHA、go1.27.3はGOVERSION、CGO=0はCGO_ENABLED、arm64はGOARCH、別コンパイラ対象はcompiler targetで停止 |
| 組込み情報・形式 | 固定版・依存h1・OS別bindings・PE32+ AMD64／ELF64 x86-64が一致 | 正常2組受理。異版ldflags、CGO=0、必須依存欠落、go.sum不一致、誤Machine、PE32を各照合点で拒否 |
| 生成・受渡し | 各OSの模擬内側ZIP1、manifest・build各1。ZIP内は36ファイル・11ディレクトリ | 両組で一致。別の空ディレクトリへunzip、全36件のSHA一致。Linux用の実行ビットあり。固定Gitの35件はMac原本とも全件バイト一致 |
| 改変・混入 | ファイルまたはディレクトリ欠落、隠しファイル追加、空dir追加、同名重複、READMEのCRLF化、ZIPモード変更を拒否 | 両OSとも該当変更でZIP inventory／content／modeエラー。展開後の隠し追加はextracted files、Linux本体の実行権限欠落はexecutable permissionで拒否 |
| 失敗時の停止、公開対象 | オフラインビルドの子が23なら後続の版検査・ZIP・配送0。成功時も合成秘密の転記0 | 子の終了23を捕捉し、後続の版検査呼出し0、delivery生成0。成功2組で子への不要環境の引継ぎ0、展開全ファイル・manifest・build内の合成秘密0件。固定の既定鍵・認証値は上記のとおり |
| 受理済み資材 | 固定製品・既存workflow・従来の試験資材の差分0。T01の原本と同じ配布構造 | T01 ZIP `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832`、展開本体 `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` を読取り再照合。両模擬ZIPの全47エントリ名（Windows本体の.exeを除く）とモードもT01に一致 |

自己レビューでT01実本体のgo version -m -jsonも読取り検査した。空のCGO設定がValueなしで出力される形式を初版の検査器が扱えず、値省略の受理と回帰対照を追加した。再照合では組込み版・Go版と24モジュール記録（ローカルNyanQLを含む）の外部依存h1が一致し、実Mac本体をWindows／Linuxの検査に渡すと両方ともbinary GOARCHで停止した。

開発Macで得た**模擬値**はWindows本体 `d26d8bfeed14e56d39243ebdad84a1da720c6f550d4e9783cf430274066345d3`、ZIP `6f7bdcda5e847761a5a6dfa3cb5a4f2eeddf0e81ace4cbd052185fb7708e693e`（77,999バイト）。Linux本体 `bfd1394ecb7ac35ecdf8696e8ac3e5066d0f93fe5c2458f8ec0d97d0bc53bd8e`、ZIP `10c9fb9b008dcdc1eb5e70205989a1418c658a563f052aef9ff852569019504f`（77,985バイト）。これらは実候補の識別値には使わない。

実行先への受渡し用PowerShell 5.1は静的確認まで。Actionsのサーバー側検証、実ランナーでのGo取得・依存解決・C/C++リンク・実警告・DLL/ELFの解析、Artifact転送、両実行先の展開・起動・ライブラリ解決・SSH/TLS・代表ケースとT13-A-03は後工程。レビュー後に所有者が公開範囲・費用・権限と起動方法を判断し、候補のハッシュを承認してから実行先での操作へ進む。T02-Bの保留、T12の残件、T13の指定範囲合格、本体1ファイル化の保留を継続。T14全体・段階04全体は未判定、段階05は未着手。

<a id="bc2-retest"></a>

## T14-BC2-01・02　レビュー結果と修正後の再検証

再検証の開始時、HEAD・追跡先origin/feature/sqlserver・公開リモート先端はすべて `ca5434599da1388572c4df03557cc5c52c6c17fa`、作業ツリーはクリーン。ChatGPTはこのコミットのT14-A受理記録、macOS ARM64指定範囲の総合合格記録、Windows 11 Home x64と既設WSL2 Ubuntu 24.04.2 LTS x86_64の選定、GitHub Actionsによる外部ビルド方式、固定製品・ビルド条件・依存の照合方式、既存Releaseとの分離方針を追加修正要求なしで受理した。この時点では、実ビルドの起動とArtifactの公開を試験資材の再レビュー後のユーザー判断としていた。

ChatGPT側のLinux独立検証ではRuby未導入のためYAML読取りのみPyYAMLに置き換え、従来5群成功。両OSの模擬ZIPのバイト数・SHA-256は上記のMac記録と一致した。以下の修正前後の結果はCodexが開発Mac（macOS 26.6 ARM64・Python 3.12.4）で、固定Gitの35ファイルと160バイトの模擬本体を使って測定した。

### BC2-01（P2）　Linux展開後のUnixモード

旧検査器は本体の実行可否だけを確認していた。修正後はlstatで種別を識別し、stat.S_IMODEで特殊ビットを含む全モードを照合する。ファイル数・ディレクトリ一覧とリンク拒否・全件ハッシュを検査し、最後に本体の実行可否も確認する。[展開後の検査器](../../tools/sqlserver-t14/check_tree.py)

| Linux用の展開物に施した変更 | 修正前 | 修正後 |
| --- | --- | --- |
| 正常（ディレクトリ11件と本体0700、他35件0600） | 終了0 | 終了0 |
| 本体0710・0755・0777、sqlディレクトリ0755・0777、config.json 0644・0700・0666 | 全8件が終了0 | 全8件が終了1。パス・期待モード・実モードを表示 |
| 本体0600 | 実行不能で終了1 | モード不一致で終了1。実行可否の独立した拒否も回帰で確認 |
| 本体04700（setuid）・02700（setgid） | Mac一時領域はchmod後、両方とも0700を返した。lstatに各特殊ビットを与えた模擬対照では両方を誤受理 | 同じlstat模擬値を両方拒否。実ファイルが04700のままでの旧誤受理はChatGPT側のLinux実測 |
| sticky付きsqlディレクトリ01700、config.json 01600、ルートディレクトリ0750、sql 0500、config.json 0400 | 今回の追加対照 | すべて拒否。実ファイル／ディレクトリを指すシンボリックリンクも拒否 |

特殊ビットの最初の再現で「chmod要求値＝実モード」という対照の前提が成立しなかったため、読み戻したビットを確認して実測と模擬を分けた。回帰16モードのうち14件が実モード、上の2件がlstatの模擬値。検査器は権限を変更しない。Windows用模擬ツリーは本体0600・sql 0755・config.json 0644でも一覧・ハッシュの正常対照を受理した。

### BC2-02（P3）　本体SHA-256の3値照合

ビルド時は固定パスのZIPエントリを読んだバイト列からSHA-256を計算し、生成直後の本体の値と照合する。受取時は `binary_sha256` と `files` 内の対象OSの本体（Linuxは `release_package/NyanQL`、Windowsは `release_package/NyanQL.exe`）を展開本体の再計算値と照合する。記録値はASCIIの16進64桁の文字列に限定し、大文字・小文字は同じ値として扱う。[ビルド検査](../../tools/sqlserver-t14/build.py) ／ [Windows受取検査](../../tools/sqlserver-t14/receive.ps1)

| 対照 | 修正前のLinux用検査器 | 修正後 |
| --- | --- | --- |
| binary_sha256欠落／64桁の0／本体とfilesだけ更新してbinary_sha256は旧値 | Mac上のCLIですべて終了0。ChatGPT側Linuxの3条件と一致 | 同じCLIですべて終了1。正常な本体・一覧・記録は終了0 |
| 展開本体だけ変更 | 終了1 | 終了1。本体の再計算値不一致 |
| 両OSの2記録欄それぞれに欠落、null、数値、真偽値、配列（正値1要素も含む）、オブジェクト、空、63/65桁、非16進、末尾改行、異なる64桁値 | 今回の追加対照 | Pythonで各欄15条件をすべて拒否（計60）。実体と一覧をそろえて別OSの本体名に変更した2組も拒否 |
| 梱包時だけ本体にバイトを追加し、ZIP自身の一覧は整合 | 今回の追加対照 | 両OSとも生成本体との不一致で停止。受渡しディレクトリ生成0 |
| 承認済み3件の外側照合と内部照合 | 従来も承認済みmanifestのSHA-256を別経路で確認 | 正常3件一致。manifest、build.json、ZIPを各々1件だけ変更すると外側照合が失敗。内側ZIPの期待SHA不一致も拒否。内部に矛盾のある合成manifestについて、その合成原本の外側SHAを別に固定した対照では3件照合が通り、次の内部検査が終了1 |

修正前の3件は受取検査器単独での記録矛盾である。別経路の承認済みmanifestダイジェストと受取ファイルの照合は従来から有効。今後も内側ZIP・manifest.json・build.jsonの3件を別経路の値と照合してから使用する。

**再検証結果。** `python3 -B tools/sqlserver-t14/test_offline.py` で従来5群と追加3群が成功、Windows PowerShell 5.1実行用の追加1群は環境がなくスキップした。PS1は型判定・絶対端を指定した正規表現・OrdinalIgnoreCaseによる文字列比較・ハッシュ検査順・固定パス・一覧検査を静的確認した。Windows向けの異常値の実行結果はMacのPython対照によるもの。PowerShellの実行・5.1パーサーによる構文検証は未実施。

固定SHA・Go・CGO・GOOS/GOARCH・依存・模擬PE/ELF、欠落／追加／重複／CRLF、ビルド終了23で後続検査・配送0、YAMLの起動条件・固定Action SHA・既存Release分離も再照合した。模擬ZIPはWindows **77,999** バイト、Linux **77,985** バイトで、SHA-256も上記の初回値と完全一致。実候補ビルド・実機起動・実DB比較は両OSとも未実施。この検証結果を再レビューに提出した。[回帰試験](../../tools/sqlserver-t14/test_offline.py) ／ [資材ハッシュ](../../tools/sqlserver-t14/assets.sha256)

自己レビューでは試験資材一覧5件を再計算し、一覧自体のSHA-256は `be742f6a7219843ce725a3a724129f4b5a16cc85eedd8fc4eb7133373c5e140a`。変更4文書のローカルリンク169件（アンカー98件）、Python構文、差分の空白を照合した。変更は文書4件と試験専用資材5件で、製品・正式Release・受理済み代表ケース・過去の試験資材との差分はない。秘密鍵・証明書本文や実トークン形式の追加も検出しなかった。

段階03、T08〜T11およびT13全体の指定範囲合格、T14-A受理・Mac指定範囲合格を維持する。Windows・Linux実機、T14全体、段階04全体は未判定。T02-Bの保留、T12の残件、製品Goソースの1ファイル化の要否・時期の保留を継続し、段階05は未着手。

<a id="first-build"></a>

## 初回pushの審査で停止した時点の記録

**最初の審査時点ではrun 0件、ジョブ0件、Artifact 0件。** 以降は停止当時の記録。公開範囲の再承認後に初めて成立したpushとその結果は[実ビルド結果・原本・受渡し用SHA-256](stage04-t14-build-run-52155787343.md)を参照。 開発開始は `7974e0d70b55ee7a825dac2d9457324c471d0e90`。HEAD・追跡先・リモート先端が一致し、作業ツリーはクリーンだった。固定製品は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、組込み版は `sqlserver-test-efb9386`。

### 7974e0dの再レビュー受理

ChatGPTはT14-BC2-01（P2、Linux展開後の権限）、T14-BC2-02（P3、本体SHA-256の整合性）、Windows／Linux試験専用ビルド資材およびオフライン検証結果を、追加修正要求なしで受理した。

| 検証元 | 結果 |
| --- | --- |
| ChatGPTのLinux独立検証 | 従来5群＋追加4群の9群で成功8・失敗0・PowerShell 5.1環境不足によるスキップ1。Ruby未導入のためYAML解析だけPyYAMLを使用。Linux実ファイルで権限異常16条件を全件拒否。setuid 04700・setgid 02700の実モードは旧検査器で終了0、修正後は終了1。全47エントリーに個別にグループ書込みを付けた47件もすべて拒否した。 |
| 同レビューのハッシュ照合 | binary_sha256の欠落、64桁の0、本体とfilesだけ変更の3条件は修正前終了0・修正後終了1。追加の両OS計56異常を全件拒否。模擬ZIPはWindows 77,999バイト、Linux 77,985バイトで、両SHA-256が上記Mac記録と一致。資材5件、文書リンク169件（アンカー98件）、git diff --checkを確認した。 |
| Codexの開発Macでの起動前再確認 | 同じ9群で成功8・失敗0・PowerShell 5.1スキップ1。Ruby/Psychを使用。Macの一時領域で保持されないsetuid/setgidの2条件は前節記載のlstat模擬対照。PowerShell 5.1上の受取検査は未実施。 |

### 公開範囲・費用・開始条件

ユーザーは、公開fork `yamakawa0/NyanQL` の標準 `windows-2025` と `ubuntu-24.04` による初回1回の試験と、Artifactを1日保存することを承認した。GitHubにサインインした第三者が未判定の実行ファイルを取得可能になること、固定製品の公開済み既定鍵 `ssl/localhost.key`、証明書、既定認証値を同梱することも明示承認の対象。ユーザー確認時の表示はGitHub Free・Public、Allow all actions and reusable workflows、Artifact/logの既定90日、Workflow permissionsはcontents/packages読取り、請求0 USD、ストレージ0 GB / 0.5 GB。予算・超過制限は未確認。公開リポジトリの標準ランナーは無料。起動前の停止時点ではジョブ実行・Artifact保存による追加利用0。課金設定やActionsの有効化設定の変更は行っていない。[GitHubの料金条件](https://docs.github.com/en/actions/concepts/billing-and-usage)

GitHub連携は対象リポジトリのpublic、認証済みのread/push権限、Actionsの実行履歴とArtifact一覧の読取りを確認した。既存workflowはrelease.ymlのみactive、Actionsタブに実行一覧があり、起動前のrun・Artifactはともに0件。ghはPATHで未検出。runと両ジョブの監視、ジョブログとArtifact ZIP取得には既存のGitHub連携を選定した。既存Artifactがなく、実ZIPのダウンロード自体は未実測。Macの段階04領域に専用ディレクトリを新設し、事前の空き容量は約11 GiBだった。

### 専用コミット・停止位置・保全

| 項目 | 実測・状態 |
| --- | --- |
| 専用ブランチ | `test/sqlserver-t14-efb9386`。開始時はローカル・リモートとも未作成。今回作成したローカルworktreeは `/private/tmp/nyanql-t14-worktree-VtEzAD8X`。ローカルコミット `bc1b91148a2ed96204f8d160b6267e1b3c407b19` の親は上記開発開始SHA。専用worktreeは保持。 |
| 変更と最終検査 | 差分は `.github/workflows/sqlserver-t14.yml` の追加1件。テンプレートとコピーのバイト一致、コミット内のSHA-256 `9eb26042634501936a17d33e4f27bd315d9a1eeb7ab9ffa48ff1d75b33508abf`、資材5件と一覧SHA-256 `be742f6a7219843ce725a3a724129f4b5a16cc85eedd8fc4eb7133373c5e140a` が指定値に一致。release.ymlは固定製品と一致。 |
| 起動予定条件 | `T14 fixed candidate`、専用refのpushのみ。対象repo・削除除外、標準2ラベル、各45分、contents: read、完全SHAのAction、checkoutの資格情報保持なし、setup-goのcache無効、Go 1.27.4・amd64・CGO=1・固定製品、1日保存の3ファイルを照合した。 |
| 最初の停止点 | Git送信用SSHによるdry-runは新規ブランチとして成功。続く通常pushに対し、自動承認レビューが「既定鍵・既定認証値を含む公開Artifactへの掲載について具体的許可が不足」として**コマンド実行前に拒否**した。依頼第3項にはこの公開への明示許可がある。GitHubへ専用refは送信されず、追加push・再実行は0件。再開にはこの公開内容を対象とするpushが承認される必要がある。 |
| 停止後の照合 | 2026-12-27 18:52:04 UTC（12-28 03:52:04 JST）、専用リモートrefなし、対象SHAのpush run 0件、リポジトリのArtifact 0件。run URL・ID・attempt、両ジョブのID・開始／終了時刻・ログはいずれも未生成。 |
| OS別の判定 | Windows・Linuxともビルド未実施。ランナー実版、Go・CC/CXX・リンカ、依存取得・リンク、警告／エラーは未観測。PEのDLL、ELFのインタプリタ・NEEDED・GLIBC/GLIBCXX/CXXABI、WSL2のglibc 2.39との適合性は未判定。 |
| 保存物 | Git管理外の `~/NyanQL-stage04-efb9386/t14-build-4m1AZOul/` にworkflows.json、initial-runs.json、artifacts.json、remote-refs.txt、preflight.jsonとSHA256SUMSを保存。SHA256SUMSのSHA-256は `a2121482ed0ac4490185073e084ace2f582aba1c1a92843eb542ce49a3aef7e2`。 |

この停止時点では、外側Artifact・内側ZIP・本体・manifest.json・build.jsonは両OSとも未生成で、サイズ・ダイジェスト・36ファイル／11ディレクトリの実候補照合は未取得。後続工程で実候補を取得した時点で、各ジョブ末尾の3ハッシュとの独立照合・固定35同梱物の照合を行い、Windowsノートへ渡す一覧を確定する。PowerShell 5.1での受取、WSL2展開後のモード・共有ライブラリ解決、製品起動・実DB試験は未実施。T14全体と段階04全体は未判定、段階05は未着手。
