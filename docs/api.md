# REST and MCP reference

Every endpoint except `GET /v1/health` requires
`Authorization: Bearer <token>`. Requests and responses are JSON. Errors look
like `{"error": "..."}` and use these status codes:

- `400` invalid input
- `401` missing or wrong token
- `404` unknown session, lease, note or ticket
- `409` version conflict; the body also includes `current_version`

Durations are given in seconds (`ttl_seconds`, `wait_seconds`,
`timeout_seconds`).

## Sessions

| Method and path | Body / query | Result |
|---|---|---|
| `POST /v1/sessions` | `{id, label?, project?, groups?, host?, cwd?, git_branch?, status_text?, channels?}` | Session. Registers or revives the session and replaces its channels. A `joined` event goes to each channel the session newly joins. |
| `GET /v1/sessions/{id}` | | Session |
| `POST /v1/sessions/{id}/heartbeat` | `{status?}` | `204`. Returns `404` if the session is unknown or has ended; register it again. |
| `POST /v1/sessions/{id}/end` | `{reason?}` | `204`. Releases the session's leases and queue tickets and posts `left`. |
| `POST /v1/sessions/{id}/join` | `{channel}` | `204` |
| `GET /v1/who?channel=` | | `{sessions: [...]}`, live sessions only |

## Messages

| Method and path | Body | Result |
|---|---|---|
| `POST /v1/messages` | `{channel, session, body, kind?, meta?, reply_to?}` | Message, including its `seq` |
| `GET /v1/messages?channel=&channel=&limit=&session=` | | `{messages}`: the last `limit` messages (default 20), oldest first. Cursors are not touched. |
| `POST /v1/read` | `{session, channels?, peek?, limit?, include_own?, attention?, skip_lease_events?, skip_presence_events?, skip_continuity_progress?}` | `{messages}`. Advances the session's cursors unless `peek` is set. |
| `POST /v1/wait` | the `read` body plus `timeout_seconds` (default 30, max 600) | `{messages, timed_out}` |

How reads behave:

- `kind` is one of `msg`, `event`, `request` or `reply`.
- If `channels` is empty, the read uses the session's own channels.
- The reader's own messages, and events about the reader, are skipped.
- A message's `from` field holds the sender's label.
- With `attention: true`, a read returns only requests and messages addressed
  to the reader. Addressing works through `meta.to` (an id or label, or a list
  of them), or through an `@label` or `@<first 8 chars of the id>` mention in
  the body.
- Attention reads use a separate cursor. Messages already delivered through it
  are not returned again by a normal read.

## Leases

| Method and path | Body / query | Result |
|---|---|---|
| `POST /v1/leases/acquire` | `{resource, session, ttl_seconds?, wait_seconds?, note?, ticket?}` | `{status, lease?, ticket?, position?, holders?}` |
| `POST /v1/leases/{id}/renew` | `{ttl_seconds?}` | Lease |
| `DELETE /v1/leases/{id}` | | `204` |
| `GET /v1/leases?resource=` | | `{resources: [{name, capacity, description, holders, queue}]}` |

`status` takes one of three values:

- `granted`: the slot is yours.
- `queued`: you hold a place in the FIFO queue. Call again with the returned
  `ticket` within the ticket grace period (15 s) to keep your place.
- `busy`: the resource is full and `wait_seconds` was 0.

If a slot is granted while you are between polls, the lease waits for your
ticket for the grace period.

## Notes

| Method and path | Body / query | Result |
|---|---|---|
| `GET /v1/note?key=` | | Note, or `404` |
| `PUT /v1/note` | `{key, value, session, meta?, if_version?, ttl_seconds?}` | Note |
| `DELETE /v1/note?key=&session=&if_version=` | | `204` |
| `GET /v1/notes?prefix=&limit=` | | `{notes}` |

Keys look like `<channel>/<path>`. `if_version` controls the write:

- Omitted: the write is unconditional.
- `0`: the write only creates the note.
- `n`: the write succeeds only if the note is currently at version `n`.

A note whose TTL has expired counts as absent, so its version is 0.

## Continuity

A continuity is a work queue. `ContinuityView` is
`{id, channel, title, goal, status, status_note, rev, counts, items, members, log?}`:

- `status`: `active`, `paused`, `done` or `cancelled`. It becomes `done` on its
  own when every item is done or skipped, and `active` again when work is
  added.
- `counts`: `{total, pending, ready, in_progress, done, failed, blocked, skipped}`;
  `ready` is the part of `pending` whose dependencies are met.
- `items[]`: `{id, pos, title, detail, status, deps, assignee, owner, owner_label,
  progress, pct, result, attempts, started_at, finished_at, progress_at, ready, wave}`.
  `owner` holds the item while it is `in_progress` and is otherwise the last
  session that worked on it. `wave` is the item's depth in the dependency
  graph, starting at 0.
- `members[]`: `{session, label, hold, joined_at, left_at?, live}`.
- `rev` grows with every change.

| Method and path | Body / query | Result |
|---|---|---|
| `GET /v1/continuities?channel=&all=1` | | `{continuities}`; open ones unless `all` |
| `POST /v1/continuities` | `{title, session, id?, channel?, goal?, items?, no_join?}` | ContinuityView. `items[]` is `{id?, title, detail?, deps?, assignee?}`. `409` if the id exists. |
| `GET /v1/continuities/{id}?log=100` | | ContinuityView with the last `log` entries |
| `DELETE /v1/continuities/{id}?session=` | | `204` |
| `POST /v1/continuities/{id}/status` | `{session, status, note?}` | ContinuityView. `status` is `active`, `paused` or `cancelled`. |
| `POST /v1/continuities/{id}/join` | `{session, no_hold?}` | ContinuityView. Also adds the session to the continuity's channel. |
| `POST /v1/continuities/{id}/leave` | `{session}` | `204`. The session's items go back to the queue. |
| `POST /v1/continuities/{id}/next` | `{session, item?, wait_seconds?, no_hold?}` | `{status, item?, inputs?, log?, hint?, continuity, title, goal, counts, others?}` |
| `POST /v1/continuities/{id}/items` | `{session, items}` | `{items}` |
| `PATCH /v1/continuities/{id}/items/{item}` | `{session, title?, detail?, deps?, assignee?, status?}` | Item. `status` may be set to `pending`, `skipped` or `blocked`. |
| `DELETE /v1/continuities/{id}/items/{item}?session=` | | `204`; `409` while the item is in progress |
| `GET /v1/continuities/{id}/items/{item}/log?limit=` | | `{log}` |
| `POST /v1/continuities/{id}/items/{item}/progress` | `{session, text, pct?}` | Item |
| `POST /v1/continuities/{id}/items/{item}/finish` | `{session, outcome, text?}` | `{item, counts}`. `outcome` is `done`, `failed`, `blocked`, `released` or `skipped`. |
| `GET /v1/continuity/mine?session=` | | `{continuities}` as that session sees them: `{id, title, channel, status, rev, member, hold, counts, held, interrupted, ready, working, token}` |

`next` answers with one of these `status` values:

- `claimed`: `item` is now held by the session. `inputs` carries the results
  of the items it depends on, and `log` its history if it was worked on before.
- `resumed`: the session already held `item`.
- `waiting`: nothing is ready for the session, but other work is in progress
  or ready for others. With `wait_seconds` (max 600) the call blocks until
  that changes.
- `stalled`: what remains is blocked, failed, or waits on such items.
- `done`, `paused`, `cancelled`.

Rules the server enforces:

- A session holds at most one item per continuity through `next`.
- Progress and finish need the holder. Another session gets `409`; a session
  id starting with `human:` may act on any item.
- Progress on a pending item claims it, so a session whose item was requeued
  can carry on if nobody else took it.
- An assignee is a session id or label (with or without `@`), or `proj:<name>`.
- Dependencies must exist and must not form a cycle (`400`).
- Every change appends to the continuity's log and posts an event to its
  channel with `meta.event = "continuity.*"`, `meta.continuity` and, for item
  events, `meta.item`. Events a session must notice (an item ready for its
  assignee, pause, resume, cancel, a failure, completion) carry `meta.to`.

## Digest

`POST /v1/digest` with `{session, channels?, max_messages?, note_prefixes?}`
returns `{self, peers, messages, unread, resources, notes, continuities}` in one
round trip (`continuities` is what `GET /v1/continuity/mine` returns).
Its unread messages are marked as read. The SessionStart hook uses it.

## Dashboard endpoints

`GET /v1/overview?history=1h` returns a snapshot for the web UI:

- `sessions`: every live session, plus sessions that ended within `history`,
  each with a `live` flag.
- `channels`: each channel's `messages`, `last_seq`, `last_at` and `members`
  (the ids of its live sessions).
- `resources`: lease holders and queues.
- `notes`: all live notes.
- `continuities`: every open continuity, and those closed within `history`
  (at least 24h), as ContinuityViews without their logs.
- `recent`: the last 200 messages across all channels, with `from` labels.
- `last_seq`.

`GET /v1/events?after=<seq>&timeout=25` long-polls for messages on every
channel with `seq > after`. It returns `{messages}`, which is empty on
timeout. It doesn't move any read cursor.

`GET /ui` serves the dashboard page without auth. `GET /` redirects to it.

## MCP

`POST /mcp` speaks MCP Streamable HTTP. It is stateless and replies with plain
JSON. The tools are:

| Tool | Arguments |
|---|---|
| `bus_who` | `channel?` |
| `bus_post` | `channel, body, kind?, reply_to?, to?, session?` |
| `bus_read` | `channels?, peek?, session?` |
| `bus_wait` | `channels?, timeout_seconds?, session?` |
| `bus_lease_acquire` | `resource, ttl_seconds?, wait_seconds?, note?, ticket?, session?` |
| `bus_lease_release` | `lease_id` |
| `bus_lease_status` | `resource?` |
| `bus_note_get` | `key` |
| `bus_note_set` | `key, value, if_version?, ttl_seconds?, session?` |
| `bus_note_list` | `prefix` |
| `bus_continuity_list` | `channel?, all?` |
| `bus_continuity_show` | `continuity` |
| `bus_continuity_create` | `title, items, id?, goal?, channel?, session?` |
| `bus_continuity_add` | `continuity, items, session?` |
| `bus_continuity_next` | `continuity, item?, wait_seconds?, session?` |
| `bus_continuity_progress` | `continuity, item, text, pct?, session?` |
| `bus_continuity_finish` | `continuity, item, outcome, text?, session?` |
| `bus_continuity_set_status` | `continuity, status, note?, session?` |

The server finds the calling session in this order:

1. the `session` argument
2. the `X-Claude-Bus-Session` header
3. the only live session on the caller's host, taken from the
   `X-Claude-Bus-Host` header that `claude-bus mcp-headers` sends

If none of these settles it, the tool returns an error that asks for `session`.
