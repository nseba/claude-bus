package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClientPrecedence(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "client.toml")
	if err := os.WriteFile(cfg, []byte("url = \"http://from-file:1\"\nhost = \"devc:x\"\ntoken_file = \""+filepath.Join(dir, "tok")+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tok"), []byte("filetoken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_BUS_CLIENT_CONFIG", cfg)
	t.Setenv("CLAUDE_BUS_URL", "")
	t.Setenv("CLAUDE_BUS_HOST", "")
	t.Setenv("CLAUDE_BUS_TOKEN", "")
	t.Setenv("CLAUDE_BUS_TOKEN_FILE", "")
	if u := ClientURL(); u != "http://from-file:1" {
		t.Fatalf("url %s", u)
	}
	if h := HostName(); h != "devc:x" {
		t.Fatalf("host %s", h)
	}
	if tok, _ := ClientToken(); tok != "filetoken" {
		t.Fatalf("token %q", tok)
	}
	t.Setenv("CLAUDE_BUS_URL", "http://env:2/")
	t.Setenv("CLAUDE_BUS_TOKEN", "envtoken")
	if u := ClientURL(); u != "http://env:2" {
		t.Fatalf("env url %s", u)
	}
	if tok, _ := ClientToken(); tok != "envtoken" {
		t.Fatalf("env token %q", tok)
	}
}

func TestRepoChannels(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".bus.toml"), []byte("project = \"p\"\ngroups = [\"g\"]\nextra_channels = [\"x:y\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := FindRepo(sub)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Channels()
	want := []string{"global", "proj:p", "group:g", "x:y"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%v", got)
		}
	}
	none, _ := FindRepo(t.TempDir())
	if c := none.Channels(); len(c) != 1 || c[0] != "global" {
		t.Fatalf("no config: %v", c)
	}
}
