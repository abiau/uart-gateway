package factory

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type execution struct {
	id, reason    string
	request       execRequest
	parser        markers
	deadline      time.Time
	changed       chan struct{}
	writeEvidence chan struct{}
	interrupt     bool
}

func (e *execution) notify() {
	select {
	case e.changed <- struct{}{}:
	default:
	}
}

func (e *execution) signalWriteEvidence() {
	if e.writeEvidence != nil {
		close(e.writeEvidence)
		e.writeEvidence = nil
	}
}

func (e *execution) result() frame {
	state := "running"
	var code, reason any
	if e.parser.done {
		state, code = "completed", e.parser.code
	} else if e.reason != "" {
		state, reason = "unknown", e.reason
	}
	output, total := e.parser.collected()
	truncated := total > e.request.maximum
	return frame{"type": "result", "id": e.id, "state": state, "reason": reason,
		"exit_code": code, "output_b64": b64(output), "output_bytes": total,
		"output_complete": e.parser.done && !truncated, "output_truncated": truncated,
		"may_still_be_running": !e.parser.done, "interrupt_requested": e.interrupt, "cwd": e.request.cwd}
}

type subscriber struct {
	events chan frame
	lost   chan struct{}
}

type terminal struct {
	id string
	*subscriber
}

type gateway struct {
	mu         sync.Mutex
	workers    sync.WaitGroup
	done       chan struct{}
	listener   net.Listener
	clients    map[net.Conn]struct{}
	log        *trafficLog
	transcript *monitorLog
	uart       io.ReadWriteCloser
	port       string
	baud       int
	newline    string

	seq            uint64
	lastRX         string
	fault          error
	writing        bool
	shellConfirmed bool
	privateLog     bool
	active, last   *execution
	terminal       *terminal
	subscribers    map[*subscriber]struct{}
}

func startGateway(uart io.ReadWriteCloser, listener net.Listener, log *trafficLog, transcript *monitorLog, port string, baud int, newline string) *gateway {
	g := &gateway{uart: uart, listener: listener, log: log, transcript: transcript, port: port, baud: baud, newline: newline,
		done: make(chan struct{}), clients: make(map[net.Conn]struct{}), subscribers: make(map[*subscriber]struct{})}
	g.workers.Go(g.readUART)
	g.workers.Go(g.accept)
	return g
}

func (g *gateway) close() {
	close(g.done)
	_ = g.listener.Close()
	_ = g.uart.Close()
	g.mu.Lock()
	for conn := range g.clients {
		_ = conn.Close()
	}
	g.mu.Unlock()
	g.workers.Wait()
	if g.transcript != nil {
		g.transcript.close()
	}
	g.log.close()
}

func (g *gateway) accept() {
	for {
		conn, err := g.listener.Accept()
		if err != nil {
			return
		}
		g.mu.Lock()
		select {
		case <-g.done:
			g.mu.Unlock()
			_ = conn.Close()
			return
		default:
		}
		if len(g.clients) >= 16 {
			g.mu.Unlock()
			_ = conn.Close()
			continue
		}
		g.clients[conn] = struct{}{}
		g.mu.Unlock()
		g.workers.Go(func() {
			defer func() {
				_ = conn.Close()
				g.mu.Lock()
				delete(g.clients, conn)
				g.mu.Unlock()
			}()
			g.handle(conn)
		})
	}
}

// 呼叫端持有 mu。磁碟和 Monitor 使用同一個事件順序。
func (g *gateway) event(kind string, event frame) time.Time {
	g.seq++
	at := time.Now()
	event["type"], event["seq"], event["time"] = kind, g.seq, at.UTC().Format(time.RFC3339Nano)
	logEvent := event
	if g.privateLog && (kind == "rx" || kind == "tx" || kind == "tx_result") {
		logEvent = make(frame, len(event))
		for key, value := range event {
			switch key {
			case "data_b64":
				data, _ := base64.StdEncoding.DecodeString(value.(string))
				logEvent["bytes"] = len(data)
			case "command", "cwd":
			default:
				logEvent[key] = value
			}
		}
		logEvent["redacted"] = true
		if kind == "tx" && event["action"] == "terminal" {
			event = logEvent
		}
	}
	g.log.write(logEvent)
	if g.transcript != nil {
		g.transcript.event(at, kind, event)
	}
	for sub := range g.subscribers {
		select {
		case sub.events <- event:
		default:
			g.drop(sub)
		}
	}
	return at
}

func (g *gateway) drop(sub *subscriber) {
	if _, ok := g.subscribers[sub]; ok {
		delete(g.subscribers, sub)
		close(sub.lost)
	}
}

func (g *gateway) subscribe() *subscriber {
	sub := &subscriber{events: make(chan frame, 128), lost: make(chan struct{})}
	g.subscribers[sub] = struct{}{}
	return sub
}

func (g *gateway) fail(err error) {
	if g.fault != nil {
		return
	}
	g.fault = err
	if g.active != nil && !g.active.parser.done {
		g.active.reason = "uart_error"
		g.active.signalWriteEvidence()
		g.active.notify()
	}
	g.event("error", frame{"error": "uart_error", "message": err.Error()})
	if g.terminal != nil {
		g.drop(g.terminal.subscriber)
	}
}

func (g *gateway) readUART() {
	var data [4096]byte
	for {
		n, err := g.uart.Read(data[:])
		select {
		case <-g.done:
			return
		default:
		}
		if n == 0 && err == nil {
			continue
		}
		g.mu.Lock()
		if n > 0 {
			at := g.event("rx", frame{"data_b64": b64(data[:n])})
			g.lastRX = at.UTC().Format(time.RFC3339Nano)
			if g.transcript != nil {
				g.transcript.receive(at, data[:n])
			}
			if e := g.active; e != nil && g.fault == nil && !e.parser.done {
				e.parser.feed(data[:n])
				if e.parser.started {
					e.signalWriteEvidence()
				}
				if e.parser.done {
					e.reason = ""
					if !g.writing {
						g.active = nil
					}
					g.event("completed", frame{"id": e.id, "exit_code": e.parser.code})
					e.notify()
				}
			}
		}
		if err != nil {
			g.fail(err)
		}
		g.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (g *gateway) unavailable() frame {
	if g.fault != nil {
		return errorFrame("uart_unavailable", g.fault.Error())
	}
	select {
	case <-g.done:
		return errorFrame("uart_unavailable", "Gateway 關閉中")
	default:
		return nil
	}
}

func (g *gateway) status() frame {
	g.mu.Lock()
	defer g.mu.Unlock()
	shell, uart := "unknown", "open"
	var last, terminalID, fault, lastRX, logError any
	if g.last != nil {
		last = g.last.result()
		shell = "idle"
	}
	if g.shellConfirmed {
		shell = "idle"
	}
	if g.active != nil {
		shell = "running"
		if g.active.reason != "" {
			shell = "uncertain"
		}
	}
	if g.privateLog {
		shell = "uncertain"
	}
	monitors := len(g.subscribers)
	if g.terminal != nil {
		terminalID, shell = g.terminal.id, "terminal"
		if _, ok := g.subscribers[g.terminal.subscriber]; ok {
			monitors--
		}
	}
	if g.fault != nil {
		fault, shell, uart = g.fault.Error(), "uncertain", "error"
	}
	if err := g.logFailure(); err != nil {
		logError = err.Error()
	}
	if g.lastRX != "" {
		lastRX = g.lastRX
	}
	return frame{"type": "status", "uart": uart, "features": features, "shell": shell, "port": g.port,
		"baudrate": g.baud, "uart_error": fault, "last_rx": lastRX, "log_error": logError,
		"monitor_count": monitors, "last_execution": last, "terminal_id": terminalID, "log_redacted": g.privateLog}
}

// 呼叫端持有 mu。
func (g *gateway) logFailure() error {
	if g.transcript != nil && g.transcript.err != nil {
		return errors.Join(g.log.err, fmt.Errorf("monitor.log: %w", g.transcript.err))
	}
	return g.log.err
}

const maxUARTWriteAttempts = 3

// 只能在持有 mu 時呼叫。等待 Shell 以本次 ID 確認已讀到完整命令列。
func (g *gateway) confirmExecWrite(e *execution) bool {
	if e.parser.started {
		return true
	}
	wait := min(time.Until(e.deadline), time.Second)
	if wait <= 0 || g.fault != nil {
		return false
	}
	evidence := make(chan struct{})
	e.writeEvidence = evidence
	timer := time.NewTimer(wait)
	g.mu.Unlock()
	select {
	case <-evidence:
	case <-timer.C:
	case <-g.done:
	}
	timer.Stop()
	g.mu.Lock()
	e.writeEvidence = nil
	return e.parser.started
}

// 先在 mu 下取得寫入權，再呼叫 transmit。UART 讀取可在寫入期間繼續。
func (g *gateway) transmit(data []byte, id any, action string) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var e *execution
	if action == "" {
		e = g.active
	}
	var n, attempts int
	var err error
	for attempts < maxUARTWriteAttempts && n < len(data) {
		if g.fault != nil {
			err = g.fault
			break
		}
		g.mu.Unlock()
		written, writeErr := g.uart.Write(data[n:])
		g.mu.Lock()
		attempts++
		if written < 0 || written > len(data)-n {
			err = fmt.Errorf("invalid UART write count: %d for %d bytes", written, len(data)-n)
			break
		}
		n += written
		err = writeErr
		// 只有明確回報部分成功才可接著送剩餘 bytes。
		if err != nil || written == 0 || (e != nil && e.parser.started) {
			break
		}
	}
	result := frame{"id": id, "accepted_bytes": n, "requested_bytes": len(data), "write_attempts": attempts}
	if action != "" {
		result["action"] = action
	}
	if err == nil && n != len(data) {
		if e != nil && g.confirmExecWrite(e) {
			result["confirmed_by_shell"] = true
		} else {
			err = fmt.Errorf("%w: %d/%d bytes after %d write attempts", io.ErrShortWrite, n, len(data), attempts)
		}
	}
	g.event("tx_result", result)
	if err != nil {
		g.fail(err)
	}
	g.writing = false
	if g.active != nil && g.active.parser.done && g.fault == nil {
		g.active = nil
	}
	return n, err
}

func (g *gateway) startExec(request execRequest) (*execution, frame) {
	id := newID()
	payload, err := request.payload(id, g.newline)
	if err != nil {
		return nil, errorFrame("invalid_request", err.Error())
	}
	g.mu.Lock()
	if reply := g.unavailable(); reply != nil {
		g.mu.Unlock()
		return nil, reply
	}
	if g.terminal != nil {
		g.mu.Unlock()
		return nil, errorFrame("terminal_busy", "互動終端占用中")
	}
	if g.privateLog {
		g.mu.Unlock()
		return nil, errorFrame("shell_uncertain", "請確認 Shell 就緒後執行 terminal --shell-ready")
	}
	if g.active != nil || g.writing {
		reply := errorFrame("busy", "前次命令尚未確認完成")
		if g.active != nil {
			reply["id"] = g.active.id
		}
		g.mu.Unlock()
		return nil, reply
	}
	e := &execution{id: id, request: request, parser: newMarkers(id, request.maximum),
		deadline: time.Now().Add(request.timeout), changed: make(chan struct{}, 1)}
	g.active, g.last, g.writing = e, e, true
	g.event("tx", frame{"id": id, "command": request.command, "cwd": request.cwd, "data_b64": b64(payload)})
	g.mu.Unlock()
	_, _ = g.transmit(payload, id, "")
	return e, nil
}

func (g *gateway) markUncertain(e *execution, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == e && !e.parser.done && e.reason == "" {
		e.reason = reason
		g.event("uncertain", frame{"id": e.id, "reason": reason})
	}
}

func (g *gateway) exec(conn net.Conn, reader *bufio.Reader, message frame) {
	request, err := parseExec(message)
	if err != nil {
		_ = sendFrame(conn, errorFrame("invalid_request", err.Error()))
		return
	}
	e, reply := g.startExec(request)
	if reply != nil {
		_ = sendFrame(conn, reply)
		return
	}
	defer g.markUncertain(e, "client_disconnected")
	if sendFrame(conn, frame{"type": "accepted", "id": e.id}) != nil {
		return
	}
	timer := time.NewTimer(time.Until(e.deadline))
	defer timer.Stop()
	select {
	case <-e.changed:
	case <-timer.C:
		g.markUncertain(e, "timeout")
	case <-clientDisconnected(reader):
		return
	case <-g.done:
		return
	}
	g.mu.Lock()
	reply = e.result()
	g.mu.Unlock()
	_ = sendFrame(conn, reply)
}

func (g *gateway) interrupt() frame {
	g.mu.Lock()
	if g.terminal != nil {
		g.mu.Unlock()
		return errorFrame("terminal_busy", "請在互動終端按 Ctrl+C")
	}
	if reply := g.unavailable(); reply != nil {
		g.mu.Unlock()
		return reply
	}
	if g.writing {
		g.mu.Unlock()
		return errorFrame("tx_busy", "UART 正在寫入")
	}
	var id any
	if g.active != nil {
		id, g.active.interrupt = g.active.id, true
	}
	data := []byte{3}
	g.writing = true
	g.event("tx", frame{"id": id, "action": "interrupt", "data_b64": b64(data)})
	g.mu.Unlock()
	n, err := g.transmit(data, id, "interrupt")
	reply := frame{"type": "interrupt", "id": id, "state": "written_to_driver", "accepted_bytes": n}
	if err != nil {
		reply["state"], reply["reason"] = "unknown", "uart_error"
	}
	return reply
}

func (g *gateway) monitor(conn net.Conn, reader *bufio.Reader) {
	g.mu.Lock()
	sub := g.subscribe()
	var info any
	if e := g.active; e != nil && !e.parser.done {
		info = frame{"id": e.id, "started": e.parser.started, "command": e.request.command,
			"cwd": e.request.cwd, "prefix_b64": e.parser.prefix()}
	}
	first := frame{"type": "monitor", "next_seq": g.seq + 1, "execution": info}
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.drop(sub); g.mu.Unlock() }()
	if sendFrame(conn, first) != nil {
		return
	}
	disconnect := clientDisconnected(reader)
	for {
		select {
		case <-sub.lost:
			_ = sendFrame(conn, errorFrame("monitor_overflow", "監控資料有缺口，請重新連線"))
			return
		case <-g.done:
			return
		case <-disconnect:
			return
		case message := <-sub.events:
			if sendFrame(conn, message) != nil {
				return
			}
		}
	}
}

func (g *gateway) openTerminal() (*terminal, frame) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if reply := g.unavailable(); reply != nil {
		return nil, reply
	}
	if g.terminal != nil || g.writing || (g.active != nil && g.active.reason == "") {
		return nil, errorFrame("busy", "UART 已有寫入者，請先處理執行中的命令")
	}
	if g.active != nil {
		g.active.reason = "terminal_takeover"
		g.active = nil
	}
	t := &terminal{id: newID()}
	g.terminal, g.shellConfirmed, g.privateLog = t, false, true
	g.event("terminal_opened", frame{"id": t.id, "log_redacted": true})
	t.subscriber = g.subscribe()
	return t, nil
}

func (g *gateway) closeTerminal(t *terminal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.terminal == t {
		g.drop(t.subscriber)
		g.terminal = nil
		g.event("terminal_closed", frame{"id": t.id, "shell": "uncertain", "log_redacted": true})
	}
}

func (g *gateway) writeTerminal(t *terminal, message frame) frame {
	encoded := message.text("data_b64")
	if message["op"] != "terminal_write" || strings.ContainsAny(encoded, "\r\n") {
		return errorFrame("invalid_request", "互動連線只接受 terminal_write 或 terminal_close")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(data) == 0 || len(data) > maxCommand {
		return errorFrame("invalid_request", "互動寫入每筆必須為 1～4096 bytes")
	}
	g.mu.Lock()
	if _, ok := g.subscribers[t.subscriber]; !ok || g.unavailable() != nil {
		g.mu.Unlock()
		return errorFrame("terminal_unavailable", "UART 或終端已失效")
	}
	g.event("tx", frame{"id": t.id, "action": "terminal", "data_b64": b64(data)})
	if _, ok := g.subscribers[t.subscriber]; !ok {
		g.mu.Unlock()
		return errorFrame("terminal_unavailable", "終端 RX 佇列已溢位")
	}
	g.writing = true
	g.mu.Unlock()
	n, err := g.transmit(data, t.id, "terminal")
	if err != nil {
		return errorFrame("uart_error", "互動寫入失敗，可能部分送出")
	}
	return frame{"type": "terminal_tx", "accepted_bytes": n}
}

func (g *gateway) handleTerminal(conn net.Conn, reader *bufio.Reader) {
	t, reply := g.openTerminal()
	if reply != nil {
		_ = sendFrame(conn, reply)
		return
	}
	defer g.closeTerminal(t)
	if sendFrame(conn, frame{"type": "terminal", "id": t.id, "newline": g.newline, "log_redacted": true}) != nil {
		return
	}
	type terminalInput struct {
		message frame
		err     error
	}
	input := make(chan terminalInput)
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		defer close(input)
		for {
			message, err := readFrame(reader)
			if errors.Is(err, io.EOF) {
				return
			}
			select {
			case input <- terminalInput{message, err}:
			case <-finished:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-g.done:
			return
		case <-t.lost:
			_ = sendFrame(conn, errorFrame("terminal_lost", "UART 故障或 RX 佇列溢位"))
			return
		case request, ok := <-input:
			if !ok {
				return
			}
			if request.err != nil {
				_ = sendFrame(conn, errorFrame("invalid_request", request.err.Error()))
				return
			}
			message := request.message
			if message["op"] == "terminal_close" {
				g.closeTerminal(t)
				_ = sendFrame(conn, frame{"type": "terminal_closed", "shell": "uncertain"})
				return
			}
			result := g.writeTerminal(t, message)
			if sendFrame(conn, result) != nil || result["type"] == "error" {
				return
			}
		case event := <-t.events:
			if sendFrame(conn, event) != nil {
				return
			}
		}
	}
}

func (g *gateway) shellReady(message frame) frame {
	g.mu.Lock()
	defer g.mu.Unlock()
	if message["confirmed"] != true {
		return errorFrame("invalid_request", "必須明確確認 Shell 已登入且前景命令已結束")
	}
	if reply := g.unavailable(); reply != nil {
		return reply
	}
	if g.terminal != nil || g.active != nil || g.writing {
		return errorFrame("busy", "請先離開 terminal 並處理待確認的命令")
	}
	g.privateLog, g.shellConfirmed = false, true
	g.event("shell_ready", frame{"confirmed": true})
	return frame{"type": "shell_ready", "confirmed": true}
}

func (g *gateway) handle(conn net.Conn) {
	reader := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	message, err := nextFrame(conn, reader)
	if err != nil {
		return
	}
	if message["op"] == "hello" {
		if sendFrame(conn, frame{"type": "hello", "features": features}) != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		message, err = nextFrame(conn, reader)
		if err != nil {
			return
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	switch message.text("op") {
	case "status":
		_ = sendFrame(conn, g.status())
	case "exec":
		g.exec(conn, reader, message)
	case "monitor":
		g.monitor(conn, reader)
	case "interrupt":
		_ = sendFrame(conn, g.interrupt())
	case "terminal":
		g.handleTerminal(conn, reader)
	case "terminal_ready":
		_ = sendFrame(conn, g.shellReady(message))
	default:
		_ = sendFrame(conn, errorFrame("invalid_request", "未知操作"))
	}
}

const logLimit = 5 << 20

type trafficLog struct {
	file *os.File
	size int64
	path string
	err  error
}

func openLog(path string) (*trafficLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &trafficLog{file: file, size: info.Size(), path: path}, nil
}

func (l *trafficLog) rotate() error {
	l.close()
	for i := 3; i > 0; i-- {
		old := l.path
		if i > 1 {
			old = fmt.Sprintf("%s.%d", l.path, i-1)
		}
		if err := os.Rename(old, fmt.Sprintf("%s.%d", l.path, i)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	next, err := openLog(l.path)
	if err == nil {
		l.file, l.size = next.file, next.size
	}
	return err
}

func (l *trafficLog) write(message frame) {
	if l.err != nil {
		return
	}
	data, err := json.Marshal(message)
	if err != nil {
		l.err = err
		return
	}
	if l.size+int64(len(data)+1) >= logLimit {
		if l.err = l.rotate(); l.err != nil {
			return
		}
	}
	n, err := l.file.Write(append(data, '\n'))
	l.size += int64(n)
	l.err = err
}

func (l *trafficLog) close() {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}
