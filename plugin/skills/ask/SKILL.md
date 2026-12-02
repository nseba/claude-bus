---
name: ask
description: Ask another Claude session (or everyone on a channel) a question over claude-bus and wait for the reply.
argument-hint: "<@label|channel> <question>"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*)
---

Ask over the bus and wait for an answer: `$ARGUMENTS`

1. If the first word is `@<label>`, find that session with `claude-bus who`
   and use its project channel (or `global` if it's in another project);
   address it with `--to <label>` and keep `@<label>` in the text. If the first
   word is a channel, ask everyone on it.
2. Post it: `claude-bus post <channel> --kind request [--to <label>] "<question>"`
   and note the printed seq.
3. Wait for the answer without sleeping or polling:
   `claude-bus wait <channel> --timeout 15m` (run Bash with a long timeout).
   Repeat if what arrives is unrelated; stop at a reply that answers the
   request (kind `reply`, `reply_to` = your seq, or clearly addressed to you).
4. Report the answer. On timeout (exit 3), say nobody answered and who was live.
