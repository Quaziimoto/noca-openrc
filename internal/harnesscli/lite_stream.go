// SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
// SPDX-License-Identifier: Apache-2.0

package harnesscli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/NVIDIA/NOCA/internal/sandboxpkg"
)

// Starting noca-agent takes seconds, a request takes milliseconds. This loop runs
// the agent's own command line once per input line, so each request keeps the same
// checks and the same record as `noca task send`.
const liteStreamLoop = `import json, sys
from noca_agent.cli import main
options = sys.argv[1:]
print(json.dumps({"ok": True, "ready": True}), flush=True)
for line in sys.stdin:
    main(options + json.loads(line))
    sys.stdout.flush()
`

const maxStreamLine = 16 << 20

type streamer interface {
	Stream(ctx context.Context, input io.Reader, output, diagnostics io.Writer, args ...string) error
}

// StreamRequest is one input line: a service request, or a screenshot.
type StreamRequest struct {
	Service string `json:"service"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	JSON    string `json:"json"`
	Timeout int    `json:"timeout"`
	View    bool   `json:"view"`
}

// LiteStream answers each JSON line of input with one JSON line of output, in order.
func (c *Client) LiteStream(ctx context.Context, target string, input io.Reader, output, diagnostics io.Writer) error {
	if c.AgentRuntime != sandboxpkg.RuntimeNative {
		return errors.New("lite commands require a current native-agent Lite sandbox; recreate with noca sandbox create --lite")
	}
	runtime, ok := c.Runtime.(streamer)
	if !ok {
		return errors.New("this runtime cannot keep a sandbox command open")
	}
	agent, err := c.nativeAgentArgv(ctx, target, "")
	if err != nil {
		return err
	}
	argv := []string{"sandbox", "exec", "-n", target, noTTYFlag, "--",
		"sh", "-c", nativeEnvironmentPrefix + "exec \"$@\"", "noca-native", agent[0], "-c", liteStreamLoop}
	argv = append(argv, agent[3:]...) // Without "python3 -m noca_agent".
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	failed := make(chan error, 1)
	go func() {
		err := forwardRequests(input, writer)
		writer.Close()
		if err != nil {
			cancel()
		}
		failed <- err
	}()
	runErr := runtime.Stream(ctx, reader, output, diagnostics, argv...)
	reader.CloseWithError(io.ErrClosedPipe)
	select {
	case err := <-failed:
		if err != nil {
			return err
		}
	default: // The command ended while the input was still open.
	}
	return runErr
}

func forwardRequests(input io.Reader, output io.Writer) error {
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, maxStreamLine)
	encoder := json.NewEncoder(output)
	for lines.Scan() {
		var req StreamRequest
		if err := json.Unmarshal(lines.Bytes(), &req); err != nil {
			return fmt.Errorf("invalid request line: %w", err)
		}
		args := []string{"lite-view"}
		if !req.View {
			var err error
			args, err = liteRequestArgs(LiteRequest{Service: req.Service, Method: req.Method, Path: req.Path, JSON: req.JSON, Timeout: req.Timeout})
			if err != nil {
				return err
			}
		}
		if err := encoder.Encode(args); err != nil {
			return err
		}
	}
	return lines.Err()
}
