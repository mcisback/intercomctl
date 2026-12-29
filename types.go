package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	kindAgent   = "agent"
	kindUser    = "user"
	kindMonitor = "monitor"

	scopeDirect    = "direct"
	scopeRole      = "role"
	scopeBroadcast = "broadcast"
	scopeUsers     = "users"
	scopeMonitors  = "monitors"

	maxData      = 1 << 20
	maxBody      = 2 << 20
	leaseTime    = 30 * time.Second
	onlineWindow = 60 * time.Second
	maxWait      = 30 * time.Second
)

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	actionPattern = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)
)

// Participant is the persisted part of a participant.
type Participant struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Roles        []string  `json:"roles"`
	RegisteredAt time.Time `json:"registered_at"`
}

// ParticipantView is a participant as the API shows it.
type ParticipantView struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Roles        []string  `json:"roles"`
	Online       bool      `json:"online"`
	LastSeen     time.Time `json:"last_seen"`
	RegisteredAt time.Time `json:"registered_at"`
}

type ParticipantListItem struct {
	ParticipantView
	Unread int `json:"unread"`
	Open   int `json:"open"`
}

// Message is immutable once stored, so it may be read without the store lock.
type Message struct {
	ID           uint64          `json:"id"`
	TS           time.Time       `json:"ts"`
	From         string          `json:"from"`
	FromKind     string          `json:"from_kind"`
	To           []string        `json:"to"`
	Scope        string          `json:"scope"`
	Role         string          `json:"role,omitempty"`
	Action       string          `json:"action,omitempty"`
	Data         json.RawMessage `json:"data"`
	ExpectsReply bool            `json:"expects_reply"`
	ReplyTo      uint64          `json:"reply_to,omitempty"`
}

type HistoryMessage struct {
	*Message
	ReadBy     []string `json:"read_by"`
	AnsweredBy []string `json:"answered_by"`
}

type PendingMessage struct {
	*Message
	WaitingOn []string `json:"waiting_on"`
}

type RegisterRequest struct {
	ID    string    `json:"id"`
	Kind  string    `json:"kind"`
	Roles *[]string `json:"roles,omitempty"`
}

type SendRequest struct {
	From         string          `json:"from"`
	FromKind     string          `json:"from_kind"`
	To           []string        `json:"to,omitempty"`
	ToRole       string          `json:"to_role,omitempty"`
	ToUsers      bool            `json:"to_users,omitempty"`
	ToMonitors   bool            `json:"to_monitors,omitempty"`
	Broadcast    bool            `json:"broadcast,omitempty"`
	Data         json.RawMessage `json:"data"`
	Action       string          `json:"action,omitempty"`
	ExpectsReply bool            `json:"expects_reply,omitempty"`
	ReplyTo      uint64          `json:"reply_to,omitempty"`
}

type SendResponse struct {
	ID           uint64   `json:"id"`
	To           []string `json:"to"`
	ExpectsReply bool     `json:"expects_reply"`
	Offline      []string `json:"offline,omitempty"`
	Warning      string   `json:"warning,omitempty"`
}

type AckRequest struct {
	ID  string   `json:"id"`
	IDs []uint64 `json:"ids"`
}

type Status struct {
	Ready        bool      `json:"ready"`
	Version      string    `json:"version"`
	PID          int       `json:"pid"`
	StartedAt    time.Time `json:"started_at"`
	Dir          string    `json:"dir"`
	Socket       string    `json:"socket"`
	TCP          string    `json:"tcp"`
	Participants int       `json:"participants"`
	Messages     int       `json:"messages"`
}

type errorBody struct {
	Error string `json:"error"`
}

// apiError carries the HTTP status that fits an error caused by the request.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func errf(status int, format string, args ...any) *apiError {
	return &apiError{status, fmt.Sprintf(format, args...)}
}

// marshal keeps <, > and & as they are so that stored content is not rewritten.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode JSON: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func validateID(id string) error {
	// "." and ".." would be rewritten as path segments in /v1/participants/:id.
	if !idPattern.MatchString(id) || id == "." || id == ".." {
		return errf(400, `invalid ID %q: use letters, digits, dot, dash or underscore, without spaces (for example "DataBased")`, id)
	}
	return nil
}

func checkAction(action string) error {
	if action != "" && !actionPattern.MatchString(action) {
		return errf(400, "invalid action %q: use up to 64 lower-case letters, digits, dots, dashes or underscores", action)
	}
	return nil
}

const (
	msgTooLarge     = "the content is larger than 1 MiB; write it to a file and send the path"
	msgBodyTooLarge = "the request is larger than 2 MiB once JSON-encoded; write it to a file and send the path"
	msgNoContent    = "the content is empty; give the content with --data or --json"
)

// checkData validates a content value and returns a private compact copy of it.
// The size of a string is that of its text, not of its escaped form.
func checkData(data []byte) (json.RawMessage, error) {
	if len(data) == 0 {
		return nil, errf(400, msgNoContent)
	}
	if !utf8.Valid(data) {
		return nil, errf(400, "the content is not valid UTF-8 text; encode binary data (for example with base64) or write it to a file and send the path")
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		return nil, errf(400, "--json is not valid JSON: %v", err)
	}
	out := buf.Bytes()
	size := len(out)
	switch {
	case string(out) == "null" || string(out) == `""`:
		return nil, errf(400, msgNoContent)
	case out[0] == '"':
		var s string
		if err := json.Unmarshal(out, &s); err != nil {
			return nil, errf(400, "--json is not valid JSON: %v", err)
		}
		size = len(s)
	}
	if size > maxData {
		return nil, errf(413, msgTooLarge)
	}
	return out, nil
}

// parseDuration accepts Go syntax or a bare number of seconds.
func parseDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		var secs float64
		secs, err = strconv.ParseFloat(s, 64)
		if err == nil && secs >= 0 && secs < 1e9 {
			d = time.Duration(secs * float64(time.Second))
		} else {
			err = strconv.ErrSyntax
		}
	}
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q: use a value such as 30s, 2m or 90", s)
	}
	return d, nil
}

func formatDuration(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10) + "s"
	}
	return d.String()
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}
