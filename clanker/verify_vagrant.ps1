$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot

function Find-Vagrant {
    $cmd = Get-Command vagrant -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    $candidates = @(
        "C:\Program Files\Vagrant\bin\vagrant.exe",
        "C:\HashiCorp\Vagrant\bin\vagrant.exe"
    )
    foreach ($c in $candidates) {
        if (Test-Path $c) { return $c }
    }
    throw "vagrant executable not found"
}

$vagrant = Find-Vagrant
$sshConfigPath = Join-Path $repoRoot "vagrant-ssh-config.tmp"
$clientStdoutLog = Join-Path $repoRoot "client-stdout.tmp"
$clientStderrLog = Join-Path $repoRoot "client-stderr.tmp"

Push-Location $repoRoot
try {
    Write-Host "==> 1. Building Windows & Linux binaries..."
    & (Join-Path $PSScriptRoot "build.ps1")

    Write-Host "==> 2. Booting & provisioning Vagrant VM..."
    & $vagrant up --provision
    if ($LASTEXITCODE -ne 0) { throw "vagrant up failed" }

    Write-Host "==> 3. Writing Vagrant SSH config..."
    & $vagrant ssh-config | Set-Content -Encoding Ascii $sshConfigPath
    if ($LASTEXITCODE -ne 0) { throw "vagrant ssh-config failed" }

    # Extract HostName and Port from ssh-config for socket counting.
    $cfgLines = Get-Content $sshConfigPath
    $sshPort = [int](($cfgLines | Select-String "^\s*Port\s+(\d+)" | ForEach-Object { $_.Matches[0].Groups[1].Value }) | Select-Object -First 1)
    if (-not $sshPort) { $sshPort = 2222 }

    Write-Host "==> 4. Verifying standard SSH TCP port forwarding is blocked by AllowTcpForwarding no..."
    $effectiveCfg = & $vagrant ssh -c "sudo sshd -T | grep -i allowtcpforwarding" 2>$null
    if ($effectiveCfg.Trim() -ne "allowtcpforwarding no") {
        throw "Expected remote sshd -T to report 'allowtcpforwarding no', got '$effectiveCfg'"
    }
    $fwdErrFile = Join-Path $repoRoot "fwd-test-err.tmp"
    $fwdTest = Start-Process -FilePath "ssh" -ArgumentList @("-F", $sshConfigPath, "-W", "127.0.0.1:18080", "default") -NoNewWindow -PassThru -RedirectStandardError $fwdErrFile
    $null = $fwdTest.Handle
    if (-not $fwdTest.WaitForExit(15000)) {
        $fwdTest.Kill()
        throw "Expected ssh -W with AllowTcpForwarding no to exit promptly with failure"
    }
    $fwdTest.WaitForExit()
    if ($null -eq $fwdTest.ExitCode -or $fwdTest.ExitCode -eq 0) {
        throw "Expected ssh -W to fail with non-zero exit code when AllowTcpForwarding no is set, got '$($fwdTest.ExitCode)'"
    }
    $fwdErrText = Get-Content $fwdErrFile -Raw -ErrorAction SilentlyContinue
    Write-Host "    Confirmed: sshd reports '$($effectiveCfg.Trim())' and ssh -W failed (exit $($fwdTest.ExitCode)): $($fwdErrText.Trim())"

    Write-Host "==> 5. Starting muxsocks client..."
    $muxExe = Join-Path $repoRoot "dist\muxsocks.exe"
    $proxyProc = Start-Process -FilePath $muxExe -ArgumentList @("client", "-listen", "127.0.0.1:1080", "-v", "--", "-F", $sshConfigPath, "default", "/usr/local/bin/muxsocks", "server", "-v") -NoNewWindow -PassThru -RedirectStandardOutput $clientStdoutLog -RedirectStandardError $clientStderrLog
    $null = $proxyProc.Handle

    try {
        # Wait up to 15s for 127.0.0.1:1080 to listen.
        $listening = $false
        for ($i = 0; $i -lt 30; $i++) {
            if ($proxyProc.HasExited) {
                $errOut = Get-Content $clientStderrLog -Raw -ErrorAction SilentlyContinue
                throw "muxsocks client exited prematurely ($($proxyProc.ExitCode)): $errOut"
            }
            $tcp = New-Object System.Net.Sockets.TcpClient
            try {
                $tcp.Connect("127.0.0.1", 1080)
                $tcp.Close()
                $listening = $true
                break
            } catch {
                Start-Sleep -Milliseconds 500
            }
        }
        if (-not $listening) { throw "muxsocks client did not open 127.0.0.1:1080 in time" }

        Write-Host "==> 6. Verifying remote DNS resolution (muxsocks-remote-only.test) via curl --socks5-hostname..."
        $remoteResp = & curl.exe -fsS --socks5-hostname 127.0.0.1:1080 "http://muxsocks-remote-only.test:18080/"
        if ($LASTEXITCODE -ne 0 -or $remoteResp.Trim() -ne "muxsocks-vm-ok") {
            throw "Remote-only DNS request failed: exit=$LASTEXITCODE body='$remoteResp'"
        }
        Write-Host "    Confirmed remote DNS & HTTP response: $($remoteResp.Trim())"

        Write-Host "==> 7. Verifying parallel transfers over a single SSH TCP socket..."
        $jobs = 1..8 | ForEach-Object {
            Start-Job -ScriptBlock {
                & curl.exe -fsS --socks5-hostname 127.0.0.1:1080 "http://muxsocks-remote-only.test:18080/"
            }
        }
        $results = $jobs | Wait-Job | Receive-Job
        $jobs | Remove-Job
        if (($results | Where-Object { $_.Trim() -eq "muxsocks-vm-ok" }).Count -ne 8) {
            throw "Expected 8 parallel SOCKS5 requests to succeed, got: $($results -join ', ')"
        }

        $sshSockets = Get-NetTCPConnection -RemoteAddress 127.0.0.1 -RemotePort $sshPort -State Established -ErrorAction SilentlyContinue
        $socketCount = ($sshSockets | Measure-Object).Count
        if ($socketCount -ne 1) {
            throw "Expected exactly 1 established SSH TCP socket on port $sshPort, found $socketCount"
        }
        Write-Host "    Confirmed: 8 parallel SOCKS5 transfers multiplexed over $socketCount SSH socket."

        Write-Host "==> 8. Checking public egress via https://ifconfig.me (if VM has internet)..."
        $vmIp = & $vagrant ssh -c "curl -fsS --max-time 8 https://ifconfig.me" 2>$null
        if ($LASTEXITCODE -eq 0 -and $vmIp) {
            $proxiedIp = & curl.exe -fsS --max-time 10 --socks5-hostname 127.0.0.1:1080 https://ifconfig.me
            if ($LASTEXITCODE -ne 0) { throw "Proxied curl to https://ifconfig.me failed" }
            if ($proxiedIp.Trim() -ne $vmIp.Trim()) {
                throw "Egress IP mismatch: proxied=$($proxiedIp.Trim()) vm=$($vmIp.Trim())"
            }
            Write-Host "    Confirmed public egress IP matches VM: $($proxiedIp.Trim())"
        } else {
            Write-Host "    Skipped public https://ifconfig.me check (VM has no internet egress); remote-only DNS check passed."
        }

        Write-Host "==> 9. Verifying clean non-zero teardown when SSH process is killed..."
        $childSsh = Get-CimInstance Win32_Process -Filter "ParentProcessId = $($proxyProc.Id) AND Name = 'ssh.exe'"
        if (-not $childSsh) {
            throw "Could not find child ssh.exe of muxsocks client PID $($proxyProc.Id)"
        }
        Stop-Process -Id $childSsh.ProcessId -Force
        if (-not $proxyProc.WaitForExit(5000)) {
            $proxyProc.Kill()
            throw "muxsocks client hung after child ssh.exe was killed"
        }
        $proxyProc.WaitForExit()
        if ($null -eq $proxyProc.ExitCode -or $proxyProc.ExitCode -eq 0) {
            throw "Expected muxsocks client to exit non-zero when ssh.exe was killed, got '$($proxyProc.ExitCode)'"
        }
        Write-Host "    Confirmed: muxsocks client exited non-zero (code $($proxyProc.ExitCode)) promptly."
    }
    finally {
        if ($proxyProc -and -not $proxyProc.HasExited) {
            $proxyProc.Kill()
            $proxyProc.WaitForExit(3000) | Out-Null
        }
    }

    Write-Host "==> ALL VAGRANT E2E ACCEPTANCE CHECKS PASSED!"
}
finally {
    Remove-Item $sshConfigPath, $clientStdoutLog, $clientStderrLog, (Join-Path $repoRoot "fwd-test-err.tmp") -ErrorAction SilentlyContinue
    Pop-Location
}
