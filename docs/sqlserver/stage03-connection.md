# 段階03　本体からのSQL Server接続

対象はR01、R02、R03の接続部分。段階02は合格済み、[R04の実装](stage03-r04.md)はChatGPTレビュー済み・受理。作業開始時の `feature/sqlserver` は `ff6c90bc9a886b615f1c90d917d62ffab095a43e`、作業ツリーはクリーンだった。

コミット `31af687ca0c688133fd65d93cf1393e47105a7d3` のR01・R02・R03の接続部分はChatGPTレビュー済み・修正要求なしで受理された。R03全体の合格判定は行っていない。後続の[R05とT05・T06の記録](stage03-output.md)は別に管理する。

## 利用する設定

通常のSQL Server認証で接続する設定例。値は架空で、パスワードは起動プロセスの環境に注入する。ODBCやSQL Server Browserは使わない。

```json
{
  "DBType": "sqlserver",
  "DBHost": "db.example.test",
  "DBPort": "1433",
  "DBName": "example",
  "DBUser": "example_app",
  "DBPasswordEnv": "EXAMPLE_DB_PASSWORD",
  "DBCAFile": "certs/example-ca.pem",
  "DBTrustServerCertificate": false,
  "MaxOpenConnections": 8,
  "MaxIdleConnections": 2,
  "ConnMaxLifetimeSeconds": 600
}
```

| 項目 | SQL Serverでの扱い |
| --- | --- |
| DBHost、DBPort | DBHostは固定TCP接続先のホスト名またはIPアドレス。IPv6も指定できる。DBPortは文字列、空・省略時のみ1433、指定時は1〜65535。名前付きインスタンスの探索は行わない。 |
| DBName、DBUser | 接続するデータベース名とSQL Serverログイン。統合認証への自動切替を避けるため、空の利用者名とドメイン付きの形式は受け付けない。 |
| DBPasswordEnv、DBPassword | 環境変数名の指定を優先する。その変数が未設定・空なら設定エラー。変数名が未指定のときだけDBPasswordを用い、空なら設定エラー。パスワードの前後の空白・特殊文字を保持する。 |
| DBCAFile | 未指定ならOS標準の信頼ルート。指定時はOSの証明書プールにPEMのCA証明書を追加する。ファイルが読めない場合、CAでない証明書や不正なPEMは設定エラー。相対パスは設定ファイルのディレクトリ基準で、既存の設定パスと同じ環境変数展開を行う。 |
| DBTrustServerCertificate | bool、既定はfalse。暗号化を要求し、署名チェーン・有効期限・接続先名を検証する。trueは隔離試験で明示した場合に限り証明書検証を省く。暗号化は有効なまま。証明書のバイト列一致だけを確認する `servercertificate` は使わない。 |
| プール設定3項目 | 正数の場合だけ既存のsetterを適用。0・省略時は最大接続数無制限、アイドル数はdatabase/sqlの既定、経過時間による破棄なし。 |

新規3項目は他の4DBの接続処理には使わない。従来のDSN生成、パスワードの扱い、製品名 `sqlite` とドライバ名 `sqlite3` の対応は維持している。

## 接続期限とプール

[本体の接続処理](../../main.go)は `net.JoinHostPort` と `net/url` で接続先とオプションを渡し、利用者・パスワード・DB名はドライバの構造化設定に直接設定する。`encrypt=true`、明示した証明書検証設定、TCPを使う。固定版の [NewConnectorConfig](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/mssql.go#L141-L157) はSQLを書き換えない `sqlserver` 系統を使う。ドライバのクエリ・引数ログを有効にしていない。

- `sql.OpenDB` に専用の `driver.Connector` を渡す。起動時にプールの接続を1本取得し、その物理接続でドライバのPingが成功してからプールに戻す。以後も新しい物理接続1本につき1回、ログイン後にPingを行う。アイドル接続の再利用ではこの接続確認を繰り返さない。
- 接続確認は共通の30秒予算。プールが新たに接続するたび、Connectに渡されたcontextから最長30秒の子contextを作る。呼出元の短い期限・取消しも反映する。DNSとTCPはHostDialerのDialContext、以後のprelogin・TLS・ログイン・Pingは同じ接続用contextを監視する。段階ごとに期限を延長しない。
- [固定版のpreloginとTLS処理](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/tds.go#L1200-L1300)には、ダイヤル後の同期読取りがある。ダイヤルに成功したソケットごとに取消し時のCloseを登録する。ドライバのI/O期限を設定してプールに持ち越すことはない。監視を止めてcontextの状態を確認し、失敗ならソケットとログイン済みの接続を閉じ、成功なら監視を解除した接続を返す。監視状態は物理接続ごとに独立しており、起動確認contextはプールに保持しない。
- 起動失敗ではプールを閉じ、HTTP・MCPの受付に進まない。設定、期限超過、取消し、ネットワーク、認証（SQL Server番号18456）、判別可能なTLS失敗を固定文で返す。型が失われたTLSハンドシェイクエラーは段階だけを示し、個々の証明書原因を断定しない。その他は接続またはPing失敗とする。ドライバ原文・接続引数をAPI応答・通常ログ・debugログに渡さない。

## 依存と配布

本体の[go.mod](../../go.mod)に `github.com/microsoft/go-mssqldb v1.12.0` を直接固定し、間接依存として `github.com/golang-sql/civil v0.0.0-20220223132316-b832511892a9`、`github.com/golang-sql/sqlexp v0.1.0`、`github.com/shopspring/decimal v1.4.0` を追加した。ドライバの要求で既存の `golang.org/x/crypto` は v0.54.0 から v0.55.0 へ更新した。既存のDBドライバは更新していない。Go Modulesが依存の試験等を照合するため、go.sumにはAzure SDK、testifyなどのチェックサムも含まれる。Azure認証をアプリに追加するものではない。

[配布ライセンス通知](../../SQLSERVER-LICENSES.txt)には固定ドライバのBSD-3-Clause、civilのApache-2.0、sqlexpのBSD-3-Clause、decimalとその元実装のMIT、ドライバ内に同梱されたライブラリ等の原文を収録した。リリースZIPに同梱する。既存のSQLite・DuckDBを含むため、本体のCGO条件は変わらない。今回リリースは作成していない。

## 専用DBでの再現手順

[本体のGo試験](../../main_test.go)の `TestSQLServerLiveConnection` だけを実行する。SSH転送、既存の専用ログイン・DB、試験用CAを準備する。[スクリプト](../../tools/sqlserver-connection/run.sh)は秘密を含まない一時設定を作成し、パスワードを `/dev/tty` で非表示入力して試験バイナリの環境だけに渡す。CAファイル、バイナリ、実行ログはGitに追加しない。

リポジトリのルートからmacOSのbashで実行する。Go 1.27.4、XcodeのDeveloperディレクトリ、CGOを使う。

```bash
(
  set -eu
  umask 077
  export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer CGO_ENABLED=1 GOWORK=off
  out=$(mktemp -d /private/tmp/nyanql-connection.XXXXXXXX)
  go build -mod=readonly -trimpath -o "$out/nyanql" main.go
  go test -mod=readonly -c -trimpath -o "$out/nyanql.test" .
  {
    git rev-parse HEAD
    shasum -a 256 main.go main_test.go go.mod go.sum tools/sqlserver-connection/run.sh
    go version -m "$out/nyanql.test"
    go version -m "$out/nyanql"
  } >"$out/build-info.txt"
  (cd "$out" && shasum -a 256 nyanql.test nyanql build-info.txt >bundle.sha256)
  /bin/bash tools/sqlserver-connection/run.sh "$out"
)
```

試験は `connectDB` の起動Ping、`SELECT 1`、日本語・アポストロフィを含む文字列の別引数での往復を照合する。`@@SPID` で再取得した接続の再利用を確かめ、その接続を保持したまま新規接続の別セッションを確認する。データ書込み・権限追加・HTTP公開は行わない。

## 検証結果（2026年12月10日）

macOS 26.6 arm64、Go 1.27.4、Xcode 13.3（13E113）、`CGO_ENABLED=1` を使用した。全体試験は開始コミットを一時ディレクトリに展開し、今回の本体・試験ソースとモジュール定義を反映して実行した。実DB用バイナリのビルド記録と各ファイルのSHA-256も一致した。

| 確認 | 観測結果 |
| --- | --- |
| 本体全体 `go test -v ./...` | 最上位330件成功、0件失敗、12件スキップ、54.462秒。従来のスキップ11件（旧MCP関連3、別管理のOAuth資材5、VPS設定3）と、端末から別実行する今回の実DB試験1件。 |
| 追加した接続の自動試験 | 7件成功。設定・環境変数・IPv6・プール設定・追加CA、SQLiteとDuckDBの接続を確認した。未知のCA、名前不一致、期限切れは実ドライバのTLSハンドシェイクで拒否された。 |
| 無応答・接続解放 | prelogin、TLS、ログイン、Pingの4箇所で各350ミリ秒の共通期限が働き、模擬接続先で切断を観測した。並行する新規接続の短い期限でも既存接続と別の新規接続は使用できた。 |
| 受付前の失敗・秘密の保護 | 設定不正のHTTP起動とMCP起動で、通常・debugとも接続エラー後に終了し、受付開始と資格情報の出力がないことを子プロセスで確認した。認証番号18456などの分類とログは模擬エラーによる試験。実DBで認証失敗を意図的に起こす試験は行っていない。 |
| 競合検出・静的検査 | 接続関連の7件を `go test -race -count=1` でも実行して成功。`go vet ./...` は成功、`gofmt -l` と `go mod tidy -diff` の差分はなく、`go mod verify` は全モジュール一致。 |
| macOS本体ビルド | リリースと同じ `main.go` からarm64実行ファイルを生成。前回と同じくGoオブジェクトのmacOS 13.0とリンク対象12.3の差による警告が出た。ビルド・試験とも終了コード0。 |

### 専用SQL Serverでの本体接続

2026年12月10日 10:57:51〜10:57:52 JST（01:57:51〜01:57:52 UTC）に `TestSQLServerLiveConnection` が **成功、終了コード0**。SSH転送の `127.0.0.1:11433` に対し、専用ログインとDB、追加CA、暗号化有効、`DBTrustServerCertificate=false` を使用した。接続先のDB名とログインを各セッションで照合した。

| 確認 | 観測結果 |
| --- | --- |
| 起動確認と再利用 | 本体の `connectDB` がPingに成功し、プールにアイドル接続が1本残った。起動確認のcontextが取り消された後も `SELECT 1` は整数1を返した。 |
| パラメータ | 日本語とアポストロフィを含む文字列を2Way SQLから1個の別引数に変換し、`nvarchar` として完全一致で取得した。 |
| 同時接続 | セッション62をプールに返して再取得すると同じ62だった。62を保持したまま新規の63を取得した。2本が使用中の状態で62のPingも再度成功した。 |

実行した試験バイナリのSHA-256は `6368315828529fdb056d54aa5279d4adc3d4d2b50790f497bb6184c0091b3260`、本体バイナリは `2b178935b6ae5769c8c4903f90b17f21d1217231a26707eba4f805db7187bdc6`。ソース・モジュール・スクリプトのハッシュ、Go版と依存版を含む `build-info.txt` のSHA-256は `2308c191f0f2cc784dc767f8692a492fecb23cf9d3bfb25365fd63888f647f28`。作業ツリー外の実行記録と照合した。バイナリ、CA、パスワード、生ログはコミットに含めない。

## 未実施事項

OUTPUT判定、製品JSON変換、SQL実行全体の期限、既存4DBすべてを揃えた実接続回帰は後続。Windows・Linux配布物や他のSQL Server環境での動作は未検証。段階02プローブとR04境界調査は再実行していない。R03全体、T04全体、T01〜T14全体の合格判定は行わない。
