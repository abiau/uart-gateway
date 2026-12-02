package factory

import (
	"bufio"
	"encoding/json"
	"net"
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
	g := startGateway(uart, testListener(t), log, "COM3", 115200, "cr")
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
