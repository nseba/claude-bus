---
name: claiming-work
description: Use before a large edit, refactor, migration or rename that touches a directory or subsystem other sessions might also be editing; when the SessionStart digest lists owner notes; when finishing such work; or when making a project decision other sessions must respect. Explains claude-bus owner notes (claims) and decision notes.
---

# Claiming areas and recording decisions

Shared notes are key/value entries named `<channel>/<path>` with versions for
optimistic concurrency. Two conventions matter:

| Key | Meaning |
|---|---|
| `proj:<name>/owner/<path>` | a session is actively changing `<path>`; others should coordinate first |
| `proj:<name>/decision/<topic>` | a decision every session on the project should follow |

## Before a large change

1. Check for claims: `claude-bus note list proj:<name>/owner/` (or `bus_note_list`).
2. If someone else owns an overlapping path, don't start editing it. Ask them on
   the project channel (`@<label>`, `--kind request`) or pick other work.
3. Claim the area with a create-only note that expires on its own:

   ```sh
   claude-bus note set --ttl 2h --if-version 0 proj:<name>/owner/src/auth "refactoring session handling"
   ```

   A conflict error means someone claimed it first: read it with
   `claude-bus note get <key>` and coordinate.

## While working and when done

- Extend a long claim by setting it again with the current version
  (`--if-version <n>`), or a fresh `--ttl`.
- When finished, delete the claim and announce it:

  ```sh
  claude-bus note del proj:<name>/owner/src/auth
  claude-bus post proj:<name> "done: session handling refactor merged"
  ```

## Decisions

Record decisions that other sessions must respect, and read them before
working in the area:

```sh
claude-bus note set proj:<name>/decision/pagination "cursor-based, opaque base64 cursors"
claude-bus note list proj:<name>/decision/
```

Keep claims small and specific (a directory or subsystem, not the whole repo).
