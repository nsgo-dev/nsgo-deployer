package railway

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
)

const (
	maxLogLines  = 5000 // the most Railway returns for one request
	streamedTail = 500  // the CLI's limit for a log subscription
	logTries     = 10   // connections in a row that may fail
)

// Logs yields the newest deployment's lines, at most 5000 of them from before the call. With Follow it reconnects when the connection drops, moves on when a newer deployment takes over, and ends when the app stops running.
func (t *Target) Logs(ctx context.Context, app string, opts deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		err := t.logs(ctx, app, opts, func(l deployer.LogLine) bool { return yield(l, nil) })
		if err != nil && !errors.Is(err, errEnough) {
			yield(deployer.LogLine{}, err)
		}
	}
}

// errEnough means the caller stopped reading.
var errEnough = errors.New("enough log lines")

func (t *Target) logs(ctx context.Context, app string, opts deployer.LogOptions, yield func(deployer.LogLine) bool) error {
	for previous := ""; ; {
		// Read again for each deployment: it may run with new secrets, which have to be hidden too.
		l, err := t.load(ctx, app, 20)
		if err != nil {
			return err
		}
		if _, err := l.owner(t.cfg.Adopt); err != nil {
			return err
		}
		if l.svc == nil {
			return nil
		}
		c, err := t.guarded(ctx, l)
		if err != nil {
			return err
		}
		d := l.state.latest()
		if d.ID == "" || d.ID == previous {
			return nil // nothing runs any more
		}
		out := func(lines []logEntry) error {
			slices.SortStableFunc(lines, func(a, b logEntry) int { return a.Timestamp.Compare(b.Timestamp) })
			for _, line := range lines {
				if line.Timestamp.Before(opts.Since) {
					continue
				}
				if !yield(deployer.LogLine{Time: line.Timestamp, Instance: line.instance(), Text: c.red.String(strings.TrimRight(line.Message, "\r\n"))}) {
					return errEnough
				}
			}
			return nil
		}
		if !opts.Follow || d.over() {
			lines, err := readLogs(ctx, c, d.ID, opts.Since)
			if err != nil {
				return err
			}
			return out(lines)
		}
		if err := t.followLogs(ctx, c, l.env, d.ID, opts.Since, out); err != nil {
			return err
		}
		previous = d.ID
	}
}

func readLogs(ctx context.Context, c client, id string, since time.Time) ([]logEntry, error) {
	var out struct {
		Lines []logEntry `json:"deploymentLogs"`
	}
	vars := map[string]any{"id": id, "limit": maxLogLines}
	if !since.IsZero() {
		vars["since"] = since
	}
	err := c.do(ctx, opLogs, vars, &out)
	return out.Lines, err
}

// over reports a deployment that will print nothing more. One that is being removed still may.
func (d deployment) over() bool { return d.ended() && d.Status != "REMOVING" }

// followLogs sends the lines of one deployment to out until that deployment is over.
//
// Lines come from two places, a query for what was printed before and a subscription for what comes next. The subscription starts first, so that nothing falls between them, and lines seen twice are dropped.
func (t *Target) followLogs(ctx context.Context, c client, env, id string, since time.Time, out func([]logEntry) error) error {
	seen := newSeen()
	for failures := 0; ; {
		got, started := false, time.Now()
		take := func(lines []logEntry) error {
			var fresh []logEntry
			for _, line := range lines {
				if seen.add(line) {
					fresh = append(fresh, line)
				}
				if line.Timestamp.After(since) {
					since = line.Timestamp
				}
			}
			got = got || len(fresh) > 0
			return out(fresh)
		}
		over, err := t.streamLogs(ctx, c, env, id, since, take)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if over || errors.Is(err, errEnough) {
			return err
		}
		if e, refused := errors.AsType[*apiError](err); refused && e.denied() {
			return err
		}
		if got || time.Since(started) > pingEvery*c.unit {
			failures = 0
		}
		if failures++; failures > logTries {
			return err
		}
		if err := sleep(ctx, c.backoff(failures-1, 30)); err != nil {
			return err
		}
	}
}

// streamLogs runs one connection. over means the deployment prints nothing more and take has all its lines.
func (t *Target) streamLogs(ctx context.Context, c client, env, id string, since time.Time, take func([]logEntry) error) (over bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := make(chan []logEntry)
	ready := make(chan struct{})
	ended := make(chan error, 1)
	subs := []subscription{
		{op: opWatchLogs, vars: map[string]any{"id": id, "limit": streamedTail}, next: func(decode func(any) error) (bool, error) {
			var out struct {
				Lines []logEntry `json:"deploymentLogs"`
			}
			if err := decode(&out); err != nil {
				return false, err
			}
			select {
			case lines <- out.Lines:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}},
		{op: opWatchDeployment, vars: map[string]any{"id": id}, next: func(decode func(any) error) (bool, error) {
			var out struct {
				Deployment deployment `json:"deployment"`
			}
			if err := decode(&out); err != nil {
				return false, err
			}
			return !out.Deployment.over(), nil
		}},
	}
	go func() { ended <- c.subscribe(ctx, subs, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-ended:
		return false, err
	}
	// It may have ended while nobody was connected, and whether the subscription tells is not documented.
	d, err := t.deployment(ctx, c, env, id)
	if err != nil {
		return false, err
	}
	backlog, err := readLogs(ctx, c, id, since)
	if err != nil {
		return false, err
	}
	if err := take(backlog); err != nil || d.over() {
		return d.over(), err
	}
	// The protocol does not confirm a subscription, so a line can be printed after that query and before Railway has started to listen. One more look finds it.
	once := time.After(5 * c.unit)
	for {
		select {
		case <-once:
			missed, err := readLogs(ctx, c, id, since)
			if err != nil {
				return false, err
			}
			if err := take(missed); err != nil {
				return false, err
			}
		case batch := <-lines:
			if err := take(batch); err != nil {
				return false, err
			}
		case err := <-ended:
			if err != nil {
				return false, err
			}
			// Its last lines may have come after the news of its end.
			rest, err := readLogs(ctx, c, id, since)
			if err != nil {
				return false, err
			}
			return true, take(rest)
		}
	}
}

// seenLines remembers the newest lines, to recognise the ones that arrive twice.
type seenLines struct {
	has   map[logKey]bool
	order []logKey
	head  int
}

type logKey struct {
	at       time.Time
	instance string
	text     string
}

func newSeen() *seenLines { return &seenLines{has: map[logKey]bool{}} }

// add reports whether line is new. It keeps two full answers' worth of lines.
func (s *seenLines) add(line logEntry) bool {
	k := logKey{line.Timestamp.UTC(), line.instance(), line.Message}
	if s.has[k] {
		return false
	}
	s.has[k] = true
	const maxSeen = 2 * maxLogLines
	if len(s.order) < maxSeen {
		s.order = append(s.order, k)
	} else {
		delete(s.has, s.order[s.head])
		s.order[s.head] = k
		s.head = (s.head + 1) % maxSeen
	}
	return true
}
