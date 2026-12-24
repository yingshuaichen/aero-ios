$ErrorActionPreference = "Stop"

$Repo = if ($env:AERO_IOS_REPO) { $env:AERO_IOS_REPO } else { "yingshuaichen/aero-ios" }
$InstallDir = if ($env:AERO_IOS_INSTALL_DIR) { $env:AERO_IOS_INSTALL_DIR } else { Join-Path $HOME ".local\bin" }
$FallbackVersion = "v0.3.2"
$MirrorHost = if ($env:AERO_IOS_MIRROR) { $env:AERO_IOS_MIRROR.TrimEnd("/") } else { "https://gh-proxy.com/https://github.com" }
$Arch = if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq "Arm64") { "arm64" } else { "amd64" }

function Resolve-TagFromRedirect([string]$Url) {
  try {
    $Resp = Invoke-WebRequest -UseBasicParsing -Uri $Url -MaximumRedirection 0 -TimeoutSec 10 -ErrorAction SilentlyContinue
    $Loc = $Resp.Headers["Location"]
    if ($Loc -and $Loc -match "/releases/tag/([^/?#]+)") { return $Matches[1] }
  } catch {
    if ($_.Exception.Response -and $_.Exception.Response.Headers.Location) {
      $Loc = $_.Exception.Response.Headers.Location.ToString()
      if ($Loc -match "/releases/tag/([^/?#]+)") { return $Matches[1] }
    }
  }
  return $null
}

if ($env:AERO_IOS_VERSION) {
  $Tag = $env:AERO_IOS_VERSION
} else {
  $Tag = Resolve-TagFromRedirect "https://github.com/$Repo/releases/latest"
  if (-not $Tag) {
    try {
      $Rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -TimeoutSec 10
      $Tag = $Rel.tag_name
    } catch {}
  }
  if (-not $Tag) {
    $Tag = Resolve-TagFromRedirect "$MirrorHost/$Repo/releases/latest"
  }
  if (-not $Tag) {
    $Tag = $FallbackVersion
    Write-Host "[aero-ios] network lookup timed out; falling back to $Tag"
  }
}

$Archive = "aero-ios-$Tag-windows-$Arch.zip"
$OfficialBase = "https://github.com/$Repo/releases/download/$Tag"
$MirrorBase = "$MirrorHost/$Repo/releases/download/$Tag"
$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("aero-ios-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TmpDir -Force | Out-Null

function Download-WithFallback([string]$RelPath, [string]$DestPath) {
  $Primary = if ($env:AERO_IOS_MIRROR) { "$MirrorBase/$RelPath" } else { "$OfficialBase/$RelPath" }
  $Secondary = if ($env:AERO_IOS_MIRROR) { "$OfficialBase/$RelPath" } else { "$MirrorBase/$RelPath" }
  try {
    Invoke-WebRequest -UseBasicParsing -Uri $Primary -OutFile $DestPath -TimeoutSec 120
  } catch {
    Invoke-WebRequest -UseBasicParsing -Uri $Secondary -OutFile $DestPath -TimeoutSec 120
  }
}

try {
  $ZipPath = Join-Path $TmpDir $Archive
  $SumsPath = Join-Path $TmpDir "SHA256SUMS.txt"
  Write-Host "[aero-ios] downloading $Archive..."
  Download-WithFallback $Archive $ZipPath
  Download-WithFallback "SHA256SUMS.txt" $SumsPath

  $Line = Get-Content $SumsPath | Where-Object { $_ -match ("\s+" + [regex]::Escape($Archive) + "$") } | Select-Object -First 1
  if (-not $Line) { throw "SHA256SUMS.txt missing checksum entry for $Archive" }
  $Expected = ($Line -split "\s+")[0].ToLowerInvariant()
  $Actual = (Get-FileHash -Algorithm SHA256 -Path $ZipPath).Hash.ToLowerInvariant()
  if ($Actual -ne $Expected) { throw "SHA-256 verification failed for $Archive" }

  Expand-Archive -Path $ZipPath -DestinationPath $TmpDir -Force
  $Bin = Get-ChildItem -Path $TmpDir -Filter "aero-ios.exe" -Recurse | Select-Object -First 1
  if (-not $Bin) { throw "Archive missing aero-ios.exe" }
  New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
  Copy-Item $Bin.FullName (Join-Path $InstallDir "aero-ios.exe") -Force
  Write-Host "[aero-ios] installed $Tag -> $(Join-Path $InstallDir 'aero-ios.exe')"
  Write-Host "[aero-ios] next steps: aero-ios doctor | aero-ios up | aero-ios mcp install --client cursor"
} finally {
  Remove-Item -Path $TmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
