# UART Client 使用說明

`uart-client-linux-amd64` 是 d3s1 等 Linux x86_64 主機可用的單一執行檔。Windows 先雙擊 `gateway/Start-UART.cmd`，並保持選單開啟。看到 SSH 反向轉送就緒後，在 d3s1 的 `client/` 目錄執行下列指令。若是手動複製而來、檔案缺少執行權限，先執行 `chmod +x uart-client-linux-amd64`。

```sh
./uart-client-linux-amd64 status
./uart-client-linux-amd64 exec --json 'uname -a'
```

`status` 應顯示 `uart=open` 和目前使用的 COM 埠。執行 `exec` 前請確認設備已登入 Shell。若只想即時觀察，可另開一個終端執行 `./uart-client-linux-amd64 monitor`。要手動操作設備，可執行 `./uart-client-linux-amd64 terminal`，按 `Ctrl+]` 離開。

若 d3s1 出現 `connection refused`，可用 `ss -ltn sport = :18081` 查看監聽狀態。若 Windows 選單顯示 SSH 轉送失敗，按 `R` 重試。若 `status` 顯示 `shell=uncertain`，先查 `last_execution`。若剛離開 `terminal`，在確認設備已登入且前景命令已結束後，執行 `./uart-client-linux-amd64 terminal --shell-ready`。

## 交給 AI Agent 使用

交代任務時，可請 Agent 先讀 `client/README.md`。Agent 可在 `client/` 執行下列指令，離線取得目前執行檔的參數、結果格式、退出碼和 argv 範例。

```sh
./uart-client-linux-amd64 --help
./uart-client-linux-amd64 exec --help
./uart-client-linux-amd64 help --json
./uart-client-linux-amd64 help exec --json
```
