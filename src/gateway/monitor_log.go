package factory

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const monitorLineChunk = 64 << 10

type monitorLog struct {
	path   string
	file   *os.File
	writer *bufio.Writer
	zone   *time.Location
	err    error

	line      []byte
	lineAt    time.Time
	blankAt   time.Time
	continued bool
	escape    ansiState
	execution *markers
	started   bool
}

func openMonitorLog(path, trafficPath, port string, started time.Time) (*monitorLog, error) {
	if path == "" {
		root := filepath.Join(filepath.Dir(trafficPath), port)
		if err := os.MkdirAll(root, 0700); err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp(root, started.Format("20060102-150405")+"-")
		if err != nil {
			return nil, err
		}
		path = filepath.Join(dir, "monitor.log")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	_, offset := started.Zone()
	log := &monitorLog{path: path, file: file, writer: bufio.NewWriter(file), zone: time.FixedZone("", offset)}
	fmt.Fprintf(log.writer, "# %s | Time zone UTC%s\n", port, started.Format("-07:00"))
	if err := log.writer.Flush(); err != nil {
		_ = file.Close()
		return nil, err
	}
	return log, nil
}

func (l *monitorLog) flush() {
	if l.err == nil {
		l.err = l.writer.Flush()
	}
}

func (l *monitorLog) stamp(at time.Time) {
	fmt.Fprintf(l.writer, "[%s] ", at.In(l.zone).Format("2006-01-02 15:04:05.000"))
}

func (l *monitorLog) flushBlank() {
	if !l.blankAt.IsZero() {
		l.stamp(l.blankAt)
		_ = l.writer.WriteByte('\n')
		l.blankAt = time.Time{}
	}
}

func (l *monitorLog) receive(at time.Time, data []byte) {
	if l.err != nil {
		return
	}
	for _, b := range data {
		if b != '\r' && b != '\n' && len(l.line) > 0 && l.line[len(l.line)-1] == '\r' {
			if l.continued || len(bytes.TrimRight(l.line, "\r")) > 0 {
				l.endLine()
			} else {
				l.line = l.line[:0]
				l.lineAt = time.Time{}
			}
		}
		if l.lineAt.IsZero() {
			l.lineAt = at
		}
		if b == '\n' {
			l.endLine()
			continue
		}
		l.line = append(l.line, b)
		if len(l.line) >= monitorLineChunk {
			// 保留同一行的時間戳，也避免拆開尾端仍未收齊的 UTF-8 字元。
			r, size := utf8.DecodeLastRune(l.line)
			if r != utf8.RuneError || size > 1 || len(l.line) >= monitorLineChunk+utf8.UTFMax-1 {
				l.writeChunk(false)
			}
		}
	}
	l.flush()
}

func (l *monitorLog) endLine() {
	defer func() {
		l.line = l.line[:0]
		l.lineAt = time.Time{}
		l.continued = false
		l.escape = ansiText
	}()
	if l.execution != nil && !l.continued {
		// Marker 必須是完整的一行，回顯中的字串不算。
		line := bytes.TrimSuffix(l.line, []byte("\r"))
		if !l.started {
			l.started = bytes.Equal(line, bytes.TrimSuffix(l.execution.begin, []byte("\n")))
			return
		}
		if digits, ok := bytes.CutPrefix(line, l.execution.end); ok && validExitDigits(digits) {
			if code, err := strconv.Atoi(string(digits)); err == nil && code <= 255 {
				l.execution = nil
				l.blankAt = time.Time{}
				return
			}
		}
		if len(bytes.TrimRight(line, "\r")) == 0 {
			// END marker 前的分隔換行不顯示。更早的空行屬於輸出。
			l.flushBlank()
			l.blankAt = l.lineAt
			return
		}
	}
	l.writeChunk(true)
}

func (l *monitorLog) writeChunk(final bool) {
	if l.execution != nil && !l.started {
		// 命令開始標記前是包裝命令的回顯。
		l.line = l.line[:0]
		l.continued = !final
		return
	}
	l.flushBlank()
	if !l.continued {
		l.stamp(l.lineAt)
	}
	_, _ = l.writer.Write(l.escape.plain(l.line))
	if final {
		_ = l.writer.WriteByte('\n')
	}
	l.line = l.line[:0]
	l.continued = !final
}

func (l *monitorLog) finishLine() {
	l.flushBlank()
	if !l.lineAt.IsZero() {
		// 收尾時可能只有提示符，或收到一半的輸出。
		l.writeChunk(true)
		l.lineAt = time.Time{}
		l.escape = ansiText
	}
}

func (l *monitorLog) event(at time.Time, kind string, event frame) {
	if l.err != nil {
		return
	}
	var note string
	switch kind {
	case "tx":
		switch event.text("action") {
		case "terminal":
			return // 互動只留下設備的畫面輸出。未回顯的按鍵不進文字檔。
		case "interrupt":
			if l.execution != nil && !l.started {
				l.finishLine()
				l.execution = nil
			}
			note = "Ctrl+C"
		default:
			command := event.text("command")
			if cwd, ok := event["cwd"].(*string); ok && cwd != nil {
				command = "[cwd=" + *cwd + "] " + command
			}
			l.receive(at, []byte(command+"\n"))
			m := newMarkers(event.text("id"), 0)
			l.execution, l.started = &m, false
			return
		}
	case "terminal_opened":
		l.finishLine()
		l.execution = nil
		note = "[Terminal opened]"
	case "terminal_closed":
		note = "[Terminal closed]"
	case "error":
		note = event.text("error") + ": " + event.text("message")
	case "uncertain":
		note = "[Command result unknown: " + event.text("reason") + "]"
	default:
		return
	}
	l.finishLine()
	l.stamp(at)
	_, _ = fmt.Fprintln(l.writer, strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(note))
	l.flush()
}

func (l *monitorLog) close() {
	if l.err == nil {
		l.finishLine()
		l.flush()
	}
	_ = l.file.Close()
}

type ansiState uint8

const (
	ansiText ansiState = iota
	ansiEscape
	ansiCSI
	ansiString
	ansiStringEscape
	ansiIntermediate
)

func (state *ansiState) plain(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		raw = raw[size:]
		switch *state {
		case ansiText:
			switch {
			case r == '\x1b':
				*state = ansiEscape
			case r == '\b':
				_, n := utf8.DecodeLastRune(out)
				out = out[:len(out)-n]
			case r == '\t' || (r >= ' ' && (r < '\x7f' || r > '\x9f')):
				out = utf8.AppendRune(out, r)
			}
		case ansiEscape:
			switch r {
			case '[':
				*state = ansiCSI
			case ']', 'P', 'X', '^', '_':
				*state = ansiString
			default:
				if r >= ' ' && r <= '/' {
					*state = ansiIntermediate
				} else {
					*state = ansiText
				}
			}
		case ansiCSI:
			if r >= '@' && r <= '~' {
				*state = ansiText
			}
		case ansiString:
			if r == '\a' {
				*state = ansiText
			} else if r == '\x1b' {
				*state = ansiStringEscape
			}
		case ansiStringEscape:
			if r == '\\' {
				*state = ansiText
			} else {
				*state = ansiString
			}
		case ansiIntermediate:
			if r >= '0' && r <= '~' {
				*state = ansiText
			}
		}
	}
	return out
}
