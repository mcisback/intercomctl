//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	dialTimeout = 3 * time.Second
	// Generous, because a daemon that is replaying a big log answers late.
	requestTimeout = 10 * time.Minute
	// The daemon pings every 15 s.
	streamIdle = 45 * time.Second
)

type client struct {
	base, target, token string // target is what error messages name
	socket              string // empty over TCP
	http                *http.Client
}

// unreachable means that no connection could be made, so nothing was sent.
type unreachable struct {
	target string
	cause  error
}

func (e *unreachable) Error() string {
	return fmt.Sprintf("cannot reach the daemon at %s: %v; start it with: intercomctl serve -d", e.target, e.cause)
}

func newHTTPClient(dial func(context.Context, string, string) (net.Conn, error)) *http.Client {
	// Without keep-alive the transport never resends a request on its own. No
	// proxy: the daemon is local.
	return &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true, DisableCompression: true}}
}

func newSocketClient(socket string) *client {
	return &client{
		base: "http://intercom", target: socket, socket: socket,
		http: newHTTPClient(func(ctx context.Context, _, _ string) (net.Conn, error) {
			if err := checkSocketPath(socket); err != nil {
				return nil, err
			}
			d := net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, "unix", socket)
		}),
	}
}

func newClient() (*client, error) {
	if u := os.Getenv("INTERCOM_URL"); u != "" {
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, fmt.Errorf("invalid INTERCOM_URL %q: use a value such as http://127.0.0.1:7700", u)
		}
		d := &net.Dialer{Timeout: dialTimeout}
		return &client{base: strings.TrimRight(u, "/"), target: u, token: os.Getenv("INTERCOM_TOKEN"), http: newHTTPClient(d.DialContext)}, nil
	}
	p, err := resolvePaths()
	if err != nil {
		return nil, err
	}
	return newSocketClient(p.socket), nil
}

func (c *client) send(ctx context.Context, method, path string, query url.Values, body []byte) (*http.Response, error) {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build the request: %w; check INTERCOM_URL", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, c.transportError(ctx, err)
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		var e errorBody
		if json.NewDecoder(res.Body).Decode(&e) != nil || e.Error == "" {
			return nil, fmt.Errorf("the server at %s answered %s; check that it is an intercomctl daemon", c.target, res.Status)
		}
		return nil, errors.New(e.Error)
	}
	return res, nil
}

func (c *client) transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return &unreachable{c.target, err}
	}
	return fmt.Errorf("lost the connection to the daemon at %s: %v; check it with 'intercomctl status' and look at the history before you send again", c.target, err)
}

// do performs one request and returns the response body.
func (c *client) do(ctx context.Context, method, path string, query url.Values, body any) ([]byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = marshal(body); err != nil {
			return nil, err
		}
		if len(payload) > maxBody {
			return nil, errors.New(msgBodyTooLarge)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	res, err := c.send(ctx, method, path, query, payload)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, c.transportError(ctx, err)
	}
	return bytes.TrimSpace(b), nil
}

// call is do with the response decoded into out.
func (c *client) call(ctx context.Context, method, path string, query url.Values, body, out any) ([]byte, error) {
	b, err := c.do(ctx, method, path, query, body)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return nil, fmt.Errorf("unreadable answer from %s: %v; check that the daemon and this binary are the same version", c.target, err)
	}
	return b, nil
}

func (c *client) status(ctx context.Context) (Status, error) {
	var st Status
	_, err := c.call(ctx, http.MethodGet, "/v1/status", nil, nil, &st)
	return st, err
}

// stream reads server-sent events until the connection ends. It always returns an error.
func (c *client) stream(ctx context.Context, query url.Values, connected func(), handle func(name string, data []byte) error) error {
	inner, cancel := context.WithCancel(ctx)
	defer cancel()
	res, err := c.send(inner, http.MethodGet, "/v1/stream", query, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	connected()
	idle := time.AfterFunc(streamIdle, cancel)
	defer idle.Stop()

	r := bufio.NewReader(res.Body)
	name := ""
	var data []byte
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("the stream ended: %w", err)
		}
		idle.Reset(streamIdle)
		line = bytes.TrimRight(line, "\r\n")
		switch {
		case len(line) == 0:
			if data != nil {
				if err := handle(name, data); err != nil {
					return err
				}
			}
			name, data = "", nil
		case bytes.HasPrefix(line, []byte("event: ")):
			name = string(line[len("event: "):])
		case bytes.HasPrefix(line, []byte("data: ")):
			data = append(data, line[len("data: "):]...)
		}
	}
}
