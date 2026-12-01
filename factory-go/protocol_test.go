package factory

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMarkersAtEverySplit(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	output := []byte("invalid\r\n__UART_END_" + id + "__:256\r\n\xff\x00last")
	wire := append([]byte("echo\r\n__UART_BEGIN_"+id+"__\r\n"), output...)
	wire = append(wire, []byte("\r\n__UART_END_"+id+"__:7\r\n~ # ")...)
	for split := range len(wire) + 1 {
		m := newMarkers(id, 1024)
		m.feed(wire[:split])
		m.feed(wire[split:])
		data, size := m.collected()
		if !m.done || m.code != 7 || !bytes.Equal(data, output) || size != len(output) {
			t.Fatalf("split %d: done=%t exit=%d size=%d output=%q", split, m.done, m.code, size, data)
		}
	}
}

func TestShellPayloadCwdScope(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX sh is unavailable")
	}
	root := t.TempDir()
	cwd := "-with a quote' and $PATH"
	if err := os.Mkdir(filepath.Join(root, cwd), 0700); err != nil {
		t.Fatal(err)
	}
	request := execRequest{command: "printf '%s' \"${PWD##*/}\"", cwd: &cwd}
	const id = "0123456789abcdef0123456789abcdef"
	payload, err := request.payload(id, "lf")
	if err != nil {
		t.Fatal(err)
	}
	run := func(payload []byte) *markers {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), sh, "-c", string(payload)+"printf 'original=%s\\n' \"${PWD##*/}\"")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CDPATH=/")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("shell exited: %v, %q", err, output)
		}
		if !bytes.Contains(output, []byte("original="+filepath.Base(root))) {
			t.Fatalf("parent directory changed: %q", output)
		}
		m := newMarkers(id, maxOutput)
		m.feed(output)
		return &m
	}
	result := run(payload)
	if !result.done || result.code != 0 || string(result.output) != cwd {
		t.Fatalf("scoped command: %q exit=%d", result.output, result.code)
	}
	missing := "./missing"
	request.cwd, request.command = &missing, "printf MUST_NOT_RUN; printf ALSO_MUST_NOT_RUN"
	payload, err = request.payload(id, "lf")
	if err != nil {
		t.Fatal(err)
	}
	result = run(payload)
	if !result.done || result.code == 0 || bytes.Contains(result.output, []byte("MUST_NOT_RUN")) {
		t.Fatalf("missing cwd: %q exit=%d", result.output, result.code)
	}
}

func TestExecRequestValidation(t *testing.T) {
	for _, wire := range []string{
		`{"command":"pwd","cwd":"/tmp\n"}`,
		`{"command":"pwd","timeout":true}`,
		`{"command":"pwd","timeout":1e999}`,
		`{"command":"pwd","max_output":1.0}`,
		`{"command":"pwd","max_output":1048577}`,
	} {
		msg, err := readFrame(bufio.NewReader(strings.NewReader(wire + "\n")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseExec(msg); err == nil {
			t.Fatalf("accepted %s", wire)
		}
	}
	if _, err := (execRequest{command: strings.Repeat("x", maxCommand)}).payload("id", "cr"); err == nil {
		t.Fatal("oversized wrapped command was accepted")
	}
}
