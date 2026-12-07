---
name: continuity-status
description: Show where a claude-bus continuity stands - progress, who holds what, what is blocked.
argument-hint: "[continuity id]"
disable-model-invocation: true
allowed-tools: Bash(claude-bus continuity:*), Bash(claude-bus cont:*), Bash(claude-bus who:*), Bash(claude-bus ui:*)
---

Report the state of the continuity: `$ARGUMENTS`

```sh
claude-bus continuity list --all            # when no id was given
claude-bus continuity show <id> --log 20
```

Summarize in a few lines: how far it is (done/total), what each session is
working on and its last recorded progress, what is ready but untaken, and
above all what is blocked or failed and what the user needs to decide. Mention
that `claude-bus ui` shows the queue as a graph. Change nothing.
