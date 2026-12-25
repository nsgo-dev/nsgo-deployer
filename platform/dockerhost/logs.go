package dockerhost

import (
	"bufio"
	"context"
	"io"
	"iter"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/nsgo-dev/nsgo-deployer"
)

// followInterval is how often Follow asks for new lines.
const followInterval = time.Second

// Logs implements deployer.Target. It reads all containers of the app in order of time, and keeps about 30 MB per container. Lines of a container are gone once a newer release has replaced it.
//
// Follow asks again every second. That also picks up the containers of a later deploy, where a stream would end with the old ones. It ends when ctx does or when the app is destroyed.
func (t *Target) Logs(ctx context.Context, name string, opts deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		fail := func(err error) { yield(deployer.LogLine{}, err) }
		if err := deployer.ValidateName(name); err != nil {
			fail(err)
			return
		}
		h, err := t.connect(ctx)
		if err != nil {
			fail(err)
			return
		}
		defer h.close()
		next := map[string]time.Time{} // by container ID
		for {
			replicas, err := h.replicas(ctx, name)
			if err != nil {
				fail(h.red.Error(err))
				return
			}
			more, err := h.merge(ctx, replicas, next, opts.Since, yield)
			if err != nil {
				fail(h.red.Error(err))
				return
			}
			if !more || !opts.Follow || len(replicas) == 0 {
				return
			}
			if err := sleep(ctx, followInterval); err != nil {
				fail(err)
				return
			}
		}
	}
}

// replicas returns the containers of an app without looking at anything else.
func (h *host) replicas(ctx context.Context, app string) ([]replica, error) {
	list, err := h.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", labelApp+"="+app)})
	if err != nil {
		return nil, err
	}
	var out []replica
	for _, c := range list.Items {
		res, err := h.docker.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		r, err := h.replica(strings.TrimPrefix(res.Container.Name, "/"), res.Container)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// merge yields the lines of all containers, oldest first, and moves next past them. It returns false if the reader has had enough.
func (h *host) merge(ctx context.Context, replicas []replica, next map[string]time.Time, since time.Time, yield func(deployer.LogLine, error) bool) (bool, error) {
	type source struct {
		id   string
		pull func() (deployer.LogLine, error, bool)
		head deployer.LogLine
	}
	var sources []*source
	advance := func(s *source) (bool, error) {
		line, err, ok := s.pull()
		s.head = line
		return ok, err
	}
	for _, r := range replicas {
		from, seen := next[r.id]
		if !seen {
			from = since
		}
		pull, stop := iter.Pull2(h.lines(ctx, r, from))
		defer stop()
		s := &source{id: r.id, pull: pull}
		if ok, err := advance(s); err != nil {
			return false, err
		} else if ok {
			sources = append(sources, s)
		}
	}
	for len(sources) > 0 {
		first := 0
		for i, s := range sources {
			if s.head.Time.Before(sources[first].head.Time) {
				first = i
			}
		}
		s := sources[first]
		next[s.id] = s.head.Time.Add(1) // since includes the moment itself
		s.head.Text = h.red.String(s.head.Text)
		if !yield(s.head, nil) {
			return false, nil
		}
		if ok, err := advance(s); err != nil {
			return false, err
		} else if !ok {
			sources = append(sources[:first], sources[first+1:]...)
		}
	}
	return true, nil
}

// lines yields what one container has printed since from.
func (h *host) lines(ctx context.Context, r replica, from time.Time) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		opts := client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true}
		if !from.IsZero() {
			opts.Since = from.UTC().Format("2006-01-02T15:04:05.000000000Z")
		}
		res, err := h.docker.ContainerLogs(ctx, r.id, opts)
		if errdefs.IsNotFound(err) {
			return
		} else if err != nil {
			yield(deployer.LogLine{}, err)
			return
		}
		defer res.Close()
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() {
			_, err := stdcopy.StdCopy(pw, pw, res)
			pw.CloseWithError(err)
		}()
		for in := bufio.NewReader(pr); ; {
			text, err := in.ReadString('\n')
			if text != "" {
				stamp, rest, _ := strings.Cut(strings.TrimRight(text, "\r\n"), " ")
				at, _ := time.Parse(time.RFC3339Nano, stamp)
				if !yield(deployer.LogLine{Time: at, Instance: r.name, Text: rest}, nil) {
					return
				}
			}
			if err == io.EOF {
				return
			} else if err != nil {
				yield(deployer.LogLine{}, err)
				return
			}
		}
	}
}
