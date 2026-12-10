# 段階02　独立Goプローブの実DB試験結果

**段階02はChatGPTレビュー済み・合格。** 2026年12月9日に実DB試験を実施し、12月10日にコミット `fe58944c71fbe4dd6ed38f8ee760cd630d58175a` の試験記録と実行対象コードが修正要求なしで受理された。専用DBで接続、パラメータの往復、同一トランザクション内の6列の型・値を照合した。明示的なROLLBACK後、別セッションから今回の試験行が0件であることを確認した。

## 実行条件と証跡

| 項目 | 今回の実行記録 |
| --- | --- |
| 実行日時 | 2026年12月9日 18:00:45〜18:00:46 JST（09:00:45〜09:00:46 UTC、秒単位の記録） |
| 実行したソース | `feature/sqlserver` の `63cd7f14b52d16ceffd2050ca6059c4ffae8e59d`。ビルド時の作業ツリーはクリーンで、バイナリの `vcs.revision` が一致し、`vcs.modified=false`。 |
| クライアント | macOS 26.6（25G72）、ARM64。Go 1.27.4、`github.com/microsoft/go-mssqldb v1.12.0`。独立モジュールを `GOWORK=off CGO_ENABLED=0 go build -mod=readonly -trimpath` でビルド。 |
| 接続条件 | SSH転送でMacの `127.0.0.1:11433` からVPSの `127.0.0.1:1433` に接続。専用DB `nyanql_sqlserver_test`、専用ログインでのSQL Server認証。プローブのホストは `127.0.0.1`、専用CAで証明書を検証（`encrypt=true`、`TrustServerCertificate=false`）。2接続で試験全体の30秒期限を共有。 |
| 実行とログの対応 | バイナリのSHA-256は `eda780345ddf3ca8897593437d9729148f7a926ecd023a6a6c11c69b50604883`。実行時に保存したチェックサムでバイナリとビルド記録を照合した。試験IDは `eb7a0c6d8eab012e3438aa410df94d1f`。 |

**ユーザーからの準備報告**　サーバーはさくらVPSのUbuntu 24.04.4 LTS（x86_64）、SQL Server 2025、パッケージ `mssql-server 17.0.5065.9-3`。専用表 `dbo.nyanql_probe` とSELECT・INSERT権限を準備済みで、準備時の表全体の行数は0件。以下の試験で計数したのは、今回の試験IDに一致する行だけである。

## 接続・パラメータ・トランザクション

| 確認項目 | 期待値 | 実測結果 | 判定 |
| --- | --- | --- | --- |
| 接続と疎通 | Ping成功、`SELECT 1` が整数 `1` を返す | Ping成功、`1` と一致 | 合格 |
| 製品と接続先DB | `@@VERSION` と製品バージョンを取得し、自DBの互換性レベルが準備値 `170` と一致 | `@@VERSION` は空でなく、製品バージョン `17.0.5065.9`、互換性レベル `170` | 合格 |
| パラメータ | `試験用 O'Reilly` を `@p1` の別引数で渡し、同じ文字列が返る | 日本語・空白・引用符を含め完全一致 | 合格 |
| INSERTとSELECT | 同一トランザクションで試験IDを付けた1行を書き込み、そのIDで1行を取得 | セッション `68` で1行取得し、下表の6列が一致 | 合格 |
| ROLLBACK後の照合 | 明示的なROLLBACKに成功し、異なる `@@SPID` で今回の試験IDの残存件数が0 | 書込み `68`、確認 `69`、`COUNT_BIG(*)` は `0` 件 | 合格 |
| プローブ終了 | 全照合後の終了コード `0` | 終了コード `0`、標準エラー0バイト | 合格 |

試験用SQLと判定条件は実行したコミットで参照できる。[接続・パラメータ・INSERT・ROLLBACK後の照合](https://github.com/yamakawa0/NyanQL/blob/63cd7f14b52d16ceffd2050ca6059c4ffae8e59d/tools/sqlserver-probe/main.go#L135-L213) ／ [同一トランザクション内のSELECTと値の照合](https://github.com/yamakawa0/NyanQL/blob/63cd7f14b52d16ceffd2050ca6059c4ffae8e59d/tools/sqlserver-probe/main.go#L217-L282)

## 列型・Go型・値

DB型は `ColumnTypes()`、Go型は `Scan` で `*any` に受けた直後の観測値。`[]uint8` はGoの `[]byte` と同じ型である。

| 列 | 実測DB型 | 実測Go型 | 期待値との照合 | 判定 |
| --- | --- | --- | --- | --- |
| `min_id` | `BIGINT` | `int64` | 最小値 `-9223372036854775808` と一致 | 合格 |
| `max_id` | `BIGINT` | `int64` | 最大値 `9223372036854775807` と一致 | 合格 |
| `amount` | `DECIMAL` | `[]uint8` | 精度38・スケール18。バイト列を文字列として照合し、末尾の0を含む `12345678901234567890.123456789012345670` と一致 | 合格 |
| `occurred_at` | `DATETIMEOFFSET` | `time.Time` | `2026-01-02T03:04:05.1234567+09:00` と一致。小数秒7桁とオフセットを保持 | 合格 |
| `guid_value` | `UNIQUEIDENTIFIER` | `[]uint8` | `mssql.UniqueIdentifier.Scan` でバイト順を解釈した結果は `00112233-4455-6677-8899-AABBCCDDEEFF`。既知のGUIDと英字の大小を区別せず一致 | 合格 |
| `payload` | `VARBINARY` | `[]uint8` | 先頭のゼロを含む3バイト `00ff80` と一致 | 合格 |

## 未確認事項と次の判断

- 段階02の上記項目に失敗・スキップはない。SQL Serverのエディションは段階02では未取得。プローブは `@@VERSION` の全文を出力しない。
- R06の製品JSON出力仕様と製品の接続設定項目名は未確定。今回の型観測をもとに、製品での表現を別途合意する。
- 本体のT01〜T14全体と既存4DBの実接続回帰は未実施。本体試験一式と模擬接続先でのタイムアウト試験も今回は再実行していない。レビュー後、[段階03のR04実装と境界試験](stage03-r04.md)に進んだ。
