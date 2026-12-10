# SQL Server 独立接続プローブ

段階02で、Goから専用の試験DBへSQL Server認証で接続し、型とROLLBACKを確認するためのコマンド。標準の `database/sql` とMicrosoft公式ドライバ `v1.12.0` を使う。環境変数・出力はプローブ専用。製品の設定項目、2Way SQL構文、APIやJSONの仕様は扱わない。[開発フローと基準](../../docs/sqlserver/README.md) ／ [ドライバの固定タグと接続オプション](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/README.md) ／ [タグのGo版要件](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/go.mod)

## 接続せずにビルドする

リポジトリのルートから実行する。以下はbash用。Go 1.25.0以降を使う。出力先を一時ディレクトリに指定するため、作業ツリーにバイナリを作らない。

```bash
cd tools/sqlserver-probe
probe_out=$(mktemp -d)
GOWORK=off go build -mod=readonly -o "$probe_out/sqlserver-probe" .
```

**準備時の確認（2026年12月3日）**　Go 1.27.4、macOS ARM64、`GOWORK=off`、`CGO_ENABLED=0` で整形・依存チェックサム・`go vet` を確認し、作業ツリー外にMach-O arm64を生成した。接続前の必須設定エラー8件と不正ポート4件で終了コード1を確認した。実DBでの接続・値・ROLLBACKは未実施。

## 管理者が実DB試験の前に準備するもの

1. 許可済みの専用試験DB、専用SQLログインと対応するDBユーザー、試験端末からのTCP経路を用意する。接続先のホスト名はサーバー証明書と一致させる。
2. 管理者が専用試験DBを選択してから以下を一度だけ実行する。`[nyanql_probe_user]` は準備済みのDBユーザー名に合わせる。同名の表がある場合は、その定義と用途を確認する。プローブ自身は表作成、削除、権限変更を行わない。

```sql
CREATE TABLE dbo.nyanql_probe (
    run_id      char(32)         NOT NULL PRIMARY KEY,
    min_id      bigint           NOT NULL,
    max_id      bigint           NOT NULL,
    amount      decimal(38,18)   NOT NULL,
    occurred_at datetimeoffset(7) NOT NULL,
    guid_value  uniqueidentifier NOT NULL,
    payload     varbinary(3)     NOT NULL
);

GRANT SELECT, INSERT ON OBJECT::dbo.nyanql_probe TO [nyanql_probe_user];
```

実行ユーザーに必要な操作は、対象DBへの接続、自DBの互換性レベルの参照、専用表のSELECT・INSERT。管理者権限やDB全体の書込み権限は不要。

## 接続設定と実行

試験端末の環境に下表の値を設定する。パスワードは秘密情報の注入機能または非表示入力で渡す。設定一覧やDSNをログ・報告に転記しない。

| 環境変数 | 指定内容 |
| --- | --- |
| `NYANQL_PROBE_HOST` | 必須。証明書を照合するホスト名。ポートやインスタンス名は含めない。 |
| `NYANQL_PROBE_PORT` | TCPポート。省略時1433。名前付きインスタンスにも固定TCPポートを使う。 |
| `NYANQL_PROBE_DATABASE` | 必須。管理者が準備した専用試験DB名。 |
| `NYANQL_PROBE_USER` | 必須。SQL Server認証の専用ログイン名。 |
| `NYANQL_PROBE_PASSWORD` | 必須。専用ログインのパスワード。 |
| `NYANQL_PROBE_CA_FILE` | 任意。専用CAを使う場合の証明書ファイル（PEMまたはDER、拡張子 `.pem`／`.der`）。省略時はOSの信頼ストアで検証。 |

TCP接続に `encrypt=true` と `TrustServerCertificate=false` を指定する。必須値の未設定・空値、ポートの不正は接続前にエラーとなる。ドライバv1.12.0のこの暗号化経路では、TLSハンドシェイクのエラーが文字列化され、証明書エラーを専用分類できない場合がある。その場合も証明書検証に失敗した接続は終了し、診断には接続段階だけを表示する。[固定ドライバのTLS処理](https://github.com/microsoft/go-mssqldb/blob/v1.12.0/tds.go#L1289-L1293)

試験開始時に30秒の期限を一つ設定し、名前解決・TCP接続、Ping、SQL、ROLLBACK後の別セッションでの照合に共用する。各TCPソケットは接続した直後から試験全体のcontextに登録し、期限に達した時点で閉じる。これによりprelogin応答待ちとTLSハンドシェイク中の入出力も打ち切られる。途中の通信や2本目の接続で期限は延長されない。ドライバの接続用contextはダイヤルにだけ使い、通常のCloseではソケットの登録を解除する。プロセスの実測時間には起動と終了処理も含まれる。

**実DB試験が許可され、対象を確認できた時点**で、ビルドに使ったシェルから以下を実行する。他の必須変数は事前に設定する。

```bash
IFS= read -r -s -p '試験ログインのパスワード: ' NYANQL_PROBE_PASSWORD
printf '\n'
export NYANQL_PROBE_PASSWORD
"$probe_out/sqlserver-probe"
probe_status=$?
unset NYANQL_PROBE_PASSWORD
printf '終了コード %d\n' "$probe_status"
```

## ループバックでの期限確認

macOS ARM64・Go 1.27.4で、変更前（`68d673f`）と修正後のバイナリを同じ条件でビルドした。模擬接続先は `127.0.0.1` の空きポートで待ち受け、架空の設定で起動したプローブのTCP接続とpreloginの送信を確認して無応答のまま保持した。経過時間は子プロセス起動から終了までを単調時計で測定した。

| 条件 | 経過時間 | 結果 |
| --- | ---: | --- |
| 変更前・prelogin無応答 | 35.009秒 | 30秒を超えても待機。検証側が35秒でSIGTERMを送り回収した（子プロセスの戻り値 `-15`、シェル換算143）。 |
| 修正後・prelogin無応答 | 30.513秒 | プローブが終了コード1で終了。検証側の上限33秒には達しなかった。 |
| 修正後・TLS無応答 | 30.016秒 | 模擬接続先が暗号化を選ぶprelogin応答を返し、ClientHelloを受け取ってから応答を停止。プローブが終了コード1で終了。 |

修正後の両ケースで標準エラーは「試験全体で時間切れ」のみ。各測定後に模擬接続先を閉じ、子プロセスの終了を確認した。ソケット単体でも、ダイヤル用contextの取消後に通信できること、通常のCloseで相手がEOFを受け取ること、異なる時刻に開いた2接続が同じ期限で閉じることを確認した。

## 実DBで照合する内容

**2026年12月9日の実行結果**　専用SQL Serverで全項目に合格した。製品バージョンは `17.0.5065.9`、互換性レベルは `170`。ROLLBACK後の別セッションで試験行の残存0件を確認し、プローブは終了コード0で終了した。段階02は12月10日にChatGPTレビュー済み・合格となった。[実行条件・列ごとの実測値と判定](../../docs/sqlserver/stage02-results.md)

1. Pingと `SELECT 1` が成功する。`@@VERSION`、製品バージョン、自DBの互換性レベルを取得し、報告用に製品バージョンと互換性レベルを表示する。
2. 日本語と引用符を含む試験文字列を `@p1` の別引数として渡し、戻り値の完全一致を確認する。
3. 実行ごとにランダムな32桁の試験IDを付け、同一トランザクションで専用表に1行INSERTしてSELECTする。各列のDB型、Goで受け取った型、照合に成功した架空の値を表示する。
4. bigintの最小値と最大値、末尾0を含むdecimal(38,18)の38桁、小数秒7桁と `+09:00`、既知GUIDのバイト順、バイナリ `00ff80` を照合する。十進数の期待値は文字列で用意する。
5. 明示的にROLLBACKする。最初の接続を保持したまま別の接続を確保し、`@@SPID` が異なることと、今回の試験IDの残存件数が0であることを確認する。途中失敗でもトランザクションはロールバックする。

全照合に成功すると終了コード0、設定不備・SQLエラー・値の不一致は終了コード1。試験時には実行コミット、Goとドライバの版、OS/CPU、DBの版・互換性、期待値と実測値、終了コードを記録する。準備段階のコンパイル成功は、実DB試験の合格に数えない。

## 段階03の読み取り専用境界試験

`-boundary` は通常プローブと独立した試験モード。テーブルを使わず、件数ごとに同じSELECTをQueryContextとExecContextで順番に実行する。SQL Serverが8003で拒否したケースも、その件数でのSQL失敗として記録する。終了コード0はすべての計測の完了を表す。他のエラーでは未判定として中断する。期限はケースごとに15秒、全体で2分。[試験SQLと計測方法](boundary.go) ／ [実行環境・結果と適用範囲](../../docs/sqlserver/stage03-r04.md)

再現する場合は、Go 1.27.4、macOS、前記の専用DB・ログインとSSH転送、専用CAを用意する。以下をリポジトリのルートからbashで実行する。`build-info.txt` にプローブのソースと依存ファイルのSHA-256、ビルドしたバイナリの依存版を記録する。

```bash
(
  set -eu
  umask 077
  cd tools/sqlserver-probe
  out=$(mktemp -d /private/tmp/nyanql-stage03.XXXXXXXX)
  GOWORK=off CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$out/sqlserver-probe" .
  {
    git rev-parse HEAD
    shasum -a 256 main.go boundary.go go.mod go.sum run-boundary.sh
    go version -m "$out/sqlserver-probe"
  } >"$out/build-info.txt"
  (cd "$out" && shasum -a 256 sqlserver-probe build-info.txt >bundle.sha256)
  /bin/bash run-boundary.sh "$out"
)
```

[実行スクリプト](run-boundary.sh) はバイナリとビルド記録を照合してから、パスワードを `/dev/tty` で非表示入力する。パスワードはプローブ子プロセスの環境にだけ渡す。実行日時・終了コード・標準出力と標準エラーは `$out/run.*` に保存し、Gitに追加しない。
