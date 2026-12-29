//go:build unix

package main

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	fiberrecover "github.com/gofiber/fiber/v3/middleware/recover"
)

const heartbeat = 15 * time.Second

// server is what the handlers of both listeners share.
type server struct {
	store    *Store
	info     Status
	ready    chan struct{} // closed when the log has been replayed
	down     chan struct{} // closed when shutdown starts
	downOnce sync.Once
}

func newServer(info Status) *server {
	return &server{store: newStore(), info: info, ready: make(chan struct{}), down: make(chan struct{})}
}

func (s *server) stop() { s.downOnce.Do(func() { close(s.down) }) }

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// newApp builds one listener's app. A non-empty token is required on every request.
func (s *server) newApp(token string) *fiber.App {
	app := fiber.New(fiber.Config{
		// Stored data must never alias Fiber's reused request buffers.
		Immutable:    true,
		BodyLimit:    maxBody,
		ErrorHandler: errorHandler,
	})
	app.Use(fiberrecover.New())
	if token != "" {
		app.Use(requireToken(token))
	}
	s.routes(app)
	return app
}

func errorHandler(c fiber.Ctx, err error) error {
	status, msg := fiber.StatusInternalServerError, "internal error: "+err.Error()+"; see the daemon log"
	var ae *apiError
	var fe *fiber.Error
	switch {
	case errors.As(err, &ae):
		status, msg = ae.status, ae.msg
	case errors.As(err, &fe):
		status, msg = fe.Code, fe.Message+"; see 'intercomctl help api' for the valid requests"
		if fe.Code == fiber.StatusRequestEntityTooLarge {
			msg = msgBodyTooLarge
		}
	default:
		fmt.Fprintln(os.Stderr, "internal error:", err) // includes recovered panics, without a trace
	}
	return reply(c.Status(status), errorBody{msg})
}

func reply(c fiber.Ctx, v any) error {
	body, err := marshal(v)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	return c.Send(body)
}

func requireToken(token string) fiber.Handler {
	want := sha256.Sum256([]byte(token))
	return func(c fiber.Ctx) error {
		got, ok := strings.CutPrefix(c.Get(fiber.HeaderAuthorization), "Bearer ")
		if !ok {
			got = c.Query("token")
		}
		sum := sha256.Sum256([]byte(got))
		if subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			return errf(401, "missing or wrong token; set INTERCOM_TOKEN to the daemon's token (the 'token' file in its directory)")
		}
		return c.Next()
	}
}

func decode(c fiber.Ctx, v any) error {
	if err := json.Unmarshal(c.Body(), v); err != nil {
		return errf(400, "the request body is not valid JSON: %v; see 'intercomctl help api'", err)
	}
	return nil
}

func queryUint(c fiber.Ctx, name string) (uint64, error) {
	v := c.Query(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, errf(400, "invalid %s %q: use a whole number", name, v)
	}
	return n, nil
}

// param copies a query value, because the store keeps what it is given.
func param(c fiber.Ctx, name string) string { return strings.Clone(c.Query(name)) }

func queryBool(c fiber.Ctx, name string) bool {
	v := c.Query(name)
	return v == "true" || v == "1"
}

func (s *server) status() Status {
	st := s.info
	if isClosed(s.ready) {
		st.Ready = true
		st.Participants, st.Messages = s.store.Counts()
	}
	return st
}

func (s *server) routes(app *fiber.App) {
	app.Get("/v1/status", func(c fiber.Ctx) error { return reply(c, s.status()) })

	// Everything else waits for the replay, so clients need no startup retries.
	app.Use(func(c fiber.Ctx) error {
		select {
		case <-s.ready:
		case <-s.down:
			if !isClosed(s.ready) {
				return errf(503, "the daemon is shutting down; start it again with: intercomctl serve -d")
			}
		}
		return c.Next()
	})

	app.Get("/v1/participants", func(c fiber.Ctx) error { return reply(c, s.store.Participants()) })

	app.Post("/v1/participants", func(c fiber.Ctx) error {
		var req RegisterRequest
		if err := decode(c, &req); err != nil {
			return err
		}
		p, err := s.store.Register(req)
		if err != nil {
			return err
		}
		return reply(c, p)
	})

	app.Delete("/v1/participants/:id", func(c fiber.Ctx) error {
		id, err := s.store.Unregister(strings.Clone(c.Params("id")), param(c, "kind"))
		if err != nil {
			return err
		}
		return reply(c, map[string]string{"unregistered": id})
	})

	app.Post("/v1/messages", func(c fiber.Ctx) error {
		var req SendRequest
		if err := decode(c, &req); err != nil {
			return err
		}
		res, err := s.store.Send(req)
		if err != nil {
			return err
		}
		return reply(c, res)
	})

	app.Get("/v1/inbox", s.inbox)

	app.Post("/v1/ack", func(c fiber.Ctx) error {
		var req AckRequest
		if err := decode(c, &req); err != nil {
			return err
		}
		if err := s.store.Ack(req.ID, req.IDs); err != nil {
			return err
		}
		return reply(c, map[string]bool{"ok": true})
	})

	app.Get("/v1/pending", func(c fiber.Ctx) error {
		id, all := param(c, "id"), queryBool(c, "all")
		if id == "" && !all {
			return errf(400, "give id=NAME or all=true")
		}
		list, err := s.store.Pending(id, param(c, "kind"), all, queryBool(c, "sent"))
		if err != nil {
			return err
		}
		return reply(c, list)
	})

	app.Get("/v1/messages", func(c fiber.Ctx) error {
		q := HistoryQuery{Participant: param(c, "participant"), Kind: param(c, "kind"), With: param(c, "with"), Limit: 20}
		var err error
		if q.Before, err = queryUint(c, "before"); err != nil {
			return err
		}
		if q.Since, err = queryUint(c, "since"); err != nil {
			return err
		}
		limit, err := queryUint(c, "limit")
		if err != nil {
			return err
		}
		if limit > 0 {
			q.Limit = int(min(limit, 1000))
		}
		list, err := s.store.History(q)
		if err != nil {
			return err
		}
		return reply(c, list)
	})

	app.Get("/v1/stream", s.stream)

	app.Post("/v1/shutdown", func(c fiber.Ctx) error {
		// The response is still written: shutdown waits for open requests.
		defer s.stop()
		return reply(c, map[string]bool{"stopping": true})
	})
}

func (s *server) inbox(c fiber.Ctx) error {
	q := InboxQuery{ID: param(c, "id"), Kind: param(c, "kind"), From: param(c, "from"), Peek: queryBool(c, "peek")}
	if q.ID == "" {
		return errf(400, "give id=NAME")
	}
	var err error
	if q.ReplyTo, err = queryUint(c, "reply_to"); err != nil {
		return err
	}
	limit, err := queryUint(c, "limit")
	if err != nil {
		return err
	}
	q.Limit = int(min(limit, 1<<30))
	var wait time.Duration
	if v := c.Query("wait"); v != "" {
		if wait, err = parseDuration(v); err != nil {
			return errf(400, "%v", err)
		}
	}
	deadline := time.Now().Add(min(wait, maxWait))
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()

	for {
		// Checked first so that a stopping daemon leases nothing more.
		if isClosed(s.down) {
			return reply(c, []*Message{})
		}
		res, err := s.store.Inbox(q)
		if err != nil {
			return err
		}
		if len(res.Messages) > 0 || !time.Now().Before(deadline) {
			return reply(c, res.Messages)
		}
		wake := deadline
		if !res.Expiry.IsZero() && res.Expiry.Before(wake) {
			wake = res.Expiry
		}
		timer := time.NewTimer(time.Until(wake))
		select {
		case <-res.Changed:
		case <-timer.C:
		case <-beat.C:
			s.store.Touch(q.ID)
		case <-s.down:
		}
		timer.Stop()
	}
}

func (s *server) stream(c fiber.Ctx) error {
	as := param(c, "as")
	var since *uint64
	// A reconnecting client's Last-Event-ID is newer than the URL it reuses.
	text := c.Get("Last-Event-ID")
	if text == "" {
		text = c.Query("since")
	}
	if text != "" {
		n, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			return errf(400, "invalid since %q: use a message ID", text)
		}
		since = &n
	}
	backlog, cursor := s.store.StreamStart(since)
	s.store.Touch(as)

	c.Set(fiber.HeaderContentType, "text/event-stream")
	c.Set(fiber.HeaderCacheControl, "no-cache")
	// The writer runs after this handler returned, so it must not use c.
	return c.SendStreamWriter(func(w *bufio.Writer) {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintln(os.Stderr, "recovered panic in stream:", r)
			}
			s.store.Touch(as)
		}()
		fmt.Fprint(w, ": ok\n\n")
		for _, m := range backlog {
			if isClosed(s.down) || writeEvent(w, event{name: "message", message: m}) != nil {
				return
			}
		}
		backlog = nil
		beat := time.NewTicker(heartbeat)
		defer beat.Stop()
		for {
			events, next, changed := s.store.EventsAfter(cursor)
			cursor = next
			for _, ev := range events {
				if writeEvent(w, ev) != nil {
					return
				}
			}
			if w.Flush() != nil {
				return
			}
			select {
			case <-changed:
			case <-beat.C:
				s.store.Touch(as)
				if _, err := w.WriteString(": ping\n\n"); err != nil {
					return
				}
			case <-s.down:
				return
			}
		}
	})
}

func writeEvent(w *bufio.Writer, ev event) error {
	var data any
	id := ""
	switch ev.name {
	case "message":
		data, id = ev.message, fmt.Sprintf("id: %d\n", ev.message.ID)
	case "participant":
		data = participantChange{ev.change, ev.participant}
	case "ack":
		data = ev.ack
	}
	body, err := marshal(data)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\n%sdata: %s\n\n", ev.name, id, body)
	return err
}

type participantChange struct {
	Change      string          `json:"change"`
	Participant ParticipantView `json:"participant"`
}
