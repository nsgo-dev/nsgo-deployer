package fly

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/superfly/fly-go"
)

// logsURL is what fly logs uses. Fly documents it but does not officially support it for other programs. fly-go's GetAppLogs is not used because its address is a global variable that would have to be set for the whole process.
const logsURL = "https://api.fly.io/api/v1/apps/"

// logRetention is about how far back Fly's logs go. Without a start time Fly sends only the last 100 lines of the last day.
const logRetention = 7 * 24 * time.Hour

type logPage struct {
	Data []struct {
		ID         string       `json:"id"`
		Attributes fly.LogEntry `json:"attributes"`
	} `json:"data"`
	Meta struct {
		NextToken string `json:"next_token"`
	} `json:"meta"`
}

func (c *client) logs(ctx context.Context, app, instance, token string) (*logPage, error) {
	q := url.Values{"next_token": {token}}
	if instance != "" {
		q.Set("instance", instance)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, logsURL+url.PathEscape(app)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", c.tokens.BubblegumHeader())
	req.Header.Set("User-Agent", userAgent)
	page := new(logPage)
	if err := c.do(req, page); err != nil {
		return nil, fmt.Errorf("read logs of %s: %w", app, err)
	}
	return page, nil
}

func logToken(since time.Time) string { return strconv.FormatInt(since.UnixNano(), 10) }

// Logs yields the lines of all Machines of the app. It is best effort: Fly keeps logs for about a week and does not promise this endpoint to other programs. With Follow it asks again every two seconds.
func (t *Target) Logs(ctx context.Context, app string, opts deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		if err := deployer.ValidateName(app); err != nil {
			yield(deployer.LogLine{}, err)
			return
		}
		since := opts.Since
		if since.IsZero() {
			since = time.Now().Add(-logRetention)
		}
		token := logToken(since)
		var last map[string]bool
		for {
			page, err := t.c.logs(ctx, app, "", token)
			if err != nil {
				yield(deployer.LogLine{}, t.redactor().Error(err))
				return
			}
			seen, added := map[string]bool{}, false
			for _, d := range page.Data {
				if d.ID != "" {
					seen[d.ID] = true
					// Fly does not say whether a page can repeat the last line of the one before.
					if last[d.ID] {
						continue
					}
				}
				added = true
				if !yield(t.line(d.Attributes), nil) {
					return
				}
			}
			if len(seen) > 0 {
				last = seen
			}
			next := page.Meta.NextToken
			more := added && next != "" && next != token
			if next != "" {
				token = next
			}
			if more {
				continue
			}
			if !opts.Follow {
				return
			}
			if err := sleep(ctx, pollInterval); err != nil {
				yield(deployer.LogLine{}, err)
				return
			}
		}
	}
}

func (t *Target) line(e fly.LogEntry) deployer.LogLine {
	at, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
	return deployer.LogLine{Time: at, Instance: e.Instance, Text: t.redactor().String(strings.TrimRight(e.Message, "\r\n"))}
}

// tail returns the last lines of one Machine for an error message, or none if they cannot be had quickly.
func (t *Target) tail(ctx context.Context, app, instance string) (lines []string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	page, err := t.c.logs(ctx, app, instance, logToken(time.Now().Add(-10*time.Minute)))
	if err != nil {
		return nil
	}
	for _, d := range page.Data {
		lines = append(lines, "  "+strings.TrimRight(d.Attributes.Message, "\r\n"))
	}
	return lines[max(0, len(lines)-10):]
}
