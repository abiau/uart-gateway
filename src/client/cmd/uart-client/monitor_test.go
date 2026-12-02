package main

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

type writeCounter struct {
	bytes.Buffer
	writes int
}

func (w *writeCounter) Write(p []byte) (int, error) {
	w.writes++
	return w.Buffer.Write(p)
}

func TestMonitorBatchDeliversOutputBeforeInvalidFrame(t *testing.T) {
	wire := `{"type":"monitor"}` + "\n" +
		`{"type":"rx","data_b64":"YQ=="}` + "\n" +
		`{"type":"rx","data_b64":"Yg=="}` + "\n" +
		"{invalid}\n"
	tests := []struct {
		options options
		want    string
	}{
		{options{}, "ab"},
		{options{full: true}, "RX  ab\n"},
		{options{json: true}, `"data_b64":"Yg=="`},
	}
	for _, tc := range tests {
		var out, diagnostics writeCounter
		code, err := renderMonitor(bufio.NewReader(strings.NewReader(wire)), tc.options, &out, &diagnostics)
		if code != 2 || err == nil || !strings.Contains(out.String(), tc.want) || out.writes != 1 {
			t.Fatalf("%+v: exit=%d err=%v writes=%d output=%q", tc.options, code, err, out.writes, out.String())
		}
	}
}
