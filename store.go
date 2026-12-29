//go:build unix

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type participant struct {
	Participant
	active   bool // false once unregistered; messages and read state are kept
	lastSeen time.Time
}

// unreadSet is an ordered set of message IDs. Removal is lazy so that
// acknowledging old messages stays cheap with a large backlog.
type unreadSet struct {
	order []uint64
	has   map[uint64]struct{}
}

func (u *unreadSet) add(id uint64) {
	u.order = append(u.order, id)
	u.has[id] = struct{}{}
}

func (u *unreadSet) remove(id uint64) {
	delete(u.has, id)
	for len(u.order) > 0 {
		if _, ok := u.has[u.order[0]]; ok {
			break
		}
		u.order = u.order[1:]
	}
	if len(u.order) > 2*len(u.has)+32 {
		u.order = slices.DeleteFunc(u.order, func(id uint64) bool {
			_, ok := u.has[id]
			return !ok
		})
	}
}

type leaseKey struct {
	who string
	id  uint64
}

type event struct {
	name        string // "message", "participant" or "ack"
	message     *Message
	change      string
	participant ParticipantView
	ack         AckRequest
}

type logEvent struct {
	T   string       `json:"t"`
	P   *Participant `json:"p,omitempty"`
	ID  string       `json:"id,omitempty"`
	M   *Message     `json:"m,omitempty"`
	IDs []uint64     `json:"ids,omitempty"`
}

// Store holds all state. Maps keyed by participant use the lower-cased ID.
type Store struct {
	mu        sync.Mutex
	log       *os.File
	logSize   int64
	torn      bool // the file may end in a partial line
	now       func() time.Time
	parts     map[string]*participant
	msgs      []*Message // ascending by ID
	byID      map[uint64]*Message
	unread    map[string]*unreadSet
	leases    map[leaseKey]time.Time
	replies   map[uint64][]*Message
	questions map[uint64]*Message // questions somebody still owes an answer
	nextID    uint64
	events    []event // changes since the daemon started, for streams
	changed   chan struct{}
}

func newStore() *Store {
	return &Store{
		now:       time.Now,
		parts:     map[string]*participant{},
		byID:      map[uint64]*Message{},
		unread:    map[string]*unreadSet{},
		leases:    map[leaseKey]time.Time{},
		replies:   map[uint64][]*Message{},
		questions: map[uint64]*Message{},
		nextID:    1,
		changed:   make(chan struct{}),
	}
}

// Load replays the log at path and opens it for appending. It returns the
// number of lines that could not be used.
func (s *Store) Load(path string) (skipped int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return 0, fmt.Errorf("open the event log: %w", err)
	}
	r := bufio.NewReaderSize(f, 1<<20)
	var size int64
	torn := false
	for {
		line, rerr := r.ReadBytes('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			f.Close()
			return skipped, fmt.Errorf("read the event log: %w", rerr)
		}
		size += int64(len(line))
		if len(line) > 0 {
			torn = line[len(line)-1] != '\n'
			if text := bytes.TrimSpace(line); len(text) > 0 {
				var ev logEvent
				if json.Unmarshal(text, &ev) != nil || !s.apply(ev) {
					skipped++
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	if torn {
		if _, err := f.Write([]byte("\n")); err != nil {
			f.Close()
			return skipped, fmt.Errorf("repair the event log: %w", err)
		}
		size++
	}
	s.log, s.logSize = f, size
	return skipped, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil {
		return nil
	}
	err := s.log.Close()
	s.log = nil
	return err
}

// commit writes the event and only then applies it, so a failed write changes nothing.
func (s *Store) commit(ev logEvent) error {
	if s.log == nil {
		return errf(500, "the daemon is shutting down; start it again with: intercomctl serve -d")
	}
	line, err := marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if s.torn {
		line = append([]byte("\n"), line...)
	}
	n, err := s.log.Write(line)
	if err != nil {
		if n > 0 && s.log.Truncate(s.logSize) != nil {
			s.torn = true
		}
		return errf(500, "cannot write the event log: %v; free disk space and try again", err)
	}
	s.torn = false
	s.logSize += int64(n)
	s.apply(ev)
	return nil
}

// apply changes memory according to one event; it is shared by replay and live use.
func (s *Store) apply(ev logEvent) bool {
	switch ev.T {
	case "reg":
		if ev.P == nil || ev.P.ID == "" {
			return false
		}
		p := *ev.P
		if p.Roles == nil {
			p.Roles = []string{}
		}
		key := strings.ToLower(p.ID)
		if old := s.parts[key]; old != nil {
			old.Participant, old.active = p, true
		} else {
			s.parts[key] = &participant{Participant: p, active: true}
		}
	case "unreg":
		p := s.parts[strings.ToLower(ev.ID)]
		if p == nil {
			return false
		}
		p.active = false
	case "msg":
		m := ev.M
		if m == nil || m.ID < s.nextID || len(m.Data) == 0 {
			return false
		}
		if m.To == nil {
			m.To = []string{}
		}
		s.nextID = m.ID + 1
		s.msgs = append(s.msgs, m)
		s.byID[m.ID] = m
		for _, to := range m.To {
			s.unreadOf(strings.ToLower(to)).add(m.ID)
		}
		if m.ExpectsReply && (len(m.To) > 0 || isGroup(m.Scope)) {
			s.questions[m.ID] = m
		}
		if m.ReplyTo > 0 {
			s.replies[m.ReplyTo] = append(s.replies[m.ReplyTo], m)
			if q := s.questions[m.ReplyTo]; q != nil && s.closed(q) {
				delete(s.questions, q.ID)
			}
		}
	case "ack":
		key := strings.ToLower(ev.ID)
		if u := s.unread[key]; u != nil {
			for _, id := range ev.IDs {
				u.remove(id)
				delete(s.leases, leaseKey{key, id})
			}
		}
	default:
		return false
	}
	return true
}

func (s *Store) unreadOf(key string) *unreadSet {
	u := s.unread[key]
	if u == nil {
		u = &unreadSet{has: map[uint64]struct{}{}}
		s.unread[key] = u
	}
	return u
}

// publish records a live change and wakes every waiter.
func (s *Store) publish(ev event) {
	s.events = append(s.events, ev)
	close(s.changed)
	s.changed = make(chan struct{})
}

func isGroup(scope string) bool { return scope == scopeUsers || scope == scopeMonitors }

func isSupervisor(kind string) bool { return kind == kindUser || kind == kindMonitor }

func aKind(kind string) string {
	if kind == kindAgent {
		return "an agent"
	}
	return "a " + kind
}

func (s *Store) notRegistered(id, kind string) error {
	ids := []string{}
	for _, p := range s.active() {
		ids = append(ids, p.ID)
	}
	list := strings.Join(ids, ", ")
	if list == "" {
		list = "(none)"
	}
	msg := fmt.Sprintf("nobody is registered as %q; registered IDs: %s", id, list)
	if kind == kindAgent && idPattern.MatchString(id) {
		msg += "; register first: intercomctl register --agent " + id
	}
	return errf(404, "%s", msg)
}

func kindConflict(p *participant, kind string) error {
	return errf(400, "%q is registered as %s, not %s; use the flag that matches its kind or choose another ID", p.ID, aKind(p.Kind), aKind(kind))
}

// lookup finds a registered participant. kind, when given, must match.
func (s *Store) lookup(id, kind string) (*participant, error) {
	p := s.parts[strings.ToLower(id)]
	if p != nil && kind != "" && p.Kind != kind {
		return nil, kindConflict(p, kind)
	}
	if p == nil || !p.active {
		return nil, s.notRegistered(id, kind)
	}
	return p, nil
}

// known also finds unregistered participants, whose messages remain readable.
func (s *Store) known(id string) (*participant, error) {
	if p := s.parts[strings.ToLower(id)]; p != nil {
		return p, nil
	}
	return nil, s.notRegistered(id, "")
}

// active returns the registered participants sorted by kind, then ID.
func (s *Store) active() []*participant {
	list := make([]*participant, 0, len(s.parts))
	for _, p := range s.parts {
		if p.active {
			list = append(list, p)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Kind != list[j].Kind {
			return list[i].Kind < list[j].Kind
		}
		return strings.ToLower(list[i].ID) < strings.ToLower(list[j].ID)
	})
	return list
}

func (s *Store) online(p *participant) bool {
	return p != nil && p.active && !p.lastSeen.IsZero() && s.now().Sub(p.lastSeen) < onlineWindow
}

func (s *Store) view(p *participant) ParticipantView {
	return ParticipantView{
		ID: p.ID, Kind: p.Kind, Roles: slices.Clone(p.Roles),
		Online: s.online(p), LastSeen: p.lastSeen.UTC(), RegisteredAt: p.RegisteredAt,
	}
}

func (s *Store) touch(id string) {
	if p := s.parts[strings.ToLower(id)]; p != nil && p.active {
		p.lastSeen = s.now()
	}
}

// Touch marks a participant as seen. Unknown IDs are ignored.
func (s *Store) Touch(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touch(id)
}

func cleanRoles(roles []string) ([]string, error) {
	out := []string{}
	for _, r := range roles {
		if !idPattern.MatchString(r) {
			return nil, errf(400, "invalid role %q: use letters, digits, dot, dash or underscore, without spaces", r)
		}
		if !containsFold(out, r) {
			out = append(out, strings.Clone(r))
		}
	}
	return out, nil
}

// register creates, restores or updates a participant. A nil roles keeps the current ones.
func (s *Store) register(id, kind string, roles *[]string) (*participant, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if kind != kindAgent && kind != kindUser && kind != kindMonitor {
		return nil, errf(400, "invalid kind %q: use agent, user or monitor", kind)
	}
	p := s.parts[strings.ToLower(id)]
	if p != nil && p.Kind != kind {
		return nil, kindConflict(p, kind)
	}
	next := Participant{ID: strings.Clone(id), Kind: strings.Clone(kind), Roles: []string{}, RegisteredAt: s.now().UTC()}
	change := "registered"
	if p != nil {
		next = p.Participant
		if p.active {
			change = "updated"
		}
	}
	if roles != nil {
		clean, err := cleanRoles(*roles)
		if err != nil {
			return nil, err
		}
		next.Roles = clean
	}
	if p != nil && p.active && slices.Equal(p.Roles, next.Roles) {
		return p, nil
	}
	if err := s.commit(logEvent{T: "reg", P: &next}); err != nil {
		return nil, err
	}
	p = s.parts[strings.ToLower(id)]
	p.lastSeen = s.now()
	s.publish(event{name: "participant", change: change, participant: s.view(p)})
	return p, nil
}

func (s *Store) Register(req RegisterRequest) (ParticipantView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.register(req.ID, req.Kind, req.Roles)
	if err != nil {
		return ParticipantView{}, err
	}
	p.lastSeen = s.now()
	return s.view(p), nil
}

// Unregister removes a participant and returns its canonical ID.
func (s *Store) Unregister(id, kind string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.lookup(id, kind)
	if err != nil {
		return "", err
	}
	if err := s.commit(logEvent{T: "unreg", ID: p.ID}); err != nil {
		return "", err
	}
	s.publish(event{name: "participant", change: "unregistered", participant: s.view(p)})
	return p.ID, nil
}

func (s *Store) Participants() []ParticipantListItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	open := map[string]int{}
	for _, q := range s.questions {
		for _, id := range s.waitingOn(q) {
			open[strings.ToLower(id)]++
		}
	}
	list := []ParticipantListItem{}
	for _, p := range s.active() {
		key := strings.ToLower(p.ID)
		item := ParticipantListItem{ParticipantView: s.view(p), Open: open[key]}
		if u := s.unread[key]; u != nil {
			item.Unread = len(u.has)
		}
		list = append(list, item)
	}
	return list
}

func (s *Store) Counts() (participants, messages int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active()), len(s.msgs)
}

// answeredBy reports whether id has replied to message n.
func (s *Store) answeredBy(n uint64, id string) bool {
	for _, r := range s.replies[n] {
		if strings.EqualFold(r.From, id) {
			return true
		}
	}
	return false
}

// closed reports whether nobody owes an answer to the question any more.
func (s *Store) closed(q *Message) bool {
	if isGroup(q.Scope) {
		for _, r := range s.replies[q.ID] {
			if isSupervisor(r.FromKind) {
				return true
			}
		}
		return false
	}
	for _, to := range q.To {
		if !s.answeredBy(q.ID, to) {
			return false
		}
	}
	return true
}

// waitingOn lists who still owes an answer to an open question. A question to
// all users or monitors is owed by whoever is registered now.
func (s *Store) waitingOn(q *Message) []string {
	out := []string{}
	if isGroup(q.Scope) {
		kind := kindUser
		if q.Scope == scopeMonitors {
			kind = kindMonitor
		}
		for _, p := range s.active() {
			if p.Kind == kind && !strings.EqualFold(p.ID, q.From) && !s.answeredBy(q.ID, p.ID) {
				out = append(out, p.ID)
			}
		}
		return out
	}
	for _, to := range q.To {
		if !s.answeredBy(q.ID, to) {
			out = append(out, to)
		}
	}
	return out
}

func (s *Store) Send(req SendRequest) (SendResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var none SendResponse

	if err := validateID(req.From); err != nil {
		return none, err
	}
	var sender *participant
	var err error
	if isSupervisor(req.FromKind) {
		sender, err = s.register(req.From, req.FromKind, nil)
	} else if req.FromKind == "" || req.FromKind == kindAgent {
		sender, err = s.lookup(req.From, req.FromKind)
	} else {
		err = errf(400, "invalid from_kind %q: use agent, user or monitor", req.FromKind)
	}
	if err != nil {
		return none, err
	}
	sender.lastSeen = s.now()

	data, err := checkData(req.Data)
	if err != nil {
		return none, err
	}
	if req.Action != "" && !actionPattern.MatchString(req.Action) {
		return none, errf(400, "invalid action %q: use up to 64 lower-case letters, digits, dots, dashes or underscores", req.Action)
	}

	modes := 0
	for _, on := range []bool{len(req.To) > 0, req.ToRole != "", req.ToUsers, req.ToMonitors, req.Broadcast} {
		if on {
			modes++
		}
	}

	m := &Message{
		From: sender.ID, FromKind: sender.Kind, To: []string{}, Scope: scopeDirect,
		Action: strings.Clone(req.Action), Data: data, ReplyTo: req.ReplyTo,
		ExpectsReply: req.ExpectsReply || strings.HasSuffix(req.Action, ".ask"),
	}
	add := func(id string) {
		if !strings.EqualFold(id, sender.ID) && !containsFold(m.To, id) {
			m.To = append(m.To, id)
		}
	}
	warning := ""

	switch {
	case req.ReplyTo > 0:
		if modes > 0 {
			return none, errf(400, "a reply takes no target; remove the target or send a new message without reply_to")
		}
		orig := s.byID[req.ReplyTo]
		if orig == nil {
			return none, errf(404, "message %d does not exist; check the number with: intercomctl history", req.ReplyTo)
		}
		own := strings.EqualFold(orig.From, sender.ID)
		if sender.Kind == kindAgent && !own && !containsFold(orig.To, sender.ID) {
			return none, errf(400, "message %d was not sent to %s; you can reply only to messages that you received or sent", orig.ID, sender.ID)
		}
		if own {
			for _, id := range orig.To {
				add(id)
			}
			if len(m.To) == 0 {
				warning = "nobody received the original message, so nobody receives this reply; it is stored in the history"
			}
		} else {
			add(orig.From)
		}
	case modes == 0:
		return none, errf(400, "say who it is for: --to, --to-role, --to-user or --to-monitor")
	case modes > 1:
		return none, errf(400, "use only one of --to, --to-role, --to-user, --to-monitor")
	case len(req.To) > 0:
		for _, id := range req.To {
			p, err := s.lookup(id, "")
			if err != nil {
				return none, err
			}
			add(p.ID)
		}
		if len(m.To) == 0 {
			return none, errf(400, "you cannot send a message only to yourself; name somebody else")
		}
	case req.ToRole != "":
		m.Scope, m.Role = scopeRole, strings.Clone(req.ToRole)
		for _, p := range s.active() {
			if containsFold(p.Roles, req.ToRole) {
				add(p.ID)
			}
		}
		if len(m.To) == 0 {
			return none, errf(404, "no recipient matches role %q; run 'intercomctl who' to see the roles", req.ToRole)
		}
	case req.Broadcast:
		m.Scope = scopeBroadcast
		for _, p := range s.active() {
			add(p.ID)
		}
	default:
		kind := kindUser
		m.Scope = scopeUsers
		if req.ToMonitors {
			kind, m.Scope = kindMonitor, scopeMonitors
		}
		for _, p := range s.active() {
			if p.Kind == kind {
				add(p.ID)
			}
		}
		if len(m.To) == 0 {
			warning = fmt.Sprintf("no %s is registered yet; the message is stored and shows in watch and pending", kind)
		}
	}

	m.ID, m.TS = s.nextID, s.now().UTC()
	if err := s.commit(logEvent{T: "msg", M: m}); err != nil {
		return none, err
	}
	s.publish(event{name: "message", message: m})

	res := SendResponse{ID: m.ID, To: m.To, ExpectsReply: m.ExpectsReply, Warning: warning}
	for _, id := range m.To {
		if !s.online(s.parts[strings.ToLower(id)]) {
			res.Offline = append(res.Offline, id)
		}
	}
	return res, nil
}

type InboxQuery struct {
	ID, Kind, From string
	ReplyTo        uint64
	Limit          int // 0 means no limit
	Peek           bool
}

type InboxResult struct {
	Messages []*Message
	Changed  <-chan struct{} // closed by the next state change
	Expiry   time.Time       // earliest lease that hides a matching message
}

// Inbox returns unread messages and leases them. With ReplyTo it instead returns
// all replies to that message, ignoring read and lease state, so that a parallel
// reader cannot make ask miss its answer.
func (s *Store) Inbox(q InboxQuery) (InboxResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := InboxResult{Messages: []*Message{}, Changed: s.changed}
	p, err := s.lookup(q.ID, q.Kind)
	if err != nil {
		return res, err
	}
	p.lastSeen = s.now()
	if q.From != "" {
		if _, err := s.known(q.From); err != nil {
			return res, err
		}
	}
	key := strings.ToLower(p.ID)
	now := s.now()
	unread := s.unreadOf(key)

	full := func() bool { return q.Limit > 0 && len(res.Messages) >= q.Limit }
	leased := func(id uint64) bool {
		until, ok := s.leases[leaseKey{key, id}]
		return ok && now.Before(until)
	}
	take := func(m *Message) {
		res.Messages = append(res.Messages, m)
		if _, isUnread := unread.has[m.ID]; isUnread && !q.Peek && !leased(m.ID) {
			s.leases[leaseKey{key, m.ID}] = now.Add(leaseTime)
		}
	}
	matches := func(m *Message) bool { return q.From == "" || strings.EqualFold(m.From, q.From) }

	if q.ReplyTo > 0 {
		for _, m := range s.replies[q.ReplyTo] {
			if full() {
				break
			}
			if matches(m) && containsFold(m.To, p.ID) {
				take(m)
			}
		}
		return res, nil
	}
	for _, id := range unread.order {
		if full() {
			break
		}
		if _, ok := unread.has[id]; !ok {
			continue
		}
		m := s.byID[id]
		if !matches(m) {
			continue
		}
		if leased(id) {
			if until := s.leases[leaseKey{key, id}]; res.Expiry.IsZero() || until.Before(res.Expiry) {
				res.Expiry = until
			}
			continue
		}
		take(m)
	}
	return res, nil
}

// Ack marks messages as read. Unknown or already read IDs are ignored.
func (s *Store) Ack(id string, ids []uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.lookup(id, "")
	if err != nil {
		return err
	}
	p.lastSeen = s.now()
	u := s.unreadOf(strings.ToLower(p.ID))
	seen := map[uint64]bool{}
	marked := []uint64{}
	for _, n := range ids {
		if _, ok := u.has[n]; ok && !seen[n] {
			seen[n] = true
			marked = append(marked, n)
		}
	}
	if len(marked) == 0 {
		return nil
	}
	if err := s.commit(logEvent{T: "ack", ID: p.ID, IDs: marked}); err != nil {
		return err
	}
	s.publish(event{name: "ack", ack: AckRequest{ID: p.ID, IDs: marked}})
	return nil
}

// Pending lists open questions: those id owes an answer, those id asked (sent),
// or every one (all).
func (s *Store) Pending(id, kind string, all, sent bool) ([]PendingMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p *participant
	if !all {
		var err error
		if p, err = s.lookup(id, kind); err != nil {
			return nil, err
		}
		p.lastSeen = s.now()
	}
	out := []PendingMessage{}
	for _, q := range s.questions {
		waiting := s.waitingOn(q)
		var include bool
		switch {
		case all, sent:
			include = (len(waiting) > 0 || isGroup(q.Scope)) && (all || strings.EqualFold(q.From, p.ID))
		default:
			include = containsFold(waiting, p.ID)
		}
		if include {
			out = append(out, PendingMessage{q, waiting})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type HistoryQuery struct {
	Participant, Kind, With string
	Before, Since           uint64
	Limit                   int
}

// History returns the newest matching messages, oldest first.
func (s *Store) History(q HistoryQuery) ([]HistoryMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var who, with string
	if q.Participant != "" {
		p, err := s.lookup(q.Participant, q.Kind)
		if err != nil {
			return nil, err
		}
		p.lastSeen = s.now()
		who = p.ID
	}
	if q.With != "" {
		p, err := s.known(q.With)
		if err != nil {
			return nil, err
		}
		with = p.ID
	}
	involves := func(m *Message, id string) bool { return strings.EqualFold(m.From, id) || containsFold(m.To, id) }
	between := func(m *Message, a, b string) bool { return strings.EqualFold(m.From, a) && containsFold(m.To, b) }

	out := []HistoryMessage{}
	for i := len(s.msgs) - 1; i >= 0 && len(out) < q.Limit; i-- {
		m := s.msgs[i]
		if q.Since > 0 && m.ID <= q.Since {
			break
		}
		if q.Before > 0 && m.ID >= q.Before {
			continue
		}
		switch {
		case who != "" && with != "":
			if !between(m, who, with) && !between(m, with, who) {
				continue
			}
		case who != "":
			if !involves(m, who) {
				continue
			}
		case with != "":
			if !involves(m, with) {
				continue
			}
		}
		h := HistoryMessage{Message: m, ReadBy: []string{}, AnsweredBy: []string{}}
		for _, to := range m.To {
			if u := s.unread[strings.ToLower(to)]; u != nil {
				if _, ok := u.has[m.ID]; !ok {
					h.ReadBy = append(h.ReadBy, to)
				}
			}
		}
		for _, r := range s.replies[m.ID] {
			if !containsFold(h.AnsweredBy, r.From) {
				h.AnsweredBy = append(h.AnsweredBy, r.From)
			}
		}
		out = append(out, h)
	}
	slices.Reverse(out)
	return out, nil
}

// StreamStart takes the backlog after since (nil for none) and the live cursor
// under one lock, so that no message is missed or sent twice.
func (s *Store) StreamStart(since *uint64) (backlog []*Message, cursor int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if since != nil {
		i := sort.Search(len(s.msgs), func(i int) bool { return s.msgs[i].ID > *since })
		backlog = slices.Clone(s.msgs[i:])
	}
	return backlog, len(s.events)
}

// EventsAfter returns the changes after cursor and a channel closed by the next one.
func (s *Store) EventsAfter(cursor int) (events []event, next int, changed <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events[cursor:]), len(s.events), s.changed
}
