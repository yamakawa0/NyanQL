# T14-D　Windowsネイティブ版SQL Serverとの実DB試験計画

**2026年12月28日 JSTのユーザー決定。** Windows 11 Home 26H2 build 26300 x64ノートにWindowsネイティブのSQL Serverを用意し、同じ端末のWindows版NyanQLから実DB試験を行う計画を追加した。今回の到達点は計画とD-1の読取り手順の準備。ChatGPTレビュー待ちで、インストール・端末変更・証明書作成・実接続の承認は別工程となる。

## 対応マトリクスと順序

| 区分 | NyanQLクライアント | SQL Server | 現在の証跡 |
| --- | --- | --- | --- |
| T14-A | macOS ARM64 | Ubuntu VPS | 指定構成・主要項目で合格 |
| T14-B | Windows 11 Home x64 | 同じUbuntu VPS | B-3受取合格。B-4はSQLiteによる起動準備、B-5は経路・実DB準備、B-6は実DB代表試験 |
| T14-C | WSL2 Ubuntu x86_64 | 同じUbuntu VPS | C-3受取合格。C-4はSQLiteによる起動準備、C-5・C-6はBと同じ区分で別に判定 |
| T14-D | Bと同じWindows本体 | 同一ノートのWindows版SQL Server | D-1準備。サーバー構築・接続・総合は未判定 |

既存のWindows本体は `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、`sqlserver-test-efb9386`、SHA-256 `32348b7035829d7a9d9e4c7f112be17547411f5bdbbd2ce50bb1b8495e29ca77`。D-1で既存SQL Server・ODBC/OLE DBを記録してからB-4、続いてB-5・B-6でVPSにSQL認証で接続する。開始時とB-6終了時のドライバ登録を比較し、NyanQL利用のためにODBCを追加せず完走したかを評価する。既設ドライバがある場合はその状態での結果とし、アンインストールは行わない。B-6の評価後にD-2を行う順序を第一候補とする。Cの工程は維持する。[D-1読取り手順](stage04-t14-d1.md) ／ [R01の代表8段階](stage04-t14.md#t14-cases)

## Microsoft公式資料と導入候補

資料確認日 **2026年12月28日 JST**。下記は候補の適合条件で、当該ノートのセットアップ実績は未取得。

- **Edition・費用**　Microsoftの17.x OS表ではWindows 11 HomeはStandard欄が対応。脚注にEnterprise DeveloperとStandard Developerの区分があるため、Standard Developer x64を第一候補にする。無償の開発・テスト・デモ専用ライセンスで非本番の固定試験データに限定する。個別の26H2 build 26300の提供チャネル・サポート期間と媒体の適用条件は導入判断時に再確認する。追加費用が必要なら保留。[OS・Edition対応表](https://learn.microsoft.com/en-us/sql/sql-server/install/hardware-and-software-requirements-for-installing-sql-server-2025?view=sql-server-ver17) ／ [ライセンス条件](https://www.microsoft.com/licensing/guidance/SQL) ／ [Windowsのリリース情報](https://learn.microsoft.com/en-us/windows/release-health/windows11-release-information)
- **CPU・容量・ランタイム**　x64、最低1.4 GHz、推奨2 GHz以上、NUMAノード当たり64コアまで。Express以外のメモリは最低1 GB・推奨4 GB以上、空きディスクの最低目安は6 GB。コンポーネント、展開領域・更新・DB・ログの余裕を見込む。.NET Framework 4.7.2以上のRelease値を照合する。表示メモリ約13 GiB、以前の空き約85 GiBは既観測値であり、今回の空き容量は未測定。max server memoryは2048 MBを初期案とし、OS・WSL2の余力とDB負荷を見て決める。この値でSQL Serverプロセス全体のメモリを制限できるわけではない。[ハードウェア・ソフトウェア要件](https://learn.microsoft.com/en-us/sql/sql-server/install/hardware-and-software-requirements-for-installing-sql-server-2025?view=sql-server-ver17) ／ [メモリ設定の範囲](https://learn.microsoft.com/en-us/sql/database-engine/configure-windows/server-memory-server-configuration-options)
- **ストレージ**　Windows 11のNVMeでは物理セクターとして8 KB・16 KB等が報告されることがある。SQL Serverが扱うセクターは512または4096バイト。各配置先で原子性・性能の物理値を読み、両方のうち大きい方を確認する。未取得または非対応ならD-2を保留し、レジストリやストレージ構成の変更は別判断とする。[MicrosoftのNVMe診断](https://learn.microsoft.com/en-us/troubleshoot/sql/database-engine/database-file-operations/troubleshoot-os-4kb-disk-sector-size)
- **セットアップの影響**　管理者によるDatabase Engine Services中心の最小構成を候補とする。新規の名前付きインスタンス `NYANQLTEST` の名前・ID・パスが既設と競合しないことを事前確認する。実行ファイル、サービス・サービスSID、レジストリ、ACL、システムDB・ログ、セットアップ支援／共有コンポーネント等が作成・更新され得る。17.x Windows SetupはODBC 17・18、OLE DB 18・19、セットアップ支援ファイルを導入する。これらはD-2の前後差として記録する。SSMS等の追加は必要性と承認を別に扱う。[セットアップウィザード](https://learn.microsoft.com/en-us/sql/database-engine/install-windows/install-sql-server-from-the-installation-wizard-setup) ／ [共存・共有機能](https://learn.microsoft.com/en-us/sql/sql-server/install/work-with-multiple-versions-and-instances-of-sql-server) ／ [自動導入コンポーネント](https://learn.microsoft.com/en-us/sql/sql-server/install/hardware-and-software-requirements-for-installing-sql-server-2025?view=sql-server-ver17)
- **接続範囲**　TCP/IPを使い、Listen AllをNo、個別IPのうちIPv4ループバックだけを有効とする案。対象個別IPのTCP Dynamic Portsは空欄、TCP Portは暫定14330。その他のIP・IPv6・ワイルドカードで待ち受けていないことを再起動後に検査する。名前付きインスタンスでもクライアントから明示ホスト・固定ポートに接続するためBrowserの探索に依存しない。既存利用者がいる共有Browserの停止は行わず、競合・分離不能なら保留。外部公開とファイアウォール例外追加は計画しない。[IP別設定](https://learn.microsoft.com/en-us/sql/tools/configuration-manager/tcp-ip-properties-ip-addresses-tab) ／ [固定ポート](https://learn.microsoft.com/en-us/sql/database-engine/configure-windows/configure-a-server-to-listen-on-a-specific-tcp-port) ／ [Browserの役割](https://learn.microsoft.com/en-us/sql/database-engine/configure-windows/sql-server-browser-service-database-engine-and-ssas)
- **TLS・SQL認証**　ローカル専用CAとサーバー証明書を候補にする。Local ComputerのPersonalストア、期限、Server Authentication EKU、KeySpec AT_KEYEXCHANGE対応のプロバイダー、サービスアカウントへの秘密鍵読取り権を確認する。実接続に使う名前をSANに含め、IPアドレスで照合する場合は対応するIP SANを用意する。ループバックへの到達と名前検証の両立を確認し、クライアントには信頼するCAの公開証明書を渡す。強制暗号化・証明書検証有効。混合モードで専用DB `nyanql_sqlserver_test`、互換性170、専用一般SQLログインとDBユーザーへの最小限の試験権限を計画する。端末管理・サービス操作と一般ユーザーのNyanQL実行は分ける。Windows統合認証は対象外。VPSのパスワード・サーバー秘密鍵・SSH鍵は移送しない。[証明書要件](https://learn.microsoft.com/en-us/sql/database-engine/configure-windows/certificate-requirements) ／ [暗号化と信頼](https://learn.microsoft.com/en-us/sql/database-engine/configure-windows/configure-sql-server-encryption) ／ [認証モード](https://learn.microsoft.com/en-us/sql/relational-databases/security/choose-an-authentication-mode)
- **更新・運用・撤去**　導入時点の媒体と適用可能なCU・セキュリティ更新を公式表で確認し、選択理由と実際のProductVersion、ProductLevel、Editionを記録する。既存VPSの受理値は17.0.5065.9 Standard Developer、互換性170。VPSは変更せず両者の差を比較条件に含める。専用エンジンサービスの手動起動を第一候補とし、管理権限または委任済み権限で当該インスタンスのみ起動・停止する。試験後は所有者が停止保管か撤去を選ぶ。撤去時は必要なDB・証跡を保全し、SetupのRemoveで対象インスタンスを特定、所有DB・専用ログイン・専用証明書・鍵・ACLの残存を点検する。既存サービスや他製品も使用するODBC・OLE DB・Browser等の共有資材は一括削除しない。[ビルドと更新](https://learn.microsoft.com/en-us/troubleshoot/sql/releases/sqlserver-2025/build-versions) ／ [サービス制御](https://learn.microsoft.com/en-us/sql/database-engine/configure-windows/start-stop-pause-resume-restart-sql-server-services) ／ [インスタンスの撤去](https://learn.microsoft.com/en-us/sql/sql-server/install/uninstall-an-existing-instance-of-sql-server-setup)

## 実DB試験と総合判定

| 区分 | 観測・合格条件 |
| --- | --- |
| D-1 導入前調査 | 通常権限でSQL Server・ドライバ・端末・空き・ポートを観測。管理者読取りでセクター確認。権限不足・失敗を未導入と数えず、導入可否・影響範囲・追加費用を判断する |
| D-2 環境構築 | 別途承認後の新規専用インスタンス、専用DB・ログイン・権限、ループバックのみの固定ポート、暗号化・SAN／CA、互換性、サービス制御、導入前後の差を確認 |
| D-3 接続・起動・再起動 | 代表1。B-6と同じWindows本体、SQL認証・追加ODBCなし。製品と独立観測の接続先・DB・ログイン・別SPID、版、PID・EOF・終了、再接続を照合 |
| D-4 SQL・API・型 | 代表2・3・5〜7。2Way SQL、CRUD件数と確定行、DECIMAL・BIGINTの桁列、NULLのJSON型、日本語と補助平面文字、日時の末尾桁・オフセット、バイナリ・GUIDを同一の期待値で照合 |
| D-5 Tx・回復 | 代表4・8。他接続でCommit後の行集合、制約違反後の先行書込み0、Rollbackと直後の回復、終了後の不存在を確認。失敗・回復・後始末を別記録 |
| D-6 Linux版との比較 | A＝B-6のWindows本体→Ubuntu VPS、B＝同一本体→Windows版へ同じ入力。両者を各固定期待値と照合してから比較し、SQL Serverの版・更新、Edition、照合順序（サーバー／DB／列）、言語・地域・時刻帯、互換性、TCPポート・経路・TLS、権限の差を併記。エラーは番号・操作・確定行で分類し、翻訳文の差のみで失敗にしない |
| D総合 | 上記の実測、異常時の停止・回収、独立観測と原本をレビューする。合格範囲は実測したWindows 11 HomeとSQL Server構成。Windows Serverへの適用は別判定 |

B-5/C-5の接続準備、B-6/C-6・D-3〜6のSQL Server実測とB-4/C-4のSQLite予行は別に判定する。Windowsサーバー環境の構築・実DB試験、T14全体、段階04全体は未判定。
