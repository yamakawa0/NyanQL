# Windows PowerShell 5.1. Run in the directory containing the inner ZIP and manifest.
param(
    [Parameter(Mandatory=$true)][ValidatePattern('^[0-9a-fA-F]{64}$')][string]$ManifestSHA256,
    [Parameter(Mandatory=$true)][string]$Destination
)
$ErrorActionPreference = 'Stop'
if ((Get-FileHash -Algorithm SHA256 -LiteralPath 'manifest.json').Hash -ne $ManifestSHA256) {
    throw 'Manifest SHA-256'
}
$m = Get-Content -Raw -Encoding UTF8 -LiteralPath 'manifest.json' | ConvertFrom-Json
if ($m.product -cne 'efb9386a678aeb4180381e5455aa9d9f6e10e0a8' -or
    $m.target -cne 'windows' -or $m.version -cne 'sqlserver-test-efb9386' -or
    $m.zip -cne 'NyanQL_windows-amd64.zip') { throw 'Candidate identity' }
if ((Get-FileHash -Algorithm SHA256 -LiteralPath $m.zip).Hash -ne $m.zip_sha256) {
    throw 'ZIP SHA-256'
}
$root = (New-Item -ItemType Directory -Path $Destination).FullName
Expand-Archive -LiteralPath $m.zip -DestinationPath $root
$files = @($m.files.PSObject.Properties)
$seen = @()
$dirs = @()
foreach ($entry in Get-ChildItem -Force -Recurse -LiteralPath $root) {
    if ($entry.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Reparse point' }
    $name = $entry.FullName.Substring($root.Length + 1).Replace('\','/')
    if ($entry.PSIsContainer) { $dirs += "$name/"; continue }
    $seen += $name
    $expected = @($files | Where-Object { $_.Name -ceq $name })
    if ($expected.Count -ne 1 -or
        (Get-FileHash -Algorithm SHA256 -LiteralPath $entry.FullName).Hash -ne $expected[0].Value) {
        throw "File SHA-256: $name"
    }
}
if ($seen.Count -ne 36 -or $files.Count -ne 36 -or $dirs.Count -ne 11 -or
    (Compare-Object -CaseSensitive @($files.Name) $seen) -or
    (Compare-Object -CaseSensitive @($m.directories) $dirs)) { throw 'Inventory' }
'36 files / 11 directories OK'
