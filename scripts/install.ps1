$ErrorActionPreference = "Stop"

$Repo = if ($env:AERO_IOS_REPO) { $env:AERO_IOS_REPO } else { "yingshuaichen/aero-ios" }
$InstallDir = if ($env:AERO_IOS_INSTALL_DIR) { $env:AERO_IOS_INSTALL_DIR } else { Join-Path $HOME ".local\bin" }
$Arch = if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq "Arm64") { "arm64" } else { "amd64" }

if ($env:AERO_IOS_VERSION) {
  $Tag = $env:AERO_IOS_VERSION
} else {
  try {
    $Resp = Invoke-WebRequest -UseBasicParsing -Uri "https://github.com/$Repo/releases/latest" -MaximumRedirection 0 -ErrorAction SilentlyContinue
    $Loc = $Resp.Headers["Location"]
    if ($Loc -and $Loc -match "/releases/tag/([^/?#]+)") {
      $Tag = $Matches[1]
    }
  } catch {
    if ($_.Exception.Response -and $_.Exception.Response.Headers.Location) {
      $Loc = $_.Exception.Response.Headers.Location.ToString()
      if ($Loc -match "/releases/tag/([^/?#]+)") { $Tag = $Matches[1] }
    }
  }
  if (-not $Tag) {
    $Rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest"
    $Tag = $Rel.tag_name
  }
}

if (-not $Tag) { throw "Failed to resolve latest release tag from $Repo" }

$Archive = "aero-ios-$Tag-windows-$Arch.zip"
$BaseUrl = "https://github.com/$Repo/releases/download/$Tag"
$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("aero-ios-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TmpDir -Force | Out-Null

try {
  $ZipPath = Join-Path $TmpDir $Archive
  $SumsPath = Join-Path $TmpDir "SHA256SUMS.txt"
  Write-Host "[aero-ios] downloading $Archive..."
  Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Archive" -OutFile $ZipPath
  Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/SHA256SUMS.txt" -OutFile $SumsPath

  $Line = Get-Content $SumsPath | Where-Object { $_ -match ("\s+" + [regex]::Escape($Archive) + "$") } | Select-Object -First 1
  if (-not $Line) { throw "SHA256SUMS.txt missing checksum entry for $Archive" }
  $Expected = ($Line -split "\s+")[0].ToLowerInvariant()
  $Actual = (Get-FileHash -Algorithm SHA256 -Path $ZipPath).Hash.ToLowerInvariant()
  if ($Actual -ne $Expected) { throw "SHA-256 verification failed for $Archive" }

  Expand-Archive -Path $ZipPath -DestinationPath $TmpDir -Force
  New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
  Copy-Item (Join-Path $TmpDir "aero-ios.exe") (Join-Path $InstallDir "aero-ios.exe") -Force
  Write-Host "[aero-ios] installed $Tag -> $(Join-Path $InstallDir 'aero-ios.exe')"
} finally {
  Remove-Item -Path $TmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
