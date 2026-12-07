package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/store"
)

// Exit codes of `continuity next` when no item was claimed.
const (
	exitContWaiting = 3 // nothing ready yet, others are working
	exitContDone    = 4 // every item is done
	exitContStopped = 5 // paused or cancelled
	exitContStalled = 6 // remaining items are blocked or failed
)

// planFile is the JSON accepted by `continuity create --plan` and `add --plan`.
type planFile struct {
	ID      string         `json:"id,omitempty"`
	Title   string         `json:"title,omitempty"`
	Goal    string         `json:"goal,omitempty"`
	Channel string         `json:"channel,omitempty"`
	Items   []bus.ItemSpec `json:"items"`
}

func readPlan(path string) (planFile, error) {
	var p planFile
	var b []byte
	var err error
	if path == "-" {
		var s string
		s, err = readAllStdin()
		b = []byte(s)
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return p, err
	}
	trimmed := strings.TrimSpace(string(b))
	if strings.HasPrefix(trimmed, "[") { // a bare list of items
		err = json.Unmarshal([]byte(trimmed), &p.Items)
	} else {
		err = json.Unmarshal([]byte(trimmed), &p)
	}
	if err != nil {
		return p, fmt.Errorf("plan %s: %w (expected {\"title\":…,\"items\":[{\"id\":…,\"title\":…,\"detail\":…,\"deps\":[…],\"assignee\":…}]})", path, err)
	}
	return p, nil
}

// stdinText returns s, or stdin when s is "-".
func stdinText(s string) (string, error) {
	if s != "-" {
		return s, nil
	}
	return readAllStdin()
}

func splitList(s string) []string {
	out := []string{}
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// contID returns the continuity a command is about: the argument when given,
// else the only open continuity this session is a member of (or could join).
func contID(cl *client.Client, args []string) (string, error) {
	if len(args) > 0 && args[0] != "" {
		return args[0], nil
	}
	mine, err := cl.ContinuityMine(ctx(), sessionID())
	if err != nil {
		return "", err
	}
	var member, open []string
	for _, m := range mine {
		open = append(open, m.ID)
		if m.Member {
			member = append(member, m.ID)
		}
	}
	switch {
	case len(member) == 1:
		return member[0], nil
	case len(member) == 0 && len(open) == 1:
		return open[0], nil
	case len(open) == 0:
		return "", errors.New("no open continuity on your channels; create one with `claude-bus continuity create`")
	}
	return "", fmt.Errorf("several continuities are open (%s); name one", strings.Join(open, ", "))
}

func continuityCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "continuity",
		Aliases: []string{"cont", "queue"},
		Short:   "Shared, resumable work queues for long autonomous runs",
		Long: `A continuity is a persistent work queue that one or more sessions drain
together. It starts from a plan (items with dependencies), can grow while it
runs, records progress on every item, and can be paused and resumed at any
point, by the same sessions or by new ones.

Typical run:
  claude-bus continuity create --title "Migrate auth" --plan plan.json
  claude-bus continuity next <id> --wait 9m     # claim the next ready item
  claude-bus continuity progress <id> <item> "what was done"
  claude-bus continuity done <id> <item> "result"
  claude-bus continuity show <id>`,
	}
	c.AddCommand(contCreateCmd(), contListCmd(), contShowCmd(), contAddCmd(), contEditCmd(), contRemoveCmd(),
		contJoinCmd(), contLeaveCmd(), contNextCmd(), contProgressCmd(), contLogCmd(), contDeleteCmd())
	c.AddCommand(contFinishCmd("done", "<id> <item> [result...]", "Finish an item (result '-' reads stdin)", false))
	c.AddCommand(contFinishCmd("fail", "<id> <item> <reason...>", "Mark an item failed", true))
	c.AddCommand(contFinishCmd("block", "<id> <item> <question...>", "Mark an item blocked on the user", true))
	c.AddCommand(contFinishCmd("release", "<id> <item> [checkpoint...]", "Put an item back in the queue with a checkpoint note", false))
	c.AddCommand(contFinishCmd("skip", "<id> <item> [reason...]", "Skip an item; its dependents may proceed", false))
	c.AddCommand(contRetryCmd())
	c.AddCommand(contStatusCmd("pause", store.ContinuityPaused, "Pause: nothing new is claimed, holders checkpoint and stop"))
	c.AddCommand(contStatusCmd("resume", store.ContinuityActive, "Resume a paused or cancelled continuity"))
	c.AddCommand(contStatusCmd("cancel", store.ContinuityCancelled, "Cancel a continuity (its history is kept)"))
	return c
}

func contCreateCmd() *cobra.Command {
	var title, goal, channel, plan string
	var noJoin bool
	c := &cobra.Command{
		Use:   "create [id]",
		Short: "Create a continuity from a plan",
		Long: `Creates a continuity and joins it. --plan takes a JSON file ('-' = stdin):

  {"title": "Migrate auth to OIDC", "goal": "what done looks like",
   "items": [
     {"id": "schema", "title": "Design the schema", "detail": "…"},
     {"id": "api",    "title": "Implement the API", "deps": ["schema"], "assignee": "proj:backend"},
     {"id": "ui",     "title": "Build the UI",      "deps": ["schema"], "assignee": "@web"},
     {"id": "e2e",    "title": "End-to-end tests",  "deps": ["api", "ui"]}
   ]}

Items without deps on each other can run in parallel in different sessions.
assignee is a session label or id, or proj:<name> for any session of that
project; leave it out to let any member take the item.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := bus.ContinuityCreateRequest{Session: sessionID(), NoJoin: noJoin}
			if plan != "" {
				p, err := readPlan(plan)
				if err != nil {
					return err
				}
				req.ID, req.Title, req.Goal, req.Channel, req.Items = p.ID, p.Title, p.Goal, p.Channel, p.Items
			}
			if len(args) == 1 {
				req.ID = args[0]
			}
			if title != "" {
				req.Title = title
			}
			if goal != "" {
				req.Goal = goal
			}
			if channel != "" {
				req.Channel = channel
			}
			v, err := newClient().ContinuityCreate(ctx(), req)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v)
			}
			fmt.Printf("created continuity %s on %s with %d items\n\n", v.ID, v.Channel, len(v.Items))
			printContinuity(v, 0)
			fmt.Printf("\nstart working: claude-bus continuity next %s\n", v.ID)
			return nil
		},
	}
	c.Flags().StringVar(&title, "title", "", "short title (required unless the plan has one)")
	c.Flags().StringVar(&goal, "goal", "", "what the run must achieve")
	c.Flags().StringVar(&channel, "channel", "", "channel it lives on (default: your project channel)")
	c.Flags().StringVar(&plan, "plan", "", "JSON plan file, '-' for stdin")
	c.Flags().BoolVar(&noJoin, "no-join", false, "don't join the continuity")
	return c
}

func contListCmd() *cobra.Command {
	var all bool
	var channel string
	c := &cobra.Command{
		Use:   "list",
		Short: "List continuities",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			vs, err := newClient().ContinuityList(ctx(), channel, all)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(vs)
			}
			if len(vs) == 0 {
				fmt.Println("no continuities")
				return nil
			}
			for _, v := range vs {
				fmt.Printf("%-24s %-9s %-16s %s — %s (%s)\n", v.ID, v.Status, v.Channel, v.Title, v.Counts, ago(v.UpdatedAt))
			}
			return nil
		},
	}
	c.Flags().BoolVar(&all, "all", false, "include done and cancelled ones")
	c.Flags().StringVar(&channel, "channel", "", "only this channel")
	return c
}

func contShowCmd() *cobra.Command {
	var logN int
	c := &cobra.Command{
		Use:     "show [id]",
		Aliases: []string{"status"},
		Short:   "Show the queue: order, parallel waves, owners and progress",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			id, err := contID(cl, args)
			if err != nil {
				return err
			}
			v, err := cl.ContinuityGet(ctx(), id, logN)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v)
			}
			printContinuity(v, logN)
			return nil
		},
	}
	c.Flags().IntVar(&logN, "log", 0, "also print the last N log entries")
	return c
}

func glyph(it store.ContinuityItem) string {
	switch it.Status {
	case store.ItemDone:
		return "✓"
	case store.ItemInProgress:
		return "▶"
	case store.ItemFailed:
		return "✗"
	case store.ItemBlocked:
		return "!"
	case store.ItemSkipped:
		return "–"
	}
	if it.Ready {
		return "○"
	}
	return "·"
}

func printContinuity(v bus.ContinuityView, logN int) {
	fmt.Printf("%s · %s · %s · rev %d\n%s\n", v.ID, strings.ToUpper(v.Status), v.Channel, v.Rev, v.Title)
	if v.StatusNote != "" {
		fmt.Printf("note: %s\n", v.StatusNote)
	}
	if v.Goal != "" {
		fmt.Printf("goal: %s\n", firstLine(v.Goal, 300))
	}
	const width = 30
	filled := 0
	if v.Counts.Total > 0 {
		filled = (v.Counts.Done + v.Counts.Skipped) * width / v.Counts.Total
	}
	fmt.Printf("[%s%s] %s\n", strings.Repeat("#", filled), strings.Repeat(".", width-filled), v.Counts)
	if len(v.Items) == 0 {
		fmt.Println("\n(no items yet)")
	}
	byID := map[string]store.ContinuityItem{}
	for _, it := range v.Items {
		byID[it.ID] = it
	}
	items := append([]store.ContinuityItem(nil), v.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Wave < items[j].Wave })
	wave := -1
	for _, it := range items {
		if it.Wave != wave {
			wave = it.Wave
			fmt.Printf("\nwave %d\n", wave+1)
		}
		line := fmt.Sprintf("  %s %-10s %s", glyph(it), it.ID, firstLine(it.Title, 70))
		var notes []string
		switch it.Status {
		case store.ItemInProgress:
			n := it.OwnerLabel
			if it.Pct > 0 {
				n += fmt.Sprintf(" %d%%", it.Pct)
			}
			if it.Progress != "" {
				n += ": " + firstLine(it.Progress, 80)
			}
			if it.ProgressAt != nil {
				n += " (" + ago(*it.ProgressAt) + ")"
			}
			notes = append(notes, n)
		case store.ItemDone, store.ItemSkipped, store.ItemFailed, store.ItemBlocked:
			n := it.Status
			if it.OwnerLabel != "" {
				n += " by " + it.OwnerLabel
			}
			if it.Result != "" {
				n += ": " + firstLine(it.Result, 80)
			}
			notes = append(notes, n)
		default:
			if it.Ready {
				notes = append(notes, "ready")
			} else {
				var waits []string
				for _, d := range it.Deps {
					if dep, ok := byID[d]; ok && dep.Status != store.ItemDone && dep.Status != store.ItemSkipped {
						waits = append(waits, d)
					}
				}
				notes = append(notes, "waits for "+strings.Join(waits, ", "))
			}
			if it.Assignee != "" {
				notes = append(notes, "for "+it.Assignee)
			}
			if it.OwnerLabel != "" {
				n := "interrupted, last worked by " + it.OwnerLabel
				if it.Progress != "" {
					n += ": " + firstLine(it.Progress, 80)
				}
				notes = append(notes, n)
			}
		}
		fmt.Printf("%s  [%s]\n", line, strings.Join(notes, "; "))
	}
	if len(v.Members) > 0 {
		var ms []string
		for _, m := range v.Members {
			state := "live"
			if m.LeftAt != nil {
				state = "left"
			} else if !m.Live {
				state = "away"
			}
			ms = append(ms, fmt.Sprintf("%s (%s)", m.Label, state))
		}
		fmt.Printf("\nmembers: %s\n", strings.Join(ms, ", "))
	}
	if logN > 0 && len(v.Log) > 0 {
		fmt.Println("\nlog")
		printContLog(v.Log)
	}
}

func printContLog(log []store.ContinuityLog) {
	for _, l := range log {
		who := l.Label
		if who == "" {
			who = "bus"
		}
		line := fmt.Sprintf("  %s %-14s %-9s", l.At.Local().Format("01-02 15:04"), who, l.Kind)
		if l.Item != "" {
			line += " " + l.Item
		}
		if l.Text != "" {
			line += ": " + firstLine(l.Text, 200)
		}
		fmt.Println(line)
	}
}

func contAddCmd() *cobra.Command {
	var itemID, detail, after, assign, plan string
	c := &cobra.Command{
		Use:   "add <id> [title...]",
		Short: "Add an item (or several with --plan) to the queue",
		Long: `Adds work discovered along the way. --after lists the items it depends on;
--assign hands it to a session (label or id) or to proj:<name>. --plan takes a
JSON list of items ('-' = stdin) to add several at once; they may depend on
each other. Adding to a finished continuity reopens it.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var specs []bus.ItemSpec
			if plan != "" {
				p, err := readPlan(plan)
				if err != nil {
					return err
				}
				specs = p.Items
			} else {
				if len(args) < 2 {
					return errors.New("give a title, or --plan")
				}
				d, err := stdinText(detail)
				if err != nil {
					return err
				}
				specs = []bus.ItemSpec{{ID: itemID, Title: strings.Join(args[1:], " "), Detail: d, Deps: splitList(after), Assignee: assign}}
			}
			items, err := newClient().ContinuityAdd(ctx(), args[0], sessionID(), specs)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(items)
			}
			for _, it := range items {
				state := "waits for " + strings.Join(it.Deps, ", ")
				if it.Ready {
					state = "ready"
				}
				fmt.Printf("added %s %q (%s)\n", it.ID, it.Title, state)
			}
			return nil
		},
	}
	c.Flags().StringVar(&itemID, "id", "", "item id (default: i<n>)")
	c.Flags().StringVar(&detail, "detail", "", "what to do and how to verify it ('-' reads stdin)")
	c.Flags().StringVar(&after, "after", "", "comma-separated ids of items this one depends on")
	c.Flags().StringVar(&assign, "assign", "", "who may take it: label, session id or proj:<name>")
	c.Flags().StringVar(&plan, "plan", "", "JSON list of items, '-' for stdin")
	return c
}

func contEditCmd() *cobra.Command {
	var title, detail, after, assign string
	var unassign, noDeps bool
	c := &cobra.Command{
		Use:   "edit <id> <item>",
		Short: "Change an item's title, detail, dependencies or assignee",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := bus.ItemPatch{Session: sessionID()}
			if cmd.Flags().Changed("title") {
				p.Title = &title
			}
			if cmd.Flags().Changed("detail") {
				d, err := stdinText(detail)
				if err != nil {
					return err
				}
				p.Detail = &d
			}
			if cmd.Flags().Changed("after") || noDeps {
				deps := splitList(after)
				p.Deps = &deps
			}
			if cmd.Flags().Changed("assign") || unassign {
				if unassign {
					assign = ""
				}
				p.Assignee = &assign
			}
			it, err := newClient().ContinuityEdit(ctx(), args[0], args[1], p)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(it)
			}
			fmt.Printf("%s %q: %s, deps [%s], assignee %q\n", it.ID, it.Title, it.Status, strings.Join(it.Deps, ", "), it.Assignee)
			return nil
		},
	}
	c.Flags().StringVar(&title, "title", "", "new title")
	c.Flags().StringVar(&detail, "detail", "", "new detail ('-' reads stdin)")
	c.Flags().StringVar(&after, "after", "", "replace the dependencies (comma-separated item ids)")
	c.Flags().BoolVar(&noDeps, "no-deps", false, "remove all dependencies")
	c.Flags().StringVar(&assign, "assign", "", "label, session id or proj:<name>")
	c.Flags().BoolVar(&unassign, "unassign", false, "let anyone take it")
	return c
}

func contRetryCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "retry <id> <item>",
		Aliases: []string{"unblock", "reopen"},
		Short:   "Put a failed, blocked, skipped or done item back in the queue",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			status := store.ItemPending
			it, err := newClient().ContinuityEdit(ctx(), args[0], args[1], bus.ItemPatch{Session: sessionID(), Status: &status})
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(it)
			}
			fmt.Printf("%s %q is pending again\n", it.ID, it.Title)
			return nil
		},
	}
}

func contRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm <id> <item>",
		Aliases: []string{"remove"},
		Short:   "Remove an item nobody is working on",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return newClient().ContinuityRemove(ctx(), args[0], args[1], sessionID())
		},
	}
}

func contJoinCmd() *cobra.Command {
	var noHold bool
	c := &cobra.Command{
		Use:   "join [id]",
		Short: "Join a continuity as a worker",
		Long: `Makes this session a member and adds it to the continuity's channel. While
a member, the Stop hook keeps the session going as long as the continuity has
work for it (an item it holds, or one it can claim). --no-hold turns that off
for this session; CLAUDE_BUS_CONTINUITY_HOLD=0 turns it off everywhere.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			id, err := contID(cl, args)
			if err != nil {
				return err
			}
			v, err := cl.ContinuityJoin(ctx(), id, sessionID(), noHold)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v)
			}
			fmt.Printf("joined %s\n\n", v.ID)
			printContinuity(v, 0)
			return nil
		},
	}
	c.Flags().BoolVar(&noHold, "no-hold", false, "don't let the Stop hook keep this session working")
	return c
}

func contLeaveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "leave [id]",
		Short: "Leave a continuity; items you hold go back to the queue",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			id, err := contID(cl, args)
			if err != nil {
				return err
			}
			if err := cl.ContinuityLeave(ctx(), id, sessionID()); err != nil {
				return err
			}
			fmt.Printf("left %s\n", id)
			return nil
		},
	}
}

func contNextCmd() *cobra.Command {
	var item string
	var wait time.Duration
	var noHold bool
	c := &cobra.Command{
		Use:   "next [id]",
		Short: "Claim the next ready item (or the one you already hold)",
		Long: `Claims the next item for this session and prints what to do. If the session
already holds an item, that item is returned again, which makes the command
safe to repeat after a restart or a context compaction. Joins the continuity
if needed.

With --wait it blocks until an item becomes ready for this session.

Exit codes: 0 an item is yours; 3 nothing ready yet (others are working);
4 everything is done; 5 paused or cancelled; 6 stalled (remaining items are
blocked or failed).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			id, err := contID(cl, args)
			if err != nil {
				return err
			}
			req := bus.NextRequest{Session: sessionID(), Item: item, NoHold: noHold}
			deadline := time.Now().Add(wait)
			var resp bus.NextResponse
			for {
				left := time.Until(deadline)
				if left > 25*time.Second {
					left = 25 * time.Second
				}
				if left < 0 {
					left = 0
				}
				req.WaitSeconds = left.Seconds()
				if resp, err = cl.ContinuityNext(ctx(), id, req); err != nil {
					return err
				}
				if resp.Status != "waiting" || !time.Now().Before(deadline) {
					break
				}
			}
			if flagJSON {
				if err := printJSON(resp); err != nil {
					return err
				}
			} else {
				printNext(resp)
			}
			switch resp.Status {
			case "claimed", "resumed":
				return nil
			case "waiting":
				return exitError{code: exitContWaiting}
			case store.ContinuityDone:
				return exitError{code: exitContDone}
			case store.ContinuityPaused, store.ContinuityCancelled:
				return exitError{code: exitContStopped}
			}
			return exitError{code: exitContStalled}
		},
	}
	c.Flags().StringVar(&item, "item", "", "claim this item instead of the next in line")
	c.Flags().DurationVar(&wait, "wait", 0, "wait this long for an item to become ready")
	c.Flags().BoolVar(&noHold, "no-hold", false, "when joining: don't let the Stop hook keep this session working")
	return c
}

func indent(s, pad string) string {
	return pad + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n"+pad)
}

func printNext(r bus.NextResponse) {
	if r.Item == nil {
		fmt.Printf("%s: continuity %s — %s\n", strings.ToUpper(r.Status), r.ID, r.Counts)
		if r.Hint != "" {
			fmt.Println(r.Hint)
		}
		for _, o := range r.Others {
			line := fmt.Sprintf("  in progress: %s %q by %s", o.ID, o.Title, o.OwnerLabel)
			if o.Progress != "" {
				line += ": " + firstLine(o.Progress, 100)
			}
			fmt.Println(line)
		}
		return
	}
	it := r.Item
	fmt.Printf("%s %s %q — continuity %s (%s): %s\n", strings.ToUpper(r.Status), it.ID, it.Title, r.ID, r.Title, r.Counts)
	if r.Goal != "" {
		fmt.Printf("goal of the run: %s\n", firstLine(r.Goal, 300))
	}
	if it.Detail != "" {
		fmt.Printf("detail:\n%s\n", indent(it.Detail, "  "))
	}
	if len(r.Inputs) > 0 {
		fmt.Println("results of the items it depends on:")
		for _, in := range r.Inputs {
			line := fmt.Sprintf("  %s %q %s", in.ID, in.Title, in.Status)
			if in.By != "" {
				line += " by " + in.By
			}
			fmt.Println(line)
			if in.Result != "" {
				fmt.Println(indent(in.Result, "    "))
			}
		}
	}
	if it.Progress != "" {
		fmt.Printf("last recorded progress: %s\n", it.Progress)
	}
	if len(r.Log) > 0 {
		fmt.Println("history of this item (it was worked on before; continue from here, don't redo it):")
		printContLog(r.Log)
	}
	fmt.Printf("report:  claude-bus continuity progress %s %s \"<what you did, what is next>\"\n", r.ID, it.ID)
	fmt.Printf("finish:  claude-bus continuity done %s %s \"<result others can build on>\"   (or fail / block / release)\n", r.ID, it.ID)
}

func contProgressCmd() *cobra.Command {
	var pct int
	c := &cobra.Command{
		Use:   "progress <id> <item> <text...>",
		Short: "Record progress on the item you hold (text '-' reads stdin)",
		Args:  cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			text, err := stdinText(strings.Join(args[2:], " "))
			if err != nil {
				return err
			}
			it, err := newClient().ContinuityProgress(ctx(), args[0], args[1], sessionID(), text, pct)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(it)
			}
			fmt.Printf("progress recorded on %s\n", it.ID)
			return nil
		},
	}
	c.Flags().IntVar(&pct, "pct", 0, "rough completion of the item, 1-100")
	return c
}

func contFinishCmd(verb, use, short string, needText bool) *cobra.Command {
	outcome := map[string]string{"done": "done", "fail": "failed", "block": "blocked", "release": "released", "skip": "skipped"}[verb]
	min := 2
	if needText {
		min = 3
	}
	return &cobra.Command{
		Use:   verb + " " + use,
		Short: short,
		Args:  cobra.MinimumNArgs(min),
		RunE: func(cmd *cobra.Command, args []string) error {
			text, err := stdinText(strings.Join(args[2:], " "))
			if err != nil {
				return err
			}
			it, counts, err := newClient().ContinuityFinish(ctx(), args[0], args[1], sessionID(), outcome, text)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]any{"item": it, "counts": counts})
			}
			fmt.Printf("%s %s — %s\n", it.ID, outcome, counts)
			if outcome == "done" || outcome == "skipped" {
				fmt.Printf("next: claude-bus continuity next %s --wait 9m\n", args[0])
			}
			return nil
		},
	}
}

func contStatusCmd(verb, status, short string) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " [id] [note...]",
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			id, err := contID(cl, args)
			if err != nil {
				return err
			}
			note := ""
			if len(args) > 1 {
				note = strings.Join(args[1:], " ")
			}
			v, err := cl.ContinuitySetStatus(ctx(), id, sessionID(), status, note)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v)
			}
			fmt.Printf("%s is %s — %s\n", v.ID, v.Status, v.Counts)
			return nil
		},
	}
}

func contLogCmd() *cobra.Command {
	var n int
	c := &cobra.Command{
		Use:   "log <id> [item]",
		Short: "Show the history of a continuity or of one item",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl := newClient()
			var log []store.ContinuityLog
			var err error
			if len(args) == 2 {
				log, err = cl.ContinuityItemLog(ctx(), args[0], args[1], n)
			} else {
				var v bus.ContinuityView
				v, err = cl.ContinuityGet(ctx(), args[0], n)
				log = v.Log
			}
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(log)
			}
			printContLog(log)
			return nil
		},
	}
	c.Flags().IntVarP(&n, "lines", "n", 50, "number of entries")
	return c
}

func contDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a continuity and its history",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return newClient().ContinuityDelete(ctx(), args[0], sessionID())
		},
	}
}
