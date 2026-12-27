# 段階04 T14-B-3・C-3　USB受渡しと実機での受取手順

**B-3・C-3の受取・展開・同一性確認は、ユーザー所有Windows・WSL2でChatGPTレビュー済み・合格。** 渡すものは `T14-52155787343` フォルダ1個。`windows` と `linux` の2ディレクトリ、計8ファイル、75,574,340バイトを照合した。起動・実DB試験は未実施。[実機結果とBC3-01](#receive-pass)　B-2・C-2の合格範囲は候補の実ビルドと同一性確認。[ChatGPTの独立検証と受理](stage04-t14-build-run-52155787343.md#build-accepted)

## Macで照合した8ファイル

2026-12-28 JST、`feature/sqlserver` の開始HEAD・追跡先・GitHub先端は `c5c5fd3bc8d4c2b8a6982bb0ba1653ed22e77bd1` で一致、作業ツリーはクリーン。固定製品 `efb9386a678aeb4180381e5455aa9d9f6e10e0a8`、組込み版 `sqlserver-test-efb9386`、試験専用コミット `bc1b91148a2ed96204f8d160b6267e1b3c407b19`、run `52155787343`、attempt `1` を対象とした。

| 受渡しフォルダからのパス | バイト | SHA-256 |
| --- | ---: | --- |
| `windows/NyanQL_windows-amd64.zip` | 37,558,630 | `69854e63585ccba79cec795d9799deb4a8c44f25eadda67c1cc758fec87f226a` |
| `windows/manifest.json` | 4,924 | `f309b51903fa98458e9db01e439843b069f299101027a777efbd4a733d61233e` |
| `windows/build.json` | 8,952 | `4cccc5c13e21c56120e93591bdaa95742b08d9a8ffc1392018d8948922936c20` |
| `windows/receive.ps1` | 2,847 | `70accf61781f1fef8426b52713841f9c387090f6b88d8783a37e337b86481153` |
| `linux/NyanQL_linux-amd64.zip` | 37,979,364 | `4760cf3971f96e5756ce9f021b8ba6a63269d31b94b28d7ba67d7ba0c6d2aa4e` |
| `linux/manifest.json` | 4,916 | `04866716ebbe0b1c905d082854674d557394ef3398b02079471bb503343c6e4f` |
| `linux/build.json` | 11,947 | `c318089877e12ae256de5b861142b40caaeac161e9bb5ca7646d6f828816ddf3` |
| `linux/check_tree.py` | 2,760 | `391d6c9540f82619cb3bcf614b3ff46a5cd19fecd6bb845f443911f1340cc9ad` |

- **原本**　`~/NyanQL-stage04-efb9386/t14-actions-EmDuN9Sn/` の `SHA256SUMS` は `d3f7af9119ff387a95f394a3ba3f711cf9ba3f598615a83690ee9df6f5e10c01`。コピー前後に23ファイルを読み直し全件一致した。受取検査器は両コミットのGit blob・作業ファイル・レビュー済み資材一覧の3経路で一致。一覧5件と一覧自体のSHA-256 `be742f6a7219843ce725a3a724129f4b5a16cc85eedd8fc4eb7133373c5e140a` も一致した。
- **コピー**　`~/NyanQL-stage04-efb9386/T14-52155787343/` を新規作成し、OS別の内側ZIP・manifest・buildと各検査器のバイト列をコピーした。コピー後に全8件を再読して元ファイルおよび上表と一致。通常ファイル8件・ディレクトリ2件で、リンク・隠しファイル・余分な項目・欠落・重複は0件。転送内容は固定された8件のみで、追加の資格情報・試験用CA・接続設定・ログ・外側Artifactの混入は0件。
- **本体**　各内側ZIPを再読し、CRCと47エントリの重複なしを確認。Windows本体のSHA-256は `32348b7035829d7a9d9e4c7f112be17547411f5bdbbd2ce50bb1b8495e29ca77`、Linux本体は `c3bde0697aa8b1ea3bb1e0490b1d5f5ef0521649a7bb3f646ff8bb5a2d237516`。いずれも固定値およびmanifest内の2欄と一致した。
- **別置きの照合記録**　`~/NyanQL-stage04-efb9386/t14-handoff-proof-52155787343-gklzz3h2/` に `SHA256SUMS` と `verification.json` を保存。8件の一覧のSHA-256は `e314476c792ccb521265453408016950b0bda9b043c4f5477552c26125f33ccc`。ユーザーがUSBへコピーする対象は受渡しフォルダ1個だけ。

## ユーザーが行う移送

1. Macで次のコマンドを実行すると、Finderが親ディレクトリを開いて受渡しフォルダを選択する。フォルダ全体をUSBメモリまたは外付けドライブにコピーする。

   ```sh
   open -R "$HOME/NyanQL-stage04-efb9386/T14-52155787343"
   ```

2. Windowsノートのエクスプローラーで `%LOCALAPPDATA%` を開き、USBからフォルダ全体をコピーする。結果は `%LOCALAPPDATA%\T14-52155787343\windows` および `linux`。USBまたはWindowsに同名フォルダが既にある場合は、上書きや結合をせず既存内容を確認する。
3. 以下の実機試験では、期待値をこのGit上の記録から参照する。Windowsで移送した8件を、WSL2でもLinux用4件を再検査する。Finderの `.DS_Store` や `._` ファイルを含む構成差、ハッシュ不一致、権限エラーが出たら、エラーと停止した段階を記録する。

**USBの管理ファイルによる停止時。** 厳密検査で余分な項目があれば展開前に止め、隠し項目を含む直下・両サブディレクトリの構成と種別を確認する。今回個別に確認したのは直下の通常ファイル `.DS_Store` 1件。Finderの管理ファイルと識別した当該1件だけを、受渡し・展開先の外に設けた専用領域に退避し、相対名・件数を記録する。ワイルドカードでの退避や除外規則は使用しない。未知の追加項目・リンクは停止のまま確認する。退避後に直下2・各OS4、8件のSHA-256を再照合してから展開する。

<a id="windows-receive"></a>

## B-3　Windows 11 Home x64での受取・展開

通常権限の **Windows PowerShell 5.1** で、次のブロックを丸ごと貼り付ける。受渡しルート・両OSのファイル名と種別・8件のハッシュを照合し、Windows用の検査器が新規の展開先を作る。成功時は `36 files / 11 directories OK` と展開先を記録する。実行ポリシーで拒否された場合は表示されたポリシーとエラーを記録して終了する。

```powershell
& {
    $ErrorActionPreference = 'Stop'
    if ($PSVersionTable.PSEdition -ne 'Desktop' -or $PSVersionTable.PSVersion.Major -ne 5 -or $PSVersionTable.PSVersion.Minor -ne 1) {
        throw 'Use Windows PowerShell 5.1'
    }
    $root = Join-Path $env:LOCALAPPDATA 'T14-52155787343'
    $destination = Join-Path $env:LOCALAPPDATA 'T14-52155787343-windows-expanded'
    $expected = @{
        windows = @{
            'NyanQL_windows-amd64.zip' = '69854e63585ccba79cec795d9799deb4a8c44f25eadda67c1cc758fec87f226a'
            'manifest.json' = 'f309b51903fa98458e9db01e439843b069f299101027a777efbd4a733d61233e'
            'build.json' = '4cccc5c13e21c56120e93591bdaa95742b08d9a8ffc1392018d8948922936c20'
            'receive.ps1' = '70accf61781f1fef8426b52713841f9c387090f6b88d8783a37e337b86481153'
        }
        linux = @{
            'NyanQL_linux-amd64.zip' = '4760cf3971f96e5756ce9f021b8ba6a63269d31b94b28d7ba67d7ba0c6d2aa4e'
            'manifest.json' = '04866716ebbe0b1c905d082854674d557394ef3398b02079471bb503343c6e4f'
            'build.json' = 'c318089877e12ae256de5b861142b40caaeac161e9bb5ca7646d6f828816ddf3'
            'check_tree.py' = '391d6c9540f82619cb3bcf614b3ff46a5cd19fecd6bb845f443911f1340cc9ad'
        }
    }
    function Assert-Directory($item) {
        if (-not $item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw "Expected a directory: $($item.FullName)"
        }
    }
    Assert-Directory (Get-Item -Force -LiteralPath $root)
    $dirs = @(Get-ChildItem -Force -LiteralPath $root)
    if ($dirs.Count -ne 2) { throw 'Expected windows and linux only' }
    foreach ($dir in $dirs) {
        Assert-Directory $dir
        if (@('windows','linux') -cnotcontains $dir.Name) { throw "Unexpected directory: $($dir.Name)" }
        $hashes = $expected[$dir.Name]
        $files = @(Get-ChildItem -Force -LiteralPath $dir.FullName)
        if ($files.Count -ne 4) { throw "Expected four files: $($dir.Name)" }
        foreach ($file in $files) {
            if ($file.PSIsContainer -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
                (@($hashes.Keys) -cnotcontains $file.Name)) { throw "Unexpected entry: $($file.FullName)" }
            $actual = (Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash
            if ($actual -ne $hashes[$file.Name]) { throw "SHA-256 mismatch: $($file.FullName)" }
            Write-Output "$($dir.Name)/$($file.Name) $actual"
        }
    }
    Get-ExecutionPolicy -List
    if ((Get-ExecutionPolicy) -eq 'Restricted') { throw 'Execution policy is Restricted' }
    if (Test-Path -LiteralPath $destination) { throw "Destination already exists: $destination" }
    Push-Location -LiteralPath (Join-Path $root 'windows')
    try {
        & .\receive.ps1 -ManifestSHA256 ($expected.windows['manifest.json']) -Destination $destination
        Write-Output "Windows extraction: $destination"
    } finally {
        Pop-Location
    }
}
```

<a id="wsl-receive"></a>

## C-3　WSL2 Ubuntuでの受取・展開

Windowsで8件の照合を終えたら、通常権限のPowerShellで次のブロックを丸ごと実行する。選定済みの登録名 `Ubuntu` を指定し、Windows側の `linux` フォルダを開始位置としてBashを開く。

```powershell
& {
    $ErrorActionPreference = 'Stop'
    $source = Join-Path $env:LOCALAPPDATA 'T14-52155787343\linux'
    if (-not (Test-Path -LiteralPath $source -PathType Container)) { throw "Missing: $source" }
    wsl.exe -d Ubuntu --cd "$source" --exec bash --noprofile --norc -i
    if ($LASTEXITCODE -ne 0) { throw "WSL exit: $LASTEXITCODE" }
}
```

開いた**UbuntuのBash**で次のブロックを実行する。Windows側の4ファイルを照合し、Linuxホームの新規専用領域へコピーする。コピーを再照合してから、その領域で内側ZIPを展開する。受取検査器は11ディレクトリと本体の0700、他35ファイルの0600、全ファイルのSHA-256、実行権限を検査する。照合結果と展開先を記録する。最後にこの専用Bashを閉じ、検査の終了コードをPowerShellに返す。

```bash
(
  set -eu
  umask 077
  [ "$WSL_DISTRO_NAME" = Ubuntu ] && [ "$(uname -m)" = x86_64 ] || { echo 'Unexpected distro or CPU' >&2; exit 1; }
  case "$(uname -r)" in *[Ww][Ss][Ll]2*) ;; *) echo 'Expected the selected WSL2 kernel' >&2; exit 1;; esac
  source_dir=$(pwd -P)
  case "$source_dir" in */T14-52155787343/linux) ;; *) echo 'Unexpected source directory' >&2; exit 1;; esac
  linux_home=$(realpath -- "$HOME")
  case "$linux_home" in /mnt/*) echo 'Use a Linux filesystem for the home directory' >&2; exit 1;; esac
  [ "$(stat -c %d -- "$source_dir")" != "$(stat -c %d -- "$linux_home")" ] || { echo 'Home is on the transfer filesystem' >&2; exit 1; }

  names=(NyanQL_linux-amd64.zip manifest.json build.json check_tree.py)
  shopt -s nullglob dotglob
  check_four() {
    local entries=(*) name
    [ "${#entries[@]}" -eq 4 ] || { echo 'Expected exactly four entries' >&2; return 1; }
    for name in "${names[@]}"; do
      [ -f "$name" ] && [ ! -L "$name" ] || { echo "Unexpected file: $name" >&2; return 1; }
    done
    sha256sum --strict -c - <<'SUMS'
4760cf3971f96e5756ce9f021b8ba6a63269d31b94b28d7ba67d7ba0c6d2aa4e  NyanQL_linux-amd64.zip
04866716ebbe0b1c905d082854674d557394ef3398b02079471bb503343c6e4f  manifest.json
c318089877e12ae256de5b861142b40caaeac161e9bb5ca7646d6f828816ddf3  build.json
391d6c9540f82619cb3bcf614b3ff46a5cd19fecd6bb845f443911f1340cc9ad  check_tree.py
SUMS
  }
  check_four
  work=$(mktemp -d -- "$linux_home/T14-52155787343.XXXXXXXX")
  printf 'Linux work: %s\n' "$work"
  cp -- "${names[@]}" "$work/"
  cd -- "$work"
  check_four
  mkdir expanded
  unzip -q NyanQL_linux-amd64.zip -d expanded
  python3 -I -B check_tree.py manifest.json expanded
  printf 'Linux extraction: %s/expanded\n' "$work"
)
exit $?
```

実機で `36 files / 11 directories OK` が出た時点で、そのOSの受取・展開結果を記録する。依存解決と起動は次の工程で、Windowsは通常権限でのDLL解決、WSL2はインタプリタ・共有ライブラリ・要求ABIを確認する。製品起動時には試験専用 `--config`・`--api` と `--mcp-server` を明示する設計とし、そのための設定・API定義は別途準備する。[両OSの代表試験計画](stage04-t14.md#t14-cases)

Macで両受取手順の固定値・検査順とBashの構文を確認した。Linux用4ファイルの検査部分はMacの一時コピーでも実行し、正常は終了0、各ファイルの1バイト改変4件、隠し項目追加、欠落、リンク置換の計7条件はすべて終了1。PowerShell 5.1は静的検査まで、WSL2固有部分は実機未確認。

T14-A・macOS ARM64とT13全体の指定範囲合格を維持する。Windows／Linuxの実機展開は合格。起動、実DB試験、OS別総合合否は未判定。T02-B、T12の残件、製品Goソース1ファイル化の判断は保留。T14全体・段階04全体は未判定、段階05は未着手。試験専用ブランチ・worktreeを保持し、Artifactは保存期間1日での自動失効に任せる。

<a id="receive-pass"></a>

## 実機受取のレビューとT14-BC3-01

ChatGPTは `7687fc8ac2a4e3d76a0686ac3c6ad62eea7e913f` のB-2・C-2の実ビルドと候補同一性の合格記録、MacでのUSB受渡し準備、8ファイル／75,574,340バイト、受取検査器・手順、Windowsへの転送結果を追加修正要求なしで受理した。Mac現物の検証は前節に記載したCodexの実測。以下のWindows・WSL2操作はユーザーが実施した。実施時刻は提供されていない。

| 証跡の取得者・環境 | 結果 |
| --- | --- |
| ChatGPT・独立Linux | GitHubから両Artifactとレビュー済み検査器を取得して8件を再構成。全サイズ・SHA、各ZIPの36ファイル・11ディレクトリ、本体3値が一致。Linux候補の展開・モード照合、Windows候補のlibarchive展開・全件照合に成功。WSL2識別情報を模擬した正常対照が成功し、非WSL2カーネル・同じ転送元/先FS・各4ファイルの1バイト改変・隠し追加・欠落・リンク置換・名前の大小変更の計10条件を拒否した。ユーザー実機の操作、Windows PowerShellコマンドの実行、製品起動は含まない |
| ユーザー・USB→Windows、BC3-01 **解決済み** | PowerShell 5.1.26100.10248、Restricted。初回は8/8、75,574,340バイトで `T14_transfer=PASS`。厳密な構成検査が `Unexpected transfer root entry count: 3` で展開前に停止。Finder由来の直下 `.DS_Store` 1件をWindows側の専用領域へ退避（`metadata_moved=root/.DS_Store`、count=1）。再検査はroot=2、windows=4、linux=4で `T14_inventory_recheck=PASS`。転送構成の停止として記録し、製品・実DBの失敗件数には算入しない |
| ユーザー・Windows 11 Home x64、B-3 **合格** | 通常権限のPowerShell個別コマンドと標準tar.exeを使用。構成・種別・8ハッシュ、製品SHA・試験SHA・版・内側ZIP・manifest本体欄を展開前に照合。新規領域で全36件のSHA、11ディレクトリ、追加・欠落・再解析ポイントなし、本体3値を確認。本体122,866,672バイト、SHA-256 `32348b7035829d7a9d9e4c7f112be17547411f5bdbbd2ce50bb1b8495e29ca77`、`T14_Windows_receive=PASS`。Restrictedを維持しreceive.ps1は未実行。管理者権限・Bypass・追加導入は使用していない |
| ユーザー・登録名UbuntuのWSL2、C-3 **合格** | Ubuntu 24.04.2 LTS x86_64、6.6.87.2-microsoft-standard-WSL2、非root。Windows側の4/4と別FSのLinuxホームにコピー後の4/4、manifestとZIPが一致。`T14-52155787343.t2gKqq6F` を使い、check_tree.pyで36ファイル／11ディレクトリ、種別・全SHA・実行可否、全11ディレクトリと本体0700・他35件0600を照合。本体95,353,000バイト、SHA-256 `c3bde0697aa8b1ea3bb1e0490b1d5f5ef0521649a7bb3f646ff8bb5a2d237516`。`T14_Linux_receive=PASS`、WSL終了0。WSL1は未使用 |

今回のMacで受渡しフォルダを読み直した時点でも固定8件は一致し、直下には別に `.DS_Store` 1件があった。原本23件は保全時の一覧と一致。Mac側の管理ファイルと元フォルダには変更を加えていない。

次は[B-4・C-4の依存解決と起動試験](stage04-t14-startup.md)。両実機での製品起動・実DB、OS別総合合否は未判定。
