package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/mcp"
)

// mcpStdioCmd bridges a stdio MCP client (the Claude Code plugin) to the
// daemon's stateless /mcp endpoint. It resolves the URL and token like every
// other client command, so the same plugin config works on the host and in
// devcontainers without per-environment URLs or a headersHelper.
func mcpStdioCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "mcp-stdio",
		Short:  "Serve the bus MCP tools over stdio by proxying to the daemon (used by the Claude Code plugin)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// This process lives exactly as long as the Claude session that
			// started it, so it keeps the session present on the bus while
			// Claude is idle and no hook fires.
			stop := make(chan struct{})
			defer close(stop)
			go keepAlive(os.Getenv("CLAUDE_CODE_SESSION_ID"), keepAliveEvery, stop)
			return proxyMCP(os.Stdin, os.Stdout, config.ClientURL()+"/mcp")
		},
	}
}

// keepAliveEvery is well under the default presence TTL (90s) so one missed
// beat does not expire the session.
const keepAliveEvery = 25 * time.Second

// keepAlive heartbeats the session until stop closes. It never registers a
// session: the hooks do that, and a session that ended explicitly (/clear,
// exit) must stay ended. Errors are ignored; the next beat retries, which
// also covers daemon restarts.
func keepAlive(session string, every time.Duration, stop <-chan struct{}) {
	if session == "" || os.Getenv("CLAUDE_BUS_KEEPALIVE") == "0" {
		return
	}
	cl := client.New()
	cl.HTTP = &http.Client{Timeout: 5 * time.Second}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			_ = cl.Heartbeat(context.Background(), session, "")
		}
	}
}

func proxyMCP(in io.Reader, out io.Writer, endpoint string) error {
	tok, _ := config.ClientToken()
	hc := &http.Client{Timeout: 6 * time.Minute} // bus_wait may block up to 5 minutes
	enc := json.NewEncoder(out)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var probe struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(line, &probe)
		isRequest := len(probe.ID) > 0 && string(probe.ID) != "null" && probe.Method != ""
		resp, err := forwardMCP(hc, endpoint, tok, line)
		if err != nil {
			if isRequest {
				_ = enc.Encode(rpcError(probe.ID, err))
			}
			continue
		}
		if len(resp) > 0 {
			if _, err := out.Write(append(bytes.TrimSpace(resp), '\n')); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

func forwardMCP(hc *http.Client, endpoint, tok string, body []byte) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderHost, config.HostName())
	if sid := os.Getenv("CLAUDE_CODE_SESSION_ID"); sid != "" {
		req.Header.Set(mcp.HeaderSession, sid)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("claude-bus daemon unreachable at %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent:
		return nil, nil // notification acknowledged
	case resp.StatusCode >= 300:
		return nil, fmt.Errorf("claude-bus daemon: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return lastSSEData(data), nil
	}
	return data, nil
}

// lastSSEData extracts the final data payload of an SSE body.
func lastSSEData(b []byte) []byte {
	var last []byte
	for _, l := range bytes.Split(b, []byte("\n")) {
		if rest, ok := bytes.CutPrefix(l, []byte("data:")); ok {
			last = bytes.TrimSpace(rest)
		}
	}
	return last
}

func rpcError(id json.RawMessage, err error) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": err.Error()}}
}
