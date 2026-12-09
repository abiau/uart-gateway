package factory

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

type uartOpener func(string, int) (io.ReadWriteCloser, error)

func openGateway(address, logPath, monitorPath, port string, baud int, newline string, open uartOpener) (*gateway, error) {
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return nil, fmt.Errorf("無法監聽 %s：%w", address, err)
	}
	uart, err := open(port, baud)
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("無法開啟 %s：%w", port, err)
	}
	traffic, err := openLog(logPath)
	if err != nil {
		_ = uart.Close()
		_ = listener.Close()
		return nil, fmt.Errorf("無法開啟 UART 紀錄：%w", err)
	}
	transcript, err := openMonitorLog(monitorPath, logPath, port, time.Now())
	if err != nil {
		traffic.close()
		_ = uart.Close()
		_ = listener.Close()
		return nil, fmt.Errorf("無法開啟 Monitor 文字紀錄：%w", err)
	}
	return startGateway(uart, listener, traffic, transcript, port, baud, newline), nil
}

func runServer(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, open uartOpener) int {
	flags := flag.NewFlagSet("uart-server", flag.ContinueOnError)
	flags.SetOutput(stderr)
	host := flags.String("host", defaultHost, "TCP 監聽位址")
	port := flags.Int("port", defaultPort, "TCP 連接埠")
	serial := flags.String("serial", "COM3", "Windows COM 埠")
	baud := flags.Int("baud", 115200, "UART 鮑率")
	newline := flags.String("newline", "cr", "Shell 換行格式（cr、lf 或 crlf）")
	logPath := flags.String("log", "logs/uart.ndjson", "UART 紀錄路徑")
	monitorPath := flags.String("monitor-log", "", "Monitor 文字紀錄路徑（預設依 COM 埠及本次啟動時間建立）")
	stopOnInputClose := flags.Bool("stop-on-stdin-close", false, "啟動器關閉標準輸入時結束並寫完紀錄")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	com := strings.ToUpper(strings.TrimSpace(*serial))
	if flags.NArg() != 0 || !comName.MatchString(com) || *port < 0 || *port > 65535 ||
		!validUARTSettings(*baud, *newline) || *logPath == "" {
		fmt.Fprintln(stderr, "參數無效，請使用 uart-server --help")
		return 2
	}
	address := net.JoinHostPort(*host, strconv.Itoa(*port))
	g, err := openGateway(address, *logPath, *monitorPath, com, *baud, *newline, open)
	if err != nil {
		fmt.Fprintf(stderr, "啟動失敗：%v\n", err)
		return 2
	}
	defer g.close()
	fmt.Fprintf(stdout, "UART %s %d 8N1 → %s\n", com, *baud, g.listener.Addr())
	var parentDone <-chan struct{}
	if *stopOnInputClose {
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, stdin)
			close(done)
		}()
		parentDone = done
	}
	select {
	case <-ctx.Done():
	case <-parentDone:
	}
	return 0
}
