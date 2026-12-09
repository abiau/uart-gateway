package factory

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type fakeUART struct {
	rx, tx chan []byte
	fault  chan error
	done   chan struct{}
}

func (p *fakeUART) Read(b []byte) (int, error) {
	select {
	case incoming := <-p.rx:
		return copy(b, incoming), nil
	case err := <-p.fault:
		return 0, err
	case <-p.done:
		return 0, io.EOF
	}
}

func (p *fakeUART) Write(b []byte) (int, error) {
	select {
	case p.tx <- bytes.Clone(b):
		return len(b), nil
	case <-p.done:
		return 0, io.ErrClosedPipe
	}
}

func (p *fakeUART) Close() error { close(p.done); return nil }

func testListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func testGateway(t *testing.T) (*gateway, *fakeUART) {
	t.Helper()
	uart := &fakeUART{rx: make(chan []byte, 32), tx: make(chan []byte, 32),
		fault: make(chan error, 1), done: make(chan struct{})}
	log, err := openLog(filepath.Join(t.TempDir(), "logs", "uart.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	g := startGateway(uart, testListener(t), log, nil, "COM37", 115200, "cr")
	t.Cleanup(g.close)
	return g, uart
}

func request(t *testing.T, addr string, message frame) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	if err := sendFrame(conn, message); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

func expectFrame(t *testing.T, reader *bufio.Reader, kind string) frame {
	t.Helper()
	message, err := readFrame(reader)
	if err != nil || message["type"] != kind {
		t.Fatalf("expected %s, got %v (%v)", kind, message, err)
	}
	return message
}

func expectBytes(t *testing.T, uart *fakeUART) []byte {
	t.Helper()
	select {
	case data := <-uart.tx:
		return data
	case <-time.After(2 * time.Second):
		t.Fatal("missing UART write")
		return nil
	}
}

func TestExecAndMonitorTCP(t *testing.T) {
	g, uart := testGateway(t)
	addr := g.listener.Addr().String()
	_, monitor := request(t, addr, frame{"op": "monitor"})
	expectFrame(t, monitor, "monitor")
	conn, reader := request(t, addr, frame{"op": "hello"})
	expectFrame(t, reader, "hello")
	if err := sendFrame(conn, frame{"op": "exec", "command": "pwd", "cwd": "/tmp/dir's", "max_output": 5}); err != nil {
		t.Fatal(err)
	}
	id := expectFrame(t, reader, "accepted").text("id")
	payload := string(expectBytes(t, uart))
	if !strings.Contains(payload, "CDPATH= cd") || !strings.HasSuffix(payload, "\r") || strings.Contains(payload, "__UART_END_"+id) {
		t.Fatalf("unexpected command wrapper %q", payload)
	}
	if tx := expectFrame(t, monitor, "tx"); tx["cwd"] != "/tmp/dir's" || tx["command"] != "pwd" {
		t.Fatal(tx)
	}
	expectFrame(t, monitor, "tx_result")
	uart.rx <- []byte("echo\r\n__UART_BEG")
	uart.rx <- []byte("IN_" + id + "__\r\n0123456\r\n__UART_END_" + id + "__:7\r\n~ # ")
	result := expectFrame(t, reader, "result")
	if result["state"] != "completed" || result["exit_code"] != json.Number("7") || result["output_b64"] != b64([]byte("01234")) || result["output_truncated"] != true || result["output_bytes"] != json.Number("7") {
		t.Fatal(result)
	}
	expectFrame(t, monitor, "rx")
	expectFrame(t, monitor, "rx")
	expectFrame(t, monitor, "completed")
}

func TestTimeoutAndInterrupt(t *testing.T) {
	g, uart := testGateway(t)
	addr := g.listener.Addr().String()
	_, first := request(t, addr, frame{"op": "exec", "command": "sleep 5", "timeout": 0.1})
	id := expectFrame(t, first, "accepted").text("id")
	expectBytes(t, uart)
	if result := expectFrame(t, first, "result"); result["reason"] != "timeout" || result["state"] != "unknown" {
		t.Fatal(result)
	}
	_, retry := request(t, addr, frame{"op": "exec", "command": "pwd"})
	if result := expectFrame(t, retry, "error"); result["error"] != "busy" {
		t.Fatal(result)
	}
	_, interrupt := request(t, addr, frame{"op": "interrupt"})
	if receipt := expectFrame(t, interrupt, "interrupt"); receipt["state"] != "written_to_driver" || receipt["id"] != id {
		t.Fatal(receipt)
	}
	if b := expectBytes(t, uart); !bytes.Equal(b, []byte{3}) {
		t.Fatal(b)
	}
	_, monitor := request(t, addr, frame{"op": "monitor"})
	expectFrame(t, monitor, "monitor")
	uart.rx <- []byte("\n__UART_BEGIN_" + id + "__\n\n__UART_END_" + id + "__:130\n")
	expectFrame(t, monitor, "rx")
	expectFrame(t, monitor, "completed")
	_, status := request(t, addr, frame{"op": "status"})
	state := expectFrame(t, status, "status")
	last := state["last_execution"].(map[string]any)
	if state["shell"] != "idle" || last["interrupt_requested"] != true || last["exit_code"] != json.Number("130") {
		t.Fatal(state)
	}
}

func TestTerminalRedactionAndConfirmation(t *testing.T) {
	g, uart := testGateway(t)
	addr := g.listener.Addr().String()
	_, monitor := request(t, addr, frame{"op": "monitor"})
	expectFrame(t, monitor, "monitor")
	conn, terminal := request(t, addr, frame{"op": "terminal"})
	expectFrame(t, terminal, "terminal")
	expectFrame(t, monitor, "terminal_opened")
	secret := "test-keyboard-input"
	_ = sendFrame(conn, frame{"op": "terminal_write", "data_b64": b64([]byte(secret))})
	if string(expectBytes(t, uart)) != secret {
		t.Fatal("wrong raw terminal bytes")
	}
	expectFrame(t, terminal, "terminal_tx")
	if event := expectFrame(t, monitor, "tx"); event["data_b64"] != nil || event["redacted"] != true {
		t.Fatal(event)
	}
	expectFrame(t, monitor, "tx_result")
	expectFrame(t, terminal, "tx")
	expectFrame(t, terminal, "tx_result")
	_ = sendFrame(conn, frame{"op": "terminal_close"})
	expectFrame(t, terminal, "terminal_closed")
	_, blocked := request(t, addr, frame{"op": "exec", "command": "pwd"})
	if event := expectFrame(t, blocked, "error"); event["error"] != "shell_uncertain" {
		t.Fatal(event)
	}
	_, confirmed := request(t, addr, frame{"op": "terminal_ready", "confirmed": true})
	expectFrame(t, confirmed, "shell_ready")
	log, err := os.ReadFile(g.log.path)
	if err != nil || bytes.Contains(log, []byte(base64.StdEncoding.EncodeToString([]byte(secret)))) || !bytes.Contains(log, []byte(`"redacted":true`)) {
		t.Fatal("terminal input was not redacted", err)
	}
}

func TestPortSelection(t *testing.T) {
	ports := []portInfo{{name: "COM7", usb: true, serial: "ABC"}, {name: "COM34", usb: true, serial: "XYZ"}}
	if choosePort(ports, uartConfig{}) != -1 || choosePort(ports[:1], uartConfig{}) != 0 ||
		choosePort(ports, uartConfig{Port: "COM34"}) != 1 || choosePort(ports, uartConfig{USBSerial: "ABC"}) != 0 {
		t.Fatal("unexpected selection")
	}
}

func TestSSHReverseStatus(t *testing.T) {
	g, _ := testGateway(t)
	server, remote := testListener(t), testListener(t)
	_, hostKey, _ := ed25519.GenerateKey(rand.Reader)
	_, stationKey, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hostKey)
	stationSigner, _ := ssh.NewSignerFromKey(stationKey)
	keys := t.TempDir()
	identity, known := filepath.Join(keys, "station"), filepath.Join(keys, "known_hosts")
	private, err := ssh.MarshalPrivateKey(stationKey, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identity, pem.EncodeToMemory(private), 0600); err != nil {
		t.Fatal(err)
	}
	line := knownhosts.Line([]string{knownhosts.Normalize(server.Addr().String())}, hostSigner.PublicKey())
	if err := os.WriteFile(known, []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(metadata ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if metadata.User() != "station" || !bytes.Equal(key.Marshal(), stationSigner.PublicKey().Marshal()) {
			return nil, os.ErrPermission
		}
		return nil, nil
	}}
	serverConfig.AddHostKey(hostSigner)
	completed := make(chan error, 1)
	go func() { completed <- serveTestForward(server, remote, serverConfig) }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	ended := make(chan error, 1)
	sshPort := server.Addr().(*net.TCPAddr).Port
	remotePort := remote.Addr().(*net.TCPAddr).Port
	go func() {
		_, err := forwardTunnel(ctx, sshConfig{Host: "127.0.0.1", User: "station", Port: sshPort, RemotePort: remotePort,
			IdentityFile: identity, KnownHosts: known}, g.listener.Addr().String(), func(string) { close(ready) })
		ended <- err
	}()
	select {
	case <-ready:
	case err := <-ended:
		t.Fatalf("SSH forward failed: %v", err)
	case <-time.After(4 * time.Second):
		t.Fatal("SSH forward did not start")
	}
	_, reply := request(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort)), frame{"op": "status"})
	if status := expectFrame(t, reply, "status"); status["uart"] != "open" || status["port"] != "COM37" {
		t.Fatal(status)
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(4 * time.Second):
		t.Fatal("SSH forward did not stop")
	}
	select {
	case err := <-completed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("test relay did not stop")
	}
}

func serveTestForward(server, listener net.Listener, config *ssh.ServerConfig) error {
	conn, err := server.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	transport, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return err
	}
	defer transport.Close()
	go func() {
		for channel := range channels {
			_ = channel.Reject(ssh.Prohibited, "fixture has no SSH sessions")
		}
	}()
	request := <-requests
	var address struct {
		Host string
		Port uint32
	}
	remotePort := uint32(listener.Addr().(*net.TCPAddr).Port)
	if request == nil || request.Type != "tcpip-forward" || ssh.Unmarshal(request.Payload, &address) != nil || address.Host != "127.0.0.1" || address.Port != remotePort {
		return io.ErrUnexpectedEOF
	}
	if err := request.Reply(true, nil); err != nil {
		return err
	}
	go ssh.DiscardRequests(requests)
	remote, err := listener.Accept()
	if err != nil {
		return err
	}
	defer remote.Close()
	payload := struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}{address.Host, address.Port, "127.0.0.1", uint32(remote.RemoteAddr().(*net.TCPAddr).Port)}
	stream, streamRequests, err := transport.OpenChannel("forwarded-tcpip", ssh.Marshal(payload))
	if err != nil {
		return err
	}
	defer stream.Close()
	go ssh.DiscardRequests(streamRequests)
	go func() { _, _ = io.Copy(stream, remote); _ = stream.CloseWrite() }()
	_, err = io.Copy(remote, stream)
	return err
}
