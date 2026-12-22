& {
    # Paste the entire block into a local, non-elevated Windows PowerShell window.
    $ErrorActionPreference = 'Stop'
    $WarningPreference = 'SilentlyContinue'
    $ProgressPreference = 'SilentlyContinue'
    $result = [ordered]@{}

    function Measure-Field([scriptblock]$ReadValue) {
        try {
            $value = & $ReadValue
            if ($null -eq $value -or $value -is [array] -or [string]::IsNullOrWhiteSpace([string]$value)) {
                return 'unknown:incomplete'
            }
            return $value
        } catch {
            if ($_.CategoryInfo.Category -eq 'PermissionDenied' -or
                $_.Exception -is [UnauthorizedAccessException]) { return 'unknown:permission' }
            if ($_.Exception -is [System.Management.Automation.CommandNotFoundException]) {
                return 'unknown:missing_command'
            }
            return 'unknown:unavailable'
        }
    }

    function Get-Digits($Value, [string]$Pattern) {
        if ([string]$Value -cmatch $Pattern) { return [string]$Value }
        return 'unknown:invalid'
    }

    $result.powershell = Get-Digits ($PSVersionTable.PSVersion.ToString()) '^\d+(\.\d+){1,3}$'
    $result.os_arch = Measure-Field {
        $arch = [Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
        if ($arch -in 'X86','X64','Arm','Arm64') { return $arch }
    }
    $result.cpu_arch = Measure-Field {
        $types = @(Get-CimInstance -ClassName Win32_Processor -Property Architecture |
            Select-Object -ExpandProperty Architecture -Unique)
        if ($types.Count -eq 1) {
            switch ([string]$types[0]) {
                '9' { 'x64' }
                '12' { 'arm64' }
                '0' { 'x86' }
                '5' { 'arm' }
            }
        }
    }
    $result.release = Measure-Field {
        $v = Get-ItemPropertyValue 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' -Name DisplayVersion
        Get-Digits $v '^(\d{2}H[12]|\d{4})$'
    }
    try {
        $os = @(Get-CimInstance -ClassName Win32_OperatingSystem -Property @('OperatingSystemSKU','Version','BuildNumber','TotalVisibleMemorySize'))
        if ($os.Count -ne 1) { throw 'incomplete' }
        $sku = Get-Digits $os[0].OperatingSystemSKU '^\d{1,4}$'
        $result.edition = switch ($sku) {
            '101' { 'Home' }
            '100' { 'HomeSingleLanguage' }
            '99' { 'HomeCountrySpecific' }
            '98' { 'HomeN' }
            default { if ($sku -match '^\d+$') { "other_sku_$sku" } else { $sku } }
        }
        $result.os_version = Get-Digits $os[0].Version '^\d+(\.\d+){1,3}$'
        $result.build = Get-Digits $os[0].BuildNumber '^\d{1,8}$'
        $result.ram_visible_gib = Measure-Field {
            if ([uint64]$os[0].TotalVisibleMemorySize -gt 0) {
                [math]::Floor(([uint64]$os[0].TotalVisibleMemorySize) / 1048576)
            }
        }
    } catch {
        foreach ($key in 'edition','os_version','build','ram_visible_gib') { $result[$key] = 'unknown:unavailable' }
    }

    foreach ($cmd in 'Get-NetAdapter','Get-NetIPInterface','Test-NetConnection','Get-VpnConnection') {
        $result[$cmd] = Measure-Field {
            try {
                $null = Get-Command -Name $cmd -CommandType @('Cmdlet','Function') -ErrorAction Stop
                'available'
            } catch [System.Management.Automation.CommandNotFoundException] { 'not_found' }
        }
    }

    # Connected IP interfaces in the default compartment, counted separately by family.
    # Local stack indices allow a second count excluding loopback; no addresses are emitted.
    $loop = @{}
    $loop.IPv4 = Measure-Field { [Net.NetworkInformation.NetworkInterface]::LoopbackInterfaceIndex }
    $loop.IPv6 = Measure-Field { [Net.NetworkInformation.NetworkInterface]::IPv6LoopbackInterfaceIndex }
    try {
        $ip = @(Get-NetIPInterface)
        if ($ip.Count -eq 0) { throw 'incomplete' }
        $families = @{}
        $external = @{IPv4 = 0; IPv6 = 0}
        foreach ($row in $ip) {
            $family = [string]$row.AddressFamily
            $state = [string]$row.ConnectionState
            if ($family -notin 'IPv4','IPv6' -or $state -notin 'Connected','Disconnected' -or
                [int]$row.InterfaceIndex -le 0) { throw 'invalid' }
            if (-not $families.ContainsKey($family)) { $families[$family] = 0 }
            if ($state -eq 'Connected') {
                $families[$family]++
                if ([string]$row.InterfaceIndex -ne [string]$loop[$family]) { $external[$family]++ }
            }
        }
        foreach ($key in 'IPv4','IPv6') {
            $result[($key.ToLowerInvariant() + '_connected')] = if ($families.ContainsKey($key)) {
                $families[$key]
            } else { 'unknown:no_family_returned' }
            $result[($key.ToLowerInvariant() + '_nonloop_connected')] = if (
                $families.ContainsKey($key) -and [string]$loop[$key] -match '^[1-9]\d*$') {
                $external[$key]
            } else { 'unknown:incomplete' }
        }
    } catch {
        foreach ($key in 'ipv4_connected','ipv6_connected','ipv4_nonloop_connected','ipv6_nonloop_connected') {
            $result[$key] = 'unknown:unavailable'
        }
    }

    # Numeric IANA interface types and a separate virtual flag; categories may overlap.
    try {
        $adapters = @(Get-NetAdapter -IncludeHidden)
        if ($adapters.Count -eq 0) { throw 'incomplete' }
        $counts = [ordered]@{up = 0; unknown_state = 0; ethernet = 0; physical_ethernet = 0; wifi = 0; ppp_or_tunnel = 0; other = 0; virtual = 0}
        foreach ($a in $adapters) {
            $op = [string]$a.CimInstanceProperties['InterfaceOperationalStatus'].Value
            if ($op -notmatch '^[1-7]$' -or $op -eq '4') {
                $counts.unknown_state++
                continue
            }
            if ($op -ne '1') { continue }
            $counts.up++
            switch ([string]$a.InterfaceType) {
                '6' {
                    $counts.ethernet++
                    if ($a.HardwareInterface -isnot [bool]) { throw 'invalid' }
                    if ($a.HardwareInterface -and $a.Virtual -eq $false) { $counts.physical_ethernet++ }
                }
                '71' { $counts.wifi++ }
                '23' { $counts.ppp_or_tunnel++ }
                '131' { $counts.ppp_or_tunnel++ }
                default {
                    if ([string]$a.InterfaceType -notmatch '^[1-9]\d*$') { throw 'invalid' }
                    $counts.other++
                }
            }
            if ($a.Virtual -isnot [bool]) { throw 'invalid' }
            if ($a.Virtual) { $counts.virtual++ }
        }
        foreach ($key in $counts.Keys) { $result["adapter_$key"] = $counts[$key] }
    } catch {
        foreach ($key in 'up','unknown_state','ethernet','physical_ethernet','wifi','ppp_or_tunnel','other','virtual') {
            $result["adapter_$key"] = 'unknown:unavailable'
        }
    }
    $result.user_vpn_connected = Measure-Field {
        $profiles = @(Get-VpnConnection)
        if ($profiles.Count -eq 0) { return 'unknown:no_profile_returned' }
        $connected = 0
        foreach ($entry in $profiles) {
            if ($entry.ConnectionStatus -eq 'Connected') { $connected++ }
            elseif ($entry.ConnectionStatus -ne 'Disconnected') { return 'unknown:state' }
        }
        $connected
    }
    $result.system_drive_free_gib = Measure-Field {
        $local = @(Get-CimInstance -ClassName Win32_LogicalDisk -Filter 'DriveType=3' -Property @('DeviceID','FreeSpace') |
            Where-Object { $_.DeviceID -eq $env:SystemDrive })
        if ($local.Count -eq 1 -and $null -ne $local[0].FreeSpace) {
            [math]::Floor(([uint64]$local[0].FreeSpace) / 1073741824)
        }
    }
    [pscustomobject]$result | ConvertTo-Json
}
