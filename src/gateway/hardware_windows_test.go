//go:build hardware

package factory

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	smokePorts     = flag.String("ports", "", "已登入 POSIX Shell 的 COM 埠，以逗號分隔")
	smokeTCPPort   = flag.String("tcp-port", strconv.Itoa(defaultPort), "測試 Server 的本機 TCP 連接埠")
	smokeInterrupt = flag.Bool("interrupt", false, "驗證 Ctrl+C 中斷執行中及已逾時的命令")
	smokeCwd       = flag.Bool("test-cwd", false, "驗證指定工作目錄、無效路徑及目錄還原")
	smokeTerminal  = flag.Bool("test-terminal", false, "驗證終端 cd、Ctrl+C 及恢復 exec")
)

func TestHardwareSmoke(t *testing.T) {
	if *smokePorts == "" {
		t.Skip("請明確指定 -ports COM3[,COM4]")
	}
	for _, name := range strings.Split(*smokePorts, ",") {
		port := strings.ToUpper(strings.TrimSpace(name))
		if !comName.MatchString(port) {
			t.Fatalf("無效 COM 埠 %q", port)
		}
		t.Run(port, func(t *testing.T) { checkHardwarePort(t, port) })
	}
}

func checkHardwarePort(t *testing.T, port string) {
	// 每輪使用獨立紀錄，避免把上一輪的 TX 計入本次統計。
	if err := os.MkdirAll("logs", 0700); err != nil {
		t.Fatal(err)
	}
	logDir, err := os.MkdirTemp("logs", "hardware-"+port+"-")
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "uart.ndjson")
	t.Logf("UART 紀錄 %s", logPath)
	g, err := openGateway(net.JoinHostPort("127.0.0.1", *smokeTCPPort), logPath, "", port, 115200, "cr", openUART)
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	addr := g.listener.Addr().String()
	if second, err := openUART(port, 115200); err == nil {
		_ = second.Close()
		t.Fatal("COM 埠可被第二次開啟")
	}
	status := func() frame {
		t.Helper()
		conn, reader := request(t, addr, frame{"op": "status"})
		defer conn.Close()
		return expectFrame(t, reader, "status")
	}
	current := status()
	if current["port"] != port || current["uart"] != "open" {
		t.Fatal(current)
	}
	monitor, events := request(t, addr, frame{"op": "monitor"})
	expectFrame(t, events, "monitor")
	execute := func(command, cwd string, timeout float64, kind string) frame {
		t.Helper()
		options := frame{"op": "exec", "command": command, "timeout": timeout}
		if cwd != "" {
			options["cwd"] = cwd
		}
		conn, reader := request(t, addr, options)
		defer conn.Close()
		if kind != "error" {
			expectFrame(t, reader, "accepted")
		}
		return expectFrame(t, reader, kind)
	}
	execResult := func(command string, code json.Number, sample []byte) {
		t.Helper()
		reply := execute(command, "", 3, "result")
		data := smokeOutput(t, reply, code)
		if !bytes.Contains(data, sample) || bytes.Contains(data, []byte("__UART_BEGIN_")) ||
			bytes.Contains(data, []byte("__UART_END_")) {
			t.Fatalf("%s: %q", command, data)
		}
	}
	execResult("uname -a", "0", []byte("Linux"))
	expectTerminalFrame(t, events, "tx")
	if expectTerminalFrame(t, events, "rx").text("data_b64") == "" {
		t.Fatal("monitor 未收到 UART 資料")
	}
	_ = monitor.Close()
	execResult("printf 'uart-smoke\\n'; printf 'stderr-smoke\\n' >&2; exit 7", "7", []byte("stderr-smoke"))
	execResult("printf '%s' \"A'B\"", "0", []byte("A'B"))
	execResult("printf '\\377\\000ABC'", "0", []byte{255, 0, 'A', 'B', 'C'})

	waitShell := func(shell string) frame {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if reply := status(); reply["shell"] == shell {
				return reply
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("未觀察到 Shell 狀態 %s", shell)
		return nil
	}
	recovered := func(id string, code json.Number) {
		t.Helper()
		last := waitShell("idle")["last_execution"].(map[string]any)
		if last["id"] != id || last["exit_code"] != code {
			t.Fatal(last)
		}
	}
	timeout := execute("sleep 1", "", 0.1, "result")
	if timeout["state"] != "unknown" || timeout["reason"] != "timeout" {
		t.Fatal(timeout)
	}
	if busy := execute("printf must-not-run", "", 3, "error"); busy["error"] != "busy" {
		t.Fatal(busy)
	}
	recovered(timeout.text("id"), "0")
	conn, reader := request(t, addr, frame{"op": "exec", "command": "sleep 1"})
	id := expectFrame(t, reader, "accepted").text("id")
	_ = conn.Close()
	waitShell("uncertain")
	recovered(id, "0")
	wantTX := 6

	runSingle := func(operation frame, kind string) frame {
		t.Helper()
		conn, reader := request(t, addr, operation)
		defer conn.Close()
		return expectFrame(t, reader, kind)
	}
	if *smokeCwd {
		start := execute("pwd", "", 3, "result")
		scoped := execute("pwd", "/tmp", 3, "result")
		if string(bytes.TrimSpace(smokeOutput(t, scoped, "0"))) != "/tmp" || scoped["cwd"] != "/tmp" {
			t.Fatal(scoped)
		}
		failed := execute("printf MUST_NOT_RUN; printf ALSO_MUST_NOT_RUN", "/__uart_cwd_missing_"+newID(), 3, "result")
		code, ok := failed["exit_code"].(json.Number)
		if !ok || code == "0" || bytes.Contains(smokeOutput(t, failed, code), []byte("MUST_NOT_RUN")) {
			t.Fatal(failed)
		}
		if next := execute("pwd", "", 3, "result"); next["cwd"] != nil || next["output_b64"] != start["output_b64"] {
			t.Fatal(next)
		}
		wantTX += 4
	}
	if *smokeTerminal {
		start := execute("pwd", "", 3, "result")
		path := string(bytes.TrimSpace(smokeOutput(t, start, "0")))
		if !strings.HasPrefix(path, "/") || !printable(path) {
			t.Fatalf("無效工作目錄 %q", path)
		}
		checkHardwareTerminal(t, addr, path)
		if reply := execute("pwd", "", 3, "error"); reply["error"] != "shell_uncertain" {
			t.Fatal(reply)
		}
		runSingle(frame{"op": "terminal_ready", "confirmed": true}, "shell_ready")
		if next := execute("pwd", "", 3, "result"); next["output_b64"] != start["output_b64"] {
			t.Fatal(next)
		}
		wantTX += 10
	}
	if *smokeInterrupt {
		waitForBegin := func(id string) {
			t.Helper()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				g.mu.Lock()
				started := g.active != nil && g.active.id == id && g.active.parser.started
				g.mu.Unlock()
				if started {
					time.Sleep(100 * time.Millisecond)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("未看到命令開始標記")
		}
		interrupt := func(id string) {
			t.Helper()
			waitForBegin(id)
			reply := runSingle(frame{"op": "interrupt"}, "interrupt")
			if reply["id"] != id || reply["state"] != "written_to_driver" || reply["accepted_bytes"] != json.Number("1") {
				t.Fatal(reply)
			}
		}
		options := frame{"op": "exec", "command": "sleep 5", "timeout": 8}
		if *smokeCwd {
			options["cwd"] = "/tmp"
		}
		conn, reader := request(t, addr, options)
		defer conn.Close()
		id := expectFrame(t, reader, "accepted").text("id")
		interrupt(id)
		reply := expectFrame(t, reader, "result")
		if reply["exit_code"] != json.Number("130") || reply["interrupt_requested"] != true {
			t.Fatal(reply)
		}
		timeout := execute("sleep 5", "", 0.1, "result")
		if timeout["reason"] != "timeout" {
			t.Fatal(timeout)
		}
		interrupt(timeout.text("id"))
		recovered(timeout.text("id"), "130")
		execResult("printf interrupt-recovered", "0", []byte("interrupt-recovered"))
		wantTX += 5
	}
	if reply := status(); reply["log_error"] != nil {
		t.Fatal(reply)
	}
	log, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	scanner := bufio.NewScanner(log)
	tx, rx, interrupts := 0, 0, 0
	for scanner.Scan() {
		var event frame
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		switch event["type"] {
		case "tx":
			tx++
			if event["action"] == "interrupt" && event["data_b64"] == b64([]byte{3}) {
				interrupts++
			}
		case "rx":
			rx++
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if tx != wantTX || rx == 0 || (*smokeInterrupt && interrupts != 2) {
		t.Fatalf("TX=%d（應為 %d） RX=%d Ctrl+C=%d", tx, wantTX, rx, interrupts)
	}
}

func smokeOutput(t *testing.T, message frame, code json.Number) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(message.text("output_b64"))
	if err != nil || message["state"] != "completed" || message["exit_code"] != code || message["output_complete"] != true {
		t.Fatalf("結果不符：%v (%v)", message, err)
	}
	return data
}

func checkHardwareTerminal(t *testing.T, addr, original string) {
	t.Helper()
	conn, reader := request(t, addr, frame{"op": "terminal"})
	defer conn.Close()
	expectFrame(t, reader, "terminal")
	send := func(data string) {
		t.Helper()
		if err := sendFrame(conn, frame{"op": "terminal_write", "data_b64": b64([]byte(data))}); err != nil {
			t.Fatal(err)
		}
	}
	prompt := func(data, expected string) {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		send(data)
		var output []byte
		acknowledged := false
		for range 256 {
			event, err := readFrame(reader)
			if err != nil {
				t.Fatal(err)
			}
			switch event["type"] {
			case "error":
				t.Fatal(event)
			case "terminal_tx":
				acknowledged = event["accepted_bytes"] == json.Number(strconv.Itoa(len(data)))
			case "rx":
				part, err := base64.StdEncoding.DecodeString(event.text("data_b64"))
				if err != nil {
					t.Fatal(err)
				}
				output = append(output, part...)
			}
			if acknowledged && bytes.HasSuffix(output, []byte(" # ")) {
				if !bytes.Contains(output, []byte(expected)) {
					t.Fatalf("終端輸出缺少 %q：%q", expected, output)
				}
				return
			}
		}
		t.Fatal("未觀察到 Shell 提示符")
	}
	prompt("\r", "")
	prompt("pwd\r", original)
	prompt("cd /tmp\r", "")
	prompt("pwd\r", "\r\n/tmp\r\n")
	send("sleep 5\r")
	if reply := expectTerminalFrame(t, reader, "terminal_tx"); reply["accepted_bytes"] != json.Number("8") {
		t.Fatal(reply)
	}
	time.Sleep(200 * time.Millisecond)
	prompt("\x03", "^C")
	prompt("cd "+quoteShell(original)+"\r", "")
	prompt("pwd\r", original)
	if err := sendFrame(conn, frame{"op": "terminal_close"}); err != nil {
		t.Fatal(err)
	}
	expectTerminalFrame(t, reader, "terminal_closed")
}
