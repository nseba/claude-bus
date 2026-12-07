// Package client is the REST client used by the CLI and the hooks.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/nseba/claude-bus/internal/api"
	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/store"
)

// Client talks to the daemon.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// APIError is a non-2xx response.
type APIError struct {
	Status         int
	Message        string
	CurrentVersion *int64
}

func (e *APIError) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status) }

// IsNotFound reports a 404.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// IsConflict reports a 409.
func IsConflict(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusConflict
}

// IsUnavailable reports that the daemon could not be reached at all
// (as opposed to answering with an error).
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status >= 502 && ae.Status <= 504
	}
	var ne net.Error
	var oe *net.OpError
	var ue *url.Error
	return errors.As(err, &oe) || errors.As(err, &ne) || errors.As(err, &ue) || errors.Is(err, io.EOF)
}

// New builds a client from env/config. Missing tokens are not an error here;
// the daemon will answer 401.
func New() *Client {
	tok, _ := config.ClientToken()
	return &Client{BaseURL: config.ClientURL(), Token: tok, HTTP: &http.Client{}}
}

// WithTimeout returns a copy whose requests time out after d.
func (c *Client) WithTimeout(d time.Duration) *Client {
	cp := *c
	cp.HTTP = &http.Client{Timeout: d, Transport: c.HTTP.Transport}
	return &cp
}

// Do performs a request with JSON in/out.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error          string `json:"error"`
			CurrentVersion *int64 `json:"current_version"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return &APIError{Status: resp.StatusCode, Message: e.Error, CurrentVersion: e.CurrentVersion}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Health checks the daemon (no auth needed).
func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Do(ctx, http.MethodGet, "/v1/health", nil, &out)
	return out, err
}

// Register registers a session.
func (c *Client) Register(ctx context.Context, r bus.RegisterRequest) (store.Session, error) {
	var s store.Session
	err := c.Do(ctx, http.MethodPost, "/v1/sessions", r, &s)
	return s, err
}

// Heartbeat refreshes presence.
func (c *Client) Heartbeat(ctx context.Context, id, status string) error {
	return c.Do(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(id)+"/heartbeat", map[string]string{"status": status}, nil)
}

// End ends a session.
func (c *Client) End(ctx context.Context, id, reason string) error {
	return c.Do(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(id)+"/end", map[string]string{"reason": reason}, nil)
}

// Who lists live sessions.
func (c *Client) Who(ctx context.Context, channel string) ([]store.Session, error) {
	var out struct {
		Sessions []store.Session `json:"sessions"`
	}
	err := c.Do(ctx, http.MethodGet, "/v1/who?channel="+url.QueryEscape(channel), nil, &out)
	return out.Sessions, err
}

// Post posts a message.
func (c *Client) Post(ctx context.Context, r bus.PostRequest) (store.Message, error) {
	var m store.Message
	err := c.Do(ctx, http.MethodPost, "/v1/messages", r, &m)
	return m, err
}

// History returns recent messages without touching cursors.
func (c *Client) History(ctx context.Context, session string, channels []string, limit int) ([]store.Message, error) {
	q := url.Values{"session": {session}, "limit": {strconv.Itoa(limit)}}
	for _, ch := range channels {
		q.Add("channel", ch)
	}
	var out struct {
		Messages []store.Message `json:"messages"`
	}
	err := c.Do(ctx, http.MethodGet, "/v1/messages?"+q.Encode(), nil, &out)
	return out.Messages, err
}

// Read reads unread messages.
func (c *Client) Read(ctx context.Context, r bus.ReadRequest) ([]store.Message, error) {
	var out struct {
		Messages []store.Message `json:"messages"`
	}
	err := c.Do(ctx, http.MethodPost, "/v1/read", r, &out)
	return out.Messages, err
}

// Wait long-polls for messages.
func (c *Client) Wait(ctx context.Context, r bus.ReadRequest, timeout time.Duration) ([]store.Message, error) {
	var out struct {
		Messages []store.Message `json:"messages"`
	}
	err := c.Do(ctx, http.MethodPost, "/v1/wait", api.WaitRequest{ReadRequest: r, TimeoutSeconds: timeout.Seconds()}, &out)
	return out.Messages, err
}

// Acquire requests a lease.
func (c *Client) Acquire(ctx context.Context, r bus.AcquireRequest) (bus.AcquireResponse, error) {
	var out bus.AcquireResponse
	err := c.Do(ctx, http.MethodPost, "/v1/leases/acquire", r, &out)
	return out, err
}

// Renew renews a lease.
func (c *Client) Renew(ctx context.Context, id string, ttl time.Duration) (store.Lease, error) {
	var out store.Lease
	err := c.Do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/renew", map[string]float64{"ttl_seconds": ttl.Seconds()}, &out)
	return out, err
}

// Release releases a lease.
func (c *Client) Release(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, "/v1/leases/"+url.PathEscape(id), nil, nil)
}

// Status returns resource status.
func (c *Client) Status(ctx context.Context, resource string) ([]bus.ResourceStatus, error) {
	var out struct {
		Resources []bus.ResourceStatus `json:"resources"`
	}
	err := c.Do(ctx, http.MethodGet, "/v1/leases?resource="+url.QueryEscape(resource), nil, &out)
	return out.Resources, err
}

// NoteGet reads a note.
func (c *Client) NoteGet(ctx context.Context, key string) (store.Note, error) {
	var n store.Note
	err := c.Do(ctx, http.MethodGet, "/v1/note?key="+url.QueryEscape(key), nil, &n)
	return n, err
}

// NoteSet writes a note.
func (c *Client) NoteSet(ctx context.Context, r bus.NoteSetRequest) (store.Note, error) {
	var n store.Note
	err := c.Do(ctx, http.MethodPut, "/v1/note", r, &n)
	return n, err
}

// NoteList lists notes under prefix.
func (c *Client) NoteList(ctx context.Context, prefix string) ([]store.Note, error) {
	var out struct {
		Notes []store.Note `json:"notes"`
	}
	err := c.Do(ctx, http.MethodGet, "/v1/notes?prefix="+url.QueryEscape(prefix), nil, &out)
	return out.Notes, err
}

// NoteDelete deletes a note.
func (c *Client) NoteDelete(ctx context.Context, key, session string, ifVersion *int64) error {
	q := url.Values{"key": {key}, "session": {session}}
	if ifVersion != nil {
		q.Set("if_version", strconv.FormatInt(*ifVersion, 10))
	}
	return c.Do(ctx, http.MethodDelete, "/v1/note?"+q.Encode(), nil, nil)
}

// Digest fetches the session-start digest data.
func (c *Client) Digest(ctx context.Context, r api.DigestRequest) (api.Digest, error) {
	var d api.Digest
	err := c.Do(ctx, http.MethodPost, "/v1/digest", r, &d)
	return d, err
}

// ---------- continuity ----------

func contPath(id string, rest ...string) string {
	p := "/v1/continuities/" + url.PathEscape(id)
	for _, r := range rest {
		p += "/" + r
	}
	return p
}

// ContinuityList lists continuities (open ones unless all).
func (c *Client) ContinuityList(ctx context.Context, channel string, all bool) ([]bus.ContinuityView, error) {
	q := url.Values{}
	if channel != "" {
		q.Set("channel", channel)
	}
	if all {
		q.Set("all", "1")
	}
	var out struct {
		Continuities []bus.ContinuityView `json:"continuities"`
	}
	err := c.Do(ctx, http.MethodGet, "/v1/continuities?"+q.Encode(), nil, &out)
	return out.Continuities, err
}

// ContinuityCreate creates a continuity from a plan.
func (c *Client) ContinuityCreate(ctx context.Context, r bus.ContinuityCreateRequest) (bus.ContinuityView, error) {
	var v bus.ContinuityView
	err := c.Do(ctx, http.MethodPost, "/v1/continuities", r, &v)
	return v, err
}

// ContinuityGet returns a continuity with its queue and the last logLimit log entries.
func (c *Client) ContinuityGet(ctx context.Context, id string, logLimit int) (bus.ContinuityView, error) {
	var v bus.ContinuityView
	err := c.Do(ctx, http.MethodGet, contPath(id)+"?log="+strconv.Itoa(logLimit), nil, &v)
	return v, err
}

// ContinuityDelete removes a continuity.
func (c *Client) ContinuityDelete(ctx context.Context, id, session string) error {
	return c.Do(ctx, http.MethodDelete, contPath(id)+"?session="+url.QueryEscape(session), nil, nil)
}

// ContinuitySetStatus pauses, resumes or cancels a continuity.
func (c *Client) ContinuitySetStatus(ctx context.Context, id, session, status, note string) (bus.ContinuityView, error) {
	var v bus.ContinuityView
	err := c.Do(ctx, http.MethodPost, contPath(id, "status"), api.ContinuityStatusRequest{Session: session, Status: status, Note: note}, &v)
	return v, err
}

// ContinuityJoin makes the session a member.
func (c *Client) ContinuityJoin(ctx context.Context, id, session string, noHold bool) (bus.ContinuityView, error) {
	var v bus.ContinuityView
	err := c.Do(ctx, http.MethodPost, contPath(id, "join"), api.ContinuityJoinRequest{Session: session, NoHold: noHold}, &v)
	return v, err
}

// ContinuityLeave ends the session's membership.
func (c *Client) ContinuityLeave(ctx context.Context, id, session string) error {
	return c.Do(ctx, http.MethodPost, contPath(id, "leave"), api.ContinuityJoinRequest{Session: session}, nil)
}

// ContinuityNext claims the next item.
func (c *Client) ContinuityNext(ctx context.Context, id string, r bus.NextRequest) (bus.NextResponse, error) {
	var out bus.NextResponse
	err := c.Do(ctx, http.MethodPost, contPath(id, "next"), r, &out)
	return out, err
}

// ContinuityAdd appends items.
func (c *Client) ContinuityAdd(ctx context.Context, id, session string, items []bus.ItemSpec) ([]store.ContinuityItem, error) {
	var out struct {
		Items []store.ContinuityItem `json:"items"`
	}
	err := c.Do(ctx, http.MethodPost, contPath(id, "items"), api.ContinuityAddRequest{Session: session, Items: items}, &out)
	return out.Items, err
}

// ContinuityEdit changes an item.
func (c *Client) ContinuityEdit(ctx context.Context, id, item string, p bus.ItemPatch) (store.ContinuityItem, error) {
	var out store.ContinuityItem
	err := c.Do(ctx, http.MethodPatch, contPath(id, "items", url.PathEscape(item)), p, &out)
	return out, err
}

// ContinuityRemove deletes an item.
func (c *Client) ContinuityRemove(ctx context.Context, id, item, session string) error {
	return c.Do(ctx, http.MethodDelete, contPath(id, "items", url.PathEscape(item))+"?session="+url.QueryEscape(session), nil, nil)
}

// ContinuityItemLog returns an item's history.
func (c *Client) ContinuityItemLog(ctx context.Context, id, item string, limit int) ([]store.ContinuityLog, error) {
	var out struct {
		Log []store.ContinuityLog `json:"log"`
	}
	err := c.Do(ctx, http.MethodGet, contPath(id, "items", url.PathEscape(item), "log")+"?limit="+strconv.Itoa(limit), nil, &out)
	return out.Log, err
}

// ContinuityProgress reports progress on an item.
func (c *Client) ContinuityProgress(ctx context.Context, id, item, session, text string, pct int) (store.ContinuityItem, error) {
	var out store.ContinuityItem
	err := c.Do(ctx, http.MethodPost, contPath(id, "items", url.PathEscape(item), "progress"), api.ContinuityProgressRequest{Session: session, Text: text, Pct: pct}, &out)
	return out, err
}

// ContinuityFinish closes work on an item with an outcome.
func (c *Client) ContinuityFinish(ctx context.Context, id, item, session, outcome, text string) (store.ContinuityItem, bus.ContinuityCounts, error) {
	var out struct {
		Item   store.ContinuityItem `json:"item"`
		Counts bus.ContinuityCounts `json:"counts"`
	}
	err := c.Do(ctx, http.MethodPost, contPath(id, "items", url.PathEscape(item), "finish"), api.ContinuityFinishRequest{Session: session, Outcome: outcome, Text: text}, &out)
	return out.Item, out.Counts, err
}

// ContinuityMine returns the open continuities as the session sees them.
func (c *Client) ContinuityMine(ctx context.Context, session string) ([]bus.ContinuityMine, error) {
	var out struct {
		Continuities []bus.ContinuityMine `json:"continuities"`
	}
	err := c.Do(ctx, http.MethodGet, "/v1/continuity/mine?session="+url.QueryEscape(session), nil, &out)
	return out.Continuities, err
}
