// Package config holds file locations, the daemon config and the per-repo .bus.toml.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// DefaultURL is used by clients when CLAUDE_BUS_URL is not set.
const DefaultURL = "http://127.0.0.1:7777"

// DataDir returns the daemon's data directory. CLAUDE_BUS_DATA_DIR overrides it.
func DataDir() string {
	if d := os.Getenv("CLAUDE_BUS_DATA_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "claude-bus")
	}
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "claude-bus")
	}
	return filepath.Join(home, ".local", "share", "claude-bus")
}

// LogDir is where hooks write their fail-open log.
func LogDir() string {
	if d := os.Getenv("CLAUDE_BUS_LOG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Logs", "claude-bus")
	}
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "claude-bus")
	}
	return filepath.Join(home, ".local", "state", "claude-bus")
}

// Duration is a time.Duration that decodes from TOML strings like "90s".
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// Resource is a declared lease resource.
type Resource struct {
	Capacity    int    `toml:"capacity"`
	Description string `toml:"description"`
}

// Daemon is the daemon config (<data dir>/config.toml).
type Daemon struct {
	Listen            string   `toml:"listen"`
	PresenceTTL       Duration `toml:"presence_ttl"`
	DefaultLeaseTTL   Duration `toml:"default_lease_ttl"`
	RetentionDays     int      `toml:"retention_days"`
	RetentionMessages int      `toml:"retention_messages"`
	JoinBacklog       Duration `toml:"join_backlog"`
	ReaperTick        Duration `toml:"reaper_tick"`
	TicketGrace       Duration `toml:"ticket_grace"`
	// ContinuityOrphanGrace is how long a claimed continuity item stays with a
	// session that stopped heartbeating before it returns to the queue.
	ContinuityOrphanGrace Duration            `toml:"continuity_orphan_grace"`
	Resources             map[string]Resource `toml:"resources"`
}

// DefaultDaemon returns the built-in defaults.
func DefaultDaemon() Daemon {
	return Daemon{
		Listen:                "0.0.0.0:7777",
		PresenceTTL:           Duration{90 * time.Second},
		DefaultLeaseTTL:       Duration{60 * time.Second},
		RetentionDays:         30,
		RetentionMessages:     10000,
		JoinBacklog:           Duration{2 * time.Hour},
		ReaperTick:            Duration{2 * time.Second},
		TicketGrace:           Duration{15 * time.Second},
		ContinuityOrphanGrace: Duration{10 * time.Minute},
		Resources: map[string]Resource{
			"heavy": {Capacity: 2, Description: "CPU/RAM-heavy work: full builds, test suites, docker image builds"},
		},
	}
}

// LoadDaemon reads path (if it exists) on top of the defaults.
func LoadDaemon(path string) (Daemon, error) {
	c := DefaultDaemon()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	var f Daemon
	md, err := toml.Decode(string(b), &f)
	if err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if md.IsDefined("listen") {
		c.Listen = f.Listen
	}
	if md.IsDefined("presence_ttl") {
		c.PresenceTTL = f.PresenceTTL
	}
	if md.IsDefined("default_lease_ttl") {
		c.DefaultLeaseTTL = f.DefaultLeaseTTL
	}
	if md.IsDefined("retention_days") {
		c.RetentionDays = f.RetentionDays
	}
	if md.IsDefined("retention_messages") {
		c.RetentionMessages = f.RetentionMessages
	}
	if md.IsDefined("join_backlog") {
		c.JoinBacklog = f.JoinBacklog
	}
	if md.IsDefined("reaper_tick") {
		c.ReaperTick = f.ReaperTick
	}
	if md.IsDefined("ticket_grace") {
		c.TicketGrace = f.TicketGrace
	}
	if md.IsDefined("continuity_orphan_grace") {
		c.ContinuityOrphanGrace = f.ContinuityOrphanGrace
	}
	if md.IsDefined("resources") {
		// Declared resources replace the built-in defaults one by one.
		for k, v := range f.Resources {
			if v.Capacity < 1 {
				v.Capacity = 1
			}
			c.Resources[k] = v
		}
	}
	if c.ReaperTick.Duration <= 0 || c.ReaperTick.Duration > 5*time.Second {
		c.ReaperTick.Duration = 2 * time.Second
	}
	return c, nil
}

// EnsureToken reads <dir>/token, creating it (0600) with a random value when missing.
func EnsureToken(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "token")
	if b, err := os.ReadFile(p); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, nil
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	t := hex.EncodeToString(buf)
	if err := os.WriteFile(p, []byte(t+"\n"), 0o600); err != nil {
		return "", err
	}
	return t, nil
}

// Client is the optional client config file (ClientConfigPath). Environment
// variables take precedence over it. It exists mainly for containers that
// were created before claude-bus was set up and so lack the env vars.
type Client struct {
	URL       string `toml:"url"`
	TokenFile string `toml:"token_file"`
	Host      string `toml:"host"`
	Label     string `toml:"label"`
}

// SessionLabel returns $CLAUDE_BUS_LABEL, else client.toml label ("" = default label).
func SessionLabel() string {
	if l := os.Getenv("CLAUDE_BUS_LABEL"); l != "" {
		return l
	}
	return LoadClient().Label
}

// ClaudeConfigDir is $CLAUDE_CONFIG_DIR, else ~/.claude.
func ClaudeConfigDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// ClientConfigPath is $CLAUDE_BUS_CLIENT_CONFIG, else <config dir>/claude-bus/client.toml
// ($XDG_CONFIG_HOME or ~/.config).
func ClientConfigPath() string {
	if p := os.Getenv("CLAUDE_BUS_CLIENT_CONFIG"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "claude-bus", "client.toml")
}

// LoadClient reads the client config file; a missing or broken file yields zero values.
func LoadClient() Client {
	var c Client
	if b, err := os.ReadFile(ClientConfigPath()); err == nil {
		_, _ = toml.Decode(string(b), &c)
	}
	return c
}

// ContainerShareDir is where devcontainers mount the host's share directory.
const ContainerShareDir = "/opt/claude-bus"

// ClientTokenFile returns the token file a client reads when CLAUDE_BUS_TOKEN is unset:
// $CLAUDE_BUS_TOKEN_FILE, client.toml token_file, /opt/claude-bus/token inside a
// container (if present), then <data dir>/token.
func ClientTokenFile() string {
	if p := os.Getenv("CLAUDE_BUS_TOKEN_FILE"); p != "" {
		return p
	}
	if p := LoadClient().TokenFile; p != "" {
		return p
	}
	if InContainer() {
		p := filepath.Join(ContainerShareDir, "token")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(DataDir(), "token")
}

// ClientToken returns the token a client should send: CLAUDE_BUS_TOKEN, else
// the contents of ClientTokenFile.
func ClientToken() (string, error) {
	if t := strings.TrimSpace(os.Getenv("CLAUDE_BUS_TOKEN")); t != "" {
		return t, nil
	}
	p := ClientTokenFile()
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("no token: set CLAUDE_BUS_TOKEN or create %s", p)
	}
	return strings.TrimSpace(string(b)), nil
}

// ContainerURL is the default bus URL inside a container.
const ContainerURL = "http://host.docker.internal:7777"

// ClientURL returns CLAUDE_BUS_URL, client.toml url, the container default
// inside a container, else DefaultURL.
func ClientURL() string {
	if u := strings.TrimRight(os.Getenv("CLAUDE_BUS_URL"), "/"); u != "" {
		return u
	}
	if u := strings.TrimRight(LoadClient().URL, "/"); u != "" {
		return u
	}
	if InContainer() {
		return ContainerURL
	}
	return DefaultURL
}

// Repo is the per-repo .bus.toml.
type Repo struct {
	Project       string   `toml:"project"`
	Groups        []string `toml:"groups"`
	ExtraChannels []string `toml:"extra_channels"`
	// Path of the .bus.toml that was found, empty if none.
	Path string `toml:"-"`
}

// Channels returns the channels a session in this repo joins.
func (r Repo) Channels() []string {
	ch := []string{"global"}
	if r.Path == "" {
		return ch // no .bus.toml: global only
	}
	if r.Project != "" {
		ch = append(ch, "proj:"+r.Project)
	}
	for _, g := range r.Groups {
		ch = append(ch, "group:"+g)
	}
	ch = append(ch, r.ExtraChannels...)
	return dedupe(ch)
}

// FindRepo searches upward from cwd for .bus.toml. Without one, project is the
// basename of the git root (or of cwd).
func FindRepo(cwd string) (Repo, error) {
	dir := cwd
	for {
		p := filepath.Join(dir, ".bus.toml")
		if b, err := os.ReadFile(p); err == nil {
			var r Repo
			if _, err := toml.Decode(string(b), &r); err != nil {
				return Repo{}, fmt.Errorf("%s: %w", p, err)
			}
			r.Path = p
			if r.Project == "" {
				r.Project = filepath.Base(dir)
			}
			return r, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	root := GitRoot(cwd)
	if root == "" {
		root = cwd
	}
	return Repo{Project: filepath.Base(root)}, nil
}

// GitRoot returns the git toplevel for dir, or "" (walks up looking for .git; no exec).
func GitRoot(dir string) string {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		p := filepath.Dir(d)
		if p == d {
			return ""
		}
		d = p
	}
}

// GitBranch reads the current branch from .git/HEAD without running git (hooks must be fast).
func GitBranch(dir string) string {
	root := GitRoot(dir)
	if root == "" {
		return ""
	}
	gitPath := filepath.Join(root, ".git")
	if fi, err := os.Stat(gitPath); err == nil && !fi.IsDir() {
		// worktree / submodule: "gitdir: <path>"
		b, _ := os.ReadFile(gitPath)
		s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "gitdir:"))
		if !filepath.IsAbs(s) {
			s = filepath.Join(root, s)
		}
		gitPath = s
	}
	b, err := os.ReadFile(filepath.Join(gitPath, "HEAD"))
	if err != nil {
		return ""
	}
	h := strings.TrimSpace(string(b))
	if strings.HasPrefix(h, "ref: refs/heads/") {
		return strings.TrimPrefix(h, "ref: refs/heads/")
	}
	if len(h) >= 8 {
		return h[:8]
	}
	return h
}

// HostName returns "host" on the machine itself, or the container name inside a container.
// CLAUDE_BUS_HOST overrides.
func HostName() string {
	if h := os.Getenv("CLAUDE_BUS_HOST"); h != "" {
		return h
	}
	if h := LoadClient().Host; h != "" {
		return h
	}
	if InContainer() {
		if n := os.Getenv("CONTAINER_NAME"); n != "" {
			return n
		}
		if n := os.Getenv("DEVCONTAINER_NAME"); n != "" {
			return n
		}
		h, _ := os.Hostname()
		return "container:" + h
	}
	return "host"
}

// InContainer reports whether we run inside a container.
func InContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if os.Getenv("REMOTE_CONTAINERS") != "" || os.Getenv("CODESPACES") != "" {
		return true
	}
	return false
}

// UserName returns the OS user name.
func UserName() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	out, err := exec.Command("id", "-un").Output()
	if err == nil {
		return strings.TrimSpace(string(out))
	}
	return "unknown"
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
