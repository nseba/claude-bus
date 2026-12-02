---
name: heavy-work
description: Use before running a CPU-, memory- or disk-heavy command such as a full build, a complete test suite, a docker image build, an integration/e2e test run, a large compile, terraform plan/apply on a big root, or anything that saturates the machine, when claude-bus is available. Explains wrapping the command in the shared `heavy` lease so parallel sessions don't overload the machine.
---

# Heavy work: take a `heavy` slot first

Several Claude sessions share one machine. The bus has a counting semaphore
named `heavy` (capacity configured by the user, usually 2). Wrap heavy
commands so they wait for a slot:

```sh
claude-bus run --lease heavy -- make test
claude-bus run --lease heavy --note "e2e suite" -- npm run test:e2e
claude-bus run --lease heavy -- docker build -t app .
```

`run` waits in FIFO order, renews the lease while the command runs, releases
it when the command exits (also on Ctrl-C or a crash, via TTL), and propagates
the exit code. If the bus is down, the command runs anyway.

## What counts as heavy

Heavy: full builds, whole test suites, docker builds, e2e/integration tests,
bundlers on large projects, `go test ./...` with `-race`, big terraform plans.

Not heavy: running one test file, linters on a few files, `git`, `ls`, small
scripts, starting a dev server you'll leave idle.

## Behaviour

- Use the Bash tool's timeout generously: `run` may wait for a slot first.
  `--wait 30m` is the default maximum wait.
- See who holds the slots: `claude-bus lease status heavy`.
- Don't hold a slot while idle. Never acquire `heavy` manually for a whole
  session; wrap each command.
- For a long-lived process, prefer `run` around it rather than
  `lease acquire` (manual leases are not renewed and expire after the TTL).
- Other named locks work the same way, for example a shared database or port:
  `claude-bus run --lease db:staging -- ./migrate.sh` (capacity 1 = mutex).
