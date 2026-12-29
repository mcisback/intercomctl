//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type testStore struct {
	*Store
	t     *testing.T
	path  string
	clock time.Time
}

func openStore(t *testing.T, path string) *testStore {
	t.Helper()
	s := &testStore{Store: newStore(), t: t, path: path, clock: time.Now()}
	s.now = func() time.Time { return s.clock }
	if _, err := s.Load(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// newTestStore has agents Ann, Bob (role dev) and Cat (dev).
func newTestStore(t *testing.T) *testStore {
	s := openStore(t, filepath.Join(t.TempDir(), "log.jsonl"))
	s.reg("Ann", kindAgent)
	s.reg("Bob", kindAgent, "dev")
	s.reg("Cat", kindAgent, "Dev")
	return s
}

func (s *testStore) reg(id, kind string, roles ...string) {
	s.t.Helper()
	if _, err := s.Register(RegisterRequest{ID: id, Kind: kind, Roles: &roles}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *testStore) send(req SendRequest) SendResponse {
	s.t.Helper()
	res, err := s.try(req)
	if err != nil {
		s.t.Fatal(err)
	}
	return res
}

func (s *testStore) try(req SendRequest) (SendResponse, error) {
	if req.FromKind == "" {
		req.FromKind = kindAgent
	}
	if req.Data == nil {
		req.Data = json.RawMessage(`"hi"`)
	}
	return s.Send(req)
}

func (s *testStore) inbox(q InboxQuery) []uint64 {
	s.t.Helper()
	res, err := s.Inbox(q)
	if err != nil {
		s.t.Fatal(err)
	}
	ids := []uint64{}
	for _, m := range res.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

func (s *testStore) pending(id string, sent bool) []uint64 {
	s.t.Helper()
	list, err := s.Pending(id, "", id == "", sent)
	if err != nil {
		s.t.Fatal(err)
	}
	ids := []uint64{}
	for _, m := range list {
		ids = append(ids, m.ID)
	}
	return ids
}

func wantIDs(t *testing.T, got []uint64, want ...uint64) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func wantErr(t *testing.T, err error, phrase string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), phrase) {
		t.Errorf("got error %v, want %q", err, phrase)
	}
}

func TestAddressing(t *testing.T) {
	s := newTestStore(t)
	check := func(req SendRequest, scope string, to ...string) {
		t.Helper()
		res := s.send(req)
		if !slices.Equal(res.To, to) || s.byID[res.ID].Scope != scope {
			t.Errorf("got %v %s, want %v %s", res.To, s.byID[res.ID].Scope, to, scope)
		}
	}
	check(SendRequest{From: "ann", To: []string{"bob", "BOB", "Bob", "Ann"}}, scopeDirect, "Bob")
	check(SendRequest{From: "Ann", ToRole: "DEV"}, scopeRole, "Bob", "Cat")
	check(SendRequest{From: "Bob", ToRole: "dev"}, scopeRole, "Cat")
	check(SendRequest{From: "Ann", Broadcast: true}, scopeBroadcast, "Bob", "Cat")

	res := s.send(SendRequest{From: "Ann", ToUsers: true})
	if len(res.To) != 0 || res.Warning == "" {
		t.Errorf("no users yet: %+v", res)
	}
	s.reg("Dan", kindUser)
	s.reg("dash", kindMonitor)
	check(SendRequest{From: "Ann", ToUsers: true}, scopeUsers, "Dan")
	check(SendRequest{From: "Ann", ToMonitors: true}, scopeMonitors, "dash")

	before := s.nextID
	for phrase, req := range map[string]SendRequest{
		`nobody is registered as "Zed"; registered IDs: Ann, Bob, Cat, dash, Dan`: {From: "Ann", To: []string{"Bob", "Zed"}},
		"register first: intercomctl register --agent Zed":                        {From: "Zed", To: []string{"Bob"}},
		`no recipient matches role "qa"; run 'intercomctl who' to see the roles`:  {From: "Ann", ToRole: "qa"},
		"you cannot send a message only to yourself":                              {From: "Ann", To: []string{"ann"}},
		"say who it is for": {From: "Ann"},
		"use only one of":   {From: "Ann", To: []string{"Bob"}, Broadcast: true},
		`"Dan" is registered as a user, not an agent`: {From: "Dan", To: []string{"Bob"}},
		"give the content with --data or --json":      {From: "Ann", To: []string{"Bob"}, Data: json.RawMessage(`""`)},
		"the content is larger than 1 MiB":            {From: "Ann", To: []string{"Bob"}, Data: json.RawMessage(`"` + strings.Repeat("a", maxData+1) + `"`)},
		"--json is not valid JSON":                    {From: "Ann", To: []string{"Bob"}, Data: json.RawMessage(`{`)},
		"invalid action":                              {From: "Ann", To: []string{"Bob"}, Action: "No Good"},
		"invalid ID":                                  {From: "A b", To: []string{"Bob"}},
	} {
		_, err := s.try(req)
		wantErr(t, err, phrase)
	}
	if s.nextID != before {
		t.Error("a failed send stored a message")
	}
	// Exactly 1 MiB of text is fine, however long its escaped form is.
	s.send(SendRequest{From: "Ann", To: []string{"Bob"}, Data: json.RawMessage(`"` + strings.Repeat(`\n`, maxData) + `"`)})

	if res := s.send(SendRequest{From: "Ann", To: []string{"Bob"}, Action: "a.ask"}); !res.ExpectsReply {
		t.Error(".ask did not force expects_reply")
	}
	// Users and monitors register themselves by sending.
	s.send(SendRequest{From: "Eve", FromKind: kindUser, To: []string{"Ann"}})
	if _, err := s.Unregister("Bob", ""); err != nil {
		t.Fatal(err)
	}
	_, err := s.try(SendRequest{From: "Ann", To: []string{"Bob"}})
	wantErr(t, err, "nobody is registered")
}

func TestReply(t *testing.T) {
	s := newTestStore(t)
	s.reg("Dan", kindUser)
	q := s.send(SendRequest{From: "Ann", To: []string{"Bob"}}).ID
	if res := s.send(SendRequest{From: "Bob", ReplyTo: q}); !slices.Equal(res.To, []string{"Ann"}) {
		t.Error(res.To)
	}
	if res := s.send(SendRequest{From: "Ann", ReplyTo: q}); !slices.Equal(res.To, []string{"Bob"}) {
		t.Error(res.To)
	}
	if res := s.send(SendRequest{From: "Dan", FromKind: kindUser, ReplyTo: q}); !slices.Equal(res.To, []string{"Ann"}) {
		t.Error(res.To)
	}
	_, err := s.try(SendRequest{From: "Cat", ReplyTo: q})
	wantErr(t, err, fmt.Sprintf("message %d was not sent to Cat; you can reply only to messages that you received or sent", q))
	_, err = s.try(SendRequest{From: "Bob", ReplyTo: 99})
	wantErr(t, err, "message 99 does not exist")
}

func TestLeaseAndAck(t *testing.T) {
	s := newTestStore(t)
	a := s.send(SendRequest{From: "Ann", To: []string{"Bob"}}).ID
	b := s.send(SendRequest{From: "Cat", To: []string{"Bob"}}).ID

	wantIDs(t, s.inbox(InboxQuery{ID: "Bob", Peek: true}), a, b)
	wantIDs(t, s.inbox(InboxQuery{ID: "Bob", From: "cat"}), b)
	wantIDs(t, s.inbox(InboxQuery{ID: "Bob", Limit: 1}), a)
	wantIDs(t, s.inbox(InboxQuery{ID: "Bob"}))
	wantIDs(t, s.inbox(InboxQuery{ID: "Bob", Peek: true}))
	res, _ := s.Inbox(InboxQuery{ID: "Bob"})
	if !res.Expiry.Equal(s.clock.Add(leaseTime)) {
		t.Error("no lease expiry reported", res.Expiry)
	}

	// A reader that never acknowledged gets the messages again.
	s.clock = s.clock.Add(leaseTime + time.Second)
	wantIDs(t, s.inbox(InboxQuery{ID: "bob"}), a, b)
	if err := s.Ack("Bob", []uint64{a, a, 999}); err != nil {
		t.Fatal(err)
	}
	s.clock = s.clock.Add(leaseTime + time.Second)
	wantIDs(t, s.inbox(InboxQuery{ID: "Bob"}), b)
}

func TestReplyLookupIgnoresReadAndLeaseState(t *testing.T) {
	s := newTestStore(t)
	q := s.send(SendRequest{From: "Ann", To: []string{"Bob"}}).ID
	r := s.send(SendRequest{From: "Bob", ReplyTo: q}).ID
	lookup := InboxQuery{ID: "Ann", ReplyTo: q, Limit: 1}

	wantIDs(t, s.inbox(InboxQuery{ID: "Ann"}), r) // leased by a parallel read
	wantIDs(t, s.inbox(lookup), r)
	s.Ack("Ann", []uint64{r})
	wantIDs(t, s.inbox(lookup), r)
	wantIDs(t, s.inbox(InboxQuery{ID: "Cat", ReplyTo: q}))

	// The lookup leases what nobody has leased yet.
	q = s.send(SendRequest{From: "Ann", To: []string{"Bob"}}).ID
	r = s.send(SendRequest{From: "Bob", ReplyTo: q}).ID
	wantIDs(t, s.inbox(InboxQuery{ID: "Ann", ReplyTo: q}), r)
	wantIDs(t, s.inbox(InboxQuery{ID: "Ann"}))
}

func TestOpenQuestions(t *testing.T) {
	s := newTestStore(t)
	s.reg("Dan", kindUser)
	s.reg("dash", kindMonitor)

	q := s.send(SendRequest{From: "Ann", To: []string{"Bob", "Cat"}, ExpectsReply: true}).ID
	wantIDs(t, s.pending("Bob", false), q)
	wantIDs(t, s.pending("Ann", true), q)
	s.send(SendRequest{From: "Bob", ReplyTo: q})
	wantIDs(t, s.pending("Bob", false))
	wantIDs(t, s.pending("Cat", false), q)
	wantIDs(t, s.pending("", false), q)
	s.send(SendRequest{From: "Cat", ReplyTo: q})
	wantIDs(t, s.pending("Ann", true))
	wantIDs(t, s.pending("", false))

	// A question to all users is owed by later users too, until any
	// supervisor answers.
	u := s.send(SendRequest{From: "Ann", ToUsers: true, ExpectsReply: true}).ID
	s.reg("Eve", kindUser)
	wantIDs(t, s.pending("Eve", false), u)
	wantIDs(t, s.pending("dash", false))
	s.send(SendRequest{From: "dash", FromKind: kindMonitor, ReplyTo: u})
	wantIDs(t, s.pending("Eve", false))
	wantIDs(t, s.pending("Dan", false))
	wantIDs(t, s.pending("", false))

	// With nobody to ask it stays visible.
	s.Unregister("dash", "")
	m := s.send(SendRequest{From: "Ann", ToMonitors: true, ExpectsReply: true}).ID
	wantIDs(t, s.pending("", false), m)
	wantIDs(t, s.pending("Ann", true), m)

	// A direct question to a user is not closed by another supervisor.
	d := s.send(SendRequest{From: "Ann", To: []string{"Dan"}, ExpectsReply: true}).ID
	s.send(SendRequest{From: "Eve", FromKind: kindUser, ReplyTo: d})
	wantIDs(t, s.pending("Dan", false), d)

	for _, p := range s.Participants() {
		if p.ID == "Dan" && p.Open != 1 {
			t.Error("open count of Dan:", p.Open)
		}
	}
}

func TestHistory(t *testing.T) {
	s := newTestStore(t)
	a := s.send(SendRequest{From: "Ann", To: []string{"Bob"}}).ID
	b := s.send(SendRequest{From: "Bob", ReplyTo: a}).ID
	c := s.send(SendRequest{From: "Cat", To: []string{"Bob"}}).ID
	s.Ack("Bob", []uint64{a})
	get := func(q HistoryQuery) (ids []uint64) {
		if q.Limit == 0 {
			q.Limit = 20
		}
		list, err := s.History(q)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range list {
			ids = append(ids, m.ID)
		}
		return ids
	}
	wantIDs(t, get(HistoryQuery{}), a, b, c)
	wantIDs(t, get(HistoryQuery{Limit: 2}), b, c)
	wantIDs(t, get(HistoryQuery{Before: c, Since: a}), b)
	wantIDs(t, get(HistoryQuery{Participant: "Ann"}), a, b)
	wantIDs(t, get(HistoryQuery{Participant: "Bob", With: "Cat"}), c)
	wantIDs(t, get(HistoryQuery{With: "Ann"}), a, b)
	list, _ := s.History(HistoryQuery{Limit: 20})
	if !slices.Equal(list[0].ReadBy, []string{"Bob"}) || !slices.Equal(list[0].AnsweredBy, []string{"Bob"}) || len(list[2].ReadBy) != 0 {
		t.Errorf("%+v", list[0])
	}
}

func TestReplay(t *testing.T) {
	s := newTestStore(t)
	q := s.send(SendRequest{From: "Ann", To: []string{"Bob"}, ExpectsReply: true}).ID
	q2 := s.send(SendRequest{From: "Ann", To: []string{"Cat"}, ExpectsReply: true}).ID
	s.send(SendRequest{From: "Cat", ReplyTo: q2})
	s.Ack("Cat", []uint64{q2})
	s.Unregister("Cat", "")
	s.Close()

	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("garbage\n{\"t\":\"nonsense\"}\n{\"t\":\"msg\",\"m\":{\"id\":50,\"da")
	f.Close()

	r := newStore()
	skipped, err := r.Load(s.path)
	if err != nil || skipped != 3 {
		t.Fatal(skipped, err)
	}
	s2 := &testStore{Store: r, t: t, path: s.path}
	wantIDs(t, s2.pending("Bob", false), q)
	wantIDs(t, s2.pending("", false), q)
	wantIDs(t, s2.inbox(InboxQuery{ID: "Bob"}), q)
	if n := len(r.unreadOf("cat").has); n != 0 {
		t.Error("ack lost:", n)
	}
	if _, err := r.lookup("Cat", ""); err == nil {
		t.Error("unregistration lost")
	}
	if res := s2.send(SendRequest{From: "Ann", To: []string{"Bob"}}); res.ID != 4 {
		t.Error("next ID", res.ID)
	}
	r.Close()

	// The repaired file keeps the event written after the torn line.
	r = newStore()
	if skipped, err = r.Load(s.path); err != nil || skipped != 3 || r.byID[4] == nil {
		t.Fatal(skipped, err)
	}
	r.Close()
}

func TestFailedWriteChangesNothing(t *testing.T) {
	s := newTestStore(t)
	s.log.Close() // every further write fails
	_, err := s.try(SendRequest{From: "Ann", To: []string{"Bob"}})
	wantErr(t, err, "cannot write the event log")
	if len(s.msgs) != 0 || s.nextID != 1 {
		t.Error("state changed")
	}
}

func TestReplayIsFast(t *testing.T) {
	if raceEnabled {
		t.Skip("timing is meaningless under the race detector")
	}
	path := filepath.Join(t.TempDir(), "log.jsonl")
	writeBigLog(t, path, 100_000)
	start := time.Now()
	s := newStore()
	if _, err := s.Load(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	took := time.Since(start)
	t.Logf("replayed %d messages in %s", len(s.msgs), took)
	if len(s.msgs) != 100_000 || took > 2*time.Second {
		t.Error(len(s.msgs), took)
	}
}

// writeBigLog writes n messages from A to B, every other one acknowledged.
func writeBigLog(t *testing.T, path string, n int) {
	t.Helper()
	var b strings.Builder
	for _, id := range []string{"A", "B"} {
		fmt.Fprintf(&b, `{"t":"reg","p":{"id":%q,"kind":"agent","roles":[],"registered_at":"2026-01-01T00:00:00Z"}}`+"\n", id)
	}
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, `{"t":"msg","m":{"id":%d,"ts":"2026-01-01T00:00:00.5Z","from":"A","from_kind":"agent","to":["B"],"scope":"direct","data":"a message of ordinary length, number %d","expects_reply":false}}`+"\n", i, i)
		if i%2 == 0 {
			fmt.Fprintf(&b, `{"t":"ack","id":"B","ids":[%d]}`+"\n", i)
		}
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParallelUse(t *testing.T) {
	s := newTestStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[uint64]int{}
	for range 20 {
		wg.Go(func() {
			for range 25 {
				if _, err := s.try(SendRequest{From: "Ann", To: []string{"Bob"}}); err != nil {
					t.Error(err)
				}
				res, err := s.Inbox(InboxQuery{ID: "Bob", Limit: 3})
				if err != nil {
					t.Error(err)
				}
				for _, m := range res.Messages {
					mu.Lock()
					seen[m.ID]++
					mu.Unlock()
					s.Ack("Bob", []uint64{m.ID})
				}
				s.Participants()
				s.Pending("", "", true, false)
			}
		})
	}
	wg.Wait()
	for _, id := range s.inbox(InboxQuery{ID: "Bob"}) {
		seen[id]++
	}
	if len(seen) != 500 {
		t.Error("lost messages:", 500-len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Error("delivered twice:", id)
		}
	}
}
