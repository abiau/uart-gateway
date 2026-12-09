package factory

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestConsoleServerLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready, stdout := io.Pipe()
	defer ready.Close()
	stdin, parent := io.Pipe()
	defer stdin.Close()
	defer parent.Close()
	var stderr bytes.Buffer
	uart := &fakeUART{rx: make(chan []byte, 1), tx: make(chan []byte, 1), done: make(chan struct{})}
	logPath := filepath.Join(t.TempDir(), "custom log.ndjson")
	monitorPath := filepath.Join(filepath.Dir(logPath), "monitor.log")
	done := make(chan int, 1)
	go func() {
		defer stdout.Close()
		args := []string{"--host", "127.0.0.1", "--port", "0", "--serial", "com7",
			"--baud", "57600", "--newline", "crlf", "--log", logPath, "--monitor-log", monitorPath, "--stop-on-stdin-close"}
		done <- runServer(ctx, args, stdin, stdout, &stderr, func(port string, baud int) (io.ReadWriteCloser, error) {
			if port != "COM7" || baud != 57600 {
				return nil, errors.New("wrong UART settings")
			}
			return uart, nil
		})
	}()
	line, err := bufio.NewReader(ready).ReadString('\n')
	_, address, found := strings.Cut(strings.TrimSpace(line), " → ")
	if err != nil || !found {
		t.Fatalf("console startup: %q, %v", line, err)
	}
	_, status := request(t, address, frame{"op": "status"})
	if status := expectFrame(t, status, "status"); status["port"] != "COM7" || status["baudrate"] != json.Number("57600") {
		t.Fatal(status)
	}
	conn, terminal := request(t, address, frame{"op": "terminal"})
	if greeting := expectFrame(t, terminal, "terminal"); greeting["newline"] != "crlf" {
		t.Fatal(greeting)
	}
	secret := []byte("not-echoed-by-device")
	if err := sendFrame(conn, frame{"op": "terminal_write", "data_b64": b64(secret)}); err != nil {
		t.Fatal(err)
	}
	if sent := expectBytes(t, uart); !bytes.Equal(sent, secret) {
		t.Fatalf("UART received %q", sent)
	}
	expectTerminalFrame(t, terminal, "terminal_tx")
	uart.rx <- []byte("visible terminal output\r\n")
	expectTerminalFrame(t, terminal, "rx")
	if err := sendFrame(conn, frame{"op": "terminal_close"}); err != nil {
		t.Fatal(err)
	}
	expectTerminalFrame(t, terminal, "terminal_closed")
	uart.rx <- []byte("output before stop\r\nfinal prompt # ")
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(monitorPath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("output before stop\n")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway did not receive the final prompt")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = parent.Close()
	if code := <-done; code != 0 || stderr.Len() != 0 {
		t.Fatalf("exit=%d stderr=%s", code, &stderr)
	}
	select {
	case <-uart.done:
	default:
		t.Fatal("UART still open")
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatal(err)
	}
	transcript, err := os.ReadFile(monitorPath)
	if err != nil || bytes.Contains(transcript, secret) || !bytes.Contains(transcript, []byte("visible terminal output")) ||
		!bytes.Contains(transcript, []byte("[Terminal opened]")) ||
		!bytes.Contains(transcript, []byte("[Terminal closed]")) || !bytes.HasSuffix(transcript, []byte("final prompt # \n")) {
		t.Fatalf("monitor log on launcher exit: %q, %v", transcript, err)
	}
	if conn, err := net.DialTimeout("tcp4", address, time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("TCP listener still accepting connections")
	}
}

func TestConsoleServerStartupFailures(t *testing.T) {
	open := func(string, int) (io.ReadWriteCloser, error) {
		return nil, errors.New("COM already open")
	}
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--help"}, 0, "uart-server"},
		{[]string{"--newline", "bad"}, 2, "參數無效"},
		{[]string{"--port", "65536"}, 2, "參數無效"},
		{[]string{"--port", "0"}, 2, "COM already open"},
	} {
		var stderr bytes.Buffer
		if code := runServer(t.Context(), tc.args, nil, io.Discard, &stderr, open); code != tc.code || !strings.Contains(stderr.String(), tc.want) {
			t.Fatalf("%v: code=%d stderr=%s", tc.args, code, &stderr)
		}
	}
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, nil, 0600); err != nil {
		t.Fatal(err)
	}
	uart := &fakeUART{done: make(chan struct{})}
	_, err := openGateway("127.0.0.1:0", filepath.Join(parent, "log.ndjson"), "", "COM3", 115200, "cr",
		func(string, int) (io.ReadWriteCloser, error) { return uart, nil })
	if err == nil {
		t.Fatal("log setup unexpectedly succeeded")
	}
	select {
	case <-uart.done:
	default:
		t.Fatal("UART leaked after log setup failure")
	}
}

func TestClientBinaryAgainstGoGateway(t *testing.T) {
	binary := os.Getenv("UART_CLIENT_BIN")
	if binary == "" {
		t.Skip("set UART_CLIENT_BIN to an executable for this platform")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	g, uart := testGateway(t)
	port := strconv.Itoa(g.listener.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, binary, append([]string{"--port", port}, args...)...)
	}
	cli := func(want string, args ...string) {
		t.Helper()
		out, err := command(args...).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte(want)) {
			t.Fatalf("%v: %v, %s", args, err, out)
		}
	}
	cli(`"type":"status"`, "status")
	cli(`"accepted_bytes":1`, "interrupt")
	if b := expectBytes(t, uart); !bytes.Equal(b, []byte{3}) {
		t.Fatalf("interrupt = %x", b)
	}
	cli(`"type":"shell_ready"`, "terminal", "--shell-ready")
	if out, err := command("terminal").CombinedOutput(); err == nil || !bytes.Contains(out, []byte("需要互動終端")) {
		t.Fatalf("redirected terminal: %v, %s", err, out)
	}
	cmd := command("exec", "--cwd", "/tmp", "pwd", "--json")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if wire := expectBytes(t, uart); !bytes.Contains(wire, []byte("CDPATH= cd")) {
		t.Fatalf("missing cwd: %s", wire)
	}
	g.mu.Lock()
	id := g.last.id
	g.mu.Unlock()
	uart.rx <- []byte("\n__UART_BEGIN_" + id + "__\n/tmp\n__UART_END_" + id + "__:7\n")
	var status *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &status) || status.ExitCode() != 1 {
		t.Fatalf("expected exit 1: %v, %s", err, &output)
	}
	reply, err := readFrame(bufio.NewReader(&output))
	if err != nil || reply["exit_code"] != json.Number("7") || reply["cwd"] != "/tmp" || reply["output_b64"] != b64([]byte("/tmp")) {
		t.Fatalf("exec reply: %v, %v", reply, err)
	}
	select {
	case b := <-uart.tx:
		t.Fatalf("unexpected second UART write: %x", b)
	default:
	}
}
