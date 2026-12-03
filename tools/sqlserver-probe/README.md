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

暗号化・証明書検証を有効にしてTCP接続する。必須値の未設定・空値、ポートの不正は接続前にエラーとなる。接続、Ping、全SQL、別セッションからの照合には合計30秒の期限を設定している。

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

## 実DBで照合する内容

1. Pingと `SELECT 1` が成功する。`@@VERSION`、製品バージョン、自DBの互換性レベルを取得し、報告用に製品バージョンと互換性レベルを表示する。
2. 日本語と引用符を含む試験文字列を `@p1` の別引数として渡し、戻り値の完全一致を確認する。
3. 実行ごとにランダムな32桁の試験IDを付け、同一トランザクションで専用表に1行INSERTしてSELECTする。各列のDB型、Goで受け取った型、照合に成功した架空の値を表示する。
4. bigintの最小値と最大値、末尾0を含むdecimal(38,18)の38桁、小数秒7桁と `+09:00`、既知GUIDのバイト順、バイナリ `00ff80` を照合する。十進数の期待値は文字列で用意する。
5. 明示的にROLLBACKする。最初の接続を保持したまま別の接続を確保し、`@@SPID` が異なることと、今回の試験IDの残存件数が0であることを確認する。途中失敗でもトランザクションはロールバックする。

全照合に成功すると終了コード0、設定不備・SQLエラー・値の不一致は終了コード1。試験時には実行コミット、Goとドライバの版、OS/CPU、DBの版・互換性、期待値と実測値、終了コードを記録する。準備段階のコンパイル成功は、実DB試験の合格に数えない。
