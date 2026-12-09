$ErrorActionPreference = 'Stop'

function Select-UARTPort {
    param($Settings)

    $configuredPort = ([string]$Settings.port).Trim().ToUpperInvariant()
    if ($configuredPort) {
        if ($configuredPort -notmatch '^COM[1-9][0-9]*$') { throw 'Invalid uart.port in config.json.' }
        return $configuredPort
    }
    if ($Settings.usb_serial_number) {
        throw 'Set uart.port to the current COM port before using this launcher.'
    }

    $ports = @([IO.Ports.SerialPort]::GetPortNames() | ForEach-Object { $_.ToUpperInvariant() } |
        Where-Object { $_ -match '^COM[1-9][0-9]*$' } | Sort-Object { $_.Length }, { $_ } -Unique)
    if ($ports.Count -eq 0) { throw 'No COM ports detected. Connect a USB-UART adapter and try again.' }
    if ($ports.Count -eq 1) { return $ports[0] }

    while ($true) {
        $inputPort = Read-Host "Select COM port ($($ports -join ', ')) or Q to quit"
        if ($null -eq $inputPort) { return }
        $choice = $inputPort.Trim().ToUpperInvariant()
        if ($choice -eq 'Q') { return }
        if ($choice -in $ports) { return $choice }
        Write-Warning 'Enter a COM port from the list.'
    }
}

function Start-ConsoleHelper {
    param([string]$Path, [string]$Arguments, [switch]$CaptureError, [switch]$RedirectInput)

    # Keep the helpers attached to this console so closing it also closes them.
    $start = New-Object System.Diagnostics.ProcessStartInfo
    $start.FileName = $Path
    $start.Arguments = $Arguments
    $start.WorkingDirectory = $PSScriptRoot
    $start.UseShellExecute = $false
    $start.RedirectStandardError = $CaptureError.IsPresent
    $start.RedirectStandardInput = $RedirectInput.IsPresent
    [System.Diagnostics.Process]::Start($start)
}

function Stop-ConsoleHelper {
    param([System.Diagnostics.Process]$Process, [switch]$CloseInput)

    if ($Process -and -not $Process.HasExited) {
        if ($CloseInput) {
            try { $Process.StandardInput.Close() } catch { Write-Warning $_.Exception.Message }
            if ($Process.WaitForExit(5000)) { return }
        }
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

function Stop-SSHForward {
    param($Connection)

    if (-not $Connection) { return }
    Stop-ConsoleHelper $Connection.Process
    if ($Connection.LogStream) {
        try {
            if ($Connection.LogTask -and -not $Connection.LogTask.Wait(5000)) { Write-Warning 'SSH log did not finish flushing.' }
        } catch {
            Write-Warning $_.Exception.Message
        } finally {
            $Connection.LogStream.Dispose()
        }
    }
}

function Start-SSHForward {
    param($Settings, [int]$LocalPort, [string]$LogPath)

    $connection = [pscustomobject]@{ Process = $null; LogStream = $null; LogTask = $null }
    try {
        $sshHost = ([string]$Settings.host).Trim()
        $sshPort = [int]$Settings.port
        $remotePort = [int]$Settings.remote_port
        if ($sshHost -notmatch '^[a-zA-Z0-9][a-zA-Z0-9._-]*$' -or
            $sshPort -lt 1 -or $sshPort -gt 65535 -or $remotePort -lt 1 -or $remotePort -gt 65535) {
            throw 'Invalid SSH hostname or port in config.json.'
        }
        $sshPath = Join-Path $env:SystemRoot 'System32\OpenSSH\ssh.exe'
        $forward = "127.0.0.1:${remotePort}:127.0.0.1:$LocalPort"
        Write-Host "Starting SSH reverse forwarding to $sshHost using your Windows OpenSSH profile..."
        $sshArguments = "-N -T -n -v -p $sshPort -o BatchMode=yes -o StrictHostKeyChecking=yes -o ExitOnForwardFailure=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=2 -R $forward $sshHost"
        $connection.LogStream = [IO.FileStream]::new($LogPath, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write, [IO.FileShare]::ReadWrite, 1)
        $connection.Process = Start-ConsoleHelper $sshPath $sshArguments -CaptureError
        $connection.LogTask = $connection.Process.StandardError.BaseStream.CopyToAsync($connection.LogStream)

        $deadline = (Get-Date).AddSeconds(12)
        while (-not $connection.Process.HasExited -and (Get-Date) -lt $deadline) {
            if (Test-SSHForwardReady $LogPath $remotePort) {
                Write-Host "SSH reverse forwarding ready on ${sshHost}:$remotePort (loopback)."
                return $connection
            }
            Start-Sleep -Milliseconds 250
        }
        throw "SSH forwarding was not confirmed. See $LogPath"
    } catch {
        Stop-SSHForward $connection
        Write-Warning $_.Exception.Message
        Write-Host 'The local UART Gateway is available. Select R to retry SSH.'
    }
}

$gatewayProcess = $null
$sshConnection = $null
$sshRetries = 0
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
    $baud = [int]$settings.uart.baud
    $newline = [string]$settings.uart.newline
    if ($baud -le 0 -or $newline -cnotin @('cr', 'lf', 'crlf')) {
        throw 'Invalid UART baud rate or newline in config.json.'
    }

    if (Get-NetTCPConnection -LocalPort $gatewayPort -State Listen -ErrorAction SilentlyContinue) {
        throw "Local port $gatewayPort is already in use. Close the existing Gateway first."
    }
    $comPort = Select-UARTPort $settings.uart
    if (-not $comPort) { exit 0 }

    $runName = (Get-Date -Format 'yyyyMMdd-HHmmss') + "-$PID"
    $logDirectory = "logs\$comPort\$runName"
    New-Item -Path (Join-Path $PSScriptRoot $logDirectory) -ItemType Directory | Out-Null
    $gatewayArguments = "--serial $comPort --baud $baud --newline $newline --log $logDirectory\uart.ndjson --monitor-log $logDirectory\monitor.log --stop-on-stdin-close"
    $gatewayProcess = Start-ConsoleHelper $serverPath $gatewayArguments -RedirectInput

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
        $sshConnection = Start-SSHForward $settings.ssh $gatewayPort (Join-Path $PSScriptRoot "$logDirectory\ssh.log")
    }

    Write-Host 'Leave this window open while using the Gateway. The local terminal takes exclusive control of UART.'
    Write-Host 'Use Ctrl+] to leave the local terminal and return to this menu.'
    Write-Host "Monitor log: $logDirectory\monitor.log"
    do {
        if ($gatewayProcess.HasExited) { throw 'The Gateway process exited. Check the log before restarting.' }
        Write-Host "[$comPort] " -ForegroundColor Cyan -NoNewline
        $choice = (Read-Host '[S] Status  [T] Local terminal  [C] Confirm shell ready for exec  [R] Retry SSH  [Q] Stop').Trim().ToUpperInvariant()
        switch ($choice) {
            'S' {
                & $clientPath status
                if ($settings.ssh.enabled -and (-not $sshConnection -or $sshConnection.Process.HasExited)) {
                    Write-Warning 'SSH reverse forwarding is stopped. Select R to retry.'
                }
            }
            'T' { & $clientPath terminal }
            'C' {
                if ((Read-Host 'Is the device logged in and idle at its shell prompt? Type YES') -ceq 'YES') {
                    & $clientPath terminal --shell-ready
                }
            }
            'R' {
                if (-not $settings.ssh.enabled) {
                    Write-Warning 'SSH reverse forwarding is disabled in config.json.'
                } elseif ($sshConnection -and -not $sshConnection.Process.HasExited) {
                    Write-Host 'SSH reverse forwarding is already running.'
                } else {
                    Stop-SSHForward $sshConnection
                    $sshRetries++
                    $retryLog = Join-Path $PSScriptRoot "$logDirectory\ssh-retry-$sshRetries.log"
                    $sshConnection = Start-SSHForward $settings.ssh $gatewayPort $retryLog
                }
            }
        }
    } until ($choice -eq 'Q')
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    exit 1
} finally {
    Stop-SSHForward $sshConnection
    Stop-ConsoleHelper $gatewayProcess -CloseInput
}
