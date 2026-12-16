# 段階04 T01　macOS ARM64候補と実DB試験手順

**実SQL ServerでのT01は未実施。** 段階03合格時の製品コミット `efb9386a678aeb4180381e5455aa9d9f6e10e0a8` を固定し、ユーザー実行用にローカル候補と試験資材を用意した。今回追加した手順・スクリプトのコミットは製品ビルド元に含まれない。

## 配布候補の記録

| 項目 | 実測・条件 |
| --- | --- |
| ビルド日時 | 2026-12-17 01:27:24〜01:27:31 JST（環境確認を含む） |
| ビルド環境 | macOS 26.6 (25G72) arm64、Go 1.27.4 darwin/arm64、Xcode 13.3 (13E113)、Apple clang 13.1.6、macOS SDK 12.3 |
| ビルド元 | 空の作業ツリー外ディレクトリに上記コミットを `git archive` で展開。go.mod・go.sumは同コミットのもの。既存のモジュールキャッシュを使用 |
| ビルドコマンド | `DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer GOOS=darwin GOARCH=arm64 CGO_ENABLED=1 GIN_MODE=release GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOFLAGS=-mod=readonly go build -ldflags "-X main.buildVersion=sqlserver-test-efb9386" -o NyanQL main.go`（PATH先頭にGo 1.27.4） |
| 組込み情報 | `go version -m` で go1.27.4、go-mssqldb v1.12.0、darwin/arm64、CGO_ENABLED=1、上記ldflagsを確認 |
| 本体 | `file` で Mach-O 64-bit executable arm64。展開後のモードは0700 |
| 動的依存 | `otool -L` でCoreFoundation、Security、libresolv.9、libc++.1、libSystem.B。SQL Server用ODBCのリンク・追加導入なし |
| ビルド警告 | Goオブジェクトの対象13.0とリンク対象12.3の差による既知のld警告が1件。go buildに新規警告なし。別途、Xcodeの版・SDK照会時にFSEvents、拡張点、CPU情報取得の環境診断が出た |
| ZIP SHA-256 | `e1429144ebe29bbfb95edf59771b3f4378764146384adfe5416618a7cad3b832` |
| 本体 SHA-256 | `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02`。ビルド直後・空のディレクトリへの展開後・保管先で一致 |

[release.yml](../../.github/workflows/release.yml) の手順で `release_package/` 以下に NyanQL、README.md、LICENSE.md、SQLSERVER-LICENSES.txt、config.json、api.json、stamps.db、javascript/、logs/、sql/、ssl/ を詰めた。ZIPのCRC、全36ファイル・11ディレクトリエントリ、展開物の実行権限を確認した。35個の同梱ファイルは固定コミットの内容とバイト単位で一致した。試験用CA、試験用設定、実行ログ、.DS_StoreはZIPに含まれない。

**既存の配布内容で取扱いに注意する箇所**　`ssl/localhost.key` は追跡済みのTLS秘密鍵、`ssl/localhost.crt` は対応する証明書。`config.json` の `BasicAuth` に既定の認証値がある。実運用での使用有無は未確認。現行構成のままユーザー領域に限定して保管し、公開・タグ作成は行っていない。

## Macの端末からの実行

既存のSSHトンネルで **Macの127.0.0.1:11433 → VPSから見た127.0.0.1:1433** を転送し、試験終了まで維持する。専用DBは `nyanql_sqlserver_test`、SQL認証ログインは `nyanql_probe_login`。読み取り可能な専用CA `$HOME/.config/nyanql-probe/ca.pem`、パスワード、Python 3（予行は3.12.4）、対話端末が必要。

```bash
"$HOME/workspace/codex/NyanQL/tools/sqlserver-t01/run.sh" "$HOME/NyanQL-stage04-efb9386"
```

スクリプトはZIP・展開済み本体・専用設定・試験資材のSHA-256とCAを確認してから、専用ログインのパスワードを1回だけ端末で非表示入力する。入力期限は120秒。環境変数名は `NYANQL_SQLSERVER_LIVE_PASSWORD`。シェルトレースを切り、パスワードを使う各子プロセスの環境にだけ渡す。設定は従来の[接続試験](../../tools/sqlserver-connection/run.sh)と同一で、証明書検証有効、最大接続数・アイドル数はともに2。専用config.jsonはversionを省略し、製品既定のconfig.json・api.jsonは使用しない。

| 保管先（すべて `$HOME/NyanQL-stage04-efb9386/` 配下） | 用途 |
| --- | --- |
| `NyanQL_macos-arm64.zip`、`build/NyanQL` | 候補ZIP、ビルド直後の本体 |
| `extracted/release_package/NyanQL` | T01で起動する展開済み本体 |
| `fixtures/` | 専用config.json、api.json、JS、SQL、実行スクリプトとハッシュ一覧 |
| `verification/`、`build.log` | オフライン検証用コード・結果、ZIP明細、ビルド警告 |
| `run-*/result.json` | 各実行で新設する非公開結果。失敗も保存する |

## T01で照合する内容

1. 起動ごとにハッシュを再確認し、同じ本体を `--config …/fixtures/config.json --api …/fixtures/api.json --mcp-server t01` で起動する。製品はSQL Serverへの接続・Pingが成功した後にだけstdioを受け付ける。HTTP待受は開始しない。
2. initializeの応答ID・プロトコル版・serverInfo.versionを確認し、initialized通知の後でtools/listを実行する。2つの通常APIに登録された実在のJSが各SQLを実行する。両方のtools/callでJSON-RPCエラー・isError、応答ID、content.textとstructuredContentの型を含む一致を検査する。
3. SELECT 1 AS ok の1列・1行と数値1を確認する。接続情報のSQLでDB名・元のログイン・正のセッション番号・製品版・エディション・互換性を照合する。過去の比較値は17.0.5065.9、Standard Developer Edition (64-bit)、170。実行時の値と差のあった項目を別々に保存する。
4. 接続情報のJSトランザクション内でサーバーの版に応じたDMV参照権限を調べ、権限がある場合は同じ@@SPIDでencrypt_optionがTRUEであることを確認する。権限がない場合は「直接観測未実施」と記録する。その場合の証跡は暗号化必須・CA検証有効の設定と接続成功まで。権限の追加や更新系SQLの実行は行わない。
5. 子が稼働中であることを確認して標準入力を閉じ、8秒以内の終了コード0と余分な応答がないことを確認する。終了を回収してから新プロセスを起動し、同じ手順を実施する。各起動の上限は100秒。SPIDの再利用を許容する。失敗時はその回で中止し、起動した子が生存していれば終了・回収する。強制終了を合格に含めない。

成功時は `T01 PASS`、失敗時は `T01 FAIL` と理由を表示し、末尾に結果ファイルの絶対パスが出る。**Codexにはその表示とresult.jsonを渡す。** 結果には日時、ハッシュ、PID、到達ステップ、終了状態、検査できた項目の期待値と実測値を記録する。端末と結果にはMCPの応答原文・標準エラーを転記しない。

## 事前検証の結果

- 配布本体と試験用API・JSを使い、一時SQLiteで初期化、ツール一覧、SELECT 1、接続情報の判定、EOF終了、再起動を予行した。SQL Server固有の情報取得SQLだけはSQLite用の合成値に置換した。DMV権限あり・なしの各2起動とも期待どおりで、全4プロセスの終了コードは0。同一の合成SPIDでも成功し、過去値との差も3項目すべて検出した。
- ハッシュ改変は起動前に検出した。SELECT値の不一致、SQL失敗、異常終了コード7、応答ID違い、不正JSON、無応答、isError、textの真偽値とstructuredContentの数値の不一致を拒否した。生存中の子だけを終了・回収し、各予行後のプロセス消滅と一時資材の削除を確認した。別途、擬似端末から同じrun.shを起動し、入力時のエコー無効・SQLiteで2回の正常終了・合成パスワードの端末出力と結果ファイルへの非記録を確認した。
- Bash構文、Pythonコンパイル、JSON解析・専用設定値、JS構文、go vet、関連するTestSQLServerConnectionSettingsとTestR08LoadedMCPTools、Git差分の空白検査は成功した。
- 実SQL ServerでのT01はユーザー実行待ち。上の予行値は実DBの版・暗号化の実測欄に転記しない。T02以降、他OS、既存4DBの配布回帰、顧客条件の確定は[段階04の試験計画](stage04-test-plan.md)で個別に管理する。
