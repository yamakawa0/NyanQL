# T14-B-4・C-4　依存解決・SQLite起動・EOF停止・再起動

**試験準備・単体試験・Macオフライン予行が完了し、ChatGPTレビュー待ち。** Windows・WSL2での依存解決と製品起動は未実施。B-3・C-3で展開した固定本体を使う。対象は製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、版 `sqlserver-test-efb9386`、試験コミット `bc1b91148a2ed96204f8d160b6267e1b3c407b19`、run 52155787343 attempt 1。開始HEAD・追跡先・GitHub先端は `7687fc8ac2a4e3d76a0686ac3c6ad62eea7e913f` で一致し、開始ツリーはクリーン。[受取結果](stage04-t14-handoff.md#receive-pass) ／ [実候補・直接依存・全ハッシュ](stage04-t14-build-run-52155787343.md)

## 対象と固定期待値

- **Windows B-4**　実機は通常権限・Windows PowerShell 5.1、Restricted。PE32+、Machine 0x8664、Optional Header 0x020B、122,866,672バイトと固定SHAを再照合する。PEの直接インポートとbuild.jsonの15件（システムDLL 3件・Universal CRT APIセット12件）が一致し、追加MinGW DLLの直接参照は0件。APIセットに物理ファイルの存在を要求しない。通常ユーザーでの実際のロード成功は、この固定本体が各回でMCP応答まで返した場合に記録する。ビルド機のPATHには依存しない。
- **Linux C-4**　登録名Ubuntu・WSL2・非root・x86_64、Linuxホームの展開物が対象。95,353,000バイト・固定SHA、ELF64 little-endian・x86-64、全展開物の種別・SHAと固定モードを照合する。インタプリタは `/lib64/ld-linux-x86-64.so.2`、NEEDEDは `libstdc++.so.6`、`libm.so.6`、`libgcc_s.so.1`、`libc.so.6`、`ld-linux-x86-64.so.2`。実機では本体ハッシュを直前に再照合してから `/usr/bin/ldd -v` をCロケールで実行する。5件の解決先と、候補自身の節の提供ライブラリ名・版・解決先をbuild.jsonのreadelf記録と照合する。39組にはGLIBCの異なる17版、GLIBCXX 14版、CXXABI 5版、GCC_3.0と複数提供元の同一版を含む。上限は順に2.38、3.4.30、1.3.13。未解決・要求欠落・出力が解釈不能なら起動前に停止する。実機のreadelfは不要。glibc表示やldconfig登録だけでは合格にしない。
- **共通**　受渡し時の固定manifest.json・build.jsonを個別SHAで照合し、製品SHA、試験SHA、版、run・attemptを確認する。展開ツリー36ファイル／11ディレクトリを再照合する。試験開始時に専用ディレクトリを作り、埋込みの固定config・api・JS・SQL計7件をコピー後と各起動直前にハッシュ照合。一時SQLiteは新規の空ファイルにSELECTだけを行う。製品の同梱設定・DBを使わず、絶対パスの `--config`、`--api` と `--mcp-server t14` を明示する。API定義はstdioとローカルJSの2ツールで、外部API・HTTP系サービス・スケジュール設定は含まない。[固定入力・期待応答](../../tools/sqlserver-t14/startup/internal/probe/cases.json) ／ [試験資材](../../tools/sqlserver-t14/startup/internal/probe/fixture)

| 各起動の順序 | 期待値 |
| --- | --- |
| 製品開始 | 固定本体のSHA再照合、PID取得、製品のstdio開始イベント。stdoutに先行データがあれば停止 |
| initialize → initialized → tools/list | JSON-RPC 2.0、ID 1、版2025-11-25、serverInfo.name=t14・固定版、tools.listChanged=false。通知に応答なし。ID 2で2ツールの名称・順序・入力スキーマ全体が一致 |
| ID 3・select_one | JS→SQLの `SELECT 1 AS ok`。`{"rows":[{"ok":1}]}`。1はJSON数値 |
| ID 4・bind_values | 2Way SQLの2引数に `日本語 O'Brien` とJSON null。n=1の文字列、n=2のnullの順。列・型・値・行数が一致 |
| EOF／再起動 | 両呼出しでcontent.textをJSONとして読み、structuredContentと固定期待値に完全一致。stdin EOF、製品の正常停止ログ、終了0、余分なstdoutなし、強制終了なしで回収。同じ本体・SQLiteで別PIDの2回目も同じ系列を完走し、専用領域を削除 |

T01の初期化・SQLite・EOF判定、T10の送受信期限と先着stdout、T13の二重表現・型・行順の判定を利用した。Windows上のPythonは未確認で、従来のPython実行器はPOSIXパイプに依存する。Windows対話用.NETとLinux用Pythonで期限・回収処理を二重実装する代わりに、両OS共通の独立Goヘルパーを用意した。外部ライブラリ・CGO・端末へのGo導入は不要。[T01](stage04-t01.md) ／ [T10のstdio](../../tools/sqlserver-t10/t10stdio.py) ／ [T13比較](../../tools/sqlserver-t13/compare.py)

## Macでの検証

Macの既存Go 1.22.5でヘルパーだけをビルドした。製品はGo 1.27.4の受理済み原本を使用。各対象ともCGO=0、amd64/v1、toolchain=local、GOWORK/GOPROXY/GOSUMDB=off、trimpath、VCS・PGO・build ID無効。新規キャッシュを使う独立2回のビルドが両OSでバイト一致し、書出し後に再読した。ヘルパーの実機実行可否は未確認。[再現ビルド](../../tools/sqlserver-t14/startup/build_helpers.py) ／ [資材SHA-256](../../tools/sqlserver-t14/startup/assets.sha256)

| 次回の受渡し対象（製品とは別フォルダ） | バイト | SHA-256 |
| --- | ---: | --- |
| t14-startup-windows.exe | 4,338,176 | `bf06869346f2bf3a2a63e34b1950768b922d2b4500f46848bfae61b0913b8f58` |
| t14-startup-linux | 4,225,344 | `bd1d733a16956c5de7560870d5fb286808b852e9e6b6b45aa624ae2d6c7f917a` |

- **実Mac製品**　固定ARM64本体 `d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02` と一時SQLiteで予行。最終race計測のPID 59803／59807、各4応答、EOF終了0、強制なし、両PID回収・一時領域削除成功。RESULT JSONのSHA-256は `8a8eb25a44c8c84efb6223834beac013bb9052a2b43d72481a594f7972a7c855`。Git管理外の `~/NyanQL-stage04-efb9386/t14-startup-check-fy6gsobh/` に実行記録・回帰結果・一覧を保全した。Mac保全本体でPE・ELFの静的検査も通過。Windows／Linux製品は起動していない。
- **単体・合成対照**　race有効のMac用ドライバで4試験群成功。正常応答・分割受信・大量の正常stderrを受理。起動失敗・先着stdout・早期終了・通知への応答・異版・スキーマ・ID不一致／欠落／重複・不正UTF-8／JSON・断片EOF・余分な応答・型／NULL／件数／順序／二重表現の不一致、stderr上限・合成秘密、送信中／応答待ち／EOF後の期限超過・非ゼロ終了を拒否。模擬子の終了をPIDでも確認。設定・JS・SQL改変、本体1バイト改変と別OS本体、manifest・build改変を拒否。対象ライブラリや版・提供先・対象節の欠落／不一致を合成ldd出力で拒否。回収未確認時の作業領域維持・削除失敗の初因保持は注入対照。[試験コード](../../tools/sqlserver-t14/startup/offline/test_startup.py)
- **停止と公開結果**　各要求は単調時計の同一期限（実機12秒）内で書込みと応答待ちを行う。stdout/stderrは別々に読み、未送信・送信状態不明・送信済みを区別する。結果JSONはPID、UTC、段階、送信状態、応答数、EOF、終了コード、強制・回収、初因と後始末を記録する。生のstdout/stderrやホスト環境の資格情報は出力しない。失敗時は後続要求・再起動を停止し、所有する子だけを回収する。回収不能なら作業領域を保持し、強制終了で合格にはしない。
- **回帰**　T10 stdio 8件、T13 mutation log 2件成功。T14既存9群は8成功、PowerShell 5.1実行1群はMac環境不足でスキップ。従来回帰の初回は既定Pythonのcryptography不足でimport時に停止。既設の同梱Pythonで再実行し、T13はunittest discoveryで2件の実行を確認した。Goの初期確認で自動ツールチェーンのキャッシュ書込みが拒否されたため、既設Goの絶対パスとlocalを明示した。追加インストールなし。専用モジュールでgo vetとrace計測を実施した。製品Goコード・go.mod・go.sumは変更していない。

Macで単体対照を再現する場合はリポジトリ直下から以下を使用する。ドライバはオフライン試験専用で、受渡し用実行ファイルには含めない。

```bash
(
  set -eu
  cd tools/sqlserver-t14/startup
  temp=$(mktemp -d)
  export GOENV=off GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOSUMDB=off
  export GOCACHE="$temp/cache" T14_OFFLINE_DRIVER="$temp/controls"
  export T14_BUILD_RECORDS="$HOME/NyanQL-stage04-efb9386/t14-actions-EmDuN9Sn"
  /usr/local/go/bin/go vet -tags=t14offline ./...
  CGO_ENABLED=1 /usr/local/go/bin/go build -race -tags=t14offline -o "$T14_OFFLINE_DRIVER" ./offline
  GORACE=atexit_sleep_ms=0 python3 -B offline/test_startup.py
)
```

## レビュー後にユーザーが実行する手順

今は実行しない。追加方針により、まず[D-1の読取り専用調査](stage04-t14-d1.md)で既存SQL Server・ODBCの状態を記録する。レビュー受理後、Macの `~/NyanQL-stage04-efb9386/T14-startup-52155787343/` だけをUSB等でWindowsの `%LOCALAPPDATA%\T14-startup-52155787343` へ移送する。B-3の8件と展開先はそのまま使用する。各ヘルパーを独立に上表と照合してから使用する。実行がOSや保護機能により制限された場合は停止理由を記録する。

### B-4　通常権限のWindows PowerShell 5.1

```powershell
& {
    $ErrorActionPreference='Stop'
    if ($PSVersionTable.PSEdition -ne 'Desktop' -or $PSVersionTable.PSVersion.Major -ne 5 -or $PSVersionTable.PSVersion.Minor -ne 1 -or -not [Environment]::Is64BitProcess) { throw 'Windows PowerShell 5.1 x64 required' }
    $p=New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    if ($p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Use a normal session' }
    Get-ExecutionPolicy -List
    $helper=Join-Path $env:LOCALAPPDATA 'T14-startup-52155787343\t14-startup-windows.exe'
    $binary=Join-Path $env:LOCALAPPDATA 'T14-52155787343-windows-expanded\release_package\NyanQL.exe'
    $records=Join-Path $env:LOCALAPPDATA 'T14-52155787343\windows'
    if ((Get-FileHash -Algorithm SHA256 -LiteralPath $helper).Hash -ne 'bf06869346f2bf3a2a63e34b1950768b922d2b4500f46848bfae61b0913b8f58') { throw 'Helper SHA-256' }
    & $helper -binary $binary -records $records
    if ($LASTEXITCODE -ne 0) { throw "T14-B-4 stopped: $LASTEXITCODE" }
}
```

### C-4　WSL2に登録したUbuntu

Windows PowerShellから専用のBashを開き、そのBashに次のLinuxブロックを貼る。

```powershell
& {
    $ErrorActionPreference='Stop'
    $src=Join-Path $env:LOCALAPPDATA 'T14-startup-52155787343'
    if (-not (Test-Path -LiteralPath $src -PathType Container)) { throw 'Missing helper directory' }
    wsl.exe -d Ubuntu --cd "$src" --exec bash --noprofile --norc -i
    if ($LASTEXITCODE -ne 0) { throw "T14-C-4 stopped: $LASTEXITCODE" }
}
```

```bash
(
  set -eu
  umask 077
  [ "$WSL_DISTRO_NAME" = Ubuntu ] && [ "$(id -u)" -ne 0 ] && [ "$(uname -m)" = x86_64 ] || exit 1
  case "$(uname -r)" in *[Ww][Ss][Ll]2*) ;; *) exit 1;; esac
  case "$(realpath "$HOME")" in /mnt/*) exit 1;; esac
  expected=bd1d733a16956c5de7560870d5fb286808b852e9e6b6b45aa624ae2d6c7f917a
  printf '%s  %s\n' "$expected" t14-startup-linux | sha256sum --strict -c -
  helper_dir=$(mktemp -d "$HOME/T14-helper.XXXXXXXX")
  cp -- t14-startup-linux "$helper_dir/"
  cd -- "$helper_dir"
  printf '%s  %s\n' "$expected" t14-startup-linux | sha256sum --strict -c -
  chmod 700 t14-startup-linux
  records="$HOME/T14-52155787343.t2gKqq6F"
  ./t14-startup-linux -binary "$records/expanded/release_package/NyanQL" -records "$records"
)
exit $?
```

全体のPass=trueと、各回のPID、Responses=4、EOF、Exit=0、Forced=false、Reaped=true、Removed=trueを結果JSONで確認する。WSLの `T14-helper.*` は受渡しヘルパーの控えで、各製品試験の一時SQLite・設定とは別に保持する。B-5/C-5は接続経路と実DB準備、B-6/C-6はUbuntu VPSに対する[代表8段階](stage04-t14.md#t14-cases)。Windowsネイティブ版SQL Serverは[T14-D](stage04-t14-d.md)で扱う。T02-B、T12、T13-A-03のWindows実機確認、本体1ファイル化の要否・時期は保留。段階03、T08〜T11、T13全体、T14-A・macOS ARM64の指定範囲合格を維持し、OS別総合・T14全体・段階04全体は未判定、段階05は未着手。
