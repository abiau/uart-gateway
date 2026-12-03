$ErrorActionPreference = 'Stop'

function Start-ConsoleHelper {
    param([string]$Path, [string]$Arguments, [switch]$CaptureError)

    # Keep the helpers attached to this console so closing it also closes them.
    $start = New-Object System.Diagnostics.ProcessStartInfo
    $start.FileName = $Path
    $start.Arguments = $Arguments
    $start.WorkingDirectory = $PSScriptRoot
    $start.UseShellExecute = $false
    $start.RedirectStandardError = $CaptureError.IsPresent
    [System.Diagnostics.Process]::Start($start)
}

function Stop-ConsoleHelper {
    param([System.Diagnostics.Process]$Process)

    if ($Process -and -not $Process.HasExited) {
        Stop-Process -InputObject $Process -ErrorAction SilentlyContinue
        if (-not $Process.WaitForExit(5000)) { Write-Warning "Could not stop process $($Process.Id)." }
    }
}

function Test-SSHForwardReady {
    param([string]$LogPath, [int]$RemotePort)

    try {
        $stream = [IO.File]::Open($LogPath, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::ReadWrite)
    } catch [IO.IOException] {
        return $false
    }

    $reader = [IO.StreamReader]::new($stream)
    try {
        $reader.ReadToEnd().Contains("remote forward success for: listen 127.0.0.1:$RemotePort, connect ")
    } finally {
        $reader.Dispose()
    }
}

$gatewayProcess = $null
$sshProcess = $null
$sshLogStream = $null
$sshLogTask = $null
$gatewayPort = 18081
$serverPath = Join-Path $PSScriptRoot 'uart-server.exe'
$clientPath = Join-Path $PSScriptRoot 'uart-client.exe'

try {
    foreach ($path in @($serverPath, $clientPath)) {
        if (-not (Test-Path -LiteralPath $path -PathType Leaf)) {
            throw "Missing deployment file: $path"
        }
    }

    $settings = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'config.json') -Raw | ConvertFrom-Json
    $comPort = ([string]$settings.uart.port).Trim().ToUpperInvariant()
    if (-not $comPort) {
        if ($settings.uart.usb_serial_number) {
            throw 'Set uart.port to the current COM port before using this launcher.'
        }
        $comPort = 'COM5'
    }
    if ($comPort -notmatch '^COM[1-9][0-9]*$') { throw 'Invalid uart.port in config.json.' }
    $baud = [int]$settings.uart.baud
    $newline = [string]$settings.uart.newline
    if ($baud -le 0 -or $newline -cnotin @('cr', 'lf', 'crlf')) {
        throw 'Invalid UART baud rate or newline in config.json.'
    }

    if (Get-NetTCPConnection -LocalPort $gatewayPort -State Listen -ErrorAction SilentlyContinue) {
        throw "Local port $gatewayPort is already in use. Close the existing Gateway first."
    }
    $runName = (Get-Date -Format 'yyyyMMdd-HHmmss') + "-$PID"
    $logDirectory = "logs\$runName"
    New-Item -Path (Join-Path $PSScriptRoot $logDirectory) -ItemType Directory | Out-Null
    $gatewayProcess = Start-ConsoleHelper $serverPath "--serial $comPort --baud $baud --newline $newline --log $logDirectory\uart.ndjson"

    $gatewayReady = $false
    $deadline = (Get-Date).AddSeconds(8)
    while (-not $gatewayProcess.HasExited -and (Get-Date) -lt $deadline) {
        $listener = Get-NetTCPConnection -LocalPort $gatewayPort -LocalAddress '127.0.0.1' -State Listen -ErrorAction SilentlyContinue
        if ($listener -and $listener.OwningProcess -eq $gatewayProcess.Id) {
            $gatewayReady = $true
            break
        }
        Start-Sleep -Milliseconds 200
    }
    if (-not $gatewayReady) { throw "Gateway did not start on $comPort. Check the error above." }

    if ($settings.ssh.enabled) {
        try {
            $sshHost = ([string]$settings.ssh.host).Trim()
            $sshPort = [int]$settings.ssh.port
            $remotePort = [int]$settings.ssh.remote_port
            if ($sshHost -notmatch '^[a-zA-Z0-9][a-zA-Z0-9._-]*$' -or
                $sshPort -lt 1 -or $sshPort -gt 65535 -or $remotePort -lt 1 -or $remotePort -gt 65535) {
                throw 'Invalid SSH hostname or port in config.json.'
            }
            $sshPath = Join-Path $env:SystemRoot 'System32\OpenSSH\ssh.exe'
            $sshLog = Join-Path $PSScriptRoot "$logDirectory\ssh.log"
            $forward = "127.0.0.1:${remotePort}:127.0.0.1:$gatewayPort"
            Write-Host "Starting SSH reverse forwarding to $sshHost using your Windows OpenSSH profile..."
            $sshArguments = "-N -T -n -v -p $sshPort -o BatchMode=yes -o StrictHostKeyChecking=yes -o ExitOnForwardFailure=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=2 -R $forward $sshHost"
            $sshLogStream = [IO.FileStream]::new($sshLog, [IO.FileMode]::Create, [IO.FileAccess]::Write, [IO.FileShare]::ReadWrite, 1)
            $sshProcess = Start-ConsoleHelper $sshPath $sshArguments -CaptureError
            $sshLogTask = $sshProcess.StandardError.BaseStream.CopyToAsync($sshLogStream)
            $forwardingReady = $false
            $deadline = (Get-Date).AddSeconds(12)
            while (-not $sshProcess.HasExited -and (Get-Date) -lt $deadline) {
                if (Test-SSHForwardReady $sshLog $remotePort) {
                    $forwardingReady = $true
                    break
                }
                Start-Sleep -Milliseconds 250
            }
            if (-not $forwardingReady) { throw "SSH forwarding was not confirmed. See $sshLog" }
            Write-Host "SSH reverse forwarding ready on ${sshHost}:$remotePort (loopback)."
        } catch {
            Stop-ConsoleHelper $sshProcess
            Write-Warning $_.Exception.Message
            Write-Host 'The local UART Gateway is available.'
        }
    }

    Write-Host 'Leave this window open while using the Gateway. The local terminal takes exclusive control of UART.'
    Write-Host 'Use Ctrl+] to leave the local terminal and return to this menu.'
    do {
        if ($gatewayProcess.HasExited) { throw 'The Gateway process exited. Check the log before restarting.' }
        $choice = Read-Host '[S] Status  [T] Local terminal  [C] Confirm shell ready for exec  [Q] Stop'
        switch ($choice.Trim().ToUpperInvariant()) {
            'S' {
                & $clientPath status
                if ($sshProcess -and $sshProcess.HasExited) { Write-Warning 'SSH reverse forwarding is stopped.' }
            }
            'T' { & $clientPath terminal }
            'C' {
                if ((Read-Host 'Is the device logged in and idle at its shell prompt? Type YES') -ceq 'YES') {
                    & $clientPath terminal --shell-ready
                }
            }
        }
    } until ($choice.Trim().ToUpperInvariant() -eq 'Q')
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    exit 1
} finally {
    Stop-ConsoleHelper $sshProcess
    Stop-ConsoleHelper $gatewayProcess
    if ($sshLogStream) {
        try {
            if ($sshLogTask -and -not $sshLogTask.Wait(5000)) { Write-Warning 'SSH log did not finish flushing.' }
        } catch {
            Write-Warning $_.Exception.Message
        } finally {
            $sshLogStream.Dispose()
        }
    }
}
