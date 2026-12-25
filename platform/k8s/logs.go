package k8s

import (
	"bufio"
	"context"
	"errors"
	"io"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
)

// stream is the log of one container run.
type stream struct {
	pod  string
	body io.ReadCloser
	in   *bufio.Reader
}

// open starts reading a pod's log. The API server puts a timestamp in front of each line.
func (t *Target) open(ctx context.Context, pod, container string, params map[string]string) (*stream, error) {
	req := t.core.Get().Namespace(t.namespace).Resource("pods").Name(pod).SubResource("log").Param("container", container).Param("timestamps", "true")
	for k, v := range params {
		req = req.Param(k, v)
	}
	body, err := req.Stream(ctx)
	if err != nil {
		return nil, err
	}
	return &stream{pod, body, bufio.NewReader(body)}, nil
}

func (s *stream) next() (deployer.LogLine, error) {
	raw, err := s.in.ReadString('\n')
	if raw == "" && err != nil {
		return deployer.LogLine{}, err
	}
	raw = strings.TrimRight(raw, "\r\n")
	line := deployer.LogLine{Instance: s.pod, Text: raw}
	if stamp, text, _ := strings.Cut(raw, " "); stamp != "" {
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			line.Time, line.Text = at, text
		}
	}
	return line, nil
}

func sinceParam(since time.Time) map[string]string {
	if since.IsZero() {
		return map[string]string{}
	}
	return map[string]string{"sinceTime": since.UTC().Format(time.RFC3339)}
}

// tail returns the last lines a failing container wrote, or "".
func (t *Target) tail(ctx context.Context, p *corev1.Pod) string {
	for _, c := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
		if c.Ready || c.State.Running == nil && c.State.Terminated == nil && c.LastTerminationState.Terminated == nil {
			continue
		}
		params := map[string]string{"tailLines": "20", "limitBytes": strconv.Itoa(16 << 10)}
		if c.State.Waiting != nil {
			params["previous"] = "true"
		}
		s, err := t.open(ctx, p.Name, c.Name, params)
		if err != nil {
			continue
		}
		var lines []string
		for {
			l, err := s.next()
			if err != nil {
				break
			}
			lines = append(lines, l.Text)
		}
		s.body.Close()
		if len(lines) > 0 {
			return strings.Join(lines, "\n")
		}
	}
	return ""
}

// Logs implements deployer.Target. It reads the app's container in every pod that still exists; the cluster keeps nothing of pods that are gone. Known secret values are masked, so the caller needs the right to read the Secrets the pods use.
func (t *Target) Logs(ctx context.Context, app string, opts deployer.LogOptions) iter.Seq2[deployer.LogLine, error] {
	return func(yield func(deployer.LogLine, error) bool) {
		m := &logMask{t: t, app: app, names: map[string]bool{}, red: t.redactor(nil)}
		fail := func(err error) { yield(deployer.LogLine{}, m.red.Error(err)) }
		if err := deployer.ValidateName(app); err != nil {
			fail(err)
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		d, err := t.deployment(ctx, app)
		if err != nil {
			fail(err)
			return
		}
		if d == nil {
			return
		}
		show := func(l deployer.LogLine) bool {
			l.Text = m.red.String(l.Text)
			return yield(l, nil)
		}
		if opts.Follow {
			err = t.follow(ctx, m, opts.Since, show)
		} else {
			err = t.recorded(ctx, m, d, opts.Since, show)
		}
		if err != nil && !errors.Is(err, errStopped) {
			fail(err)
		}
	}
}

// logMask hides secret values in an app's log. It keeps what it has learned, because pods of an earlier release go on writing after their Secret is gone.
type logMask struct {
	t     *Target
	app   string
	names map[string]bool // the Secrets whose values are known
	hide  []string
	red   *redact.Redactor
}

func (m *logMask) learn(ctx context.Context, d *appsv1.Deployment, all []corev1.Pod) error {
	known, err := m.t.visibleSecrets(ctx, m.app, d, all)
	if err != nil {
		return err
	}
	for _, s := range known {
		m.names[s.Name] = true
	}
	m.hide = append(m.hide, values(known)...)
	slices.Sort(m.hide)
	m.hide = slices.Compact(m.hide)
	m.red = m.t.redactor(nil, m.hide...)
	return nil
}

// covers is false for a pod that uses a Secret of ours which was cleaned up before it could be read. Such a pod is about to stop, and what to hide in its log is unknown.
func (m *logMask) covers(p *corev1.Pod) bool {
	return !slices.ContainsFunc(kube.SecretNames(p.Spec), func(name string) bool {
		return strings.HasPrefix(name, secretPrefix(m.app)) && !m.names[name]
	})
}

// errStopped means the caller asked for no more lines, so it must not be called again.
var errStopped = errors.New("stopped by the caller")

// deployment returns nil if the app is not deployed.
func (t *Target) deployment(ctx context.Context, app string) (*appsv1.Deployment, error) {
	u, err := t.get(ctx, deployments, app)
	if err != nil || u == nil {
		return nil, err
	}
	d := &appsv1.Deployment{}
	return d, decode(u, d)
}

// run finds the app's container in a pod and says how often it was restarted and whether its current run has started.
func run(p *corev1.Pod, app string) (name string, restarts int32, started bool) {
	name = shownContainer(corev1.PodTemplateSpec{ObjectMeta: p.ObjectMeta, Spec: p.Spec}, app).Name
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == name {
			return name, c.RestartCount, c.State.Waiting == nil
		}
	}
	return name, 0, false
}

// recorded yields what the pods have written so far, merged by time.
func (t *Target) recorded(ctx context.Context, m *logMask, d *appsv1.Deployment, since time.Time, yield func(deployer.LogLine) bool) error {
	all, err := t.pods(ctx, d)
	if err != nil {
		return err
	}
	if err := m.learn(ctx, d, all); err != nil {
		return err
	}
	type source struct {
		*stream
		line deployer.LogLine
	}
	var sources []*source
	defer func() {
		for _, s := range sources {
			s.body.Close()
		}
	}()
	advance := func(s *source) (bool, error) {
		for {
			line, err := s.next()
			if err == io.EOF {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			// sinceTime counts whole seconds, so lines from before since can come first.
			if s.line = line; line.Time.IsZero() || !line.Time.Before(since) {
				return true, nil
			}
		}
	}
	for i := range all {
		if !m.covers(&all[i]) {
			continue
		}
		name, restarts, started := run(&all[i], m.app)
		var runs []map[string]string
		if restarts > 0 {
			// The run before the last restart is usually the one that explains it.
			previous := sinceParam(since)
			previous["previous"] = "true"
			runs = append(runs, previous)
		}
		if started {
			runs = append(runs, sinceParam(since))
		}
		for _, params := range runs {
			s, err := t.open(ctx, all[i].Name, name, params)
			if isStatus(err, 404) || isStatus(err, 400) {
				continue // the pod or its earlier run is gone by now
			}
			if err != nil {
				return err
			}
			src := &source{stream: s}
			sources = append(sources, src)
			if more, err := advance(src); err != nil {
				return err
			} else if !more {
				src.body.Close()
				sources = sources[:len(sources)-1]
			}
		}
	}
	// Again, for a container that restarted before its log was opened.
	if err := m.learn(ctx, d, all); err != nil {
		return err
	}
	for len(sources) > 0 {
		s := slices.MinFunc(sources, func(a, b *source) int { return a.line.Time.Compare(b.line.Time) })
		if !yield(s.line) {
			return errStopped
		}
		more, err := advance(s)
		if err != nil {
			return err
		}
		if !more {
			s.body.Close()
			sources = slices.DeleteFunc(sources, func(x *source) bool { return x == s })
		}
	}
	return nil
}

// follow yields lines as they are written, from every pod that exists or appears, until ctx ends or the app is destroyed. Lines of different pods come in the order they arrive.
func (t *Target) follow(ctx context.Context, m *logMask, since time.Time, yield func(deployer.LogLine) bool) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	type item struct {
		deployer.LogLine
		first *corev1.Pod // set on the first line after a log was opened
	}
	lines := make(chan item)
	ended := make(chan types.UID)
	open := map[types.UID]bool{}
	last := map[types.UID]time.Time{} // of the lines passed on, to continue after a restart
	// While a crashed container waits for its next run, the cluster serves the log of the last one.
	opens := func(p corev1.Pod) bool {
		_, restarts, started := run(&p, m.app)
		return !open[p.UID] && (started || restarts > 0)
	}
	poll := time.NewTicker(t.poll)
	defer poll.Stop()
	for {
		d, err := t.deployment(ctx, m.app)
		if err != nil || d == nil {
			return err
		}
		all, err := t.pods(ctx, d)
		if err != nil {
			return err
		}
		// Whenever a log is opened, because the container may have started long after its pod appeared, with a Secret that was not there before.
		if slices.ContainsFunc(all, opens) {
			if err := m.learn(ctx, d, all); err != nil {
				return err
			}
		}
		for i := range all {
			p := &all[i]
			if !opens(*p) || !m.covers(p) {
				continue
			}
			name, _, _ := run(p, m.app)
			from := since
			if !last[p.UID].IsZero() {
				from = last[p.UID]
			}
			params := sinceParam(from)
			params["follow"] = "true"
			open[p.UID] = true
			wg.Go(func() {
				defer func() {
					select {
					case ended <- p.UID:
					case <-ctx.Done():
					}
				}()
				s, err := t.open(ctx, p.Name, name, params)
				if err != nil {
					return // the pod may be gone; the next look decides
				}
				defer s.body.Close()
				first := p
				for {
					l, err := s.next()
					if err != nil {
						return
					}
					// sinceTime counts whole seconds, so the start of a reopened log repeats.
					if !l.Time.IsZero() && !l.Time.After(from) {
						continue
					}
					select {
					case lines <- item{l, first}:
						first = nil
					case <-ctx.Done():
						return
					}
				}
			})
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case id := <-ended:
				delete(open, id)
			case l := <-lines:
				if l.first != nil {
					// The container may have restarted between the look at the Secrets and the opening. Once it has written something, it has read its own.
					if err := m.learn(ctx, d, []corev1.Pod{*l.first}); err != nil {
						return err
					}
				}
				for i := range all {
					if all[i].Name == l.Instance {
						last[all[i].UID] = l.Time
					}
				}
				if !yield(l.LogLine) {
					return errStopped
				}
			case <-poll.C:
				waiting = false
			}
		}
	}
}
