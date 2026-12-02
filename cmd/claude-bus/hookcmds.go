package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/hooks"
)

func hookCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "hook <event>",
		Short: "Claude Code hook entrypoint (reads hook JSON on stdin; always exits 0)",
		Args:  cobra.MaximumNArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			ev := ""
			if len(args) == 1 {
				ev = args[0]
			}
			hooks.NewRunner().Run(ev, os.Stdin, os.Stdout)
		},
	}
}

func mcpHeadersCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "mcp-headers",
		Short:  "Print MCP request headers as JSON (used as Claude Code headersHelper)",
		Hidden: true,
		Run: func(cmd *cobra.Command, args []string) {
			h := map[string]string{"X-Claude-Bus-Host": config.HostName()}
			if tok, err := config.ClientToken(); err == nil {
				h["Authorization"] = "Bearer " + tok
			}
			_ = json.NewEncoder(os.Stdout).Encode(h)
		},
	}
}

func mcpConfigCmd() *cobra.Command {
	var project bool
	return &cobra.Command{
		Use:   "mcp-config",
		Short: "Print the Claude Code MCP server entry for this bus",
		Run: func(cmd *cobra.Command, args []string) {
			bin, url := installBin(project), config.ClientURL()
			if project {
				url = "${CLAUDE_BUS_URL:-" + config.DefaultURL + "}"
			}
			_ = printJSON(map[string]any{"mcpServers": map[string]any{"claude-bus": hooks.MCPServerConfig(bin, url)}})
		},
	}
}

// hookBin is the binary written into hook commands: bare "claude-bus" for
// shared project files, "$HOME/.local/bin/claude-bus" when the binary lives
// there (portable between host and devcontainers), else the absolute path.
func hookBin(project bool) string {
	if project {
		return "claude-bus"
	}
	abs := installBin(false)
	home, _ := os.UserHomeDir()
	if home != "" {
		local := filepath.Join(home, ".local", "bin", "claude-bus")
		if abs == local {
			return hooks.PortableBin
		}
		if p, err := filepath.EvalSymlinks(local); err == nil && p == abs {
			return hooks.PortableBin
		}
	}
	return abs
}

// installBin is the binary path written into the MCP headersHelper: absolute
// for user scope, bare "claude-bus" (resolved via PATH) for shared project files.
func installBin(project bool) string {
	if project {
		return "claude-bus"
	}
	if exe, err := os.Executable(); err == nil {
		if p, err := filepath.EvalSymlinks(exe); err == nil {
			exe = p
		}
		// A `go run` binary lives in a temp dir; fall back to PATH then.
		if !strings.Contains(exe, "go-build") {
			return exe
		}
	}
	if p, err := exec.LookPath("claude-bus"); err == nil {
		return p
	}
	return "claude-bus"
}

func installHooksCmd() *cobra.Command {
	var user, project, noMCP, uninstall, dryRun bool
	var bin, settingsPath string
	c := &cobra.Command{
		Use:   "install-hooks [--user|--project]",
		Short: "Write claude-bus hooks and the MCP server into Claude Code settings",
		Long: `--user (default) merges hooks into ~/.claude/settings.json and registers the
MCP server at user scope. --project writes <repo>/.claude/settings.json and
<repo>/.mcp.json using the bare "claude-bus" command (must be on PATH) so the
files can be committed. Existing settings are merged, never clobbered, and a
timestamped backup is written first.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if user && project {
				return errors.New("choose --user or --project")
			}
			if bin == "" {
				bin = hookBin(project)
			}
			home, _ := os.UserHomeDir()
			root := ""
			if project {
				cwd, _ := os.Getwd()
				root = config.GitRoot(cwd)
				if root == "" {
					root = cwd
				}
			}
			if settingsPath == "" {
				if project {
					settingsPath = filepath.Join(root, ".claude", "settings.json")
				} else {
					settingsPath = filepath.Join(home, ".claude", "settings.json")
				}
			}
			s, err := hooks.ReadJSONFile(settingsPath)
			if err != nil {
				return err
			}
			if uninstall {
				s = hooks.RemoveHooks(s)
			} else {
				s = hooks.MergeHooks(s, bin)
			}
			if dryRun {
				fmt.Printf("# %s\n", settingsPath)
				if err := printJSON(s); err != nil {
					return err
				}
			} else {
				backup, err := hooks.WriteJSONFile(settingsPath, s)
				if err != nil {
					return err
				}
				verb := "installed hooks in"
				if uninstall {
					verb = "removed hooks from"
				}
				fmt.Printf("%s %s", verb, settingsPath)
				if backup != "" {
					fmt.Printf(" (backup: %s)", backup)
				}
				fmt.Println()
			}
			if noMCP {
				return nil
			}
			if project {
				return installProjectMCP(filepath.Join(root, ".mcp.json"), uninstall, dryRun)
			}
			return installUserMCP(installBin(false), uninstall, dryRun)
		},
	}
	c.Flags().BoolVar(&user, "user", false, "install for the current user (default)")
	c.Flags().BoolVar(&project, "project", false, "install into the current repository")
	c.Flags().BoolVar(&noMCP, "no-mcp", false, "don't register the MCP server")
	c.Flags().BoolVar(&uninstall, "uninstall", false, "remove claude-bus hooks and MCP server")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print what would be written")
	c.Flags().StringVar(&bin, "bin", "", "claude-bus path to put in hook commands (default: \"$HOME/.local/bin/claude-bus\" if installed there)")
	c.Flags().StringVar(&settingsPath, "settings", "", "settings file to edit (overrides --user/--project location)")
	return c
}

func installProjectMCP(path string, uninstall, dryRun bool) error {
	m, err := hooks.ReadJSONFile(path)
	if err != nil {
		return err
	}
	servers, _ := m["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if uninstall {
		delete(servers, "claude-bus")
	} else {
		servers["claude-bus"] = hooks.MCPServerConfig("claude-bus", "${CLAUDE_BUS_URL:-"+config.DefaultURL+"}")
	}
	m["mcpServers"] = servers
	if dryRun {
		fmt.Printf("# %s\n", path)
		return printJSON(m)
	}
	if _, err := hooks.WriteJSONFile(path, m); err != nil {
		return err
	}
	fmt.Printf("updated MCP server in %s\n", path)
	return nil
}

// installUserMCP registers the server at user scope via the claude CLI, which
// owns ~/.claude.json; editing that file directly races with running sessions.
func installUserMCP(bin string, uninstall, dryRun bool) error {
	entry, _ := json.Marshal(hooks.MCPServerConfig(bin, config.ClientURL()))
	claude, err := exec.LookPath("claude")
	if err != nil {
		fmt.Fprintf(os.Stderr, "claude CLI not found on PATH; add the MCP server manually:\n  claude mcp add-json --scope user claude-bus '%s'\n", entry)
		return nil
	}
	if dryRun {
		fmt.Printf("# would run: claude mcp add-json --scope user claude-bus '%s'\n", entry)
		return nil
	}
	_ = exec.Command(claude, "mcp", "remove", "--scope", "user", "claude-bus").Run()
	if uninstall {
		fmt.Println("removed MCP server claude-bus (user scope)")
		return nil
	}
	out, err := exec.Command(claude, "mcp", "add-json", "--scope", "user", "claude-bus", string(entry)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("claude mcp add-json: %v: %s", err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("registered MCP server claude-bus at %s/mcp (user scope)\n", config.ClientURL())
	return nil
}
