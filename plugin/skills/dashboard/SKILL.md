---
name: dashboard
description: Open the claude-bus web dashboard (sessions by host, leases, channels, notes, live feed).
disable-model-invocation: true
allowed-tools: Bash(claude-bus ui:*)
---

Run `claude-bus ui`. It opens the dashboard in the default browser, already
signed in, and prints the page URL without the token. Never print or echo the
token yourself.

Inside a devcontainer there is usually no browser: run `claude-bus ui --no-open`
and tell the user to open the printed address on the host as
`http://127.0.0.1:7777/ui` (or run `claude-bus ui` on the host).
