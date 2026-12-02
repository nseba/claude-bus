---
name: handoff
description: Hand off the current task to another session over claude-bus - write a handoff note with state and next steps and notify it.
argument-hint: "[@label] [topic]"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*), Bash(git status:*), Bash(git diff:*), Bash(git log:*)
---

Hand off the current work: `$ARGUMENTS`

1. Summarize from this conversation and `git status`/`git diff --stat`:
   goal, what's done, what's in progress, open questions, exact next steps,
   files touched, how to verify. Keep it under ~40 lines.
2. Store it as a note so it survives this session:
   `claude-bus note set proj:<name>/handoff/<topic> -` with the summary on stdin
   (pick a short kebab-case topic if none was given).
3. Notify: `claude-bus post proj:<name> --kind request [--to <label>] "handoff: <topic> - read note proj:<name>/handoff/<topic>"`.
4. Release this session's claims on the area (see `/session-bus:release`)
   unless the user says to keep them, and report what you posted.
