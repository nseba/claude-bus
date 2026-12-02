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
| `POST /v1/read` | `{session, channels?, peek?, limit?, include_own?, attention?, skip_lease_events?, skip_presence_events?}` | `{messages}`. Advances the session's cursors unless `peek` is set. |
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

## Digest

`POST /v1/digest` with `{session, channels?, max_messages?, note_prefixes?}`
returns `{self, peers, messages, unread, resources, notes}` in one round trip.
Its unread messages are marked as read. The SessionStart hook uses it.

## Dashboard endpoints

`GET /v1/overview?history=1h` returns a snapshot for the web UI:

- `sessions`: every live session, plus sessions that ended within `history`,
  each with a `live` flag.
- `channels`: each channel's `messages`, `last_seq`, `last_at` and `members`
  (the ids of its live sessions).
- `resources`: lease holders and queues.
- `notes`: all live notes.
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

The server finds the calling session in this order:

1. the `session` argument
2. the `X-Claude-Bus-Session` header
3. the only live session on the caller's host, taken from the
   `X-Claude-Bus-Host` header that `claude-bus mcp-headers` sends

If none of these settles it, the tool returns an error that asks for `session`.
