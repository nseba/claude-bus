// Command claude-bus is the daemon and CLI of the claude-bus coordination bus.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nseba/claude-bus/internal/api"
	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/mcp"
	"github.com/nseba/claude-bus/internal/store"
)

var version = "dev"

var (
	flagSession string
	flagJSON    bool
)

// exitError carries a process exit code through cobra.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

func main() {
	api.Version = version
	mcp.Version = version
	root := &cobra.Command{
		Use:           "claude-bus",
		Short:         "Local coordination bus for Claude Code sessions",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&flagSession, "session", "", "session id (default: $CLAUDE_BUS_SESSION, $CLAUDE_CODE_SESSION_ID, human:<user>)")
	root.PersistentFlags().BoolVar(&flagJSON, "json", false, "print JSON")
	root.AddCommand(daemonCmd(), uiCmd(), installPluginCmd(), mcpStdioCmd(), whoCmd(), postCmd(), readCmd(), waitCmd(), logCmd(), tailCmd(), leaseCmd(), runCmd(), noteCmd(), continuityCmd(),
		hookCmd(), installHooksCmd(), doctorCmd(), mcpConfigCmd(), mcpHeadersCmd())
	if err := root.Execute(); err != nil {
		var ee exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		fmt.Fprintln(os.Stderr, "claude-bus:", err)
		os.Exit(1)
	}
}

// sessionID resolves the identity used for CLI calls.
func sessionID() string {
	for _, v := range []string{flagSession, os.Getenv("CLAUDE_BUS_SESSION"), os.Getenv("CLAUDE_CODE_SESSION_ID")} {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return "human:" + config.UserName()
}

func newClient() *client.Client { return client.New() }

func ctx() context.Context { return context.Background() }

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func formatMessage(m store.Message) string {
	from := m.From
	if from == "" {
		from = m.SessionID
	}
	t := m.CreatedAt.Local().Format("15:04")
	switch m.Kind {
	case "event":
		return fmt.Sprintf("%s [%s] * %s", t, m.Channel, m.Body)
	case "request":
		return fmt.Sprintf("%s [%s] #%d %s REQUEST: %s", t, m.Channel, m.Seq, from, m.Body)
	case "reply":
		return fmt.Sprintf("%s [%s] #%d %s (re #%d): %s", t, m.Channel, m.Seq, from, deref(m.ReplyTo), m.Body)
	default:
		return fmt.Sprintf("%s [%s] #%d %s: %s", t, m.Channel, m.Seq, from, m.Body)
	}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
