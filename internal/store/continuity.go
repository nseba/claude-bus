package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const continuitySchema = `
CREATE TABLE IF NOT EXISTS continuities (
  id TEXT PRIMARY KEY,
  channel TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  goal TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  status_note TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  rev INTEGER NOT NULL DEFAULT 1,
  next_item INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS continuity_items (
  continuity_id TEXT NOT NULL,
  id TEXT NOT NULL,
  pos INTEGER NOT NULL,
  title TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  deps_json TEXT NOT NULL DEFAULT '[]',
  assignee TEXT NOT NULL DEFAULT '',
  owner TEXT NOT NULL DEFAULT '',
  owner_label TEXT NOT NULL DEFAULT '',
  progress TEXT NOT NULL DEFAULT '',
  pct INTEGER NOT NULL DEFAULT 0,
  result TEXT NOT NULL DEFAULT '',
  attempts INTEGER NOT NULL DEFAULT 0,
  created_by TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  started_at INTEGER,
  finished_at INTEGER,
  progress_at INTEGER,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (continuity_id, id)
);
CREATE INDEX IF NOT EXISTS continuity_items_status ON continuity_items(status);
CREATE TABLE IF NOT EXISTS continuity_members (
  continuity_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  label TEXT NOT NULL DEFAULT '',
  hold INTEGER NOT NULL DEFAULT 1,
  joined_at INTEGER NOT NULL,
  left_at INTEGER,
  PRIMARY KEY (continuity_id, session_id)
);
CREATE INDEX IF NOT EXISTS continuity_members_s ON continuity_members(session_id);
CREATE TABLE IF NOT EXISTS continuity_log (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  continuity_id TEXT NOT NULL,
  item_id TEXT NOT NULL DEFAULT '',
  session_id TEXT NOT NULL DEFAULT '',
  label TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  text TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS continuity_log_c ON continuity_log(continuity_id, item_id, seq);
`

// Continuity statuses.
const (
	ContinuityActive    = "active"
	ContinuityPaused    = "paused"
	ContinuityDone      = "done"
	ContinuityCancelled = "cancelled"
)

// Item statuses.
const (
	ItemPending    = "pending"
	ItemInProgress = "in_progress"
	ItemDone       = "done"
	ItemFailed     = "failed"
	ItemBlocked    = "blocked"
	ItemSkipped    = "skipped"
)

// Continuity is a persistent work queue shared by correlated sessions.
type Continuity struct {
	ID         string    `json:"id"`
	Channel    string    `json:"channel"`
	Title      string    `json:"title"`
	Goal       string    `json:"goal,omitempty"`
	Status     string    `json:"status"`
	StatusNote string    `json:"status_note,omitempty"`
	CreatedBy  string    `json:"created_by"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	Rev        int64     `json:"rev"`
	NextItem   int64     `json:"-"`
}

// ContinuityItem is one unit of work in a continuity.
type ContinuityItem struct {
	Continuity string   `json:"continuity"`
	ID         string   `json:"id"`
	Pos        int64    `json:"pos"`
	Title      string   `json:"title"`
	Detail     string   `json:"detail,omitempty"`
	Status     string   `json:"status"`
	Deps       []string `json:"deps"`
	Assignee   string   `json:"assignee,omitempty"`
	// Owner is the session holding the item while in_progress, and otherwise
	// the last session that worked on it.
	Owner      string     `json:"owner,omitempty"`
	OwnerLabel string     `json:"owner_label,omitempty"`
	Progress   string     `json:"progress,omitempty"`
	Pct        int        `json:"pct,omitempty"`
	Result     string     `json:"result,omitempty"`
	Attempts   int        `json:"attempts,omitempty"`
	CreatedBy  string     `json:"created_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ProgressAt *time.Time `json:"progress_at,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`

	// Derived by the service, not stored.
	Ready bool `json:"ready"`
	Wave  int  `json:"wave"`
}

// ContinuityMember is a session taking part in a continuity.
type ContinuityMember struct {
	Continuity string     `json:"continuity"`
	Session    string     `json:"session"`
	Label      string     `json:"label"`
	Hold       bool       `json:"hold"`
	JoinedAt   time.Time  `json:"joined_at"`
	LeftAt     *time.Time `json:"left_at,omitempty"`
}

// ContinuityLog is one entry of a continuity's history.
type ContinuityLog struct {
	Seq        int64     `json:"seq"`
	Continuity string    `json:"continuity"`
	Item       string    `json:"item,omitempty"`
	Session    string    `json:"session,omitempty"`
	Label      string    `json:"label,omitempty"`
	Kind       string    `json:"kind"`
	Text       string    `json:"text,omitempty"`
	At         time.Time `json:"at"`
}

func nullMS(t *time.Time) sql.NullInt64 {
	if t == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: ms(*t), Valid: true}
}

const continuityCols = `id,channel,title,goal,status,status_note,created_by,created_at,updated_at,rev,next_item`

func scanContinuity(sc interface{ Scan(...any) error }) (Continuity, error) {
	var c Continuity
	var created, updated int64
	err := sc.Scan(&c.ID, &c.Channel, &c.Title, &c.Goal, &c.Status, &c.StatusNote, &c.CreatedBy, &created, &updated, &c.Rev, &c.NextItem)
	c.CreatedAt, c.UpdatedAt = fromMS(created), fromMS(updated)
	return c, err
}

// PutContinuity inserts or replaces the continuity row.
func (s *Store) PutContinuity(ctx context.Context, c Continuity) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO continuities(`+continuityCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET channel=excluded.channel,title=excluded.title,goal=excluded.goal,status=excluded.status,
status_note=excluded.status_note,updated_at=excluded.updated_at,rev=excluded.rev,next_item=excluded.next_item`,
		c.ID, c.Channel, c.Title, c.Goal, c.Status, c.StatusNote, c.CreatedBy, ms(c.CreatedAt), ms(c.UpdatedAt), c.Rev, c.NextItem)
	return err
}

// GetContinuity loads one continuity row.
func (s *Store) GetContinuity(ctx context.Context, id string) (Continuity, error) {
	c, err := scanContinuity(s.db.QueryRowContext(ctx, `SELECT `+continuityCols+` FROM continuities WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// ListContinuities returns continuities, newest activity first. A non-empty
// channel restricts the list to that channel.
func (s *Store) ListContinuities(ctx context.Context, channel string) ([]Continuity, error) {
	q := `SELECT ` + continuityCols + ` FROM continuities`
	args := []any{}
	if channel != "" {
		q += ` WHERE channel=?`
		args = append(args, channel)
	}
	q += ` ORDER BY updated_at DESC LIMIT 500`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Continuity{}
	for rows.Next() {
		c, err := scanContinuity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteContinuity removes a continuity with its items, members and log.
func (s *Store) DeleteContinuity(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM continuity_items WHERE continuity_id=?`,
		`DELETE FROM continuity_members WHERE continuity_id=?`,
		`DELETE FROM continuity_log WHERE continuity_id=?`,
		`DELETE FROM continuities WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const itemCols = `continuity_id,id,pos,title,detail,status,deps_json,assignee,owner,owner_label,progress,pct,result,attempts,created_by,created_at,started_at,finished_at,progress_at,updated_at`

func scanItem(sc interface{ Scan(...any) error }) (ContinuityItem, error) {
	var it ContinuityItem
	var deps string
	var created, updated int64
	var started, finished, progAt sql.NullInt64
	err := sc.Scan(&it.Continuity, &it.ID, &it.Pos, &it.Title, &it.Detail, &it.Status, &deps, &it.Assignee, &it.Owner, &it.OwnerLabel,
		&it.Progress, &it.Pct, &it.Result, &it.Attempts, &it.CreatedBy, &created, &started, &finished, &progAt, &updated)
	if err != nil {
		return it, err
	}
	_ = json.Unmarshal([]byte(deps), &it.Deps)
	if it.Deps == nil {
		it.Deps = []string{}
	}
	it.CreatedAt, it.UpdatedAt = fromMS(created), fromMS(updated)
	it.StartedAt, it.FinishedAt, it.ProgressAt = nullTime(started), nullTime(finished), nullTime(progAt)
	return it, nil
}

// PutItem inserts or replaces an item row.
func (s *Store) PutItem(ctx context.Context, it ContinuityItem) error {
	if it.Deps == nil {
		it.Deps = []string{}
	}
	deps, _ := json.Marshal(it.Deps)
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO continuity_items(`+itemCols+`) VALUES(?`+strings.Repeat(",?", 19)+`)`,
		it.Continuity, it.ID, it.Pos, it.Title, it.Detail, it.Status, string(deps), it.Assignee, it.Owner, it.OwnerLabel,
		it.Progress, it.Pct, it.Result, it.Attempts, it.CreatedBy, ms(it.CreatedAt), nullMS(it.StartedAt), nullMS(it.FinishedAt),
		nullMS(it.ProgressAt), ms(it.UpdatedAt))
	return err
}

// DeleteItem removes one item.
func (s *Store) DeleteItem(ctx context.Context, continuity, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM continuity_items WHERE continuity_id=? AND id=?`, continuity, id)
	return err
}

func (s *Store) queryItems(ctx context.Context, where string, args ...any) ([]ContinuityItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+itemCols+` FROM continuity_items `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContinuityItem{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// Items lists a continuity's items in queue order.
func (s *Store) Items(ctx context.Context, continuity string) ([]ContinuityItem, error) {
	return s.queryItems(ctx, `WHERE continuity_id=? ORDER BY pos, id`, continuity)
}

// ItemsInProgress lists every claimed item across continuities (reaper).
func (s *Store) ItemsInProgress(ctx context.Context) ([]ContinuityItem, error) {
	return s.queryItems(ctx, `WHERE status=? ORDER BY continuity_id, pos`, ItemInProgress)
}

// PutMember inserts or replaces a membership.
func (s *Store) PutMember(ctx context.Context, m ContinuityMember) error {
	hold := 0
	if m.Hold {
		hold = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO continuity_members(continuity_id,session_id,label,hold,joined_at,left_at) VALUES(?,?,?,?,?,?)`,
		m.Continuity, m.Session, m.Label, hold, ms(m.JoinedAt), nullMS(m.LeftAt))
	return err
}

func (s *Store) queryMembers(ctx context.Context, where string, args ...any) ([]ContinuityMember, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT continuity_id,session_id,label,hold,joined_at,left_at FROM continuity_members `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContinuityMember{}
	for rows.Next() {
		var m ContinuityMember
		var hold int
		var joined int64
		var left sql.NullInt64
		if err := rows.Scan(&m.Continuity, &m.Session, &m.Label, &hold, &joined, &left); err != nil {
			return nil, err
		}
		m.Hold, m.JoinedAt, m.LeftAt = hold != 0, fromMS(joined), nullTime(left)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Members lists everyone who joined a continuity (including those who left).
func (s *Store) Members(ctx context.Context, continuity string) ([]ContinuityMember, error) {
	return s.queryMembers(ctx, `WHERE continuity_id=? ORDER BY joined_at, session_id`, continuity)
}

// Memberships lists the continuities a session is currently a member of.
func (s *Store) Memberships(ctx context.Context, session string) ([]ContinuityMember, error) {
	return s.queryMembers(ctx, `WHERE session_id=? AND left_at IS NULL ORDER BY joined_at`, session)
}

// AppendContinuityLog adds a history entry.
func (s *Store) AppendContinuityLog(ctx context.Context, l ContinuityLog) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO continuity_log(continuity_id,item_id,session_id,label,kind,text,at) VALUES(?,?,?,?,?,?,?)`,
		l.Continuity, l.Item, l.Session, l.Label, l.Kind, l.Text, ms(l.At))
	return err
}

// ContinuityLogTail returns the last limit history entries, oldest first. A
// non-empty item restricts it to that item.
func (s *Store) ContinuityLogTail(ctx context.Context, continuity, item string, limit int) ([]ContinuityLog, error) {
	q := `SELECT seq,continuity_id,item_id,session_id,label,kind,text,at FROM continuity_log WHERE continuity_id=?`
	args := []any{continuity}
	if item != "" {
		q += ` AND item_id=?`
		args = append(args, item)
	}
	q += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContinuityLog{}
	for rows.Next() {
		var l ContinuityLog
		var at int64
		if err := rows.Scan(&l.Seq, &l.Continuity, &l.Item, &l.Session, &l.Label, &l.Kind, &l.Text, &at); err != nil {
			return nil, err
		}
		l.At = fromMS(at)
		out = append(out, l)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}
