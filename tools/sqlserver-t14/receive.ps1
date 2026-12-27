# Windows PowerShell 5.1. Run in the directory containing the inner ZIP and manifest.
param(
    [Parameter(Mandatory=$true)][ValidatePattern('^[0-9a-fA-F]{64}$')][string]$ManifestSHA256,
    [Parameter(Mandatory=$true)][string]$Destination
)
$ErrorActionPreference = 'Stop'
function Assert-Digest($Value, [string]$Field) {
    if ($Value -isnot [string] -or $Value -cnotmatch '\A[0-9A-Fa-f]{64}\z') {
        throw "Invalid SHA-256: $Field"
    }
}

if ((Get-FileHash -Algorithm SHA256 -LiteralPath 'manifest.json').Hash -ne $ManifestSHA256) {
    throw 'Manifest SHA-256'
}
$m = Get-Content -Raw -Encoding UTF8 -LiteralPath 'manifest.json' | ConvertFrom-Json
if ($m.product -cne 'efb9386a678aeb4180381e5455aa9d9f6e10e0a8' -or
    $m.target -cne 'windows' -or $m.version -cne 'sqlserver-test-efb9386' -or
    $m.zip -cne 'NyanQL_windows-amd64.zip') { throw 'Candidate identity' }
Assert-Digest $m.zip_sha256 'zip_sha256'
if ((Get-FileHash -Algorithm SHA256 -LiteralPath $m.zip).Hash -ne $m.zip_sha256) {
    throw 'ZIP SHA-256'
}
$binaryName = 'release_package/NyanQL.exe'
$files = @($m.files.PSObject.Properties)
$listedBinary = @($files | Where-Object { $_.Name -ceq $binaryName })
if ($listedBinary.Count -ne 1 -or $files.Name -ccontains 'release_package/NyanQL') {
    throw 'Manifest binary path'
}
Assert-Digest $m.binary_sha256 'binary_sha256'
Assert-Digest $listedBinary[0].Value $binaryName
if (-not [string]::Equals($m.binary_sha256, $listedBinary[0].Value, [StringComparison]::OrdinalIgnoreCase)) {
    throw 'Manifest binary SHA-256'
}

$root = (New-Item -ItemType Directory -Path $Destination).FullName
Expand-Archive -LiteralPath $m.zip -DestinationPath $root
$seen = @()
$dirs = @()
foreach ($entry in Get-ChildItem -Force -Recurse -LiteralPath $root) {
    if ($entry.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Reparse point' }
    $name = $entry.FullName.Substring($root.Length + 1).Replace('\','/')
    if ($entry.PSIsContainer) { $dirs += "$name/"; continue }
    $seen += $name
    $expected = @($files | Where-Object { $_.Name -ceq $name })
    if ($expected.Count -ne 1) { throw "Unexpected file: $name" }
    Assert-Digest $expected[0].Value $name
    $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $entry.FullName).Hash
    if ($name -ceq $binaryName -and
        -not [string]::Equals($actual, $m.binary_sha256, [StringComparison]::OrdinalIgnoreCase)) {
        throw 'Extracted binary SHA-256'
    }
    if (-not [string]::Equals($actual, $expected[0].Value, [StringComparison]::OrdinalIgnoreCase)) {
        throw "File SHA-256: $name"
    }
}
if ($seen.Count -ne 36 -or $files.Count -ne 36 -or $dirs.Count -ne 11 -or
    (Compare-Object -CaseSensitive @($files.Name) $seen) -or
    (Compare-Object -CaseSensitive @($m.directories) $dirs)) { throw 'Inventory' }
'36 files / 11 directories OK'
