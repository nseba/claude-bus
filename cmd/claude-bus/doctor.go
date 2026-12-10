package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/hooks"
)

func doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check connectivity, token, config, hooks and clock",
		RunE: func(cmd *cobra.Command, args []string) error {
			failed := 0
			ok := func(f string, a ...any) { fmt.Printf("  ok    "+f+"\n", a...) }
			warn := func(f string, a ...any) { fmt.Printf("  warn  "+f+"\n", a...) }
			bad := func(f string, a ...any) { failed++; fmt.Printf("  FAIL  "+f+"\n", a...) }

			fmt.Println("client")
			u := config.ClientURL()
			ok("bus url %s (from %s)", u, sourceOf("CLAUDE_BUS_URL", "default"))
			tokSrc := "CLAUDE_BUS_TOKEN"
			if os.Getenv("CLAUDE_BUS_TOKEN") == "" {
				tokSrc = os.Getenv("CLAUDE_BUS_TOKEN_FILE")
				if tokSrc == "" {
					tokSrc = filepath.Join(config.DataDir(), "token")
				}
			}
			tok, err := config.ClientToken()
			if err != nil {
				bad("token: %v", err)
			} else {
				ok("token found in %s (%d chars)", tokSrc, len(tok))
			}
			ok("host name %q, session %q", config.HostName(), sessionID())
			if config.InContainer() {
				if pu, err := url.Parse(u); err == nil {
					if _, err := net.LookupHost(pu.Hostname()); err != nil {
						bad("cannot resolve %s inside the container (add --add-host=host.docker.internal:host-gateway)", pu.Hostname())
					}
				}
			}

			fmt.Println("daemon")
			cl := newClient().WithTimeout(3 * time.Second)
			t0 := time.Now()
			h, err := cl.Health(context.Background())
			rtt := time.Since(t0)
			if err != nil {
				bad("not reachable at %s: %v", u, err)
			} else {
				ok("reachable, version %v, round trip %v", h["version"], rtt.Round(time.Millisecond))
				if ts, ok2 := h["time"].(string); ok2 {
					if st, err := time.Parse(time.RFC3339Nano, ts); err == nil {
						skew := time.Since(st) - rtt/2
						if skew < 0 {
							skew = -skew
						}
						if skew > 2*time.Second {
							warn("clock skew %v between this machine and the daemon (presence/lease TTLs are judged by the daemon clock)", skew.Round(time.Millisecond))
						} else {
							ok("clock skew %v", skew.Round(time.Millisecond))
						}
					}
				}
				if _, err := cl.Who(context.Background(), ""); err != nil {
					bad("authenticated request failed: %v", err)
				} else {
					ok("token accepted")
				}
				if code, err := mcpProbe(u, tok); err != nil || code != 200 {
					bad("MCP endpoint %s/mcp: status %d %v", u, code, err)
				} else {
					ok("MCP endpoint answers initialize")
				}
			}

			fmt.Println("repo")
			cwd, _ := os.Getwd()
			repo, err := config.FindRepo(cwd)
			if err != nil {
				bad("%v", err)
			} else if repo.Path == "" {
				warn("no .bus.toml found above %s; sessions here join only: %s", cwd, strings.Join(repo.Channels(), ", "))
			} else {
				ok("%s: project %q, channels %s", repo.Path, repo.Project, strings.Join(repo.Channels(), ", "))
			}

			fmt.Println("claude code")
			found := false
			for _, p := range []string{filepath.Join(config.ClaudeConfigDir(), "settings.json"), filepath.Join(config.GitRoot(cwd), ".claude", "settings.json")} {
				if s, err := hooks.ReadJSONFile(p); err == nil && hooks.HasHooks(s) {
					ok("hooks installed in %s (install-hooks): %s", p, strings.Join(hooks.InstalledHooks(s), ", "))
					found = true
				}
			}
			plugin := pluginInstalled()
			switch {
			case plugin && found:
				ok("plugin %s installed; its copy of each hook listed above stays quiet (claude-bus install-plugin removes those entries)", pluginID)
			case plugin:
				ok("plugin %s installed (hooks, MCP tools, skills)", pluginID)
			case !found:
				warn("no claude-bus hooks found; run: claude-bus install-plugin (or claude-bus install-hooks)")
			}
			if failed > 0 {
				return exitError{code: 1}
			}
			return nil
		},
	}
}

func sourceOf(env, def string) string {
	if os.Getenv(env) != "" {
		return "$" + env
	}
	return def
}

// pluginInstalled reports whether the session-bus plugin is installed and
// not disabled in user settings.
func pluginInstalled() bool {
	var reg struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	b, err := os.ReadFile(filepath.Join(config.ClaudeConfigDir(), "plugins", "installed_plugins.json"))
	if err != nil || json.Unmarshal(b, &reg) != nil {
		return false
	}
	if _, ok := reg.Plugins[pluginID]; !ok {
		return false
	}
	s, _ := hooks.ReadJSONFile(filepath.Join(config.ClaudeConfigDir(), "settings.json"))
	en, _ := s["enabledPlugins"].(map[string]any)
	v, set := en[pluginID]
	return !set || v == true
}

func mcpProbe(base, tok string) (int, error) {
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-bus-doctor","version":"0"}}}`
	req, _ := http.NewRequest("POST", base+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}
