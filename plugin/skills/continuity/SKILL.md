---
name: continuity
description: Use when the user asks to "use continuity", to run a large task autonomously, to work through a queue or plan to the end without stopping, or to split a large task between several Claude sessions; when the SessionStart context or a Stop-hook message mentions a continuity; when a bus message says a continuity item is ready for you, or that a continuity was paused or resumed; and when the user asks to pause, stop, resume, extend or check such a run. Explains the claude-bus continuity work queue - plan, claim, record progress, finish, add items, hand work to other sessions, stop and resume at any point.
---

# Continuity: a shared, resumable work queue

A continuity is a work queue stored in the claude-bus daemon. It starts from a
plan, grows while the run goes on, and belongs to nobody's context window: it
survives compaction, `/clear`, a closed terminal and a daemon restart. One
session can drain it alone, or several sessions can share it, each taking the
items meant for it. The user watches it in the dashboard (`claude-bus ui`).

Every item is `pending`, `in_progress`, `done`, `failed`, `blocked` (needs the
user) or `skipped`. An item is *ready* when it is pending and everything it
depends on is done or skipped. Items with no dependency between them form a
*wave* and can run in parallel in different sessions.

All commands are `claude-bus continuity <verb>` (alias `claude-bus cont`). The
`bus_continuity_*` MCP tools do the same; pass `session` to them.

## Starting a run

1. **Look first.** `claude-bus continuity list` shows open continuities. If one
   already covers the task, resume it (below) instead of creating a second one.
2. **Plan.** Break the task into items that each end in something checkable
   (a passing test, a merged file, a decision written down). Aim for items of
   roughly 10–60 minutes; a queue of 5–30 items is normal. For each item write:
   - `id`: short and meaningful (`schema`, `api-auth`, `e2e`), not `i7`;
   - `title`: what will be true when it is done;
   - `detail`: what to do, where, and how to verify it. Write it for a session
     that has none of your context, because that may be who picks it up;
   - `deps`: the ids it needs finished first. Leave independent items
     independent, that is what lets them run in parallel;
   - `assignee` (optional): see "Working with other sessions".
3. **Create it** with the plan on stdin. It lives on your project channel
   unless you pass `--channel` (use `group:<name>` when sessions of several
   repositories share it):

   ```sh
   claude-bus continuity create --plan - <<'JSON'
   {"id": "oidc-migration", "title": "Migrate auth to OIDC",
    "goal": "All services log in through OIDC; legacy cookies removed; e2e green.",
    "items": [
      {"id": "design", "title": "Decide token and session model", "detail": "…"},
      {"id": "api",    "title": "API accepts OIDC tokens", "deps": ["design"], "detail": "…"},
      {"id": "web",    "title": "Web login uses OIDC",     "deps": ["design"], "detail": "…"},
      {"id": "e2e",    "title": "Login e2e suite passes",  "deps": ["api", "web"], "detail": "…"}
    ]}
   JSON
   ```

4. Tell the user the continuity id and that the queue is visible in the
   dashboard, then start the loop. Don't wait for approval of the plan unless
   the user asked to review it first.

## The loop

Repeat until `next` says the queue is done:

```sh
claude-bus continuity next <id> --wait 9m     # run Bash with timeout 600000
```

| Exit | Meaning | What to do |
|---|---|---|
| 0 | an item is yours (`CLAIMED`), or you already held one (`RESUMED`) | do the work described in the output |
| 3 | nothing is ready for you yet, others are working | run the same command again; it blocks until work appears |
| 4 | every item is done | verify the goal as a whole, report to the user, stop |
| 5 | paused or cancelled | stop; see "Stopping" |
| 6 | stalled: what remains is blocked or failed | report what is blocked and why, stop |

For the item you hold:

1. Read the whole `next` output. It carries the item's detail, the results of
   the items it depends on, and, when the item was started before, its history.
   **Continue from that history; don't redo finished work.**
2. Do the work. Follow the other bus conventions meanwhile: wrap heavy
   commands in `claude-bus run --lease heavy -- …`, claim directories before
   large edits.
3. **Record progress as you go**, after each meaningful step and at least
   every 10 minutes:

   ```sh
   claude-bus continuity progress <id> <item> --pct 60 "migration written and applied locally; next: backfill script"
   ```

   Write it as a checkpoint: what is finished, what is next, anything a
   successor must know (branch, files, the command that verifies it). This is
   what makes the run resumable, and it is all the user sees while you work.
4. **Close the item**, always, with exactly one of:

   | Command | When |
   |---|---|
   | `done <id> <item> "<result>"` | finished and verified. The result is handed to the items that depend on it, so state facts they need: names, paths, decisions, how you verified. |
   | `fail <id> <item> "<why>"` | it can't be done as planned. Say what you tried. Then add replacement items if you see another way. |
   | `block <id> <item> "<question>"` | only the user can unblock it (a credential, a decision, an approval). Go on with other items. |
   | `release <id> <item> "<checkpoint>"` | you are stopping before it is finished. The checkpoint is where the next session starts. |
   | `skip <id> <item> "<why>"` | it turned out to be unnecessary. |

5. Tell the user in one line what was finished and what is next, then run
   `next` again. Don't stop between items and don't ask whether to continue;
   the run is autonomous.

Never mark an item done that you didn't finish or verify. `fail` and `block`
are honest outcomes; a false `done` breaks every item that depends on it.

## Changing the plan while it runs

The plan is expected to change. Put new work in the queue instead of keeping
it in your head:

```sh
claude-bus continuity add <id> --id fix-flaky-login --after api "Fix the flaky login test" --detail "…"
claude-bus continuity add <id> --plan -            # several items as a JSON list on stdin
claude-bus continuity edit <id> <item> --after a,b --assign @web --detail "…"
claude-bus continuity retry <id> <item>            # failed / blocked / skipped / done → pending again
claude-bus continuity rm <id> <item>               # only items nobody is working on
```

Split an item that turns out too large: add the parts as new items, make the
items that depended on it depend on the parts (`edit --after`), and `skip` or
narrow the original.

## Working with other sessions

- A session joins with `claude-bus continuity join <id>`; `next` joins
  implicitly. Members are on the continuity's channel and see its events.
- Without an assignee any member may take an item. Use `assignee` to place
  work: `@<label>` or a session id for one session, `proj:<name>` for whichever
  session works in that repository. Give work in another repository to
  `proj:<that repo>`; don't edit another project's files yourself.
- The assignee is told as soon as its item becomes ready. To hand over more
  than the item's detail holds, put it in the `done` result of the item it
  depends on, or post to the channel (`bus-coordination` skill).
- See who is live with `claude-bus who <channel>` before assigning to a label.
  If nobody can take an item assigned elsewhere, say so to the user rather
  than waiting forever.
- When you have nothing ready, wait with `next --wait 9m`, repeatedly. Don't
  sleep, don't poll `show`, don't take an item assigned to someone else.

## Stopping and resuming

**The user asks to stop or pause:**

```sh
claude-bus continuity pause <id> "<why>"                       # everyone: nothing new is claimed
claude-bus continuity release <id> <item> "<state and next steps>"   # your own item
```

Then stop and report where things stand. If only you should stop while others
go on, use `claude-bus continuity leave <id>` instead of `pause`.

**You are told a continuity was PAUSED** (a bus message, or `next` exits 5):
finish the step you are in, `release` your item with a checkpoint, and stop.

**Resuming** (a new session, after `/clear`, the next day):

```sh
claude-bus continuity show <id>        # where things stand
claude-bus continuity resume <id>      # only if it is paused and the user asked to continue
claude-bus continuity next <id> --wait 9m
```

`next` gives you back the item you held, or the interrupted item you worked on
before, together with its history. Resume a paused continuity only when the
user asks.

## What the hooks do for you

- **Session start, `/clear`, compaction:** the claude-bus context lists the
  continuities you are in, the item you hold and its last progress. When you
  see it, you are in the middle of a run: call `next` and carry on.
- **Progress reminder:** if you hold an item for 10 minutes without recording
  progress, a tool call brings a reminder. Record progress then.
- **Stop hold:** when you try to end your turn while the continuity still has
  work for you, the Stop hook sends you back once with what to do. If you truly
  can't continue, close the item (`block`, `fail` or `release`) and stop again;
  it won't hold you twice for the same situation.
- An item whose session ended goes back to the queue at once; one whose session
  went silent goes back after 10 minutes. If you are told an item is "held by"
  someone else, drop it and call `next`.

## Reporting to the user

Keep it short and regular: one line when an item is finished (what, and what
is next), a few lines when the plan changes or something blocks. At the end,
summarize against the goal: what was done, what failed or was skipped and why,
what the user must still decide. `claude-bus continuity show <id> --log 30`
gives you the facts for that summary.
