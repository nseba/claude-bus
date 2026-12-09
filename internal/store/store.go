// Package store is the SQLite persistence layer.
//
// It uses a single connection (database/sql pool of size 1) so all writes are
// serialized by Go rather than by SQLite's busy handler; the bus service adds
// its own locking on top for multi-statement invariants.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // driver
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store wraps the database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL DEFAULT '',
  project TEXT NOT NULL DEFAULT '',
  groups_json TEXT NOT NULL DEFAULT '[]',
  host TEXT NOT NULL DEFAULT '',
  cwd TEXT NOT NULL DEFAULT '',
  git_branch TEXT NOT NULL DEFAULT '',
  status_text TEXT NOT NULL DEFAULT '',
  started_at INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL,
  ended_at INTEGER,
  end_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS sessions_live ON sessions(ended_at, last_seen_at);
CREATE TABLE IF NOT EXISTS session_channels (
  session_id TEXT NOT NULL,
  channel TEXT NOT NULL,
  PRIMARY KEY (session_id, channel)
);
CREATE INDEX IF NOT EXISTS session_channels_ch ON session_channels(channel);
CREATE TABLE IF NOT EXISTS channels (
  name TEXT PRIMARY KEY,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  channel TEXT NOT NULL,
  session_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  body TEXT NOT NULL,
  meta TEXT NOT NULL DEFAULT '{}',
  reply_to INTEGER,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_ch_seq ON messages(channel, seq);
CREATE INDEX IF NOT EXISTS messages_created ON messages(created_at);
CREATE TABLE IF NOT EXISTS cursors (
  session_id TEXT NOT NULL,
  channel TEXT NOT NULL,
  seq INTEGER NOT NULL,
  PRIMARY KEY (session_id, channel)
);
CREATE TABLE IF NOT EXISTS leases (
  id TEXT PRIMARY KEY,
  resource TEXT NOT NULL,
  session_id TEXT NOT NULL,
  note TEXT NOT NULL DEFAULT '',
  ttl_ms INTEGER NOT NULL,
  acquired_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS leases_res ON leases(resource);
CREATE TABLE IF NOT EXISTS notes (
  key TEXT PRIMARY KEY,
  channel TEXT NOT NULL,
  value TEXT NOT NULL,
  meta TEXT NOT NULL DEFAULT '{}',
  updated_by TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  version INTEGER NOT NULL,
  expires_at INTEGER
);
`

// Open opens (and migrates) the database at path. Use ":memory:" for tests.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		dsn = "file:" + path
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)
	if _, err := db.Exec(schema + continuitySchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO meta(k,v) VALUES('schema_version','1')`); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle (tests, doctor).
func (s *Store) DB() *sql.DB { return s.db }

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

func nullTime(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := fromMS(n.Int64)
	return &t
}

// ---------- sessions ----------

// Session is a Claude Code instance.
type Session struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	Project    string     `json:"project"`
	Groups     []string   `json:"groups"`
	Host       string     `json:"host"`
	Cwd        string     `json:"cwd"`
	GitBranch  string     `json:"git_branch"`
	StatusText string     `json:"status_text"`
	StartedAt  time.Time  `json:"started_at"`
	LastSeenAt time.Time  `json:"last_seen_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	EndReason  string     `json:"end_reason,omitempty"`
	Channels   []string   `json:"channels,omitempty"`
}

const sessionCols = `id,label,project,groups_json,host,cwd,git_branch,status_text,started_at,last_seen_at,ended_at,end_reason`

func scanSession(sc interface{ Scan(...any) error }) (Session, error) {
	var s Session
	var groups string
	var started, seen int64
	var ended sql.NullInt64
	err := sc.Scan(&s.ID, &s.Label, &s.Project, &groups, &s.Host, &s.Cwd, &s.GitBranch, &s.StatusText, &started, &seen, &ended, &s.EndReason)
	if err != nil {
		return s, err
	}
	_ = json.Unmarshal([]byte(groups), &s.Groups)
	if s.Groups == nil {
		s.Groups = []string{}
	}
	s.StartedAt, s.LastSeenAt, s.EndedAt = fromMS(started), fromMS(seen), nullTime(ended)
	return s, nil
}

// GetSession loads one session (with its channels).
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE id=?`, id)
	sess, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sess, ErrNotFound
	}
	if err != nil {
		return sess, err
	}
	sess.Channels, err = s.SessionChannels(ctx, id)
	return sess, err
}

// UpsertSession inserts or updates the descriptive fields of a session and
// clears ended_at. started_at is kept for existing rows.
func (s *Store) UpsertSession(ctx context.Context, x Session, now time.Time) error {
	g, _ := json.Marshal(x.Groups)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO sessions(id,label,project,groups_json,host,cwd,git_branch,status_text,started_at,last_seen_at,ended_at,end_reason)
VALUES(?,?,?,?,?,?,?,?,?,?,NULL,'')
ON CONFLICT(id) DO UPDATE SET
  label=CASE WHEN excluded.label<>'' THEN excluded.label ELSE label END,
  project=excluded.project, groups_json=excluded.groups_json, host=excluded.host,
  cwd=excluded.cwd, git_branch=excluded.git_branch,
  status_text=CASE WHEN excluded.status_text<>'' THEN excluded.status_text ELSE status_text END,
  last_seen_at=excluded.last_seen_at, ended_at=NULL, end_reason=''`,
		x.ID, x.Label, x.Project, string(g), x.Host, x.Cwd, x.GitBranch, x.StatusText, ms(now), ms(now))
	return err
}

// Touch updates last_seen_at (and optionally status) of a not-ended session.
// Returns false if the session does not exist or has ended.
func (s *Store) Touch(ctx context.Context, id, status string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at=?,
  status_text=CASE WHEN ?<>'' THEN ? ELSE status_text END
  WHERE id=? AND ended_at IS NULL`, ms(now), status, status, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Revive makes a session live again if it ended only because its presence
// lapsed. Sessions that ended explicitly stay ended.
func (s *Store) Revive(ctx context.Context, id string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET ended_at=NULL, end_reason='', last_seen_at=?
  WHERE id=? AND ended_at IS NOT NULL AND end_reason='expired'`, ms(now), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// EndSession marks a session ended. Returns false if it was already ended or unknown.
func (s *Store) EndSession(ctx context.Context, id, reason string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET ended_at=?, end_reason=? WHERE id=? AND ended_at IS NULL`, ms(now), reason, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// StaleSessions returns not-ended sessions whose last_seen_at is before cutoff.
func (s *Store) StaleSessions(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM sessions WHERE ended_at IS NULL AND last_seen_at < ?`, ms(cutoff))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// LiveSessions lists sessions seen after cutoff and not ended, optionally only members of channel.
func (s *Store) LiveSessions(ctx context.Context, cutoff time.Time, channel string) ([]Session, error) {
	q := `SELECT ` + sessionCols + ` FROM sessions WHERE ended_at IS NULL AND last_seen_at >= ?`
	args := []any{ms(cutoff)}
	if channel != "" {
		q += ` AND id IN (SELECT session_id FROM session_channels WHERE channel=?)`
		args = append(args, channel)
	}
	q += ` ORDER BY last_seen_at DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []Session
	for rows.Next() {
		x, err := scanSession(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Channels, err = s.SessionChannels(ctx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SetSessionChannels replaces the session's channel membership.
func (s *Store) SetSessionChannels(ctx context.Context, id string, channels []string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_channels WHERE session_id=?`, id); err != nil {
		return err
	}
	for _, c := range channels {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_channels(session_id,channel) VALUES(?,?)`, id, c); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO channels(name,created_at) VALUES(?,?)`, c, ms(now)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddSessionChannel adds one channel membership.
func (s *Store) AddSessionChannel(ctx context.Context, id, channel string, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO channels(name,created_at) VALUES(?,?)`, channel, ms(now)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO session_channels(session_id,channel) VALUES(?,?)`, id, channel)
	return err
}

// SessionChannels lists a session's channels.
func (s *Store) SessionChannels(ctx context.Context, id string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT channel FROM session_channels WHERE session_id=? ORDER BY channel`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- messages ----------

// Message is one channel message.
type Message struct {
	Seq       int64           `json:"seq"`
	Channel   string          `json:"channel"`
	SessionID string          `json:"session_id"`
	From      string          `json:"from,omitempty"` // sender label, filled on read
	Kind      string          `json:"kind"`
	Body      string          `json:"body"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	ReplyTo   *int64          `json:"reply_to,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// InsertMessage appends a message and returns it with seq set.
func (s *Store) InsertMessage(ctx context.Context, m Message) (Message, error) {
	if len(m.Meta) == 0 {
		m.Meta = json.RawMessage(`{}`)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO channels(name,created_at) VALUES(?,?)`, m.Channel, ms(m.CreatedAt)); err != nil {
		return m, err
	}
	var reply sql.NullInt64
	if m.ReplyTo != nil {
		reply = sql.NullInt64{Int64: *m.ReplyTo, Valid: true}
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO messages(channel,session_id,kind,body,meta,reply_to,created_at) VALUES(?,?,?,?,?,?,?)`,
		m.Channel, m.SessionID, m.Kind, m.Body, string(m.Meta), reply, ms(m.CreatedAt))
	if err != nil {
		return m, err
	}
	m.Seq, err = res.LastInsertId()
	return m, err
}

// MessagesAfter returns messages in channel with seq > after, oldest first, at most limit.
func (s *Store) MessagesAfter(ctx context.Context, channel string, after int64, limit int) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq,channel,session_id,kind,body,meta,reply_to,created_at
FROM messages WHERE channel=? AND seq>? ORDER BY seq LIMIT ?`, channel, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var meta string
		var reply sql.NullInt64
		var created int64
		if err := rows.Scan(&m.Seq, &m.Channel, &m.SessionID, &m.Kind, &m.Body, &meta, &reply, &created); err != nil {
			return nil, err
		}
		m.Meta = json.RawMessage(meta)
		if reply.Valid {
			v := reply.Int64
			m.ReplyTo = &v
		}
		m.CreatedAt = fromMS(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

// RecentMessages returns the last limit messages across channels, oldest first.
func (s *Store) RecentMessages(ctx context.Context, channels []string, limit int) ([]Message, error) {
	if len(channels) == 0 {
		return nil, nil
	}
	q := `SELECT seq,channel,session_id,kind,body,meta,reply_to,created_at FROM messages WHERE channel IN (?` +
		strings.Repeat(",?", len(channels)-1) + `) ORDER BY seq DESC LIMIT ?`
	args := make([]any, 0, len(channels)+1)
	for _, c := range channels {
		args = append(args, c)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var meta string
		var reply sql.NullInt64
		var created int64
		if err := rows.Scan(&m.Seq, &m.Channel, &m.SessionID, &m.Kind, &m.Body, &meta, &reply, &created); err != nil {
			return nil, err
		}
		m.Meta = json.RawMessage(meta)
		if reply.Valid {
			v := reply.Int64
			m.ReplyTo = &v
		}
		m.CreatedAt = fromMS(created)
		out = append(out, m)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// ChannelStat summarizes one channel.
type ChannelStat struct {
	Name     string    `json:"name"`
	Messages int64     `json:"messages"`
	LastSeq  int64     `json:"last_seq"`
	LastAt   time.Time `json:"last_at,omitzero"`
}

// ChannelStats lists every known channel with message counts.
func (s *Store) ChannelStats(ctx context.Context) ([]ChannelStat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.name, COUNT(m.seq), COALESCE(MAX(m.seq),0), COALESCE(MAX(m.created_at),0)
FROM channels c LEFT JOIN messages m ON m.channel=c.name GROUP BY c.name ORDER BY c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChannelStat{}
	for rows.Next() {
		var c ChannelStat
		var last int64
		if err := rows.Scan(&c.Name, &c.Messages, &c.LastSeq, &last); err != nil {
			return nil, err
		}
		if last > 0 {
			c.LastAt = fromMS(last)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MessagesSince returns messages on any channel with seq > after, oldest first.
func (s *Store) MessagesSince(ctx context.Context, after int64, limit int) ([]Message, error) {
	q := `SELECT seq,channel,session_id,kind,body,meta,reply_to,created_at FROM messages WHERE seq > ? ORDER BY seq LIMIT ?`
	args := []any{after, limit}
	if after < 0 { // newest `limit` messages
		q = `SELECT * FROM (SELECT seq,channel,session_id,kind,body,meta,reply_to,created_at FROM messages ORDER BY seq DESC LIMIT ?) ORDER BY seq`
		args = []any{limit}
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		var meta string
		var reply sql.NullInt64
		var created int64
		if err := rows.Scan(&m.Seq, &m.Channel, &m.SessionID, &m.Kind, &m.Body, &meta, &reply, &created); err != nil {
			return nil, err
		}
		m.Meta = json.RawMessage(meta)
		if reply.Valid {
			v := reply.Int64
			m.ReplyTo = &v
		}
		m.CreatedAt = fromMS(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

// RecentSessions returns sessions seen or ended after since (live or not), newest first.
func (s *Store) RecentSessions(ctx context.Context, since time.Time) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE last_seen_at >= ? OR ended_at >= ? ORDER BY last_seen_at DESC LIMIT 500`, ms(since), ms(since))
	if err != nil {
		return nil, err
	}
	var out []Session
	for rows.Next() {
		x, err := scanSession(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, x)
	}
	rows.Close()
	for i := range out {
		if out[i].Channels, err = s.SessionChannels(ctx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

// LastSeq returns the highest seq in channel (0 if none).
func (s *Store) LastSeq(ctx context.Context, channel string) (int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM messages WHERE channel=?`, channel).Scan(&v)
	return v.Int64, err
}

// SeqBefore returns the highest seq in channel created before t (0 if none).
func (s *Store) SeqBefore(ctx context.Context, channel string, t time.Time) (int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM messages WHERE channel=? AND created_at < ?`, channel, ms(t)).Scan(&v)
	return v.Int64, err
}

// GetCursor returns the cursor for (session, channel) and whether it exists.
func (s *Store) GetCursor(ctx context.Context, session, channel string) (int64, bool, error) {
	var v int64
	err := s.db.QueryRowContext(ctx, `SELECT seq FROM cursors WHERE session_id=? AND channel=?`, session, channel).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return v, err == nil, err
}

// SetCursor moves the cursor forward (never backwards).
func (s *Store) SetCursor(ctx context.Context, session, channel string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO cursors(session_id,channel,seq) VALUES(?,?,?)
ON CONFLICT(session_id,channel) DO UPDATE SET seq=MAX(seq,excluded.seq)`, session, channel, seq)
	return err
}

// PruneMessages deletes messages older than cutoff and keeps at most keep per channel.
func (s *Store) PruneMessages(ctx context.Context, cutoff time.Time, keep int) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE created_at < ?`, ms(cutoff))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if keep > 0 {
		res, err = s.db.ExecContext(ctx, `DELETE FROM messages WHERE seq IN (
  SELECT seq FROM (SELECT seq, ROW_NUMBER() OVER (PARTITION BY channel ORDER BY seq DESC) rn FROM messages) WHERE rn > ?)`, keep)
		if err != nil {
			return n, err
		}
		m, _ := res.RowsAffected()
		n += m
	}
	return n, nil
}

// ---------- leases ----------

// Lease is a held slot of a resource.
type Lease struct {
	ID         string        `json:"id"`
	Resource   string        `json:"resource"`
	SessionID  string        `json:"session_id"`
	Note       string        `json:"note,omitempty"`
	TTL        time.Duration `json:"-"`
	AcquiredAt time.Time     `json:"acquired_at"`
	ExpiresAt  time.Time     `json:"expires_at"`
}

// InsertLease stores a lease.
func (s *Store) InsertLease(ctx context.Context, l Lease) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO leases(id,resource,session_id,note,ttl_ms,acquired_at,expires_at) VALUES(?,?,?,?,?,?,?)`,
		l.ID, l.Resource, l.SessionID, l.Note, l.TTL.Milliseconds(), ms(l.AcquiredAt), ms(l.ExpiresAt))
	return err
}

// UpdateLeaseExpiry sets a new expiry.
func (s *Store) UpdateLeaseExpiry(ctx context.Context, id string, exp time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE leases SET expires_at=? WHERE id=?`, ms(exp), id)
	return err
}

// DeleteLease removes a lease.
func (s *Store) DeleteLease(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM leases WHERE id=?`, id)
	return err
}

// AllLeases loads every lease (used at startup).
func (s *Store) AllLeases(ctx context.Context) ([]Lease, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,resource,session_id,note,ttl_ms,acquired_at,expires_at FROM leases ORDER BY acquired_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lease
	for rows.Next() {
		var l Lease
		var ttl, a, e int64
		if err := rows.Scan(&l.ID, &l.Resource, &l.SessionID, &l.Note, &ttl, &a, &e); err != nil {
			return nil, err
		}
		l.TTL, l.AcquiredAt, l.ExpiresAt = time.Duration(ttl)*time.Millisecond, fromMS(a), fromMS(e)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ---------- notes ----------

// Note is a shared key/value entry.
type Note struct {
	Key       string          `json:"key"`
	Channel   string          `json:"channel"`
	Value     string          `json:"value"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt time.Time       `json:"updated_at"`
	Version   int64           `json:"version"`
	ExpiresAt *time.Time      `json:"expires_at,omitempty"`
}

const noteCols = `key,channel,value,meta,updated_by,updated_at,version,expires_at`

func scanNote(sc interface{ Scan(...any) error }) (Note, error) {
	var n Note
	var meta string
	var upd int64
	var exp sql.NullInt64
	if err := sc.Scan(&n.Key, &n.Channel, &n.Value, &meta, &n.UpdatedBy, &upd, &n.Version, &exp); err != nil {
		return n, err
	}
	n.Meta = json.RawMessage(meta)
	n.UpdatedAt, n.ExpiresAt = fromMS(upd), nullTime(exp)
	return n, nil
}

// GetNote returns a note that has not expired at now.
func (s *Store) GetNote(ctx context.Context, key string, now time.Time) (Note, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+noteCols+` FROM notes WHERE key=? AND (expires_at IS NULL OR expires_at > ?)`, key, ms(now))
	n, err := scanNote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrNotFound
	}
	return n, err
}

// PutNote writes a note row (caller has checked versions).
func (s *Store) PutNote(ctx context.Context, n Note) error {
	if len(n.Meta) == 0 {
		n.Meta = json.RawMessage(`{}`)
	}
	var exp sql.NullInt64
	if n.ExpiresAt != nil {
		exp = sql.NullInt64{Int64: ms(*n.ExpiresAt), Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO notes(`+noteCols+`) VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(key) DO UPDATE SET channel=excluded.channel,value=excluded.value,meta=excluded.meta,
updated_by=excluded.updated_by,updated_at=excluded.updated_at,version=excluded.version,expires_at=excluded.expires_at`,
		n.Key, n.Channel, n.Value, string(n.Meta), n.UpdatedBy, ms(n.UpdatedAt), n.Version, exp)
	return err
}

// DeleteNote removes a note row.
func (s *Store) DeleteNote(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM notes WHERE key=?`, key)
	return err
}

// RawNoteVersion returns the stored version of a key regardless of expiry (0 if absent).
func (s *Store) RawNoteVersion(ctx context.Context, key string) (int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT version FROM notes WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v.Int64, err
}

// ListNotes returns live notes whose key starts with prefix.
func (s *Store) ListNotes(ctx context.Context, prefix string, now time.Time, limit int) ([]Note, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+noteCols+` FROM notes
WHERE substr(key,1,?)=? AND (expires_at IS NULL OR expires_at > ?) ORDER BY key LIMIT ?`, len(prefix), prefix, ms(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ExpiredNotes returns notes whose expiry is at or before now.
func (s *Store) ExpiredNotes(ctx context.Context, now time.Time) ([]Note, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+noteCols+` FROM notes WHERE expires_at IS NOT NULL AND expires_at <= ?`, ms(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
