package factory

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultHost = "127.0.0.1"
	defaultPort = 18081
	maxCommand  = 4096
	maxOutput   = 1 << 20
	maxFrame    = 2 << 20
)

var localAddress = net.JoinHostPort(defaultHost, strconv.Itoa(defaultPort))
var endings = map[string]string{"cr": "\r", "lf": "\n", "crlf": "\r\n"}
var features = []string{"cwd", "terminal"}

type frame map[string]any

func (f frame) text(key string) string {
	value, _ := f[key].(string)
	return value
}

func errorFrame(kind, message string) frame {
	return frame{"type": "error", "error": kind, "message": message}
}

func readFrame(reader *bufio.Reader) (frame, error) {
	var data []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(data)+len(part) > maxFrame {
			return nil, errors.New("NDJSON 訊息過大")
		}
		data = append(data, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("NDJSON 格式不正確")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var message frame
	if err := decoder.Decode(&message); err != nil || message == nil {
		return nil, errors.New("NDJSON 必須為物件")
	}
	return message, nil
}

func sendFrame(conn net.Conn, message frame) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data)+1 > maxFrame {
		return errors.New("NDJSON 訊息過大")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	_, err = conn.Write(append(data, '\n'))
	return err
}

func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

func newID() string {
	var data [16]byte
	rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

func printable(value string) bool {
	return len(value) <= maxCommand && strings.TrimSpace(value) != "" && strings.IndexFunc(value, func(r rune) bool {
		return !unicode.IsPrint(r)
	}) == -1
}

type execRequest struct {
	command string
	cwd     *string
	timeout time.Duration
	maximum int
}

func parseExec(message frame) (execRequest, error) {
	request := execRequest{command: message.text("command"), timeout: 10 * time.Second, maximum: maxOutput}
	if !printable(request.command) {
		return request, errors.New("command 必須為非空單行文字，不可含控制字元")
	}
	if value := message["cwd"]; value != nil {
		cwd, ok := value.(string)
		if !ok || !printable(cwd) {
			return request, errors.New("cwd 必須為非空單行 IPCam 路徑")
		}
		request.cwd = &cwd
	}
	if value, exists := message["timeout"]; exists {
		number, ok := value.(json.Number)
		seconds, err := number.Float64()
		if !ok || err != nil || seconds < 0.1 || seconds > 300 {
			return request, errors.New("timeout 必須為 0.1～300 秒")
		}
		request.timeout = time.Duration(seconds * float64(time.Second))
	}
	if value, exists := message["max_output"]; exists {
		number, ok := value.(json.Number)
		maximum, err := number.Int64()
		if !ok || err != nil || maximum < 1 || maximum > maxOutput {
			return request, errors.New("max_output 必須為 1～1048576 bytes")
		}
		request.maximum = int(maximum)
	}
	return request, nil
}

func quoteShell(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func (r execRequest) payload(id, newline string) ([]byte, error) {
	command := r.command
	if r.cwd != nil {
		cwd := *r.cwd
		if strings.HasPrefix(cwd, "-") {
			cwd = "./" + cwd
		}
		command = "CDPATH= cd " + quoteShell(cwd) + " && exec sh -c " + quoteShell(command)
	}
	wire := fmt.Sprintf(`( trap ':' INT; set -- '%s'; printf '\n__UART_BEGIN_%%s__\n' "$1"; sh -c %s </dev/null 2>&1 && _uart_rc=0 || _uart_rc=$?; printf '\n__UART_END_%%s__:%%s\n' "$1" "$_uart_rc" )`, id, quoteShell(command)) + endings[newline]
	if len(wire) > maxCommand || strings.Contains(wire, "__UART_BEGIN_"+id+"__") || strings.Contains(wire, "__UART_END_"+id+"__:") {
		return nil, errors.New("含包裝的命令超過 4096 bytes 或包含保留標記")
	}
	return []byte(wire), nil
}

type markers struct {
	begin, beginCR, end []byte
	maximum             int
	started, done       bool
	lineStart           bool
	code, total         int
	pending, output     []byte
	tail                [2]byte
}

func newMarkers(id string, maximum int) markers {
	begin := "__UART_BEGIN_" + id + "__"
	return markers{begin: []byte(begin + "\n"), beginCR: []byte(begin + "\r\n"),
		end: []byte("__UART_END_" + id + "__:"), maximum: maximum}
}

func (m *markers) appendOutput(b byte) {
	m.tail = [2]byte{m.tail[1], b}
	m.total++
	if len(m.output) < m.maximum {
		m.output = append(m.output, b)
	}
}

func (m *markers) feed(data []byte) {
	for _, b := range data {
		if m.done {
			return
		}
		if !m.lineStart {
			if m.started {
				m.appendOutput(b)
			}
			m.lineStart = b == '\n'
			continue
		}
		m.pending = append(m.pending, b)
		if !m.started {
			if bytes.Equal(m.pending, m.begin) || bytes.Equal(m.pending, m.beginCR) {
				m.started = true
				m.pending = m.pending[:0]
			} else if !bytes.HasPrefix(m.begin, m.pending) && !bytes.HasPrefix(m.beginCR, m.pending) {
				m.pending = m.pending[:0]
				m.lineStart = b == '\n'
			}
			continue
		}
		if bytes.HasPrefix(m.end, m.pending) {
			continue
		}
		if suffix, found := bytes.CutPrefix(m.pending, m.end); found {
			digits := bytes.TrimSuffix(bytes.TrimSuffix(suffix, []byte("\n")), []byte("\r"))
			if validExitDigits(digits) {
				if b != '\n' {
					continue
				}
				if code, err := strconv.Atoi(string(digits)); err == nil && code <= 255 {
					m.finish(code)
					return
				}
			}
		}
		for _, pending := range m.pending {
			m.appendOutput(pending)
		}
		m.pending = m.pending[:0]
		m.lineStart = b == '\n'
	}
}

func validExitDigits(digits []byte) bool {
	return len(digits) <= 3 && bytes.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

func (m *markers) finish(code int) {
	m.done, m.code = true, code
	m.pending = m.pending[:0]
	if m.tail[1] == '\n' {
		m.total--
		if m.tail[0] == '\r' {
			m.total--
		}
	}
	m.output = m.output[:min(m.total, m.maximum)]
}

func (m *markers) collected() ([]byte, int) {
	if !m.started || len(m.pending) == 0 {
		return m.output, m.total
	}
	keep := min(len(m.pending), m.maximum-len(m.output))
	return append(bytes.Clone(m.output), m.pending[:keep]...), m.total + len(m.pending)
}

func (m *markers) prefix() string {
	if !m.started {
		if m.lineStart {
			return b64(append([]byte("\n"), m.pending...))
		}
		return ""
	}
	var prefix []byte
	if m.tail == [2]byte{'\r', '\n'} {
		prefix = []byte("\r\n")
	} else if m.tail[1] == '\r' || m.tail[1] == '\n' {
		prefix = []byte{m.tail[1]}
	}
	return b64(append(prefix, m.pending...))
}

func clientDisconnected(reader *bufio.Reader) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		_, _ = reader.ReadByte()
		close(done)
	}()
	return done
}

func nextFrame(conn net.Conn, reader *bufio.Reader) (frame, error) {
	message, err := readFrame(reader)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = sendFrame(conn, errorFrame("invalid_request", err.Error()))
	}
	return message, err
}
