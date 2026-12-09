package factory

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func expectTerminalFrame(t *testing.T, reader *bufio.Reader, kind string) frame {
	t.Helper()
	for {
		message, err := readFrame(reader)
		if err != nil {
			t.Fatalf("expected terminal %s: %v", kind, err)
		}
		if message["type"] == kind {
			return message
		}
		if message["type"] == "error" {
			t.Fatalf("expected terminal %s, got %v", kind, message)
		}
	}
}

func TestMalformedTerminalDoesNotWriteUART(t *testing.T) {
	g, uart := testGateway(t)
	addr := g.listener.Addr().String()
	for _, wire := range []string{"{broken}\n", "{\"op\":\"terminal_write\",\"data_b64\":\"YQ==\\n\"}\n"} {
		conn, reader := request(t, addr, frame{"op": "terminal"})
		expectFrame(t, reader, "terminal")
		if _, err := conn.Write([]byte(wire)); err != nil {
			t.Fatal(err)
		}
		if reply := expectFrame(t, reader, "error"); reply["error"] != "invalid_request" {
			t.Fatal(reply)
		}
		if _, err := readFrame(reader); err == nil {
			t.Fatal("invalid terminal session stayed open")
		}
		_ = conn.Close()
	}
	select {
	case sent := <-uart.tx:
		t.Fatalf("invalid terminal sent UART bytes %q", sent)
	default:
	}
}

func TestDisconnectKeepsExecUntilOriginalMarker(t *testing.T) {
	g, uart := testGateway(t)
	addr := g.listener.Addr().String()
	_, monitor := request(t, addr, frame{"op": "monitor"})
	expectFrame(t, monitor, "monitor")
	conn, execution := request(t, addr, frame{"op": "exec", "command": "sleep 2"})
	id := expectFrame(t, execution, "accepted").text("id")
	expectBytes(t, uart)
	expectFrame(t, monitor, "tx")
	expectFrame(t, monitor, "tx_result")
	_ = conn.Close()
	if e := expectFrame(t, monitor, "uncertain"); e["reason"] != "client_disconnected" || e["id"] != id {
		t.Fatal(e)
	}
	_, busy := request(t, addr, frame{"op": "exec", "command": "pwd"})
	if reply := expectFrame(t, busy, "error"); reply["error"] != "busy" {
		t.Fatal(reply)
	}
	uart.rx <- []byte("\n__UART_BEGIN_" + id + "__\nlate\n__UART_END_" + id + "__:0\n")
	expectFrame(t, monitor, "rx")
	expectFrame(t, monitor, "completed")
	_, status := request(t, addr, frame{"op": "status"})
	reply := expectFrame(t, status, "status")
	last := reply["last_execution"].(map[string]any)
	if reply["shell"] != "idle" || last["id"] != id || last["exit_code"] != json.Number("0") {
		t.Fatal(reply)
	}
	select {
	case sent := <-uart.tx:
		t.Fatalf("busy exec or disconnect wrote UART %q", sent)
	default:
	}
}

func TestSlowUARTWriteKeepsReceivingAndBlocksOtherWriters(t *testing.T) {
	uart := &slowWriteUART{
		fakeUART: &fakeUART{rx: make(chan []byte, 2), tx: make(chan []byte, 1), done: make(chan struct{})},
		release:  make(chan struct{}),
	}
	log, err := openLog(t.TempDir() + "/uart.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	g := startGateway(uart, testListener(t), log, nil, "COM3", 115200, "cr")
	t.Cleanup(g.close)
	addr := g.listener.Addr().String()
	_, monitor := request(t, addr, frame{"op": "monitor"})
	expectFrame(t, monitor, "monitor")
	_, execution := request(t, addr, frame{"op": "exec", "command": "pwd"})
	expectBytes(t, uart.fakeUART)
	tx := expectFrame(t, monitor, "tx")
	uart.rx <- []byte("immediate data")
	if reply := expectFrame(t, monitor, "rx"); reply["data_b64"] != b64([]byte("immediate data")) {
		t.Fatal(reply)
	}
	_, interrupt := request(t, addr, frame{"op": "interrupt"})
	if reply := expectFrame(t, interrupt, "error"); reply["error"] != "tx_busy" {
		t.Fatal(reply)
	}
	close(uart.release)
	expectFrame(t, monitor, "tx_result")
	expectFrame(t, execution, "accepted")
	id := tx.text("id")
	uart.rx <- []byte("\n__UART_BEGIN_" + id + "__\n\n__UART_END_" + id + "__:0\n")
	expectFrame(t, execution, "result")
}

type slowWriteUART struct {
	*fakeUART
	release chan struct{}
}

func (u *slowWriteUART) Write(b []byte) (int, error) {
	n, err := u.fakeUART.Write(b)
	select {
	case <-u.release:
		return n, err
	case <-u.done:
		return 0, net.ErrClosed
	}
}

type uartWriteStep struct {
	limit int
	err   error
}

type partialWriteUART struct {
	*fakeUART
	steps []uartWriteStep
}

func (u *partialWriteUART) Write(data []byte) (int, error) {
	if len(u.steps) == 0 {
		return u.fakeUART.Write(data)
	}
	step := u.steps[0]
	u.steps = u.steps[1:]
	n, err := u.fakeUART.Write(data[:min(step.limit, len(data))])
	if err != nil {
		return n, err
	}
	return n, step.err
}

func TestExecUARTPartialWrites(t *testing.T) {
	for _, test := range []struct {
		name          string
		steps         []uartWriteStep
		accepted      []int
		shellConfirms bool
		fault         error
	}{
		{name: "continues from first unwritten byte", steps: []uartWriteStep{{limit: 512}, {limit: 256}}, accepted: []int{512, 256, -1}},
		{name: "matching shell marker confirms zero driver count", steps: []uartWriteStep{{}}, accepted: []int{0}, shellConfirms: true},
		{name: "echo and another execution marker do not confirm zero count", steps: []uartWriteStep{{}}, accepted: []int{0}, fault: io.ErrShortWrite},
		{name: "stops on zero progress", steps: []uartWriteStep{{limit: 512}, {}}, accepted: []int{512, 0}, fault: io.ErrShortWrite},
		{name: "stops on driver error", steps: []uartWriteStep{{limit: 512}, {limit: 256, err: io.ErrClosedPipe}}, accepted: []int{512, 256}, fault: io.ErrClosedPipe},
		{name: "bounds repeated short writes", steps: []uartWriteStep{{limit: 512}, {limit: 256}, {limit: 128}}, accepted: []int{512, 256, 128}, fault: io.ErrShortWrite},
	} {
		t.Run(test.name, func(t *testing.T) {
			uart := &partialWriteUART{
				fakeUART: &fakeUART{rx: make(chan []byte, 1), tx: make(chan []byte, 8), done: make(chan struct{})},
				steps:    test.steps,
			}
			log, err := openLog(filepath.Join(t.TempDir(), "uart.ndjson"))
			if err != nil {
				t.Fatal(err)
			}
			g := startGateway(uart, testListener(t), log, nil, "COM3", 115200, "cr")
			t.Cleanup(g.close)
			addr := g.listener.Addr().String()
			_, monitor := request(t, addr, frame{"op": "monitor"})
			expectFrame(t, monitor, "monitor")
			command := "printf %s '" + strings.Repeat("YWJj", 768) + "' >> /mnt/ramdisk/transfer-test"
			_, execution := request(t, addr, frame{"op": "exec", "command": command})
			tx := expectFrame(t, monitor, "tx")
			id := tx.text("id")
			payload, err := base64.StdEncoding.DecodeString(tx.text("data_b64"))
			if err != nil || id == "" {
				t.Fatalf("invalid exec TX for %s: %v", id, err)
			}
			offset := 0
			for _, size := range test.accepted {
				if size == -1 {
					size = len(payload) - offset
				}
				if part := expectBytes(t, uart.fakeUART); !bytes.Equal(part, payload[offset:offset+size]) {
					t.Fatalf("unexpected UART data at offset %d (got %d bytes, want %d)", offset, len(part), size)
				}
				offset += size
			}
			if offset == 0 {
				markerID := strings.Repeat("0", len(id))
				if test.shellConfirms {
					markerID = id
				}
				echo := append(bytes.Clone(payload), []byte("\r\n__UART_BEGIN_"+markerID+"__\r\n")...)
				uart.rx <- echo
				expectFrame(t, monitor, "rx")
			}
			result := expectFrame(t, monitor, "tx_result")
			confirmed, _ := result["confirmed_by_shell"].(bool)
			if result["id"] != id || result["accepted_bytes"] != json.Number(strconv.Itoa(offset)) ||
				result["requested_bytes"] != json.Number(strconv.Itoa(len(payload))) ||
				result["write_attempts"] != json.Number(strconv.Itoa(len(test.accepted))) || confirmed != test.shellConfirms {
				t.Fatal(result)
			}
			if reply := expectFrame(t, execution, "accepted"); reply["id"] != id {
				t.Fatal(reply)
			}
			select {
			case extra := <-uart.tx:
				t.Fatalf("unexpected extra UART write of %d bytes", len(extra))
			default:
			}
			if test.fault != nil {
				if event := expectFrame(t, monitor, "error"); event["error"] != "uart_error" || !strings.Contains(event.text("message"), test.fault.Error()) {
					t.Fatal(event)
				}
				if reply := expectFrame(t, execution, "result"); reply["state"] != "unknown" || reply["reason"] != "uart_error" {
					t.Fatal(reply)
				}
				_, next := request(t, addr, frame{"op": "exec", "command": "pwd"})
				if reply := expectFrame(t, next, "error"); reply["error"] != "uart_unavailable" {
					t.Fatal(reply)
				}
				return
			}
			markers := "\n__UART_END_" + id + "__:0\n"
			if !test.shellConfirms {
				markers = "\n__UART_BEGIN_" + id + "__" + markers
			}
			uart.rx <- []byte(markers)
			expectFrame(t, monitor, "rx")
			expectFrame(t, monitor, "completed")
			if reply := expectFrame(t, execution, "result"); reply["state"] != "completed" || reply["exit_code"] != json.Number("0") {
				t.Fatal(reply)
			}
		})
	}
}

func TestUARTErrorAndLogFailureReachStatus(t *testing.T) {
	g, uart := testGateway(t)
	addr := g.listener.Addr().String()
	g.mu.Lock()
	_ = g.log.file.Close()
	g.mu.Unlock()
	_, monitor := request(t, addr, frame{"op": "monitor"})
	expectFrame(t, monitor, "monitor")
	uart.rx <- []byte("RX despite log failure")
	expectFrame(t, monitor, "rx")
	_, status := request(t, addr, frame{"op": "status"})
	if reply := expectFrame(t, status, "status"); reply["log_error"] == nil || reply["last_rx"] == nil {
		t.Fatal(reply)
	}
	uart.fault <- net.ErrClosed
	expectFrame(t, monitor, "error")
	_, interrupt := request(t, addr, frame{"op": "interrupt"})
	if reply := expectFrame(t, interrupt, "error"); reply["error"] != "uart_unavailable" {
		t.Fatal(reply)
	}
	select {
	case sent := <-uart.tx:
		t.Fatalf("wrote after UART error %q", sent)
	default:
	}
}
