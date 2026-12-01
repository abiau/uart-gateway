# Go 工廠版 Windows Gateway

Win11 x64 工位使用 `Start-Gateway.exe`。單一 Go 執行檔包含 COM 列舉、UART Gateway、原生視窗和 SSH 反向轉送。工位只需可用的 USB-UART 驅動程式與到指定 SSH 主機的網路。

## 維護者建置

使用 Go 1.26 以上。在專案目錄執行 `./scripts/build-factory-go.ps1`。Go 若未加入 PATH，可用 `-Go` 指定 `go.exe` 的路徑。預設輸出是 `dist/uart-gateway-go-win11-x64` 資料夾，包含圖形版 `Start-Gateway.exe` 和命令列版 `uart-server.exe`。建置保留既有的輸出，可用 `-OutputDirectory` 指定新位置。

命令列版用法請見[Windows Server 說明](../README.md#windows-11-命令列-server)。工位需要內建 SSH 反向轉送時，使用圖形版。

## 每個工位的設定

1. 複製一份交付資料夾。在 `config.json` 填寫 `ssh.host`、SSH 連接埠 `ssh.port`、專用帳號 `ssh.user` 和此工位的 `ssh.remote_port`。同一台 SSH 主機上同時連線的工位各自使用不同遠端埠。範本以 `d3s1` 和 `18101` 為例。單機驗證可設定 `ssh.enabled` 為 `false`。
2. 在 `keys` 放入工位專用 OpenSSH 私鑰，以及已核對的 `known_hosts`。連線時直接從設定的檔案讀取私鑰，工位私鑰須能在無人輸入密碼的情況下載入。使用可獨立撤銷的金鑰並以受控管道交付。`known_hosts` 的主機名稱與 SSH 埠須符合設定，例如 `d3s1` 或非預設埠的 `[d3s1]:2222`。
3. `uart.port` 可指定固定 COM 埠，例如 `COM7`。若希望辨識同一個 USB-UART，即使 COM 編號變更也自動選取，可改填 `uart.usb_serial_number`。兩項留空時，偵測到單一 USB 序列埠會自動啟動。多個或無法辨識時可在視窗選埠、重新掃描，再按「啟動」。
4. 將已設定的資料夾交給 PE。若需以壓縮檔交付，可自行壓縮整個資料夾。PE 接上 USB-UART，雙擊 `Start-Gateway.exe`，並在遠端驗證期間保持視窗開啟。資料夾內的 `START-HERE.txt` 提供操作說明。

## SSH 主機端

為工位專用帳號登錄公鑰並限制權限。以 `uart-station` 和遠端埠 `18101` 為例：

```sshconfig
Match User uart-station
    AuthenticationMethods publickey
    AllowTcpForwarding remote
    AllowStreamLocalForwarding no
    PermitListen 127.0.0.1:18101
    GatewayPorts no
    MaxSessions 0
    AllowAgentForwarding no
    X11Forwarding no
```

本機 Gateway 監聽工位的 `127.0.0.1:18081`，遠端也只監聽 `127.0.0.1`。能在 SSH 主機上連到轉送埠的程序即可使用 UART，請使用受信任的 SSH 主機。以維護帳號登入 SSH 主機，在該主機執行：

```bash
uart-client --port 18101 status
uart-client --port 18101 monitor
```

現有 `exec`、`monitor`、`status`、`interrupt` 和 `terminal` 使用同一套協定。`monitor` 顯示訂閱後收到的資料。工位會寫入 `logs/uart.ndjson`。SSH 連線建立後若中斷，程式等待五秒後嘗試重連，並保留本機 Gateway 的命令追蹤。若 SSH 顯示失敗，處理原因後可按「重連 SSH」。

維護者可在 `factory-go` 目錄執行 `go test ./...` 驗證協定和端到端 SSH 測試。
