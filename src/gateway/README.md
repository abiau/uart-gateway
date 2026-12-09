# Go 工廠版 Windows Gateway

Win11 x64 工位使用專案根目錄的 `gateway/`。其中的 `Start-Gateway.exe` 包含 COM 列舉、UART Gateway、原生視窗和 SSH 反向轉送。工位需要 USB-UART 驅動程式與到指定 SSH 主機的網路。[建置方式](../../README.md#維護者建置)

## 每個工位的設定

1. 複製一份 `gateway/`。在 `config.json` 填寫 `ssh.host` 和專用帳號 `ssh.user`。SSH 連接埠 `ssh.port` 預設為 `22`，轉送埠 `ssh.remote_port` 預設為 `18081`。同一台 SSH 主機上同時連線的工位各自使用不同遠端埠。單機驗證可設定 `ssh.enabled` 為 `false`。
2. 在 `keys` 放入工位專用 OpenSSH 私鑰，以及已核對的 `known_hosts`。連線時直接從設定的檔案讀取私鑰，工位私鑰須能在無人輸入密碼的情況下載入。使用可獨立撤銷的金鑰並以受控管道交付。`known_hosts` 的主機名稱與 SSH 埠須符合設定，例如 `d3s1` 或非預設埠的 `[d3s1]:2222`。
3. `uart.port` 可指定固定 COM 埠，例如 `COM7`。若希望辨識同一個 USB-UART，即使 COM 編號變更也自動選取，可改填 `uart.usb_serial_number`。兩項留空時，偵測到單一 USB 序列埠會自動啟動。多個或無法辨識時可在視窗選埠、重新掃描，再按「啟動」。
4. 工位接上 USB-UART 後雙擊 `Start-Gateway.exe`，在遠端驗證期間保持視窗開啟。驗證完成可按「停止」或關閉視窗。

## SSH 主機端

為工位專用帳號登錄公鑰並限制權限。以下以 `uart-station` 和預設轉送埠 `18081` 為例。

```sshconfig
Match User uart-station
    AuthenticationMethods publickey
    AllowTcpForwarding remote
    AllowStreamLocalForwarding no
    PermitListen 127.0.0.1:18081
    GatewayPorts no
    MaxSessions 0
    AllowAgentForwarding no
    X11Forwarding no
```

使用 Ubuntu 16.04 內建的 OpenSSH 7.2 時，省略 `PermitListen` 並保留 `GatewayPorts no`。Gateway 與反向轉送預設各自監聽該主機的 `127.0.0.1:18081`，能在 SSH 主機上連到轉送埠的程序即可使用 UART。在 SSH 主機執行：

```bash
uart-client status
uart-client monitor
```

工位會寫入 `gateway/logs/uart.ndjson`，並在 `gateway/logs/COMn/` 為每次連線建立 `monitor.log`。SSH 連線建立後若中斷，程式等待五秒後嘗試重連，並保留本機 Gateway 的命令追蹤。若 SSH 顯示失敗，處理原因後可按「重連 SSH」。

## 維護用命令列 Server

在 Win11 上使用 PowerShell，從專案根目錄建置並啟動：

```powershell
New-Item -ItemType Directory -Force build | Out-Null
go -C src/gateway build -trimpath -o ../../build/uart-server.exe ./cmd/uart-server
.\build\uart-server.exe --serial COM4
```

預設使用 COM3、115200 8N1、CR、停用 flow control，並在 `127.0.0.1:18081` 監聽。用 `--help` 查看 COM、鮑率、換行、地址、埠和 Log 參數。PowerShell 內按 Ctrl+C 會停止 Server 並釋放 COM。每個 COM 和監聽埠同時供一個程式使用。

命令列 Server 使用外部 SSH 轉送。已有轉送的工位可沿用既有設定，也可在另一個 PowerShell 建立：

```powershell
ssh -N -o ExitOnForwardFailure=yes -R 127.0.0.1:18081:127.0.0.1:18081 user@linux-host
```

## Windows 命令列一鍵啟動

在專案根目錄用 PowerShell 建置 Windows Server 和 Client：

```powershell
go -C src/gateway build -trimpath -o ../../gateway/uart-server.exe ./cmd/uart-server
go -C src/client build -trimpath -o ../../gateway/uart-client.exe ./cmd/uart-client
```

雙擊 `gateway/Start-UART.cmd`。啟動器讀取 `gateway/config.json` 的鮑率、換行及 COM 設定。`uart.port` 留空時，偵測到多個 COM 埠會列出清單，輸入 `COM3` 或 `COM5` 等埠名後按 Enter。只有一個 COM 埠時自動選用。若要每次直接連到指定的埠，可在 `uart.port` 填入埠名。操作選單會顯示目前使用的 COM 埠。要換埠時，按 `Q` 離開後重新啟動。

SSH 使用目前 Windows 帳號的 OpenSSH 設定及金鑰，請先確認已能透過該設定連到 `ssh.host`。SSH 連線失敗或中斷後，按 `R` 可重試，同時保留現有的 UART Gateway。每次重試的紀錄都會另存為 `ssh-retry-N.log`。

保留選單視窗即可讓遠端 Client 連線。按 `T` 可進入本機 UART 終端，按 `Ctrl+]` 返回選單。離開終端後，若要恢復 `exec`，先確認設備 Shell 已登入且閒置，再用 `C` 確認。按 `Q` 停止 Gateway 和 SSH。

啟動時會顯示 `logs\COMn\啟動時間-PID\monitor.log` 的位置。檔案記錄該次 COM 連線的 Monitor 文字與設備在 `T` 終端顯示的內容，每行帶毫秒時間戳。互動時未回顯的按鍵不會寫入文字檔。[Monitor 文字日誌](../../README.md#monitor-文字日誌)
