package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/client"
)

func runCmd() *cobra.Command {
	var resource, note, onUnavailable string
	var wait, ttl time.Duration
	var quiet bool
	c := &cobra.Command{
		Use:   "run --lease <resource> [flags] -- <cmd...>",
		Short: "Run a command while holding a lease (auto-renewed, released on exit)",
		Long: `Waits for a slot of the resource (FIFO), runs the command, renews the lease
while it runs and releases it when the command exits, including on signals.
The command's exit code is propagated. If the bus is unreachable the command
runs anyway unless --on-unavailable=fail.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if resource == "" {
				return errors.New("--lease is required")
			}
			if onUnavailable != "run" && onUnavailable != "fail" {
				return errors.New("--on-unavailable must be run or fail")
			}
			if note == "" {
				note = truncateArgs(args, 80)
			}
			logf := func(format string, a ...any) {
				if !quiet {
					fmt.Fprintf(os.Stderr, "claude-bus: "+format+"\n", a...)
				}
			}
			code := runWithLease(newClient(), runOpts{
				resource: resource, note: note, wait: wait, ttl: ttl, onUnavailable: onUnavailable,
				session: sessionID(), args: args, logf: logf,
			})
			if code != 0 {
				return exitError{code: code}
			}
			return nil
		},
	}
	c.Flags().StringVar(&resource, "lease", "", "resource to hold, e.g. heavy")
	c.Flags().DurationVar(&wait, "wait", 30*time.Minute, "max time to wait for a slot")
	c.Flags().DurationVar(&ttl, "ttl", 0, "lease TTL (renewed every ttl/3; default from daemon)")
	c.Flags().StringVar(&note, "note", "", "what this is (default: the command line)")
	c.Flags().StringVar(&onUnavailable, "on-unavailable", envOr("CLAUDE_BUS_ON_UNAVAILABLE", "run"), "run | fail when the bus is unreachable")
	c.Flags().BoolVarP(&quiet, "quiet", "q", false, "no status output")
	return c
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type runOpts struct {
	resource, note, onUnavailable, session string
	wait, ttl                              time.Duration
	args                                   []string
	logf                                   func(string, ...any)
}

// Exit codes used by run itself.
const (
	exitTimeout     = 75  // EX_TEMPFAIL: no slot within --wait
	exitUnavailable = 69  // EX_UNAVAILABLE: bus down and --on-unavailable=fail
	exitInterrupted = 130 // interrupted while waiting
)

// fatalAPIError reports client mistakes that should not fall back to running unleased.
func fatalAPIError(err error) bool {
	var ae *client.APIError
	if errors.As(err, &ae) {
		return ae.Status == 400 || ae.Status == 404 || ae.Status == 409
	}
	return false
}

func runWithLease(cl *client.Client, o runOpts) int {
	sig := make(chan os.Signal, 8)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sig)

	lease, code, ok := acquireForRun(cl, o, sig)
	if !ok {
		return code
	}

	child := exec.Command(o.args[0], o.args[1:]...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	if lease != nil {
		child.Env = append(os.Environ(), "CLAUDE_BUS_LEASE="+lease.ID)
	}
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "claude-bus: %v\n", err)
		release(cl, lease)
		return 127
	}

	stopRenew := make(chan struct{})
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		if lease == nil {
			return
		}
		every := lease.TTL / 3
		if lease.TTL == 0 {
			every = time.Until(lease.ExpiresAt) / 3
		}
		if every < 200*time.Millisecond {
			every = 200 * time.Millisecond
		}
		t := time.NewTicker(every)
		defer t.Stop()
		lost := false
		for {
			select {
			case <-stopRenew:
				return
			case <-t.C:
				c2 := cl.WithTimeout(5 * time.Second)
				_, err := c2.Renew(context.Background(), lease.ID, o.ttl)
				if err != nil && client.IsNotFound(err) && !lost {
					lost = true
					o.logf("warning: lease %s was lost (expired or released by the bus); command keeps running", lease.ID)
				} else if err != nil && !lost {
					o.logf("warning: renew failed: %v", err)
				}
			}
		}
	}()

	// Forward signals. When run is attached to a terminal the tty already
	// delivered SIGINT/SIGQUIT to the whole process group, so don't double them.
	tty := term.IsTerminal(int(os.Stdin.Fd()))
	waitErr := make(chan error, 1)
	go func() { waitErr <- child.Wait() }()
	var err error
loop:
	for {
		select {
		case s := <-sig:
			if tty && (s == syscall.SIGINT || s == syscall.SIGQUIT) {
				continue
			}
			_ = child.Process.Signal(s)
		case err = <-waitErr:
			break loop
		}
	}
	close(stopRenew)
	<-renewDone
	release(cl, lease)

	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	fmt.Fprintf(os.Stderr, "claude-bus: %v\n", err)
	return 1
}

// leaseInfo is what run needs from a granted lease.
type leaseInfo struct {
	ID        string
	TTL       time.Duration
	ExpiresAt time.Time
}

func acquireForRun(cl *client.Client, o runOpts, sig chan os.Signal) (*leaseInfo, int, bool) {
	deadline := time.Now().Add(o.wait)
	req := bus.AcquireRequest{Resource: o.resource, Session: o.session, TTLSeconds: o.ttl.Seconds(), Note: o.note}
	lastPos := -1
	started := time.Now()
	for {
		left := time.Until(deadline)
		if left > 20*time.Second {
			left = 20 * time.Second
		}
		if left < 0 {
			left = 0
		}
		req.WaitSeconds = left.Seconds()
		type result struct {
			resp bus.AcquireResponse
			err  error
		}
		ctx, cancel := context.WithCancel(context.Background())
		rc := make(chan result, 1)
		go func() {
			r, err := cl.WithTimeout(left+10*time.Second).Acquire(ctx, req)
			rc <- result{r, err}
		}()
		var res result
		select {
		case res = <-rc:
			cancel()
		case s := <-sig:
			cancel()
			o.logf("interrupted while waiting for %s", o.resource)
			if s == syscall.SIGTERM {
				return nil, 128 + int(syscall.SIGTERM), false
			}
			return nil, exitInterrupted, false
		}
		if res.err != nil {
			if fatalAPIError(res.err) && (req.Ticket == "" || !client.IsNotFound(res.err)) {
				fmt.Fprintf(os.Stderr, "claude-bus: %v\n", res.err)
				return nil, 2, false
			}
			if req.Ticket != "" && client.IsNotFound(res.err) {
				req.Ticket = "" // our queue slot was dropped (e.g. daemon restart); queue again
				continue
			}
			if o.onUnavailable == "fail" {
				fmt.Fprintf(os.Stderr, "claude-bus: bus unavailable: %v\n", res.err)
				return nil, exitUnavailable, false
			}
			o.logf("warning: bus unavailable (%v); running without lease", res.err)
			return nil, 0, true
		}
		switch res.resp.Status {
		case "granted":
			l := res.resp.Lease
			if lastPos >= 0 {
				o.logf("acquired %s after %s", o.resource, time.Since(started).Round(time.Second))
			}
			return &leaseInfo{ID: l.ID, TTL: l.ExpiresAt.Sub(l.AcquiredAt), ExpiresAt: l.ExpiresAt}, 0, true
		case "queued":
			req.Ticket = res.resp.Ticket
			if res.resp.Position != lastPos {
				lastPos = res.resp.Position
				o.logf("waiting for %s: queue position %d (held by %s)", o.resource, lastPos, holderNames(res.resp.Holders))
			}
			if time.Now().After(deadline) {
				fmt.Fprintf(os.Stderr, "claude-bus: no %s slot within %s\n", o.resource, o.wait)
				return nil, exitTimeout, false
			}
		default: // busy: only with zero wait
			fmt.Fprintf(os.Stderr, "claude-bus: %s busy (held by %s)\n", o.resource, holderNames(res.resp.Holders))
			return nil, exitTimeout, false
		}
	}
}

func holderNames(hs []bus.HolderInfo) string {
	var n []string
	for _, h := range hs {
		s := h.Label
		if h.Note != "" {
			s += ": " + h.Note
		}
		n = append(n, s)
	}
	if len(n) == 0 {
		return "nobody"
	}
	return strings.Join(n, "; ")
}

func release(cl *client.Client, l *leaseInfo) {
	if l == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = cl.Release(ctx, l.ID)
}

func truncateArgs(args []string, n int) string {
	s := strings.Join(args, " ")
	if len(s) > n {
		s = s[:n-1] + "…"
	}
	return s
}
