package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/daemon"
)

func daemonCmd() *cobra.Command {
	var listen, dataDir string
	c := &cobra.Command{
		Use:   "daemon",
		Short: "Run the bus server in the foreground",
		RunE: func(cmd *cobra.Command, args []string) error {
			return daemon.Run(daemon.Options{DataDir: dataDir, Listen: listen})
		},
	}
	c.Flags().StringVar(&listen, "listen", "", "listen address (overrides config.toml)")
	c.Flags().StringVar(&dataDir, "data-dir", "", "data directory (default: platform data dir or $CLAUDE_BUS_DATA_DIR)")
	return c
}

func whoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "who [channel]",
		Short: "List live sessions",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ch := ""
			if len(args) == 1 {
				ch = args[0]
			}
			ss, err := newClient().Who(ctx(), ch)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ss)
			}
			if len(ss) == 0 {
				fmt.Println("no live sessions")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "LABEL\tHOST\tBRANCH\tSEEN\tSTATUS\tCHANNELS")
			for _, s := range ss {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Label, s.Host, s.GitBranch, ago(s.LastSeenAt), s.StatusText, strings.Join(s.Channels, ","))
			}
			return tw.Flush()
		},
	}
}

func postCmd() *cobra.Command {
	var kind, to string
	var replyTo int64
	c := &cobra.Command{
		Use:   "post <channel> <text...>",
		Short: "Post a message to a channel",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := bus.PostRequest{Channel: args[0], Session: sessionID(), Kind: kind, Body: strings.Join(args[1:], " ")}
			if replyTo > 0 {
				req.ReplyTo = &replyTo
				if kind == "" {
					req.Kind = "reply"
				}
			}
			if to != "" {
				req.Meta, _ = json.Marshal(map[string]any{"to": strings.Split(to, ",")})
			}
			m, err := newClient().Post(ctx(), req)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(m)
			}
			fmt.Printf("posted #%d to %s\n", m.Seq, m.Channel)
			return nil
		},
	}
	c.Flags().StringVar(&kind, "kind", "", "msg | request | reply | event (default msg)")
	c.Flags().Int64Var(&replyTo, "reply-to", 0, "seq of the message this replies to")
	c.Flags().StringVar(&to, "to", "", "comma-separated session ids or labels this is addressed to")
	return c
}

func readCmd() *cobra.Command {
	var peek, all bool
	var limit int
	c := &cobra.Command{
		Use:   "read [channel...]",
		Short: "Print unread messages (default: the session's channels)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := newClient().Read(ctx(), bus.ReadRequest{Session: sessionID(), Channels: args, Peek: peek, IncludeOwn: all, Limit: limit})
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ms)
			}
			if len(ms) == 0 {
				fmt.Fprintln(os.Stderr, "no unread messages")
			}
			for _, m := range ms {
				fmt.Println(formatMessage(m))
			}
			return nil
		},
	}
	c.Flags().BoolVar(&peek, "peek", false, "don't advance the read cursor")
	c.Flags().BoolVar(&all, "all", false, "include own messages")
	c.Flags().IntVar(&limit, "limit", 100, "max messages per channel")
	return c
}

func waitCmd() *cobra.Command {
	var timeout time.Duration
	var peek bool
	c := &cobra.Command{
		Use:   "wait [channel...]",
		Short: "Block until unread messages arrive, print them (exit 3 on timeout)",
		Long: `Long-polls the bus until there are unread messages on the given channels
(default: the session's channels), prints them, marks them read and exits 0.
With --timeout it exits 3 when nothing arrived. Lease churn events are skipped.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			req := bus.ReadRequest{Session: sessionID(), Channels: args, Peek: peek, SkipLeaseEvents: true, SkipPresenceEvents: true, SkipContinuityProgress: true}
			var deadline time.Time
			if timeout > 0 {
				deadline = time.Now().Add(timeout)
			}
			backoff := time.Second
			for {
				chunk := 60 * time.Second
				if !deadline.IsZero() {
					left := time.Until(deadline)
					if left <= 0 {
						return exitError{code: 3}
					}
					if left < chunk {
						chunk = left
					}
				}
				ms, err := cl.Wait(ctx(), req, chunk)
				if err != nil {
					if !client.IsUnavailable(err) {
						return err
					}
					time.Sleep(backoff)
					if backoff < 15*time.Second {
						backoff *= 2
					}
					continue
				}
				backoff = time.Second
				if len(ms) == 0 {
					continue
				}
				if flagJSON {
					return printJSON(ms)
				}
				for _, m := range ms {
					fmt.Println(formatMessage(m))
				}
				return nil
			}
		},
	}
	c.Flags().DurationVar(&timeout, "timeout", 0, "give up after this long (exit 3); 0 = wait forever")
	c.Flags().BoolVar(&peek, "peek", false, "don't mark the messages read")
	return c
}

func logCmd() *cobra.Command {
	var n int
	c := &cobra.Command{
		Use:   "log [channel...]",
		Short: "Show the last messages (doesn't affect read cursors)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := newClient().History(ctx(), sessionID(), args, n)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ms)
			}
			for _, m := range ms {
				fmt.Println(formatMessage(m))
			}
			return nil
		},
	}
	c.Flags().IntVarP(&n, "lines", "n", 20, "number of messages")
	return c
}

func tailCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tail <channel...>",
		Short: "Follow channels (for humans); Ctrl-C to stop",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			// tail uses its own cursor so it never steals messages from a Claude session.
			sess := sessionID() + "#tail"
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
			backoff := time.Second
			for {
				select {
				case <-sig:
					return nil
				default:
				}
				ms, err := cl.Wait(ctx(), bus.ReadRequest{Session: sess, Channels: args, IncludeOwn: true}, 25*time.Second)
				if err != nil {
					fmt.Fprintln(os.Stderr, "claude-bus: tail:", err)
					select {
					case <-sig:
						return nil
					case <-time.After(backoff):
					}
					if backoff < 15*time.Second {
						backoff *= 2
					}
					continue
				}
				backoff = time.Second
				for _, m := range ms {
					if flagJSON {
						b, _ := json.Marshal(m)
						fmt.Println(string(b))
					} else {
						fmt.Println(formatMessage(m))
					}
				}
			}
		},
	}
}

func leaseCmd() *cobra.Command {
	c := &cobra.Command{Use: "lease", Short: "Acquire, release and inspect leases"}
	var ttl, wait time.Duration
	var note string
	acq := &cobra.Command{
		Use:   "acquire <resource>",
		Short: "Acquire a slot (does not renew; use 'run' for that)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			req := bus.AcquireRequest{Resource: args[0], Session: sessionID(), TTLSeconds: ttl.Seconds(), Note: note}
			deadline := time.Now().Add(wait)
			for {
				left := time.Until(deadline)
				if left > 25*time.Second {
					left = 25 * time.Second
				}
				if left < 0 {
					left = 0
				}
				req.WaitSeconds = left.Seconds()
				resp, err := cl.Acquire(ctx(), req)
				if err != nil {
					return err
				}
				switch resp.Status {
				case "granted":
					if flagJSON {
						return printJSON(resp.Lease)
					}
					fmt.Println(resp.Lease.ID)
					fmt.Fprintf(os.Stderr, "acquired %s, expires %s (renew with: claude-bus lease renew %s)\n", resp.Lease.Resource, resp.Lease.ExpiresAt.Local().Format("15:04:05"), resp.Lease.ID)
					return nil
				case "busy":
					printHolders(resp.Holders)
					return exitError{code: 75}
				}
				req.Ticket = resp.Ticket
				if time.Now().After(deadline) {
					fmt.Fprintf(os.Stderr, "timed out at queue position %d\n", resp.Position)
					return exitError{code: 75}
				}
				fmt.Fprintf(os.Stderr, "waiting for %s: queue position %d\n", args[0], resp.Position)
			}
		},
	}
	acq.Flags().DurationVar(&ttl, "ttl", 0, "lease TTL (default from daemon, 60s)")
	acq.Flags().DurationVar(&wait, "wait", 0, "how long to wait for a slot (0 = fail if busy)")
	acq.Flags().StringVar(&note, "note", "", "what the lease is for")

	rel := &cobra.Command{
		Use:   "release <lease-id>",
		Short: "Release a lease",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return newClient().Release(ctx(), args[0])
		},
	}
	var renewTTL time.Duration
	ren := &cobra.Command{
		Use:   "renew <lease-id>",
		Short: "Renew a lease",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := newClient().Renew(ctx(), args[0], renewTTL)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(l)
			}
			fmt.Printf("renewed until %s\n", l.ExpiresAt.Local().Format("15:04:05"))
			return nil
		},
	}
	ren.Flags().DurationVar(&renewTTL, "ttl", 0, "new TTL (default: the lease's TTL)")
	st := &cobra.Command{
		Use:   "status [resource]",
		Short: "Show holders and queue",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := ""
			if len(args) == 1 {
				r = args[0]
			}
			rs, err := newClient().Status(ctx(), r)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(rs)
			}
			for _, x := range rs {
				fmt.Printf("%s  %d/%d held, %d waiting", x.Name, len(x.Holders), x.Capacity, len(x.Queue))
				if x.Description != "" {
					fmt.Printf("  — %s", x.Description)
				}
				fmt.Println()
				for _, h := range x.Holders {
					fmt.Printf("  holder  %-24s since %s  %s  (lease %s)\n", h.Label, ago(h.Since), h.Note, h.LeaseID)
				}
				for i, q := range x.Queue {
					fmt.Printf("  queue %d %-24s since %s  %s\n", i+1, q.Label, ago(q.Since), q.Note)
				}
			}
			return nil
		},
	}
	c.AddCommand(acq, rel, ren, st)
	return c
}

func printHolders(hs []bus.HolderInfo) {
	fmt.Fprintln(os.Stderr, "busy; held by:")
	for _, h := range hs {
		fmt.Fprintf(os.Stderr, "  %s since %s %s\n", h.Label, ago(h.Since), h.Note)
	}
}

func noteCmd() *cobra.Command {
	c := &cobra.Command{Use: "note", Short: "Shared key/value notes (<channel>/<path>)"}
	get := &cobra.Command{
		Use:  "get <key>",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := newClient().NoteGet(ctx(), args[0])
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(n)
			}
			fmt.Printf("# %s  v%d  by %s %s\n%s\n", n.Key, n.Version, n.UpdatedBy, ago(n.UpdatedAt), n.Value)
			return nil
		},
	}
	var ifVersion int64 = -1
	var ttl time.Duration
	var meta string
	set := &cobra.Command{
		Use:   "set <key> <value...>",
		Short: "Write a note (value '-' reads stdin)",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			val := strings.Join(args[1:], " ")
			if val == "-" {
				b, err := readAllStdin()
				if err != nil {
					return err
				}
				val = b
			}
			req := bus.NoteSetRequest{Key: args[0], Value: val, Session: sessionID(), TTLSeconds: ttl.Seconds()}
			if ifVersion >= 0 {
				v := ifVersion
				req.IfVersion = &v
			}
			if meta != "" {
				req.Meta = json.RawMessage(meta)
			}
			n, err := newClient().NoteSet(ctx(), req)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(n)
			}
			fmt.Printf("%s v%d\n", n.Key, n.Version)
			return nil
		},
	}
	set.Flags().Int64Var(&ifVersion, "if-version", -1, "only write if the note is at this version (0 = create only)")
	set.Flags().DurationVar(&ttl, "ttl", 0, "expire the note after this long (soft claims)")
	set.Flags().StringVar(&meta, "meta", "", "JSON metadata")
	list := &cobra.Command{
		Use:  "list [prefix]",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := ""
			if len(args) == 1 {
				p = args[0]
			}
			ns, err := newClient().NoteList(ctx(), p)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ns)
			}
			for _, n := range ns {
				exp := ""
				if n.ExpiresAt != nil {
					exp = " (expires " + n.ExpiresAt.Local().Format("15:04") + ")"
				}
				fmt.Printf("%s  v%d  %s%s\n    %s\n", n.Key, n.Version, n.UpdatedBy, exp, firstLine(n.Value, 100))
			}
			return nil
		},
	}
	var delVersion int64 = -1
	del := &cobra.Command{
		Use:     "del <key>",
		Aliases: []string{"delete", "rm"},
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var ifv *int64
			if delVersion >= 0 {
				ifv = &delVersion
			}
			return newClient().NoteDelete(ctx(), args[0], sessionID(), ifv)
		},
	}
	del.Flags().Int64Var(&delVersion, "if-version", -1, "only delete if the note is at this version")
	c.AddCommand(get, set, list, del)
	return c
}

func readAllStdin() (string, error) {
	var sb strings.Builder
	buf := make([]byte, 32*1024)
	for {
		n, err := os.Stdin.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return sb.String(), nil
}

func firstLine(s string, n int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

func uiCmd() *cobra.Command {
	var printURL, noOpen bool
	c := &cobra.Command{
		Use:   "ui",
		Short: "Open the web dashboard in a browser (passes the token in the URL fragment)",
		Long: `Opens <bus url>/ui in the default browser. The token travels in the URL
fragment (#token=...), which browsers never send to the server; the page keeps it
in localStorage and removes it from the address bar.

The token is not printed unless you pass --print-url.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			base := strings.TrimRight(config.ClientURL(), "/")
			base = strings.Replace(base, "://0.0.0.0", "://127.0.0.1", 1)
			page := base + "/ui"
			tok, err := config.ClientToken()
			if err != nil {
				return fmt.Errorf("token: %w", err)
			}
			full := page + "#token=" + url.QueryEscape(tok)
			if printURL {
				fmt.Println(full)
			} else {
				fmt.Println(page)
			}
			if noOpen {
				return nil
			}
			opener := "xdg-open"
			if runtime.GOOS == "darwin" {
				opener = "open"
			}
			if _, err := exec.LookPath(opener); err != nil {
				fmt.Fprintln(os.Stderr, "no browser opener found; open the URL above and paste the token from", config.ClientTokenFile())
				return nil
			}
			return exec.Command(opener, full).Start()
		},
	}
	c.Flags().BoolVar(&printURL, "print-url", false, "print the URL including the token")
	c.Flags().BoolVar(&noOpen, "no-open", false, "don't launch a browser")
	return c
}
