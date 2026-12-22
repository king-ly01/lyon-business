# irm https://raw.githubusercontent.com/king-ly01/lyonex/main/install.ps1 | iex
& {
    $ErrorActionPreference = 'Stop'
    $version = if ($env:LYONEX_VERSION) { $env:LYONEX_VERSION } else { 'latest' }
    $base = if ($env:LYONEX_BASE_URL) { $env:LYONEX_BASE_URL } elseif ($env:LYONEX_MIRROR) { $env:LYONEX_MIRROR } else { 'https://github.com/king-ly01/lyonex' }
    $installDir = if ($env:LYONEX_INSTALL_DIR) { $env:LYONEX_INSTALL_DIR } else { Join-Path $env:USERPROFILE '.local\bin' }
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
    $asset = "lyonex-windows-$arch.exe"
    $uri = [uri]$base
    if ($base -match '[@?#]' -or !$uri.IsAbsoluteUri -or !$uri.Host -or $uri.UserInfo -or $uri.Query -or $uri.Fragment -or
        ($uri.Scheme -ne 'https' -and !($uri.Scheme -eq 'http' -and $uri.Host -in 'localhost','127.0.0.1'))) {
        throw 'Use HTTPS or a local HTTP server on localhost or 127.0.0.1.'
    }
    if ($version -notmatch '\A[a-zA-Z0-9._+-]+\z' -or $version -in '.', '..') { throw 'Invalid release tag' }
    $route = if ($version -eq 'latest') { 'latest/download' } else { "download/$version" }
    $url = "$($base.TrimEnd('/'))/releases/$route"

    Add-Type -AssemblyName System.Net.Http
    $tmp = Join-Path $env:TEMP "lyonex-$([guid]::NewGuid())"
    $stage = $null
    $client = $null
    $tls = [Net.ServicePointManager]::SecurityProtocol
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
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
                        if ($i -ge 5 -or $source.Scheme -ne 'https') { throw 'Invalid download redirect' }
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
        [IO.Directory]::CreateDirectory($installDir) | Out-Null
        $stage = Join-Path $installDir "lyonex-$([guid]::NewGuid()).exe"
        [IO.File]::Copy($binary, $stage)
        $exe = Join-Path $installDir 'lyonex.exe'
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
        & $exe --version
        if ($LASTEXITCODE -ne 0) { throw 'lyonex --version failed' }
    } finally {
        if ($client) { $client.Dispose() }
        [Net.ServicePointManager]::SecurityProtocol = $tls
        if ($stage) { [IO.File]::Delete($stage) }
        Remove-Item -LiteralPath $tmp -Recurse -Force
    }
}
