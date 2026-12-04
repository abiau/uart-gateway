package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestHelpCLI(t *testing.T) {
	for _, test := range []struct {
		args    []string
		command string
		count   int
		asJSON  bool
	}{
		{[]string{"-h"}, "", 5, false},
		{[]string{"--help", "--json"}, "", 5, true},
		{[]string{"help", "--json"}, "", 5, true},
		{[]string{"help", "exec", "--json"}, "exec", 1, true},
		{[]string{"exec", "--help"}, "exec", 1, false},
		{[]string{"status", "--json", "-h"}, "status", 1, true},
	} {
		o, err := parse(test.args)
		if err != nil || !o.help || o.op != test.command || o.json != test.asJSON {
			t.Fatalf("%v: %+v, %v", test.args, o, err)
		}
		var output bytes.Buffer
		if err := printHelp(&output, o.op, o.json); err != nil {
			t.Fatal(err)
		}
		if !test.asJSON {
			if !strings.Contains(output.String(), "用法") {
				t.Fatal(output.String())
			}
			continue
		}
		var doc struct {
			Version  int           `json:"schema_version"`
			Options  []helpOption  `json:"global_options"`
			Commands []commandHelp `json:"commands"`
		}
		if err := json.Unmarshal(output.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Version != 1 || len(doc.Options) != 2 || len(doc.Commands) != test.count {
			t.Fatalf("%v: %+v", test.args, doc)
		}
		if test.command != "" && doc.Commands[0].Name != test.command {
			t.Fatalf("%v: got help for %q", test.args, doc.Commands[0].Name)
		}
	}
}

func TestHelpExamplesUseAcceptedArguments(t *testing.T) {
	for _, cmd := range helpCommands {
		if len(cmd.Examples) == 0 || len(cmd.Exits) == 0 || len(cmd.Fields) == 0 {
			t.Fatalf("%s: missing examples, exits or fields", cmd.Name)
		}
		for _, args := range cmd.Examples {
			o, err := parse(args)
			if err != nil || o.op != cmd.Name || o.help {
				t.Fatalf("%s %v: %+v, %v", cmd.Name, args, o, err)
			}
		}
	}
	if _, err := parse([]string{"help", "unknown"}); err == nil {
		t.Fatal("accepted help for an unknown command")
	}
	if _, err := parse([]string{"--json", "exec", "pwd"}); err == nil {
		t.Fatal("accepted an exec output option before the command")
	}
	o, err := parse([]string{"exec", "--", "--help"})
	if err != nil || o.help || o.command != "--help" {
		t.Fatalf("literal command: %+v, %v", o, err)
	}
}
