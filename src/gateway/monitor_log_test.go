package factory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMonitorLogExecAndTerminal(t *testing.T) {
	start := time.Date(2026, 12, 8, 14, 30, 12, 0, time.FixedZone("Taipei", 8*60*60))
	path := filepath.Join(t.TempDir(), "monitor.log")
	log, err := openMonitorLog(path, "", "COM5", start)
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	log.receive(at(100), []byte("~ "))
	log.receive(at(110), []byte("# "))
	log.event(at(120), "tx", frame{"id": id, "command": "pwd"})
	log.receive(at(130), []byte("wrapped echo\r\n\r\n__UART_BEGIN_"+id[:8]))
	log.receive(at(140), []byte(id[8:]+"__\r\n/mnt/"))
	log.receive(at(150), []byte("ramdisk\r\n\r\n__UART_END_"+id+"__:0\r\n~ # "))
	log.event(at(160), "terminal_opened", frame{})
	log.event(at(170), "tx", frame{"action": "terminal", "data_b64": b64([]byte("non-echoed-secret"))})
	terminal := []byte("\x1b[32m設備\x1b[0m\r\n")
	log.receive(at(180), terminal[:6])
	log.receive(at(190), terminal[6:])
	log.receive(at(200), []byte("typoX\b\r\n"))
	log.event(at(210), "terminal_closed", frame{})
	log.event(at(220), "error", frame{"error": "uart_error", "message": "short write"})
	log.receive(at(230), []byte("last prompt # "))
	log.close()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "# COM5 | Time zone UTC+08:00\n" +
		"[2026-12-08 14:30:12.100] ~ # pwd\n" +
		"[2026-12-08 14:30:12.140] /mnt/ramdisk\n" +
		"[2026-12-08 14:30:12.150] ~ # \n" +
		"[2026-12-08 14:30:12.160] [Terminal opened]\n" +
		"[2026-12-08 14:30:12.180] 設備\n" +
		"[2026-12-08 14:30:12.200] typo\n" +
		"[2026-12-08 14:30:12.210] [Terminal closed]\n" +
		"[2026-12-08 14:30:12.220] uart_error: short write\n" +
		"[2026-12-08 14:30:12.230] last prompt # \n"
	if string(got) != want {
		t.Fatalf("monitor log:\n%s\nwant:\n%s", got, want)
	}
}

func TestMonitorLogLongLineHasOneTimestamp(t *testing.T) {
	trafficPath := filepath.Join(t.TempDir(), "uart.ndjson")
	start := time.Date(2026, 12, 8, 14, 30, 12, 0, time.UTC)
	log, err := openMonitorLog("", trafficPath, "COM3", start)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(log.path) != "monitor.log" || filepath.Dir(filepath.Dir(log.path)) != filepath.Join(filepath.Dir(trafficPath), "COM3") {
		t.Fatal(log.path)
	}
	body := strings.Repeat("x", monitorLineChunk-1) + "設備" + strings.Repeat("y", monitorLineChunk)
	log.receive(start, []byte(body[:monitorLineChunk]))
	log.receive(start.Add(time.Millisecond), []byte(body[monitorLineChunk:]+"\n"))
	log.close()
	got, err := os.ReadFile(log.path)
	if err != nil {
		t.Fatal(err)
	}
	want := "# COM3 | Time zone UTC+00:00\n[2026-12-08 14:30:12.000] " + body + "\n"
	if string(got) != want {
		t.Fatalf("long monitor line differs (got %d bytes, want %d)", len(got), len(want))
	}
}
