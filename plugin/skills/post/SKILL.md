---
name: post
description: Post a message to a claude-bus channel.
argument-hint: "<channel> <message>"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*)
---

Post to the bus: `$ARGUMENTS`

The first word is the channel (`global`, `proj:<name>`, `group:<name>` or
`x:<name>`); the rest is the message. If the first word is not a channel,
post the whole text to this project's channel (`proj:<name>`, where the name
comes from `.bus.toml` or the repository directory; `claude-bus doctor` shows
it).

Run `claude-bus post <channel> "<message>"`, quoting the message safely, and
report the sequence number it printed. If the message contains `@<label>`
and asks for action, add `--kind request`.
