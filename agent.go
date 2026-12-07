package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// A small HTTP API to the zot continuous host for clients that cannot hold a
// WebSocket, such as the igor Apple Watch app (watchOS only allows plain
// HTTP). zotty talks to the host over its local socket with the host token,
// so clients only need the zotty token.
//
//	GET  /agent/sessions                       top-level sessions, newest first
//	POST /agent/ask    {id?, workspace?, text}  submit; creates a session without id
//	GET  /agent/reply?id=&after=&wait=          long-poll replies after an entry sequence
//	POST /agent/approve {id, allow}             decide a pending approval
//
// All paths are also served under /term.

type AgentConfig struct {
	Socket    string
	TokenFile string
}

func defaultAgent() AgentConfig {
	h, _ := os.UserHomeDir()
	return AgentConfig{Socket: filepath.Join(h, ".zot-store", "host.sock"), TokenFile: filepath.Join(h, ".zot-store", "web-token")}
}

type hostConn struct {
	conn net.Conn
	r    *bufio.Reader
	next atomic.Int64
}

func (a AgentConfig) dial(ctx context.Context) (*hostConn, error) {
	tok, err := os.ReadFile(a.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("zot host token: %w", err)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", a.Socket)
	if err != nil {
		return nil, fmt.Errorf("zot host is not running: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	h := &hostConn{conn: c, r: bufio.NewReaderSize(c, 1<<20)}
	if err := h.call("hello", map[string]string{"token": strings.TrimSpace(string(tok))}, nil); err != nil {
		c.Close()
		return nil, err
	}
	return h, nil
}

func (h *hostConn) Close() { h.conn.Close() }

// call is strictly request/response; no watches run on this connection.
func (h *hostConn) call(method string, params, out any) error {
	id := "z" + strconv.FormatInt(h.next.Add(1), 10)
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if _, err := h.conn.Write(append(b, '\n')); err != nil {
		return err
	}
	for {
		line, err := h.r.ReadBytes('\n')
		if err != nil {
			return err
		}
		var f struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			Success bool            `json:"success"`
			Data    json.RawMessage `json:"data"`
			Error   string          `json:"error"`
		}
		if json.Unmarshal(line, &f) != nil || f.Type != "response" || f.ID != id {
			continue
		}
		if !f.Success {
			return errors.New(f.Error)
		}
		if out != nil {
			return json.Unmarshal(f.Data, out)
		}
		return nil
	}
}

type agentSession struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Created string `json:"created"`
	// Preview is the last thing said, for sessions without a title.
	Preview string `json:"preview,omitempty"`
	Updated string `json:"updated,omitempty"`
}

// previewCount bounds the snapshots read per session list request.
const previewCount = 20

type rawEntry struct {
	Type    string          `json:"type"`
	Content string          `json:"content"`
	Message json.RawMessage `json:"message"`
	Time    string          `json:"time"`
}

type snapshot struct {
	Revision     uint64 `json:"revision"`
	Conversation struct {
		ID            string `json:"id"`
		Title         string `json:"title"`
		EntrySequence uint64 `json:"entry_sequence"`
	} `json:"conversation"`
	Entries   []rawEntry `json:"entries"`
	Chain     any        `json:"chain"`
	Approvals []struct {
		ID      string `json:"id"`
		Tool    string `json:"tool"`
		Summary string `json:"summary"`
		State   string `json:"state"`
	} `json:"approvals"`
	Queue []struct {
		State string `json:"state"`
	} `json:"queue"`
}

// Message is one transcript line for the watch: what the user said and
// the prose the agent wrote. Tool calls and reasoning are left out.
type Message struct {
	Seq  uint64 `json:"seq"`
	Role string `json:"role"`
	Text string `json:"text"`
	Time string `json:"time,omitempty"`
}

type Approval struct {
	ID      string `json:"id"`
	Tool    string `json:"tool"`
	Summary string `json:"summary,omitempty"`
}

type Reply struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Sequence  uint64     `json:"sequence"`
	Busy      bool       `json:"busy"`
	Messages  []Message  `json:"messages"`
	Approvals []Approval `json:"approvals"`
	// Tools is the number of tool calls made after the cursor, so the
	// watch can show that the agent is working.
	Tools int `json:"tools"`
}

func assistantProse(msg json.RawMessage, fallback string) (string, int) {
	var m struct {
		Content []struct {
			Text      *string `json:"text"`
			Name      string  `json:"name"`
			ID        string  `json:"id"`
			Reasoning *string `json:"reasoning_id"`
			Summary   *string `json:"summary"`
			Encrypted *string `json:"encrypted_content"`
		} `json:"content"`
	}
	if len(msg) == 0 || json.Unmarshal(msg, &m) != nil || len(m.Content) == 0 {
		return fallback, 0
	}
	var parts []string
	tools := 0
	for _, b := range m.Content {
		switch {
		case b.Reasoning != nil || b.Summary != nil || b.Encrypted != nil:
		case b.Name != "" && b.ID != "":
			tools++
		case b.Text != nil && strings.TrimSpace(*b.Text) != "":
			parts = append(parts, strings.TrimSpace(*b.Text))
		}
	}
	return strings.Join(parts, "\n\n"), tools
}

func buildReply(s snapshot, after uint64) Reply {
	r := Reply{ID: s.Conversation.ID, Title: s.Conversation.Title, Sequence: s.Conversation.EntrySequence, Busy: s.Chain != nil, Messages: []Message{}, Approvals: []Approval{}}
	first := s.Conversation.EntrySequence - uint64(len(s.Entries)) + 1
	for i, e := range s.Entries {
		seq := first + uint64(i)
		if seq <= after {
			continue
		}
		switch e.Type {
		case "user", "steer", "continue":
			if strings.TrimSpace(e.Content) != "" {
				r.Messages = append(r.Messages, Message{Seq: seq, Role: "user", Text: e.Content, Time: e.Time})
			}
		case "assistant":
			text, tools := assistantProse(e.Message, e.Content)
			r.Tools += tools
			if text != "" {
				r.Messages = append(r.Messages, Message{Seq: seq, Role: "assistant", Text: text, Time: e.Time})
			}
		case "attempt":
			if e.Content != "" {
				r.Messages = append(r.Messages, Message{Seq: seq, Role: "error", Text: e.Content, Time: e.Time})
			}
		}
	}
	for _, a := range s.Approvals {
		if a.State == "pending" {
			r.Approvals = append(r.Approvals, Approval{ID: a.ID, Tool: a.Tool, Summary: a.Summary})
		}
	}
	for _, q := range s.Queue {
		if q.State == "queued" {
			r.Busy = true
		}
	}
	return r
}

func (s *Server) agentAuthorized(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method != method {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	// authorized only allows GET; reuse its token and origin checks.
	get := r.Clone(r.Context())
	get.Method = http.MethodGet
	return s.authorized(w, get)
}

func (s *Server) withHost(w http.ResponseWriter, r *http.Request, timeout time.Duration, fn func(h *hostConn) (any, error)) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	h, err := s.Agent.dial(ctx)
	if err != nil {
		http.Error(w, truncate(err.Error(), 300), http.StatusBadGateway)
		return
	}
	defer h.Close()
	out, err := fn(h)
	if err != nil {
		http.Error(w, truncate(err.Error(), 300), http.StatusBadRequest)
		return
	}
	writeJSON(w, out)
}

func (s *Server) serveSessions(w http.ResponseWriter, r *http.Request) {
	if !s.agentAuthorized(w, r, http.MethodGet) {
		return
	}
	s.withHost(w, r, 15*time.Second, func(h *hostConn) (any, error) {
		var all []struct {
			agentSession
			Owner any `json:"owner"`
		}
		after := ""
		for page := 0; page < 10; page++ {
			var res struct {
				Conversations []struct {
					agentSession
					Owner any `json:"owner"`
				} `json:"conversations"`
				After string `json:"after"`
			}
			if err := h.call("conversation.list", map[string]any{"after": after, "limit": 200}, &res); err != nil {
				return nil, err
			}
			all = append(all, res.Conversations...)
			if len(res.Conversations) < 200 {
				break
			}
			after = res.After
		}
		out := []agentSession{}
		for _, c := range all {
			if c.Owner == nil {
				out = append(out, c.agentSession)
			}
		}
		// Newest first; RFC 3339 strings sort chronologically.
		sortSessions(out, func(a agentSession) string { return a.Created })
		if len(out) > previewCount {
			out = out[:previewCount]
		}
		for i := range out {
			var snap snapshot
			if h.call("conversation.snapshot", map[string]any{"id": out[i].ID, "limit": 6}, &snap) != nil {
				continue
			}
			msgs := buildReply(snap, 0).Messages
			if len(msgs) > 0 {
				last := msgs[len(msgs)-1]
				out[i].Preview = clip(strings.Join(strings.Fields(last.Text), " "), 140)
				out[i].Updated = last.Time
			}
		}
		// Most recently active first.
		sortSessions(out, func(a agentSession) string {
			if a.Updated != "" {
				return a.Updated
			}
			return a.Created
		})
		return map[string]any{"sessions": out}, nil
	})
}

// clip shortens s to n runes without splitting a character.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

func sortSessions(s []agentSession, key func(agentSession) string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && key(s[j]) > key(s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func readBody(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(v)
}

func (s *Server) serveAsk(w http.ResponseWriter, r *http.Request) {
	if !s.agentAuthorized(w, r, http.MethodPost) {
		return
	}
	var p struct {
		ID        string `json:"id"`
		Workspace string `json:"workspace"`
		Text      string `json:"text"`
		RequestID string `json:"request_id"`
	}
	if err := readBody(r, &p); err != nil || strings.TrimSpace(p.Text) == "" {
		http.Error(w, "text required", http.StatusBadRequest)
		return
	}
	s.withHost(w, r, 20*time.Second, func(h *hostConn) (any, error) {
		id := p.ID
		if id == "" {
			ws := p.Workspace
			if ws == "" {
				ws = "watch " + time.Now().Format("2006-01-02 15:04:05")
			}
			var c struct {
				ID string `json:"id"`
			}
			if err := h.call("conversation.create", map[string]any{"workspace": ws}, &c); err != nil {
				return nil, err
			}
			id = c.ID
		}
		var snap snapshot
		if err := h.call("conversation.snapshot", map[string]any{"id": id, "limit": 1}, &snap); err != nil {
			return nil, err
		}
		req := p.RequestID
		if req == "" {
			req = "watch-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		}
		if err := h.call("conversation.submit", map[string]any{"id": id, "content": p.Text, "request_id": req, "policy": "queue"}, nil); err != nil {
			return nil, err
		}
		// The cursor is the last entry before the question, so the next
		// reply poll includes the question itself.
		return map[string]any{"id": id, "after": snap.Conversation.EntrySequence}, nil
	})
}

func (s *Server) serveReply(w http.ResponseWriter, r *http.Request) {
	if !s.agentAuthorized(w, r, http.MethodGet) {
		return
	}
	q := r.URL.Query()
	id := q.Get("id")
	if id == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
	wait, _ := strconv.Atoi(q.Get("wait"))
	wait = max(0, min(wait, 25))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	s.withHost(w, r, time.Duration(wait+15)*time.Second, func(h *hostConn) (any, error) {
		deadline := time.Now().Add(time.Duration(wait) * time.Second)
		var first *Reply
		for {
			var snap snapshot
			if err := h.call("conversation.snapshot", map[string]any{"id": id, "limit": limit}, &snap); err != nil {
				return nil, err
			}
			rep := buildReply(snap, after)
			if first == nil {
				first = &rep
			}
			// Return as soon as something changed for the caller: new
			// text, an approval, or the run finished.
			changed := len(rep.Messages) > 0 || len(rep.Approvals) > 0 || rep.Busy != first.Busy || !rep.Busy
			if changed || time.Now().After(deadline) || r.Context().Err() != nil {
				return rep, nil
			}
			select {
			case <-r.Context().Done():
				return rep, nil
			case <-time.After(time.Second):
			}
		}
	})
}

func (s *Server) serveApprove(w http.ResponseWriter, r *http.Request) {
	if !s.agentAuthorized(w, r, http.MethodPost) {
		return
	}
	var p struct {
		ID    string `json:"id"`
		Allow bool   `json:"allow"`
	}
	if err := readBody(r, &p); err != nil || p.ID == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	s.withHost(w, r, 15*time.Second, func(h *hostConn) (any, error) {
		if err := h.call("approval.decide", map[string]any{"id": p.ID, "allow": p.Allow, "scope": "call", "reason": "igor watch"}, nil); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	})
}
