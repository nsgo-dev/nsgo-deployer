package railway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// endpoint is Railway's public GraphQL API, for HTTP and, with the graphql-transport-ws protocol, WebSocket. Sources: docs.railway.com/integrations/api and connect_websocket in the CLI's src/subscription.rs.
const endpoint = "https://backboard.railway.com/graphql/v2"

const (
	requestTimeout = 90 * time.Second // the CLI's DEFAULT_HTTP_TIMEOUT_SECS
	readAttempts   = 4
	// maxRateWait is the longest pause, in client.unit, taken inside one call. A Free plan's window is an hour, and nobody expects Plan to sit that long.
	maxRateWait  = 30
	maxBody      = 32 << 20
	maxWSMessage = 16 << 20
	pingEvery    = 30 // in client.unit
)

// client sends the operations in api.go. It is a value: withSecrets returns a copy that also hides more values.
type client struct {
	http   *http.Client
	header http.Header
	source func(context.Context) (deployer.Secret, error) // Config.TokenSource
	unit   time.Duration                                  // one second, shorter in tests
	hidden []string                                       // the token, and values that must not leave the package
	red    *redact.Redactor
}

func newClient(cfg Config, token string) client {
	h := http.Header{"User-Agent": {"nsgo-deployer"}}
	// The two token kinds use different headers. Source: docs.railway.com/integrations/api#choosing-a-token-type and new_authorized in the CLI's src/client.rs.
	switch {
	case cfg.TokenSource != nil: // sign adds it to each request
	case cfg.ProjectToken:
		h.Set("Project-Access-Token", token)
	default:
		h.Set("Authorization", "Bearer "+token)
	}
	return client{
		http: &http.Client{
			Transport: cfg.Transport,
			// Go forwards custom headers such as Project-Access-Token to any host it is redirected to, and this API never redirects.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		header: h,
		source: cfg.TokenSource,
		unit:   time.Second,
		hidden: []string{token},
		red:    redact.New(token),
	}
}

// sign returns the header of one request, and c hiding the token in it.
func (c client) sign(ctx context.Context) (http.Header, client, error) {
	h := c.header.Clone()
	if c.source == nil {
		return h, c, nil
	}
	secret, err := c.source(ctx)
	if err != nil {
		return nil, c, err
	}
	token, _ := secret.Reveal()
	if token == "" {
		return nil, c, errors.New("the token source gave no token")
	}
	h.Set("Authorization", "Bearer "+token)
	return h, c.withSecrets([]string{token}), nil
}

// withSecrets hides values, on top of those already hidden, in every error and message made from now on. Railway's own error text can repeat what it was sent.
func (c client) withSecrets(values []string) client {
	c.hidden = slices.Concat(c.hidden, values)
	c.red = redact.New(c.hidden...)
	return c
}

// clean removes secrets from an error made of text that came from outside. The original is dropped with them, so that unwrapping cannot bring them back.
func (c client) clean(err error) error {
	if text := c.red.String(err.Error()); text != err.Error() {
		return errors.New(text)
	}
	return err
}

// apiError is an answer from Railway saying no. Its text is already redacted.
type apiError struct{ msg string }

func (e *apiError) Error() string { return e.msg }

// denied reports a refusal of access. Railway sends it as HTTP 200 with the message "Not Authorized". Source: docs.railway.com/integrations/api#errors.
func (e *apiError) denied() bool { return strings.Contains(strings.ToLower(e.msg), "not authorized") }

func isDenied(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.denied()
}

// rateError is a 429. Railway did not run the request.
type rateError struct{ after time.Duration }

func (e *rateError) Error() string {
	if e.after > 0 {
		return fmt.Sprintf("Railway's request limit is used up; try again in %s", e.after)
	}
	return "Railway's request limit is used up; try again later"
}

// lostError means the request may or may not have run.
type lostError struct{ err error }

func (e *lostError) Error() string { return "no answer from Railway: " + e.err.Error() }
func (e *lostError) Unwrap() error { return e.err }

// operation is one GraphQL document. Writes are never repeated by the client, because a lost answer does not say whether the write ran.
type operation struct {
	name  string
	query string
	write bool
}

func (c client) do(ctx context.Context, op operation, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"operationName": op.name, "query": op.query, "variables": vars})
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := range readAttempts {
		if attempt > 0 {
			delay := c.unit << (attempt - 1)
			if r, ok := errors.AsType[*rateError](lastErr); ok && r.after > 0 {
				if r.after > maxRateWait*c.unit {
					break
				}
				delay = r.after
			}
			if err := sleep(ctx, delay); err != nil {
				return err
			}
		}
		lastErr = c.once(ctx, body, out)
		_, limited := errors.AsType[*rateError](lastErr)
		_, lost := errors.AsType[*lostError](lastErr)
		if !limited && (!lost || op.write) || ctx.Err() != nil {
			break
		}
	}
	if lastErr != nil {
		return fmt.Errorf("railway %s: %w", op.name, lastErr)
	}
	return nil
}

func (c client) once(ctx context.Context, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	header, c, err := c.sign(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = header
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return &lostError{c.clean(err)}
	}
	defer resp.Body.Close()
	// Source: docs.railway.com/integrations/api#rate-limits. The CLI reads Retry-After as whole seconds (parse_graphql_response).
	if resp.StatusCode == http.StatusTooManyRequests {
		seconds, _ := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After")))
		return &rateError{time.Duration(seconds) * c.unit}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return &lostError{c.clean(err)}
	}
	if resp.StatusCode >= 500 {
		return &lostError{fmt.Errorf("HTTP %d", resp.StatusCode)}
	}
	var answer gqlResponse
	if err := json.Unmarshal(data, &answer); err != nil {
		return &apiError{fmt.Sprintf("HTTP %d with a body that is not GraphQL", resp.StatusCode)}
	}
	return answer.decode(c.red, out)
}

type gqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []gqlError      `json:"errors"`
}

type gqlError struct {
	Message    string `json:"message"`
	Extensions struct {
		TraceID string `json:"traceId"`
	} `json:"extensions"`
}

func (r gqlResponse) decode(red *redact.Redactor, out any) error {
	if len(r.Errors) > 0 {
		msgs := make([]string, len(r.Errors))
		for i, e := range r.Errors {
			msgs[i] = red.String(e.Message)
			if e.Extensions.TraceID != "" {
				msgs[i] += " (trace " + e.Extensions.TraceID + ")"
			}
		}
		return &apiError{strings.Join(msgs, "; ")}
	}
	if len(r.Data) == 0 || string(r.Data) == "null" {
		return &apiError{"an answer without data"}
	}
	if err := json.Unmarshal(r.Data, out); err != nil {
		// Only the place is named: the decoder's own message can quote the value it did not expect.
		msg := "an answer in an unexpected form"
		if e, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			msg += " at " + e.Field
		}
		return &apiError{msg}
	}
	return nil
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// backoff is the pause before try n, counted from 0: 1, 2, 4 and so on up to limit, in client.unit.
func (c client) backoff(n, limit int) time.Duration {
	return time.Duration(min(1<<min(n, 10), limit)) * c.unit
}

// wsMessage is one graphql-transport-ws frame. Source: the protocol at github.com/enisdenjo/graphql-ws/blob/master/PROTOCOL.md, which the CLI asks for by name.
type wsMessage struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// errStreamEnded means the connection worked and then closed or went quiet.
var errStreamEnded = errors.New("the Railway stream ended")

// subscribe runs subscriptions on one connection and calls each with its payload, until ctx ends or one returns false or an error. A nil error means a handler asked to stop. ready, if set, is called once the subscriptions are sent.
func (c client) subscribe(ctx context.Context, subs []subscription, ready func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	header, c, err := c.sign(ctx)
	if err != nil {
		return err
	}
	dialCtx, dialDone := context.WithTimeout(ctx, 30*time.Second)
	conn, resp, err := websocket.Dial(dialCtx, "wss"+strings.TrimPrefix(endpoint, "https"), &websocket.DialOptions{
		HTTPClient:   c.http,
		HTTPHeader:   header, // the CLI authenticates on the upgrade request, not in connection_init
		Subprotocols: []string{"graphql-transport-ws"},
	})
	dialDone()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
			return &rateError{}
		}
		return &lostError{c.clean(err)}
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxWSMessage)

	if err := wsjson.Write(ctx, conn, wsMessage{Type: "connection_init"}); err != nil {
		return &lostError{c.clean(err)}
	}
	go c.keepAlive(ctx, cancel, conn)
	for {
		var m wsMessage
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			if ctx.Err() != nil {
				return &lostError{errStreamEnded} // the caller knows whether it was the one to stop
			}
			// A close reason is Railway's text, so it is redacted like any other.
			return &lostError{fmt.Errorf("%w: %w", errStreamEnded, c.clean(err))}
		}
		switch m.Type {
		case "connection_ack":
			for i, s := range subs {
				payload, err := json.Marshal(map[string]any{"operationName": s.op.name, "query": s.op.query, "variables": s.vars})
				if err != nil {
					return err
				}
				if err := wsjson.Write(ctx, conn, wsMessage{ID: strconv.Itoa(i), Type: "subscribe", Payload: payload}); err != nil {
					return &lostError{c.clean(err)}
				}
			}
			if ready != nil {
				ready()
				ready = nil
			}
		case "ping": // a protocol message, separate from WebSocket pings, that must be answered
			if err := wsjson.Write(ctx, conn, wsMessage{Type: "pong"}); err != nil {
				return &lostError{c.clean(err)}
			}
		case "next":
			i, err := strconv.Atoi(m.ID)
			if err != nil || i < 0 || i >= len(subs) {
				continue
			}
			var answer gqlResponse
			if err := json.Unmarshal(m.Payload, &answer); err != nil {
				return &apiError{"a subscription message in an unexpected form"}
			}
			more, err := subs[i].next(func(out any) error { return answer.decode(c.red, out) })
			if err != nil || !more {
				return err
			}
		case "error":
			var errs []gqlError
			_ = json.Unmarshal(m.Payload, &errs) // an unreadable payload still ends the stream, below
			if len(errs) == 0 {
				errs = []gqlError{{Message: "the subscription failed"}}
			}
			return gqlResponse{Errors: errs}.decode(c.red, nil)
		case "complete":
			return &lostError{errStreamEnded}
		}
	}
}

// keepAlive ends a connection whose other side is gone without saying so, which would otherwise look like a quiet app forever.
func (c client) keepAlive(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn) {
	for sleep(ctx, pingEvery*c.unit) == nil {
		pingCtx, done := context.WithTimeout(ctx, 10*time.Second)
		err := conn.Ping(pingCtx)
		done()
		if err != nil {
			cancel()
			return
		}
	}
}

type subscription struct {
	op   operation
	vars map[string]any
	// next handles one message; false ends the connection without an error.
	next func(decode func(out any) error) (more bool, err error)
}
