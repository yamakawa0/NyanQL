# T14-D-1　Windows端末の導入前調査

**ChatGPTレビュー待ち。実機調査は未実施。** B-4の初回起動前にSQL Server・ドライバ・端末のベースラインを採る。D-2の採否は別に判断する。[試験順序と導入条件](stage04-t14-d.md)

## 通常権限の読取り

レビュー後、Windows 11 Homeの64ビットWindows PowerShell 5.1にブロック全体を貼る。固定ラベルと件数・数値・状態のみを転記する。`ok:0` は成功して0件、`not-registered` は該当登録なし、`not-on-path` はPATHで未検出、`denied` は権限不足、`unknown` は取得・解析失敗。

```powershell
& {
    $ErrorActionPreference = 'Stop'
    $WarningPreference = 'SilentlyContinue'
    if (-not [Environment]::Is64BitProcess -or $PSVersionTable.PSEdition -ne 'Desktop' -or $PSVersionTable.PSVersion.Major -ne 5 -or $PSVersionTable.PSVersion.Minor -ne 1) { 'host=unsupported'; return }
    $p=New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    if ($p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { 'host=use-normal-session'; return }
    function Observe($label,[scriptblock]$read) {
        try {
            $answer=& $read
            if ($null -eq $answer) { "$label=unknown" } else { "$label=$answer" }
        } catch {
            $e=$_.Exception
            $denied=$_.CategoryInfo.Category -eq 'PermissionDenied'
            while ($e) {
                if ($e -is [UnauthorizedAccessException] -or $e -is [Security.SecurityException] -or $e.HResult -in @(-2147024891,-2147217405) -or $e.StatusCode -eq 'AccessDenied') { $denied=$true }
                $e=$e.InnerException
            }
            if ($denied) { "$label=denied" } else { "$label=unknown" }
        }
    }
    function Read-Reg($view,$path,[scriptblock]$read) {
        $base=[Microsoft.Win32.RegistryKey]::OpenBaseKey('LocalMachine',$view)
        try {
            $key=$base.OpenSubKey($path,$false)
            if (!$key) { return 'not-registered' }
            try { & $read $key } finally { $key.Close() }
        } finally { $base.Close() }
    }
    Observe 'os_build_sku' {
        $o=Get-CimInstance Win32_OperatingSystem
        if ($o.BuildNumber -notmatch '^\d+$' -or $null -eq $o.OperatingSystemSKU) { return 'unknown' }
        'ok:{0},{1}' -f [int]$o.BuildNumber,[int]$o.OperatingSystemSKU
    }
    Observe 'cpu_arch_cores_threads_maxMHz' {
        $cpus=@(Get-CimInstance Win32_Processor)
        if (!$cpus.Count) { return 'unknown' }
        foreach ($cpu in $cpus) { if ($null -eq $cpu.Architecture -or !$cpu.NumberOfCores -or !$cpu.NumberOfLogicalProcessors -or !$cpu.MaxClockSpeed) { return 'unknown' } }
        ($cpus | ForEach-Object { '{0},{1},{2},{3}' -f [int]$_.Architecture,[int]$_.NumberOfCores,[int]$_.NumberOfLogicalProcessors,[int]$_.MaxClockSpeed }) -join '/'
    }
    Observe 'ram_MiB' { $m=(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory; if ($m -gt 0) { [int64]($m/1MB) } }
    Observe 'system_fs_freeGiB' {
        $v=Get-CimInstance Win32_LogicalDisk -Filter ("DeviceID='{0}'" -f $env:SystemDrive)
        if ($null -eq $v.FreeSpace -or $v.FileSystem -notin @('NTFS','ReFS','exFAT','FAT32')) { return 'unknown' }
        '{0},{1:N1}' -f $v.FileSystem,($v.FreeSpace/1GB)
    }
    Observe 'netfx_release' {
        Read-Reg Registry64 'SOFTWARE\Microsoft\NET Framework Setup\NDP\v4\Full' {
            param($k) $r=$k.GetValue('Release')
            if ($null -eq $r) { 'not-registered' } else { 'ok:{0},atLeast472={1}' -f [int]$r,([int]$r -ge 461808) }
        }
    }
    foreach ($view in 'Registry64','Registry32') {
        Observe "instances_$view" {
            Read-Reg $view 'SOFTWARE\Microsoft\Microsoft SQL Server\Instance Names\SQL' {
                param($k) $names=@($k.GetValueNames() | Where-Object { $_ })
                'ok:{0},candidateTaken={1}' -f $names.Count,($names -contains 'NYANQLTEST')
            }
        }
        Observe "odbc_$view" {
            Read-Reg $view 'SOFTWARE\ODBC\ODBCINST.INI\ODBC Drivers' {
                param($k) $names=@($k.GetValueNames() | Where-Object { $_ -match 'SQL Server|SQL Native Client' -and $k.GetValue($_) -eq 'Installed' })
                'ok:{0},v17={1},v18={2}' -f $names.Count,($names -contains 'ODBC Driver 17 for SQL Server'),($names -contains 'ODBC Driver 18 for SQL Server')
            }
        }
        foreach ($driver in 'MSOLEDBSQL','MSOLEDBSQL19','SQLNCLI11','SQLOLEDB') {
            Observe ("ole_{0}_{1}" -f $view,$driver) { Read-Reg $view "SOFTWARE\Classes\$driver\CLSID" { param($k) if ($k.GetValue('')) { 'registered' } else { 'unknown' } } }
        }
        Observe "ssms_registered_$view" {
            Read-Reg $view 'SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall' {
                param($k) $n=0
                foreach ($id in $k.GetSubKeyNames()) {
                    $entry=$k.OpenSubKey($id,$false)
                    if (!$entry) { return 'unknown' }
                    try { if ($entry.GetValue('DisplayName') -match 'SQL Server Management Studio') { $n++ } } finally { $entry.Close() }
                }
                "ok:$n"
            }
        }
    }
    Observe 'sql_services' {
        $all=@(Get-Service | Where-Object { $_.Name -match '^(MSSQL|SQLAgent|SQLServerAgent|SQLBrowser|SQLWriter|SQLTELEMETRY|MSOLAP|ReportServer|MsDtsServer|SSIS)' })
        'ok:{0},candidateTaken={1},browserRunning={2}' -f $all.Count,($all.Name -contains 'MSSQL$NYANQLTEST'),(@($all | Where-Object { $_.Name -eq 'SQLBrowser' -and $_.Status -eq 'Running' }).Count -gt 0)
    }
    foreach ($tool in 'ssms.exe','sqlcmd.exe','SQLServerManager17.msc') {
        Observe "path_$tool" {
            try { $null=Get-Command $tool -CommandType Application -ErrorAction Stop; 'found' }
            catch [System.Management.Automation.CommandNotFoundException] { 'not-on-path' }
        }
    }
    Observe 'tcp14330_in_use' {
        $connections=@(Get-NetTCPConnection)
        'ok:{0}' -f @($connections | Where-Object { $_.LocalPort -eq 14330 }).Count
    }
    foreach ($family in 'ipv4','ipv6') {
        Observe "dynamic_tcp_$family" {
            $raw=@(& netsh.exe interface $family show dynamicport tcp 2>&1)
            if ($LASTEXITCODE -ne 0) {
                if (($raw -join ' ') -match 'denied|elevation|拒否|管理者特権') { return 'denied' }
                return 'unknown'
            }
            $range=@{}
            foreach ($line in $raw) {
                if ([string]$line -match '^\s*(Start Port|開始ポート(?:番号)?)\s*[:：]\s*([0-9]+)\s*$') {
                    if ($range.ContainsKey('start')) { return 'unknown' }; $range.start=[long]$Matches[2]
                }
                if ([string]$line -match '^\s*(Number of Ports|ポート(?:の)?数)\s*[:：]\s*([0-9]+)\s*$') {
                    if ($range.ContainsKey('countPorts')) { return 'unknown' }; $range.countPorts=[long]$Matches[2]
                }
            }
            if ($range.Count -ne 2) { return 'unknown' }
            $lo=$range.start; $hi=$lo+$range.countPorts-1
            if ($lo -lt 1 -or $range.countPorts -lt 1 -or $hi -gt 65535) { return 'unknown' }
            'ok:{0}-{1},includes14330={2}' -f $lo,$hi,(14330 -ge $lo -and 14330 -le $hi)
        }
    }
}
```

CPU Architectureの9はx64。各ビューのSQL Server系ODBC・主要OLE DBプロバイダー登録、SSMSの登録とPATHでの探索結果を併記する。PATH外・ユーザー別登録の有無は個別確認。ポートは観測時点の利用数で、導入直前にも再確認する。使用中・動的範囲内・観測不能なら14330の採用は保留する。[.NETのRelease値](https://learn.microsoft.com/en-us/dotnet/framework/install/how-to-determine-which-versions-are-installed) ／ [OLE DBの版別登録](https://learn.microsoft.com/en-us/sql/connect/oledb/major-version-differences) ／ [TCP状態](https://learn.microsoft.com/en-us/powershell/module/nettcpip/get-nettcpconnection)

## 別途承認する管理者の読取り

`fsutil fsinfo sectorinfo` は管理者権限の別セッションで読む。最初はシステムボリュームを対象とし、データ・ログ・tempdbの配置候補が別ならそれぞれの数値も判断前に確認する。生の出力は共有しない。[fsutilの実行条件](https://learn.microsoft.com/en-us/windows-server/administration/windows-commands/fsutil) ／ [SQL Serverのセクター条件](https://learn.microsoft.com/en-us/troubleshoot/sql/database-engine/database-file-operations/troubleshoot-os-4kb-disk-sector-size)

```powershell
& {
    $ErrorActionPreference='Stop'
    try {
        $p=New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
        if (!$p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { 'sector=denied'; return }
        $raw=@(& fsutil.exe fsinfo sectorinfo $env:SystemDrive 2>&1)
        if ($LASTEXITCODE -ne 0) {
            if (($raw -join ' ') -match 'denied|elevation|拒否|管理者特権') { 'sector=denied' } else { 'sector=unknown' }
            return
        }
        $fields=@{}
        foreach ($line in $raw) {
            if ([string]$line -match '^\s*(LogicalBytesPerSector|PhysicalBytesPerSectorForAtomicity|PhysicalBytesPerSectorForPerformance|FileSystemEffectivePhysicalBytesPerSectorForAtomicity)\s*[:：]\s*(\d+)\s*$') {
                if ($fields.ContainsKey($Matches[1])) { 'sector=unknown'; return }
                $fields[$Matches[1]]=[long]$Matches[2]
            }
        }
        if ($fields.Count -ne 4) { 'sector=unknown'; return }
        $a=$fields.PhysicalBytesPerSectorForAtomicity; $b=$fields.PhysicalBytesPerSectorForPerformance
        'sector_logical_atomic_perf_effective={0},{1},{2},{3}' -f $fields.LogicalBytesPerSector,$a,$b,$fields.FileSystemEffectivePhysicalBytesPerSectorForAtomicity
        'sector_physical_supported={0}' -f ($a -in @(512,4096) -and $b -in @(512,4096))
    } catch [UnauthorizedAccessException] { 'sector=denied' } catch { 'sector=unknown' }
}
```

権限不足、現地語で項目名を識別できない場合、物理値が512・4096以外の場合は導入判定を保留。特にNVMeで原子性または性能の物理値が4096を超える場合、論理値やファイルシステム実効値が小さくても合格にしない。

## Macでの準備検証

PowerShellブロックの権限分離・読取り対象・出力範囲を静的に検査した。掲載コマンドから抽出した正規表現をPythonで使用し、英語・日本語の動的範囲、境界・欠落・重複・無関係な数値・アクセス拒否、512／4096および8 KB／16 KBの物理セクターと不足項目を合成照合した。SQL Server系ドライバ／サービスの合成一覧も固定形式の件数に集計し、権限エラーの分類と個別名を転記しない出力を確認した。PowerShell 5.1での構文・OS API・現地語の実出力、当該端末の権限・ハードウェアは実機確認待ち。[検証資材](../../tools/sqlserver-t14/d1/test_plan.py)
