package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/hooks"
)

func hookCmd() *cobra.Command {
	var fromPlugin bool
	c := &cobra.Command{
		Use:   "hook <event>",
		Short: "Claude Code hook entrypoint (reads hook JSON on stdin; exits 0, or 2 when Watch wakes the session)",
		Long: `Claude Code hook entrypoint. Reads the hook JSON on stdin.

The events SessionStart, UserPromptSubmit, PostToolUse, Stop and SessionEnd
always exit 0. "Watch" is the bus listener, run as an asyncRewake hook: it
waits for messages that should wake the session and exits 2 with them on
stderr, which wakes Claude even when the session is idle. CLAUDE_BUS_WAKE
picks what wakes it: attention (default: requests and messages addressed to
the session), all (any message on its channels) or off.`,
		Args: cobra.MaximumNArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			ev := ""
			if len(args) == 1 {
				ev = args[0]
			}
			if fromPlugin && settingsHookInstalled(ev) {
				_, _ = io.Copy(io.Discard, os.Stdin)
				return // an install-hooks entry runs this hook instead; don't double up
			}
			if ev == "Watch" {
				os.Exit(hooks.NewRunner().Watch(os.Stdin, os.Stderr))
			}
			hooks.NewRunner().Run(ev, os.Stdin, os.Stdout)
		},
	}
	c.Flags().BoolVar(&fromPlugin, "plugin", false, "called by the Claude Code plugin: stay silent if an install-hooks entry runs the same hook")
	return c
}

// settingsHookInstalled reports an install-hooks entry for the given hook in
// the user's or the current project's Claude settings.
func settingsHookInstalled(hook string) bool {
	paths := []string{filepath.Join(config.ClaudeConfigDir(), "settings.json")}
	if cwd, err := os.Getwd(); err == nil {
		if root := config.GitRoot(cwd); root != "" {
			paths = append(paths, filepath.Join(root, ".claude", "settings.json"), filepath.Join(root, ".claude", "settings.local.json"))
		}
	}
	for _, p := range paths {
		if s, err := hooks.ReadJSONFile(p); err == nil && hooks.HasHook(s, hook) {
			return true
		}
	}
	return false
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
	var only []string
	var bin, settingsPath string
	c := &cobra.Command{
		Use:   "install-hooks [--user|--project]",
		Short: "Write claude-bus hooks and the MCP server into Claude Code settings",
		Long: `--user (default) merges hooks into ~/.claude/settings.json and registers the
MCP server at user scope. --project writes <repo>/.claude/settings.json and
<repo>/.mcp.json using the bare "claude-bus" command (must be on PATH) so the
files can be committed. Existing settings are merged, never clobbered, and a
timestamped backup is written first.

--only installs just the named hooks and leaves the others as they are, for
example --only Watch to give sessions started before the plugin had the bus
watcher the watcher too: Claude Code applies settings changes to running
sessions, but plugin changes only after /reload-plugins or a restart.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if user && project {
				return errors.New("choose --user or --project")
			}
			for _, h := range only {
				if !hooks.KnownHook(h) {
					return fmt.Errorf("--only: unknown hook %q", h)
				}
			}
			if len(only) > 0 {
				noMCP = true // the plugin, or an earlier full install, provides the MCP server
			}
			if bin == "" {
				bin = hookBin(project)
			}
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
					settingsPath = filepath.Join(config.ClaudeConfigDir(), "settings.json")
				}
			}
			s, err := hooks.ReadJSONFile(settingsPath)
			if err != nil {
				return err
			}
			if uninstall {
				s = hooks.RemoveHooks(s)
			} else {
				s = hooks.MergeHooks(s, bin, only...)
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
	c.Flags().StringSliceVar(&only, "only", nil, "install just these hooks (e.g. Watch); implies --no-mcp")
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

// DefaultPluginSource is the marketplace the plugin is installed from.
const DefaultPluginSource = "nseba/claude-bus"

// pluginID is the plugin's id in its marketplace ("claude-" names are reserved
// for Anthropic, so the plugin is called session-bus).
const pluginID = "session-bus@session-bus"

func installPluginCmd() *cobra.Command {
	var source, scope string
	var keepLegacy, uninstall bool
	c := &cobra.Command{
		Use:   "install-plugin",
		Short: "Install the session-bus Claude Code plugin (hooks, MCP tools, skills) and remove install-hooks entries",
		Long: `Adds the session-bus plugin marketplace (this repository) and installs the plugin with the
claude CLI. The plugin provides the same hooks and MCP tools as install-hooks,
plus skills and slash commands. Unless --keep-legacy is given, hooks and the
user-scope MCP server written by install-hooks are removed afterwards so
nothing runs twice. --uninstall removes the plugin again.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			claude, err := exec.LookPath("claude")
			if err != nil {
				return errors.New("claude CLI not found on PATH")
			}
			run := func(args ...string) error {
				out, err := exec.Command(claude, args...).CombinedOutput()
				msg := strings.TrimSpace(string(out))
				if err != nil {
					return fmt.Errorf("claude %s: %v: %s", strings.Join(args, " "), err, msg)
				}
				if msg != "" {
					fmt.Println(msg)
				}
				return nil
			}
			if uninstall {
				return run("plugin", "uninstall", pluginID, "--scope", scope)
			}
			addErr := run("plugin", "marketplace", "add", source, "--scope", scope)
			// Refresh the catalog either way: an already added marketplace is
			// not re-read by "add", and a stale one hides new plugin versions.
			if err := run("plugin", "marketplace", "update", "session-bus"); err != nil && addErr != nil {
				return addErr
			}
			if err := run("plugin", "install", pluginID, "--scope", scope); err != nil {
				return err
			}
			// "install" keeps an existing installation as it is; bring it to
			// the catalog's version. Fails harmlessly when nothing is installed
			// at this scope under an older CLI.
			if err := run("plugin", "update", pluginID, "--scope", scope); err != nil {
				fmt.Fprintf(os.Stderr, "plugin update skipped: %v\n", err)
			}
			if keepLegacy {
				return nil
			}
			p := filepath.Join(config.ClaudeConfigDir(), "settings.json")
			if s, err := hooks.ReadJSONFile(p); err == nil && hooks.HasHooks(s) {
				backup, err := hooks.WriteJSONFile(p, hooks.RemoveHooks(s))
				if err != nil {
					return err
				}
				fmt.Printf("removed install-hooks entries from %s (backup: %s)\n", p, backup)
			}
			if exec.Command(claude, "mcp", "remove", "--scope", "user", "claude-bus").Run() == nil {
				fmt.Println("removed user-scope MCP server claude-bus (the plugin provides it now)")
			}
			fmt.Println("restart Claude Code sessions to load the plugin")
			return nil
		},
	}
	c.Flags().StringVar(&source, "source", DefaultPluginSource, "marketplace source: owner/repo, git URL or local path")
	c.Flags().StringVar(&scope, "scope", "user", "user | project | local")
	c.Flags().BoolVar(&keepLegacy, "keep-legacy", false, "keep hooks and MCP server written by install-hooks")
	c.Flags().BoolVar(&uninstall, "uninstall", false, "uninstall the plugin")
	return c
}
