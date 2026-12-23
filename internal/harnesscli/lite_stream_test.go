// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package harnesscli

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/openshell"
	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
)

type streamRunner struct {
	argv  []string
	input string
}

func (r *streamRunner) Run(context.Context, ...string) (openshell.Result, error) {
	return openshell.Result{Stdout: "--mcp-registry"}, nil
}

func (r *streamRunner) Stream(_ context.Context, input io.Reader, output, _ io.Writer, args ...string) error {
	r.argv = args
	data, err := io.ReadAll(input)
	r.input = string(data)
	_, _ = io.WriteString(output, "answer\n")
	return err
}

func TestLiteStreamRunsTheAgentsOwnCommands(t *testing.T) {
	runner := &streamRunner{}
	client := &Client{Runtime: runner, AgentRuntime: sandboxpkg.RuntimeNative}
	input := `{"view":true}` + "\n" + `{"service":"computer","method":"post","path":"/mouse/click","json":"{}"}` + "\n"
	var output bytes.Buffer
	if err := client.LiteStream(context.Background(), "box", strings.NewReader(input), &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := `["lite-view"]` + "\n" + `["lite-request","--service","computer","--method","POST","--path","/mouse/click","--json","{}"]` + "\n"
	if runner.input != want || output.String() != "answer\n" {
		t.Fatalf("input = %s, output = %s", runner.input, output.String())
	}
	if !slices.Contains(runner.argv, "--config") || slices.Contains(runner.argv, "-m") {
		t.Fatalf("argv = %q", runner.argv)
	}
}

func TestLiteStreamStopsAtABadRequest(t *testing.T) {
	for _, line := range []string{"nonsense", `{"service":"files","method":"GET","path":"/x"}`} {
		runner := &streamRunner{}
		client := &Client{Runtime: runner, AgentRuntime: sandboxpkg.RuntimeNative}
		if err := client.LiteStream(context.Background(), "box", strings.NewReader(line+"\n"), io.Discard, io.Discard); err == nil {
			t.Errorf("%s was accepted", line)
		}
		if runner.input != "" {
			t.Errorf("%s reached the sandbox as %s", line, runner.input)
		}
	}
}
