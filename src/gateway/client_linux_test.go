package factory

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestClientTerminalPTY(t *testing.T) {
	binary := os.Getenv("UART_CLIENT_BIN")
	if binary == "" {
		t.Skip("set UART_CLIENT_BIN to the Linux client executable")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	fd := int(slave.Fd())
	before, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	g, uart := testGateway(t)
	port := strconv.Itoa(g.listener.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--port", port, "terminal")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	lines := make(chan []byte, 8)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(master)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
	}()
	waitOutput := func(want string) {
		t.Helper()
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("terminal closed before %q", want)
				}
				if bytes.Contains(line, []byte(want)) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("terminal timed out waiting for %q", want)
			}
		}
	}
	sendKey := func(data []byte) {
		t.Helper()
		if _, err := master.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	waitOutput("Ctrl+C")
	uart.rx <- []byte("UART device output\n")
	waitOutput("UART device output")
	sendKey([]byte("pwd\r"))
	var data []byte
	for len(data) < 4 {
		data = append(data, expectBytes(t, uart)...)
	}
	if !bytes.Equal(data, []byte("pwd\r")) {
		t.Fatalf("keyboard bytes = %x", data)
	}
	sendKey([]byte{3})
	if b := expectBytes(t, uart); !bytes.Equal(b, []byte{3}) {
		t.Fatalf("Ctrl+C bytes = %x", b)
	}
	sendKey([]byte{0x1d})
	waitOutput("已離開終端")
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	after, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil || *before != *after {
		t.Fatalf("terminal attributes not restored: before=%+v after=%+v err=%v", before, after, err)
	}
	select {
	case b := <-uart.tx:
		t.Fatalf("Ctrl+] unexpectedly sent UART bytes %x", b)
	default:
	}
}
