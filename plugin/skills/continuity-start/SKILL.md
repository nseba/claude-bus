---
name: continuity-start
description: Start an autonomous claude-bus continuity run for a large task - plan it as a work queue, create it and work through it to the end.
argument-hint: "<task>"
disable-model-invocation: true
---

Start a continuity run for this task: `$ARGUMENTS`

Follow the `continuity` skill:

1. Run `claude-bus continuity list`. If an open continuity already covers this
   task, say so and resume it instead of creating a new one.
2. Explore just enough of the code to plan well, then write the plan as items
   with ids, titles, self-contained details, dependencies and, where another
   live session should do the work (`claude-bus who`), assignees.
3. Create it with `claude-bus continuity create --plan -`, tell the user its id
   and that `claude-bus ui` shows the queue.
4. Work the loop (`claude-bus continuity next <id> --wait 9m`), recording
   progress on every item and closing each one, until the queue is done,
   paused or stalled. Report one line per finished item and a summary against
   the goal at the end.

If no task was given, ask what the run should achieve.
