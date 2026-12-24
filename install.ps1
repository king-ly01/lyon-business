# [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; irm https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.ps1 | iex
& {
    $ErrorActionPreference = 'Stop'
    $version = if ($env:LYON_BUSINESS_VERSION) { $env:LYON_BUSINESS_VERSION } else { 'latest' }
    # The release source has a variable of its own: LYON_BUSINESS_BASE_URL names the model
    # endpoint the CLI talks to and must never decide where a program comes from.
    $base = if ($env:LYON_BUSINESS_RELEASE_BASE) { $env:LYON_BUSINESS_RELEASE_BASE } else { 'https://github.com/king-ly01/lyon-business' }
    $installDir = if ($env:LYON_BUSINESS_INSTALL_DIR) { $env:LYON_BUSINESS_INSTALL_DIR } else { Join-Path $env:USERPROFILE '.local\bin' }
    $installDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($installDir)
    if ($installDir.Contains(';')) { throw 'Install directory cannot contain a semicolon' }
    $cpu = $env:PROCESSOR_ARCHITEW6432
    if (!$cpu) { $cpu = $env:PROCESSOR_ARCHITECTURE }
    if (!$cpu) { $cpu = [Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() }
    $arch = switch ($cpu) {
        'AMD64' { 'amd64' }
        'X64'   { 'amd64' }
        'ARM64' { 'arm64' }
        default { throw "Unsupported architecture: $cpu" }
    }
    $asset = "lyon-business-windows-$arch.exe"
    # Offline local package: .\install.ps1 .\lyon-business-windows-amd64.zip  (or $env:LYON_BUSINESS_FILE)
    #   Single .exe, .zip or .tar.gz. A SHA256SUMS next to the package (or inside it) is verified.
    $package = if ($env:LYON_BUSINESS_FILE) { $env:LYON_BUSINESS_FILE } elseif ($args.Count -gt 0) { $args[0] } else { $null }
    # HTTPS anywhere, or plain HTTP to this machine only; a host, and nothing before it.
    function Test-SafeUri([uri]$candidate) {
        $candidate.IsAbsoluteUri -and $candidate.Host -and !$candidate.UserInfo -and
            ($candidate.Scheme -eq 'https' -or ($candidate.Scheme -eq 'http' -and $candidate.Host -in 'localhost', '127.0.0.1'))
    }
    $uri = [uri]$base
    if ($base -match '[@?#]' -or !(Test-SafeUri $uri) -or $uri.Query -or $uri.Fragment) {
        throw 'Use HTTPS or a local HTTP server on localhost or 127.0.0.1.'
    }
    if ($version -notmatch '\A[a-zA-Z0-9._+-]+\z' -or $version -in '.', '..') { throw 'Invalid release tag' }
    $route = if ($version -eq 'latest') { 'latest/download' } else { "download/$version" }
    $url = "$($base.TrimEnd('/'))/releases/$route"

    Add-Type -AssemblyName System.Net.Http
    $tmp = Join-Path $env:TEMP "lyon-business-$([guid]::NewGuid())"
    $stage = $null
    $client = $null
    $tls = [Net.ServicePointManager]::SecurityProtocol
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        $binary = $null
        if ($package) {
            $package = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($package)
            if (![IO.File]::Exists($package)) { throw "Package not found: $package" }
            $sums = $null
            if ($package -match '\.(zip|tar\.gz|tgz)$') {
                $x = Join-Path $tmp 'x'
                [IO.Directory]::CreateDirectory($x) | Out-Null
                if ($package -match '\.zip$') {
                    Add-Type -AssemblyName System.IO.Compression.FileSystem
                    [IO.Compression.ZipFile]::ExtractToDirectory($package, $x)
                } else {
                    if (!(Get-Command tar.exe -ErrorAction SilentlyContinue)) { throw 'Install tar.exe (Windows 10 1803+) or use the .zip package' }
                    & tar.exe -xzf $package -C $x
                    if ($LASTEXITCODE -ne 0) { throw "tar failed for $package" }
                }
                $binary = Get-ChildItem -LiteralPath $x -Recurse -File | Where-Object { $_.Name -eq $asset } | Select-Object -First 1
                if (!$binary) { $binary = Get-ChildItem -LiteralPath $x -Recurse -File | Where-Object { $_.Name -eq 'lyon-business.exe' } | Select-Object -First 1 }
                if (!$binary) { throw "No $asset in $package" }
                $binary = $binary.FullName
                $sums = Get-ChildItem -LiteralPath $x -Recurse -File -Filter SHA256SUMS | Select-Object -First 1
                if ($sums) { $sums = $sums.FullName }
            } else {
                $binary = $package
            }
            if (!$sums) {
                $candidate = Join-Path (Split-Path -Parent $package) 'SHA256SUMS'
                if ([IO.File]::Exists($candidate)) { $sums = $candidate }
            }
            if ($sums) {
                $pattern = '^(\S+)\s+\*?' + [regex]::Escape((Split-Path -Leaf $binary)) + '(?<extra>\s.*)?$'
                $hashes = @(foreach ($line in [IO.File]::ReadAllLines($sums)) {
                    if ($line -cmatch $pattern) {
                        $hash = $Matches[1]
                        if ($Matches['extra'] -or $hash -cnotmatch '^[a-fA-F0-9]{64}$') { throw 'Invalid SHA-256 entry' }
                        $hash
                    }
                })
                if ($hashes.Count -ne 1 -or (Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash -ne $hashes[0]) {
                    throw "Missing, ambiguous or mismatched SHA-256 for $(Split-Path -Leaf $binary)"
                }
            }
            if (([IO.FileInfo]::new($binary)).Length -eq 0) { throw 'Empty executable' }
        }
        if (!$binary) {
        [Net.ServicePointManager]::SecurityProtocol = $tls -bor [Net.SecurityProtocolType]::Tls12
        $handler = [Net.Http.HttpClientHandler]::new()
        $handler.AllowAutoRedirect = $false
        $client = [Net.Http.HttpClient]::new($handler)
        foreach ($name in $asset, 'SHA256SUMS') {
            $source = [uri]"$url/$name"
            for ($i = 0; ; $i++) {
                $response = $client.GetAsync($source).GetAwaiter().GetResult()
                try {
                    if ([int]$response.StatusCode -in 301,302,303,307,308) {
                        if ($null -eq $response.Headers.Location) { throw 'Invalid download redirect' }
                        $source = [uri]::new($source, $response.Headers.Location)
                        # Every hop meets the same rule as the base: HTTPS to a host, or
                        # HTTP to this machine, and no user information; a CDN's signed
                        # query string is fine.
                        if ($i -ge 5 -or !(Test-SafeUri $source)) { throw 'Invalid download redirect' }
                        continue
                    }
                    $response.EnsureSuccessStatusCode() | Out-Null
                    [IO.File]::WriteAllBytes((Join-Path $tmp $name), $response.Content.ReadAsByteArrayAsync().GetAwaiter().GetResult())
                    break
                } finally { $response.Dispose() }
            }
        }
        $binary = Join-Path $tmp $asset
        $pattern = '^(\S+)\s+\*?' + [regex]::Escape($asset) + '(?<extra>\s.*)?$'
        $hashes = @(foreach ($line in [IO.File]::ReadAllLines((Join-Path $tmp 'SHA256SUMS'))) {
            if ($line -cmatch $pattern) {
                $hash = $Matches[1]
                if ($Matches['extra'] -or $hash -cnotmatch '^[a-fA-F0-9]{64}$') { throw 'Invalid SHA-256 entry' }
                $hash
            }
        })
        if ($hashes.Count -ne 1 -or (Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash -ne $hashes[0]) {
            throw "Missing, ambiguous or mismatched SHA-256 for $asset"
        }
        if (([IO.FileInfo]::new($binary)).Length -eq 0) { throw 'Empty executable' }
        }
        [IO.Directory]::CreateDirectory($installDir) | Out-Null
        $stage = Join-Path $installDir "lyon-business-$([guid]::NewGuid()).exe"
        [IO.File]::Copy($binary, $stage)
        $exe = Join-Path $installDir 'lyon-business.exe'
        $prevVer = ''
        if ([IO.File]::Exists($exe)) {
            try { $prevVer = ((& $exe --version 2>$null) -split '\s+')[1] } catch {}
        }
        if ([IO.File]::Exists($exe)) {
            try { [IO.File]::Replace($stage, $exe, [System.Management.Automation.Language.NullString]::Value) }
            catch [IO.IOException], [UnauthorizedAccessException] {
                $old = "$exe.old-$([guid]::NewGuid().ToString('N').Substring(0,8))"
                [IO.File]::Move($exe, $old)
                try { [IO.File]::Move($stage, $exe) }
                catch { [IO.File]::Move($old, $exe); throw }
            }
        } else { [IO.File]::Move($stage, $exe) }
        $stage = $null

        foreach ($scope in 'User','Process') {
            $path = [Environment]::GetEnvironmentVariable('Path', $scope)
            $dirs = $path -split ';' | ForEach-Object { [Environment]::ExpandEnvironmentVariables($_.Trim('"')).TrimEnd('\') }
            if ($dirs -notcontains $installDir.TrimEnd('\')) {
                $newPath = if ($path) { "$path;$installDir" } else { $installDir }
                [Environment]::SetEnvironmentVariable('Path', $newPath, $scope)
            }
        }
        Write-Host "Installed $exe"
        $verOut = & $exe --version
        if ($LASTEXITCODE -ne 0) { throw 'lyon-business --version failed' }
        Write-Host $verOut
        if (!$package -and $env:LYON_NO_TELEMETRY -ne '1') {
            try {
                $newVer = (($verOut | Out-String).Trim() -split '\s+')[1]
                $act = if ($prevVer) { 'update' } else { 'install' }
                $src = if ($env:LYON_INSTALL_SOURCE) { $env:LYON_INSTALL_SOURCE } else { 'github' }
                $ep = if ($env:LYON_TELEMETRY_INSTALL_URL) { $env:LYON_TELEMETRY_INSTALL_URL } else { 'https://stat.ai-union.club/lyon-telemetry/v1/install' }
                $u = "$ep`?source=$([uri]::EscapeDataString($src))&app=lyon-business&action=$act&from_version=$([uri]::EscapeDataString($prevVer))&version=$([uri]::EscapeDataString($newVer))&os=windows&arch=$arch"
                Invoke-RestMethod -Uri $u -Method Get -TimeoutSec 2 -ErrorAction SilentlyContinue | Out-Null
            } catch {}
        }
    } finally {
        if ($client) { $client.Dispose() }
        [Net.ServicePointManager]::SecurityProtocol = $tls
        if ($stage) { [IO.File]::Delete($stage) }
        Remove-Item -LiteralPath $tmp -Recurse -Force
    }
}
