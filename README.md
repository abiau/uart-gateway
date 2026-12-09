# uart-gateway

讓 Linux 上的 Codex 經 TCP 與 Windows UART 操作 IPCam Shell，不需要 SSH 登入 IPCam。exec 使用已登入的 Shell，terminal 可手動登入與互動操作。

```text
uart-gateway/
├── gateway/                       Win11 部署
│   ├── Start-Gateway.exe          雙擊啟動 UART 與 SSH 反向轉送
│   ├── config.json                COM 與 SSH 設定
│   └── keys/                      工位私鑰、已核對的 known_hosts
├── client/                        Ubuntu 部署
│   ├── uart-client-linux-amd64     x86_64
│   └── uart-client-linux-arm64     aarch64
└── src/
    ├── gateway/                   Go Gateway、命令列 Server 與測試
    └── client/                    Go Client 與測試
```

## Windows 11 Gateway

1. 將建置好的 `gateway/` 複製到 Win11。在同目錄的 `config.json` 填寫 Ubuntu 的 `ssh.host` 和 `ssh.user`。SSH 連接埠 `ssh.port` 預設為 `22`。
2. 在 `gateway/keys/` 放入與設定相符的工位私鑰與已核對的 `known_hosts`。
3. 接上 USB-UART，雙擊 `Start-Gateway.exe`。若畫面要求選擇 COM，選好後按「啟動」。看到 COM 已開啟和 SSH 轉送已建立後，保持視窗開啟。

Win11 的 UART 服務與 Ubuntu 上的 SSH 轉送預設都監聽 `127.0.0.1:18081`。若既有工位的 `config.json` 指定其他 `ssh.remote_port`，請將它改成 `18081`，並同步調整 SSH 主機上的 `PermitListen` 規則（若有）。[工位與 SSH 主機設定](src/gateway/README.md)

## Ubuntu Server 16.04／22.04 Client

將 `client/` 複製到接收 SSH 轉送的 Ubuntu 主機。使用 `uname -m` 確認架構。以下以 `x86_64` 為例，`aarch64` 請改用 `uart-client-linux-arm64`。

```sh
cd client
mkdir -p ~/.local/bin
install -m 755 uart-client-linux-amd64 ~/.local/bin/uart-client
export PATH="$HOME/.local/bin:$PATH"
uart-client status
uart-client exec 'uname -a'
uart-client monitor
uart-client terminal
```

Client 預設連線 `127.0.0.1:18081`。若工位使用其他轉送埠，請把 `--port` 放在子指令前。

```bash
uart-client --host 127.0.0.1 --port 18082 status
```

`--host` 同樣放在子指令前。TCP 介面供受信任的本機及 SSH 轉送使用，能連到該埠的程序即可執行 UART 指令。

## CLI 指令

### Help 與 AI Agent

在 d3s1 使用 Client 時，可以參閱部署、連線故障處理及提供給 AI Agent 的 JSON Help。[Client 使用說明](client/README.md)

```sh
uart-client --help
uart-client exec --help
uart-client help --json
uart-client help exec --json
```

所有說明都可以離線查看。`help --json` 輸出全部子指令，指定子指令時只輸出該項。JSON 文件包含 `schema_version`、選項與預設值、輸出欄位、退出碼，以及可直接傳給程序的 `examples_argv` 陣列。陣列元素為程式名稱之後的參數，像 `uname -a` 這樣的單行命令是一個元素。

### exec

```bash
uart-client exec 'uname -a'
uart-client exec 'cd /tmp && pwd'
uart-client exec --cwd /mnt/flash2/patch 'ls'
uart-client exec 'sleep 2; printf done' --timeout 5
uart-client exec 'uname -a' --json
```

Server 使用隨機 128-bit ID 的開始／結束 Marker，結束標記帶 Exit Code。標記在 Shell 原文中拆開組合，TTY Echo 不會誤判為完成；只有完整匹配的標記行才算完成，支援跨 RX 區塊與 CRLF。

前提是 IPCam 已登入可用的 POSIX sh／BusyBox ash。命令在 IPCam 的子 Shell 執行，stdin 為 `/dev/null`，stdout／stderr 合併；`exit 7` 不會登出父 Shell，每次命令的工作目錄與變數不會保留到下次。互動程式或重開機指令可能沒有完成標記。輸出是「標記間觀察到的 UART bytes」，可能混入 Kernel／背景訊息，不能當作獨立的純 stdout。

使用 `--cwd` 明確指定本次 exec 的 **IPCam 工作目錄**：

```sh
uart-client exec --cwd /mnt/flash2/patch 'pwd'
uart-client exec --cwd /mnt/flash2/patch 'ls'
uart-client exec --cwd '/tmp/path with spaces' 'ls'
```

路徑由 Server 安全處理引號，作為字面值，不展開 `$變數`、`~` 或 Shell 語法；含空白、單引號及以 `-` 開頭的路徑均支援，空路徑與控制字元會拒絕。絕對路徑從 IPCam 根目錄計算，相對路徑從原登入 Shell 的目錄計算，且不受 CDPATH 搜尋影響。

先切換目錄成功，才執行整條命令。目錄不存在時回報 stderr 與非零 Exit Code，連分號後的命令也不執行。此選項只影響本次 exec；下一次沒有 `--cwd` 時仍使用原登入 Shell 的目錄。不新增全域工作目錄狀態。

exec JSON 結果、status 最近結果、Monitor 原始事件會包含 `cwd`，未指定時為 null。精簡 Monitor 會在原始命令前顯示 `[cwd=路徑]`，完整模式可查看實際含目錄切換的包裝。新增選項後請重新啟動 Server，再使用更新的 Client。

指定 `--cwd` 時，Client 會先在同一條 TCP 連線送出唯讀 `hello`，確認 Server 宣告支援 cwd，才送出 exec。舊 Server 不支援時會明確回報 `cwd_unsupported`／提示重啟，原命令不會送出，避免舊程序忽略 cwd 後在錯誤目錄執行。一般未指定 cwd 的 exec 不增加握手。可用 status 的 `features` 清單是否包含 `cwd` 確認目前連線的 Server 支援此功能；欄位缺少時應重啟正在執行的 Server，更新磁碟上的程式不會自動更新已啟動的程序。

命令包裝的外層子 Shell 設置 INT trap，讓內層命令被 Ctrl+C 中斷後仍可輸出 Exit Code 與完成 Marker；不改動登入 Shell 的 trap。設備忽略 SIGINT、停用終端中斷或命令改動終端設定時，仍可能無法收到完成標記。

命令須為單行，含包裝上限 4096 bytes；多步驟可使用 `;` 或 `&&`。Timeout 預設 10 秒，可設 0.1～300 秒。輸出保留前 1 MiB，可用 `--max-output` 調整；超限後仍解析完成標記，明確回報截斷。

一般 exec 輸出至互動終端時，會原樣呈現 ANSI 顏色、游標移動、退格、CR／LF 等控制字元；Windows Console 會暫時啟用 ANSI／VT，顯示後還原主控台模式。Windows 上以 UTF-8 解碼，無效字元顯示為替代字元。輸出至管線／檔案時維持可讀跳脫格式，ESC、其他控制字元及無效 UTF-8 不會被直接執行。

exec 仍在命令完成或逾時後一次顯示已收集的輸出；需要即時互動畫面請使用 terminal 或 monitor。此顯示調整只需使用更新的 Client，無須重啟 Server。`--json` 維持結構化資料，提供原始 bytes 的 `output_b64`：

| 欄位 | 意義 |
| --- | --- |
| `id` | Server 產生的本次命令識別 |
| `state` | `completed`、`running` 或 `unknown` |
| `exit_code` | 只有 `completed` 才有 0～255 的值 |
| `reason` | 例如 `timeout`、`client_disconnected`、`uart_error` |
| `output_b64` | 標記間原始 UART bytes，移除包裝的分隔換行 |
| `output_complete` | 已完成且保留了完整輸出 |
| `output_truncated` | 是否超過保留上限 |
| `may_still_be_running` | 沒有觀察到完成時為 true |
| `interrupt_requested` | 是否曾對此命令嘗試傳送 Ctrl+C；不代表設備已停止 |
| `cwd` | 本次指定的 IPCam 工作目錄；未指定為 null |

CLI 退出碼：`0`＝完成、Exit Code 0 且輸出完整；`1`＝完成、Exit Code 非零且輸出完整；`2`＝拒絕、連線失敗、結果不明或輸出截斷；`130`＝Client Ctrl+C。設備的原始 Exit Code 請讀取 JSON。

### monitor

```bash
uart-client monitor
uart-client monitor --full
uart-client monitor --json
```

Monitor 唯讀訂閱連線後的事件，不回放歷史，提供兩種顯示模式：

| 模式 | 指令 | 顯示內容 |
| --- | --- | --- |
| 精簡（預設） | `uart-client monitor` | 顯示使用者原始命令、RX 結果與 Shell 提示符，不加時間、方向或命令狀態 |
| 完整 | `uart-client monitor --full` | 本機時區的毫秒時間、TX／RX 方向、寫入結果、命令完成與錯誤 |

精簡模式收到 TX 時顯示使用者原始指令，例如 `uname -a` 或 `ls`；指定 cwd 時加上 `[cwd=路徑]`，明確表示只影響該次命令，不代表登入 Shell 已改變目錄。中途加入正在執行的命令時也會顯示此標記。隱藏 Gateway 包裝的 Echo、開始／結束 Marker 與額外分隔換行，再連續顯示 RX 結果。即使設備停用 Echo，也會顯示原始命令一次，不會出現內部 `trap`、`printf` 或 `__UART_BEGIN_...`。

```text
~ # uname -a
Linux Network-Camera ... aarch64 GNU/Linux
~ # ls
c0  s0  s3
event  s1  s4
~ #
```

指令會接在目前已顯示的 Shell 提示符後面；若剛連線尚未收到提示符，會先顯示指令，不猜測設備的 Prompt。中途加入執行中的命令時，會先顯示目前原始指令，再接收後續輸出。命令從另一個終端的 exec 送出；Monitor 不接受鍵盤命令輸入。只有致命錯誤會另寫 stderr。

指定工作目錄時的畫面：

```text
~ # [cwd=/mnt/flash2/patch] ls
apply_patch_after  display.sh
~ # pwd
/mnt/ramdisk
~ #
```

`[cwd=…]` 是 Monitor 的顯示說明，不會作為 UART 指令送出；未指定 cwd 時不加標記。只更新此顯示方式時，重新開啟 Monitor 即可。

在 Monitor 視窗按 **Ctrl+C 會結束本機 Monitor 並回到 PowerShell／Shell**，不送出遠端中斷；要中斷 IPCam 命令請另用 `uart-client interrupt`。Client 在收到中斷時關閉 TCP 連線，即使沒有 RX 或只收到半筆 NDJSON 也能退出。

過濾依目前命令的唯一 ID 判斷，支援折行 Echo、跨 RX 區塊的 Marker、連續 exec 與命令執行途中才加入 Monitor。只有收到匹配的開始 Marker 後才顯示命令輸出；開始之前的 Echo／資料暫不顯示。未執行 Gateway 命令時，RX 直接顯示；命令輸出的顏色、游標、CR／LF、二進位 bytes 及其他 ID 的類似 Marker 內容保留。完整模式與 `--json` 保留原始 Echo 與框架供查驗，Server Log 與 exec 的完成判讀不受顯示過濾影響。

Windows Console 在監控期間啟用 ANSI／VT，離開時還原設定。UART 分段不會拆壞 UTF-8 或 ANSI 控制序列。Windows 主控台逐步解碼 UTF-8，無效字元顯示為替代字元；精簡模式輸出至管線／檔案時保留過濾後的原始 bytes。更新後建議重新啟動 Server 與 Monitor，讓中途加入的 Monitor 能取得目前命令與標記解析前綴。

完整模式範例：

```text
[22:18:19.123] TX  （送出的 Shell 命令包裝）
[22:18:19.124] TX_RESULT  {"accepted_bytes":300,"id":"...","type":"tx_result",...}
[22:18:19.150] RX  Linux IPCam ...
[22:18:19.153] DONE  {"exit_code":0,"id":"...","type":"completed",...}
```

TX 顯示實際送出的完整包裝，interrupt 顯示為 `Ctrl+C (0x03)`。RX 以每個邏輯行第一筆資料的時間加前綴，不會因 UART 分段重複插入時間；Prompt 不必等到換行就會顯示。若 TX／狀態事件插入尚未結束的 RX 行，會先分行，再顯示事件，後續 RX 另起一行。

完整模式保留 ANSI SGR 顏色；為避免覆蓋時間戳記，游標移動、清畫面、退格及單獨 CR 等改為 `<ESC[3;5H>`、`<ESC[2J>`、`<BS>`、`<CR>` 文字。一般 CRLF 合為一個換行。需要原本的游標／畫面效果請用精簡模式。

`--json` 是另外的原始事件輸出，保留每個事件的 UTC 時間、序號及原始 `data_b64`，不執行控制序列；與 `--full` 互斥。需要完整保存事件請用此模式或 Server Log。

Monitor 不能寫 UART，也不能在同一連線改成 exec、interrupt 或 terminal。每個 Monitor 最多排隊 128 筆事件；太慢時移除訂閱並盡可能回報 `monitor_overflow`，持續阻塞的 TCP 連線則關閉。斷線後不補回缺口；慢速 Monitor 不阻塞 UART 廣播。

### terminal：同畫面輸入與接收

在 Ubuntu 的互動終端執行：

```sh
uart-client terminal
```

純接收或導出資料請使用 monitor。若畫面沒有提示符，可自行按 Enter。

此模式將鍵盤資料直接送到 UART，不包裝 Shell 命令、不加 Marker、不做本機 Echo，原樣顯示 UART RX。可以手動輸入帳密、回答互動提示、觀察 reboot 後的開機與登入畫面；顏色、游標、方向鍵、退格與 UTF-8 由終端處理。Enter 遵循 Gateway 的 `uart.newline` 或命令列 Server 的 `--newline` 設定，預設 CR。

| 按鍵 | 行為 |
| --- | --- |
| Ctrl+C | 傳送 `0x03` 給 IPCam，不退出本機 terminal |
| Ctrl+] | 離開本機 terminal，回到 PowerShell／Shell，不中斷設備程式 |

terminal 內的 `cd` 直接改變登入 Shell 的目錄，會保留至後續互動及未指定 cwd 的 exec；`exec --cwd` 仍只影響當次子 Shell。離開時清除尚未送出的鍵盤輸入，避免殘留帳密在本機 Shell 執行，並還原主控台的輸入／輸出模式。

**獨占與恢復：** terminal 取得獨占寫入權，其他 terminal、exec、外部 interrupt 都被拒絕；Monitor 仍可唯讀接收。已有正常執行中的 exec 時，先等它完成或明確 interrupt。逾時／Client 斷線留下的未知命令可以由 terminal 人工接手，原執行結果保持 unknown，不會偽造完成或重送。

離開或斷線後，Server 保留 `shell=uncertain` 並阻擋新的 exec。確認設備已登入 Shell、前景命令已結束後，明確執行：

```sh
uart-client terminal --shell-ready
uart-client exec 'pwd'
```

`--shell-ready` 是人工對目前狀態的確認，不進入終端、不探測或寫 UART；它恢復 exec 與正常 Log，不還原未知舊命令的 Exit Code。若尚未確定設備狀態，先重新進入 terminal 查看／恢復。Server 不會因看到 Prompt 或離開終端就自動確認。

**帳密與 Log：** 從 terminal 開始到明確 shell-ready 為止，`uart.ndjson` 的 TX／RX 只保存時間、方向、序號與 byte 數，內容以 `redacted: true` 隱去。其他 Monitor 也只能看到隱去內容的互動 TX；完整模式顯示 `<互動輸入已隱去，N bytes>`。`monitor.log` 記錄設備的 RX 文字，包含設備主動回顯的內容。未回顯的密碼不會出現在文字檔中。分享日誌前請檢查設備是否曾顯示敏感資料。

每次互動寫入最多 4096 bytes，最多一筆未確認 TX，未送鍵盤佇列也最多 4096 bytes。Driver 接受不代表命令完成；寫入失敗、回覆逾時、連線中斷或 RX 佇列溢位都不重送／自動重連。UART 裝置被拔除時需修復後手動重啟，不會藉自動重開 COM 恢復輸入。

### status

```bash
uart-client status
```

輸出 JSON，包括 UART 狀態、COM、Baud Rate、最近 RX 時間、唯讀 Monitor 數、Log 錯誤，以及目前／最近一次命令的結果與輸出。`terminal_id` 是目前互動連線，`log_redacted` 表示 `uart.ndjson` 是否正在隱去內容。只保存一筆 exec 結果，不提供跨 Server 重啟的歷史查詢。

| Shell 狀態 | 意義 |
| --- | --- |
| `unknown` | 尚未觀察到任何命令完成，並非已確認 Shell 就緒 |
| `running` | 有命令等待完成標記 |
| `terminal` | 互動終端獨占寫入中 |
| `idle` | 最近一次命令已收到完成標記，沒有待確認的命令 |
| `uncertain` | 逾時、Client 斷線、UART 故障，或互動終端離開後尚未人工確認 |

`idle` 只是最近完成的證據，無法保證設備此刻沒有重啟或退出 Shell。status 不送 UART 探測指令；Server 啟動不會辨識先前遺留的命令，第一次 exec 前應確認設備已就緒。

### interrupt：送 Ctrl+C 到 IPCam

```sh
uart-client interrupt
uart-client status
```

若 exec 正在等待，請另開終端送出；在 Monitor 或 exec 視窗按鍵盤 Ctrl+C 仍只停止本機 Client，不會自動傳到 IPCam。

Server 收到明確請求後只寫入一次 `0x03`，不附加換行、不重送原命令，也不在失敗／斷線後重送中斷。正常回覆為 JSON：

```json
{"type":"interrupt","id":"目前命令ID或null","state":"written_to_driver","accepted_bytes":1}
```

退出碼 `0` 只代表 Driver 已接受中斷字元，不代表 IPCam 已停止。原命令鎖保留至收到原本的完成 Marker；用 status 查詢並核對原命令 ID、Exit Code 及 `interrupt_requested`。常見的被 SIGINT 中斷 Exit Code 為 130，實際結果仍以完成 Marker 為準。

逾時／Client 斷線後仍可 interrupt。若沒有 Server 追蹤中的命令，也允許傳送，`id` 為 null，供中斷先前手動啟動的前景程式；此時只能從 Monitor 觀察 Shell 是否回復，不會憑傳送成功宣稱 Shell 已就緒。Ctrl+C 作用於設備終端當時的前景程式，不能保證中止忽略 SIGINT 的程式或背景工作。

UART 正在執行另一次寫入時，中斷回覆 `tx_busy`，不排隊；中斷寫入期間也不接受新 exec。寫入失敗／部分寫入回報結果不明並封鎖後續寫入。缺少完成 Marker 時仍維持鎖定，不以看到 Prompt 代替完成。舊 Server 必須重新啟動才有 interrupt；新版 INT trap 只適用於新版送出的命令。

## Timeout／斷線與恢復

- 同時只能有一個 exec；另一個立即收到 `busy`，不排隊。
- Timeout、Client Ctrl+C 或 Tunnel 斷線不等於設備命令停止。Server 保留命令鎖與解析器，繼續接收 UART；不重送、不自動送 Ctrl+C。需要中斷時明確執行 interrupt。
- 使用 status 查詢原命令，核對 `id`。之後收到原命令的完成 Marker，Server 更新結果並解除鎖。
- 可先明確執行 interrupt，再用 status 等待原命令完成。若一直沒有完成標記，後續 exec 一律拒絕；先由人確認設備、原命令已結束及 Shell 可用，再手動重啟 Server。
- Windows COM 每次寫入的期限為一秒。驅動回報部分成功時，Gateway 只接著寫其餘 bytes，每筆 TX 最多呼叫驅動三次。若驅動回報零 bytes，或達到上限仍未寫完，`exec` 會在命令剩餘時間內最多等一秒，讓 Shell 用本次的開始標記確認已收到命令。未取得確認的短寫入或驅動回報錯誤會封鎖後續寫入。修復連線、確認設備狀態後重啟。
- 重啟 Server 會遺失記憶體中的結果與命令鎖，**不會停止 IPCam 上的命令**，不能藉由重啟證明可以執行下一條命令。

## TCP 協定與 Log

TCP 使用 NDJSON：每行一個 JSON 物件，每個連線只執行一個操作，可在操作前先送一次唯讀 hello 確認功能。

```json
{"op":"exec","command":"uname -a","timeout":10,"max_output":1048576}
{"op":"exec","command":"ls","cwd":"/mnt/flash2/patch"}
{"op":"hello"}
{"op":"monitor"}
{"op":"status"}
{"op":"interrupt"}
{"op":"terminal"}
{"op":"terminal_ready","confirmed":true}
```

hello 回覆 `{"type":"hello","features":["cwd","terminal"]}`，不寫 UART；確認後在同一連線送 exec，避免跨連線檢查期間 Server 換版。exec 先收到 `accepted`（含 ID，代表已接受本次寫入嘗試），再收到 `result`；拒絕時收到 `error`，不送 UART。interrupt 回覆單筆 `interrupt` 或 `error`；傳送嘗試以 `tx`／`tx_result` 的 `action: interrupt` 記錄與廣播。Monitor 先收到 `monitor`，後續接收 `tx`、`rx`、`tx_result`、`completed` 等事件。每筆 NDJSON 上限 2 MiB，同時最多 16 個 TCP Client；錯誤請求不觸發 UART 寫入。

terminal 先回覆 `{"type":"terminal","id":"...","newline":"cr","log_redacted":true}`，之後同一連線雙向傳送。Client 必須等到此回覆後才送 `{"op":"terminal_write","data_b64":"..."}`，Server 回覆 `terminal_tx`／`accepted_bytes`，並持續推送 RX。`{"op":"terminal_close"}` 離開互動連線；只接受這兩種終端操作，不能切換成 exec。`terminal_ready` 是獨立的明確人工確認操作。Slow terminal 的 RX 佇列同樣有 128 筆上限，溢位會撤銷寫入並中斷連線，UART Reader 繼續接收。

預設 Log 為 `logs/uart.ndjson`，每檔約 5 MiB，保留三份輪替備份。記錄 UTC 時間、遞增序號、方向及 Base64 原始資料。每筆 `tx` 對應一筆 `tx_result`，其中 `requested_bytes` 是預期寫入量，`accepted_bytes` 是 Driver 回報的累計接受量，`write_attempts` 是呼叫 Driver 的次數。短寫入由本次 Shell 開始標記確認時，另記 `confirmed_by_shell=true`。設備是否執行完成仍以 Shell 完成標記為準。

可用 `--log 路徑` 調整。Log 寫入失敗會反映於 status 的 `log_error`，UART 接收仍繼續，但紀錄不再視為完整。Log 可能包含命令、輸出與機密；`logs/` 不納入 Git。

### Monitor 文字日誌

Gateway 從開啟 COM 埠起就寫入 UTF-8 `monitor.log`。使用 `Start-UART.cmd` 時，路徑為 `gateway/logs/COM5/20261208-143012-1234/monitor.log` 這類依 COM 埠和啟動時間區分的目錄。同次連線的 `uart.ndjson` 也放在同一個目錄。直接啟動 Server 時可用 `--monitor-log` 指定新檔路徑。預設在 `--log` 所在目錄按 COM 埠及啟動時間建立子目錄。

文字檔保留整次連線的記錄，即使 TCP Monitor 沒有連線也會寫入。每行使用 Gateway 的毫秒時間戳，同一行分段收到時取第一段時間，時區寫在檔頭。內容接近精簡 Monitor，包含 exec 原始命令、設備文字、提示符與錯誤。進出互動終端會標記，這段只記錄設備回傳的可見文字。以 `Q` 正常停止時也會寫入當下尚未換行的提示符或輸出。任何一份日誌寫入失敗時，可在 `status` 的 `log_error` 查看。

## 效能與緩衝

UART 收到第一個 byte 後，立即再讀取當時已在 Driver Buffer 的資料，合為一筆 RX；每筆最多 4096 bytes。不等待湊滿、不增加 sleep，也不改變 bytes 順序。若第二次讀取失敗，第一次已收到的 bytes 仍先送入 Log、Monitor 與 Marker 解析，再回報 UART 錯誤。

Monitor 集中處理 TCP 讀取緩衝中已完整的 NDJSON 訊息，再輸出畫面。三種顯示模式均保留事件順序；只有半筆訊息時保留解析緩衝，已完整的 Prompt 不等待下一次資料。若後續訊息損壞，先交付前面合法的事件，再報錯。

這些調整降低 JSON、Log、TCP 與畫面更新的次數。Log 仍按每筆事件同步保存，沒有新增背景 Writer、認證流程或套件；Baud Rate、TCP 設定與 Marker 完成判讀保持原有行為。UART 115200 8N1 的理論上限仍是每方向 11520 bytes/s。

2026-11-14 在 Windows 11 以當時的實作比較優化前後：

| 項目 | 優化前 | 優化後 |
| --- | --- | --- |
| 128 KiB、64-byte burst 的 RX 事件數 | 4096 | 2048 |
| 同一資料的 Log 大小 | 514989 bytes | 347053 bytes |
| 五次測試的處理時間中位數 | 約 82 ms | 約 47 ms |
| 同次 TCP recv 含 512 筆 RX 時，精簡模式的畫面寫入／flush 次數 | 512 | 1 |

前後 UART bytes 的 SHA-256 相同，三種 Monitor 模式的顯示內容也完全相同。這是離線模擬、未限制 UART 線速的處理成本比較，不能視為實體 UART 或 SSH Tunnel 的傳輸速度提升；實際改善幅度取決於 Driver 分段與 TCP 封包到達情況。本機完整比較結果存於 `logs/performance-comparison.json`。

## 維護者建置

使用 Go 1.26 以上，在專案根目錄以 `go build` 直接輸出至部署目錄。Linux Client 以 `CGO_ENABLED=0` 靜態連結，amd64 使用 v1 CPU 基準。

```sh
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 GOAMD64=v1 go -C src/gateway build -trimpath -ldflags '-H=windowsgui -s -w' -o ../../gateway/Start-Gateway.exe ./cmd/start-gateway
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go -C src/client build -trimpath -o ../../client/uart-client-linux-amd64 ./cmd/uart-client
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go -C src/client build -trimpath -o ../../client/uart-client-linux-arm64 ./cmd/uart-client
```

## 測試

在 Linux 開發機完成建置後，從專案根目錄執行：

```sh
go -C src/client test ./...
go -C src/client vet ./...
UART_CLIENT_BIN="$PWD/client/uart-client-linux-amd64" go -C src/gateway test ./...
go -C src/gateway vet ./...
```

Fake UART 整合測試以真實 TCP 驗證命令、Monitor、手動 Shell 恢復、逾時後遲到完成，以及 SSH 反向轉送。CI 也會在 Ubuntu 容器執行 Linux Client。

COM 實機測試請在 Win11 的 `src/gateway` 目錄執行。請確認 IPCam 已登入 POSIX Shell，並釋放指定的 COM 與 TCP 埠。測試會依序打開指定 COM，實際向設備送出測試命令。

```powershell
go test -tags hardware -run '^TestHardwareSmoke$' -count=1 -v -args -ports COM3,COM4
go test -tags hardware -run '^TestHardwareSmoke$' -count=1 -v -args -ports COM4 -tcp-port 18082 -interrupt -test-cwd -test-terminal
```

每輪紀錄放在 `src/gateway/logs/hardware-COMx-*/uart.ndjson`。選用 `-test-terminal` 時，測試等待 IPCam 的 ` # ` 提示符，並驗證回到原始工作目錄。
