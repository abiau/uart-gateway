package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type helpOption struct {
	Flag        string  `json:"flag"`
	Value       string  `json:"value,omitempty"`
	Type        string  `json:"type"`
	Required    bool    `json:"required,omitempty"`
	Default     any     `json:"default,omitempty"`
	Min         float64 `json:"minimum,omitempty"`
	Max         float64 `json:"maximum,omitempty"`
	Description string  `json:"description"`
}

type helpField struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type helpExit struct {
	Code        int    `json:"code"`
	Description string `json:"description"`
}

type commandHelp struct {
	Name     string       `json:"name"`
	Usage    string       `json:"usage"`
	Summary  string       `json:"summary"`
	IO       string       `json:"stdout"`
	Options  []helpOption `json:"options,omitempty"`
	Notes    []string     `json:"notes"`
	Fields   []helpField  `json:"fields,omitempty"`
	Exits    []helpExit   `json:"exit_codes"`
	Examples [][]string   `json:"examples_argv"`
}

const helpUsage = "uart-client help [COMMAND] [--json]"

var globalHelpOptions = []helpOption{
	{Flag: "--host", Value: "HOST", Type: "string", Default: defaultHost, Description: "Gateway 或 SSH 反向轉送的主機。放在子指令前。"},
	{Flag: "--port", Value: "PORT", Type: "string", Default: defaultPort, Description: "Gateway 或 SSH 反向轉送的 TCP 連接埠。放在子指令前。"},
}

const resultUnknown = "結果不明時，命令可能仍在設備端執行。先用 status 核對 last_execution.id 和 state，再確認是否可另行執行。"

var helpCommands = []commandHelp{
	{
		Name: "status", Usage: "uart-client [GLOBAL] status",
		Summary: "查詢 Gateway、UART 和最近一次 exec 的狀態。",
		IO:      "stdout 為一個 JSON 物件。先檢查 type，再讀欄位。",
		Notes: []string{
			"唯讀查詢，UART 可用與 Shell 就緒分開判斷。收到 type=status 時，退出碼 0 代表查詢成功。",
			"shell 狀態：unknown 表示尚缺就緒證據，idle 表示已觀察到完成或收到人工確認，running 表示等待完成標記，terminal 表示互動終端獨占，uncertain 表示需要確認設備狀態。",
			"last_execution 只保留目前或最近一筆，Gateway 重啟後會清空。用 id 識別原命令。",
		},
		Fields: []helpField{
			{"type", "status 或 error。"},
			{"uart", "open 或 error。"},
			{"uart_error", "UART 錯誤文字或 null。"},
			{"port", "Windows COM 埠。"},
			{"baudrate", "UART 鮑率。"},
			{"shell", "unknown、running、terminal、idle 或 uncertain。"},
			{"terminal_id", "目前互動連線 ID 或 null。"},
			{"features", "Gateway 支援的功能，例如 cwd、terminal。"},
			{"last_execution", "exec 的 result 物件或 null。欄位定義見 exec --help。"},
			{"last_rx", "最近 RX 的 UTC 時間或 null。"},
			{"monitor_count", "唯讀訂閱數。"},
			{"log_redacted", "日誌內容是否正在隱去。"},
			{"log_error", "日誌錯誤文字或 null。"},
		},
		Exits:    []helpExit{{0, "已取得狀態。"}, {2, "參數或連線錯誤，或 Gateway 拒絕請求。"}, {130, "本機 Client 收到 Ctrl+C。"}},
		Examples: [][]string{{"status"}, {"--host", defaultHost, "--port", defaultPort, "status"}},
	},
	{
		Name: "exec", Usage: "uart-client [GLOBAL] exec [--cwd PATH] [--timeout SEC] [--max-output N] [--json] COMMAND",
		Summary: "在已登入的裝置 Shell 執行單行命令，等待結果。",
		IO:      "預設在結束等待後輸出收集的 UART 文字。--json 在收到回覆時輸出一個 result 或 error 物件。",
		Options: []helpOption{
			{Flag: "COMMAND", Type: "string", Required: true, Description: fmt.Sprintf("傳入一個非空、可列印的單行參數，含 Gateway 包裝至多 %d bytes。", maxExecInputBytes)},
			{Flag: "--", Value: "COMMAND", Type: "string", Description: "將最後一個參數當成原樣命令，可用於以連字號開頭的命令。"},
			{Flag: "--cwd", Value: "PATH", Type: "string", Description: "本次命令的裝置端目錄，按字面處理。指定時先檢查 Gateway 的 cwd 功能。"},
			{Flag: "--timeout", Value: "SEC", Type: "number", Default: defaultTimeout, Min: minTimeout, Max: maxTimeout, Description: "Gateway 等待完成標記的秒數。逾時後裝置程式可能繼續執行。"},
			{Flag: "--max-output", Value: "N", Type: "integer", Default: maxOutputBytes, Min: 1, Max: maxOutputBytes, Description: "保留的輸出 bytes 上限。超過時仍等待原命令的完成標記。"},
			{Flag: "--json", Type: "boolean", Description: "輸出 JSON 物件。優先使用此模式做自動化。"},
		},
		Notes: []string{
			"先確認裝置停在已登入的 POSIX Shell 提示符。每次執行開啟子 Shell，stdin 為 /dev/null，stdout 和 stderr 合併到 UART。",
			"一次只接受一條 exec。busy 或 terminal_busy 表示寫入權被占用，shell_uncertain 需要人工確認裝置狀態。",
			"cwd_unsupported 表示命令尚未送到 UART。若指定目錄切換失敗，子 Shell 會回報非零 exit_code。",
			"把 COMMAND 當成 argv 的一個元素傳入。--json 模式下解析 type、state 和 output_complete，以 Base64 解碼 output_b64，再從 exit_code 取得裝置退出碼。",
			"連線或本機錯誤時 stdout 可能為空，請一起讀 stderr 與程序退出碼。",
			resultUnknown,
		},
		Fields: []helpField{
			{"type", "result 或 error。以下結果欄位適用於 result。"},
			{"error", "type=error 時的錯誤代碼。"},
			{"message", "type=error 時的說明。"},
			{"id", "本次執行 ID。"},
			{"cwd", "指定的裝置目錄或 null。"},
			{"state", "completed、running 或 unknown。"},
			{"reason", "例如 timeout、client_disconnected、uart_error 或 null。"},
			{"exit_code", "裝置端 0～255 的退出碼。未觀察到完成標記時為 null。"},
			{"output_b64", "Base64 原始 UART bytes，可能混入背景 UART 訊息。"},
			{"output_bytes", "觀察到的總 bytes 數。"},
			{"output_complete", "已觀察到完整結果時為 true。"},
			{"output_truncated", "輸出超過保留上限時為 true。"},
			{"may_still_be_running", "尚缺完成標記時為 true。"},
			{"interrupt_requested", "Gateway 已嘗試傳送中斷時為 true。"},
		},
		Exits:    []helpExit{{0, "命令完成、裝置退出碼為 0，且輸出完整。"}, {1, "命令完成、裝置退出碼非零，且輸出完整。"}, {2, "請求遭拒、連線錯誤、結果不明或輸出截斷。"}, {130, "本機 Client 停止等待。裝置端仍可能執行。"}},
		Examples: [][]string{{"exec", "--json", "uname -a"}, {"exec", "--cwd", "/tmp", "--timeout", "5", "--json", "pwd"}},
	},
	{
		Name: "monitor", Usage: "uart-client [GLOBAL] monitor [--full | --json]",
		Summary: "唯讀訂閱 UART 事件，持續顯示後續資料。",
		IO:      "串流。預設為精簡終端文字，--full 為時間戳與方向，--json 為每行一個獨立 JSON 物件（NDJSON）。",
		Options: []helpOption{
			{Flag: "--full", Type: "boolean", Description: "顯示時間、方向、送出結果與完成事件。與 --json 互斥。"},
			{Flag: "--json", Type: "boolean", Description: "逐行輸出原始事件，供程式解析。與 --full 互斥。"},
		},
		Notes: []string{
			"訂閱範圍始於連線，沒有歷史回放。可和另一支 Client 的 exec 或 terminal 同時執行。",
			"自動化請使用 --json，逐行解析並檢查 type。第一筆 monitor 代表訂閱成功。資料方向及是否隱去由事件欄位決定。",
			"讀完所需事件後可向本機 Client 送 Ctrl+C（SIGINT）結束訂閱。這個按鍵只作用於本機。",
			"訂閱速度跟不上時 Gateway 可能發出 monitor_overflow 或斷線。重連後的新訂閱從當時開始。",
		},
		Fields: []helpField{
			{"type", "monitor、tx、rx、tx_result、completed、uncertain、error 或其他狀態事件。"},
			{"seq", "後續事件的序號。初始訂閱回覆可沒有這個欄位。"},
			{"time", "後續事件的 UTC 時戳。初始訂閱回覆可沒有這個欄位。"},
			{"data_b64", "適用於含 UART 原始資料的事件，可用 Base64 解碼。"},
			{"redacted", "互動 TX 內容已隱去時為 true。設備 RX 可能含設備自行回顯的資料。"},
			{"bytes", "已隱去內容的 byte 數。"},
		},
		Exits:    []helpExit{{2, "訂閱遭拒、讀取錯誤或連線結束。"}, {130, "本機 Client 收到 Ctrl+C。"}},
		Examples: [][]string{{"monitor", "--json"}, {"monitor", "--full"}},
	},
	{
		Name: "terminal", Usage: "uart-client [GLOBAL] terminal [--shell-ready]",
		Summary: "互動式 UART 終端，或明確確認 Shell 已就緒。",
		IO:      "互動模式顯示原始 UART RX。--shell-ready 輸出單一 JSON 物件。",
		Options: []helpOption{
			{Flag: "--shell-ready", Type: "boolean", Description: "人工確認已登入 Shell 且前景命令已結束。這個操作只更新 Gateway 狀態，可從非 TTY 呼叫。"},
		},
		Notes: []string{
			"互動模式需要 stdin 和 stdout 都連到 TTY，會獨占 UART 寫入權。可在另一個連線用 monitor 唯讀接收。",
			"互動模式的 Ctrl+C 送到設備，Ctrl+] 結束本機終端。Enter 依照 Gateway 的 UART 換行設定發送。",
			"離開終端後 Shell 為 uncertain。只有親自確認已回到登入後的 Shell 提示符，才用 --shell-ready 恢復 exec。",
			"自進入終端至確認就緒之前，Gateway 會隱去 UART 日誌中的收發內容。Monitor 仍可能看見設備回顯。",
			"若 Gateway 回覆 busy，先離開其他互動終端並處理待確認的命令。用 status 查詢狀態。",
		},
		Fields:   []helpField{{"type", "--shell-ready 成功時為 shell_ready，拒絕時為 error。"}, {"confirmed", "--shell-ready 確認成功時為 true。"}},
		Exits:    []helpExit{{0, "終端正常離開或就緒確認成功。"}, {2, "終端或確認請求失敗。"}, {130, "本機 Client 收到中斷信號。"}},
		Examples: [][]string{{"terminal"}, {"terminal", "--shell-ready"}},
	},
	{
		Name: "interrupt", Usage: "uart-client [GLOBAL] interrupt",
		Summary: "向裝置 UART 送一次 Ctrl+C（0x03）。",
		IO:      "stdout 為一個 interrupt 或 error JSON 物件。",
		Notes: []string{
			"只在確定要中斷裝置目前的前景作業時使用。即使 Gateway 沒有追蹤中的 exec，仍可能影響裝置當下的前景程式。",
			"若另有互動終端占用 UART，請在持有互動終端的連線按 Ctrl+C。若回覆 tx_busy，當次中斷未排隊。",
			"written_to_driver 僅代表 Driver 接受字元。用 status 核對原本的執行 ID 與完成狀態。",
		},
		Fields: []helpField{
			{"type", "interrupt 或 error。"},
			{"id", "目前 exec 的 ID，無追蹤中命令時為 null。"},
			{"state", "written_to_driver 或 unknown。"},
			{"accepted_bytes", "Driver 接受的 byte 數。"},
		},
		Exits:    []helpExit{{0, "Driver 已接受中斷字元。"}, {2, "中斷遭拒、連線失敗或寫入結果不明。"}, {130, "本機 Client 停止等待。"}},
		Examples: [][]string{{"interrupt"}},
	},
}

func findCommandHelp(name string) *commandHelp {
	for i := range helpCommands {
		if helpCommands[i].Name == name {
			return &helpCommands[i]
		}
	}
	return nil
}

func printHelp(out io.Writer, name string, asJSON bool) error {
	commands := helpCommands
	if name != "" {
		cmd := findCommandHelp(name)
		if cmd == nil {
			return fmt.Errorf("未知子指令 %q", name)
		}
		commands = []commandHelp{*cmd}
	}
	if asJSON {
		doc := struct {
			SchemaVersion int           `json:"schema_version"`
			Program       string        `json:"program"`
			HelpUsage     string        `json:"help_usage"`
			GlobalOptions []helpOption  `json:"global_options"`
			Commands      []commandHelp `json:"commands"`
		}{1, "uart-client", helpUsage, globalHelpOptions, commands}
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(doc)
	}

	var help strings.Builder
	if name == "" {
		fmt.Fprintln(&help, "用法: uart-client [GLOBAL] COMMAND ARGUMENTS")
		fmt.Fprintln(&help, "子指令說明: uart-client COMMAND --help")
		fmt.Fprintln(&help, "JSON 說明: "+helpUsage)
		fmt.Fprintln(&help)
		for _, cmd := range commands {
			fmt.Fprintf(&help, "  %-10s %s\n", cmd.Name, cmd.Summary)
		}
	} else {
		cmd := commands[0]
		fmt.Fprintf(&help, "%s\n\n用法: %s\n\n", cmd.Summary, cmd.Usage)
		for _, option := range cmd.Options {
			writeHelpOption(&help, option)
		}
		fmt.Fprintln(&help, "\n行為與前提")
		for _, note := range cmd.Notes {
			fmt.Fprintf(&help, "  - %s\n", note)
		}
		fmt.Fprintln(&help, "\n輸出")
		fmt.Fprintln(&help, "  "+cmd.IO)
		for _, field := range cmd.Fields {
			fmt.Fprintf(&help, "  %-25s %s\n", field.Name, field.Description)
		}
		fmt.Fprintln(&help, "\n退出碼")
		for _, exit := range cmd.Exits {
			fmt.Fprintf(&help, "  %3d  %s\n", exit.Code, exit.Description)
		}
		fmt.Fprintln(&help, "\n範例")
		for _, example := range cmd.Examples {
			fmt.Fprint(&help, "  uart-client")
			for _, arg := range example {
				if strings.ContainsRune(arg, ' ') {
					arg = strconv.Quote(arg)
				}
				fmt.Fprint(&help, " "+arg)
			}
			fmt.Fprintln(&help)
		}
	}
	fmt.Fprintln(&help, "\n全域選項")
	for _, option := range globalHelpOptions {
		writeHelpOption(&help, option)
	}
	_, err := io.WriteString(out, help.String())
	return err
}

func writeHelpOption(out io.Writer, option helpOption) {
	label := option.Flag
	if option.Value != "" {
		label += " " + option.Value
	}
	fmt.Fprintf(out, "  %-19s %s", label, option.Description)
	if option.Required {
		fmt.Fprint(out, " 必填。")
	}
	if option.Default != nil {
		fmt.Fprintf(out, " 預設 %v。", option.Default)
	}
	if option.Max != 0 {
		fmt.Fprintf(out, " 範圍 %g～%g。", option.Min, option.Max)
	}
	fmt.Fprintln(out)
}
