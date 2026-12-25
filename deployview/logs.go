package deployview

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// maxLines bounds the log lines kept while following; the oldest go first.
const maxLines = 5000

// logs shows the app's output and reads it only while it is on screen.
type logs struct{ *view }

// lines are the ones kept, first being the number of the oldest, so that a line keeps its identity as older ones go.
type lines struct {
	first int
	all   []deployer.LogLine
	// several says that they come from more than one instance, which is when its name is worth the room.
	several bool
}

// tail carries lines from the goroutine reading them to the engine, many at a time: a busy app prints faster than a screen can follow.
type tail struct {
	mu      sync.Mutex
	pending []deployer.LogLine
	posted  bool
	hidden  *redact.Redactor
}

// add keeps line for the next take, and reports whether the caller has to ask for one.
func (t *tail) add(line deployer.LogLine) bool {
	line.Instance, line.Text = printable.Text(line.Instance, ""), printable.LogLine(t.hidden.String(line.Text))
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = append(t.pending, line)
	if n := len(t.pending); n > 2*maxLines {
		t.pending = slices.Clone(t.pending[n-maxLines:])
	}
	ask := !t.posted
	t.posted = true
	return ask
}

func (t *tail) take() []deployer.LogLine {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.pending
	t.pending, t.posted = nil, false
	return out
}

func (l lines) with(more []deployer.LogLine) lines {
	all := append(l.all, more...)
	if drop := len(all) - maxLines; drop > 0 {
		all = slices.Clone(all[drop:])
		l.first += drop
	}
	l.all = all
	l.several = l.several || slices.ContainsFunc(more, func(m deployer.LogLine) bool { return m.Instance != all[0].Instance })
	return l
}

// Render implements core.Node.
func (l logs) Render(cx *core.Scope) core.Node {
	follow := core.NewSignal(cx, true)
	since := core.NewSignal(cx, time.Hour)
	restart := core.NewSignal(cx, 0)
	kept := core.NewSignalFunc(cx, lines{}, nil)
	reading := core.NewSignal(cx, true)
	broke := core.NewSignal(cx, "")
	state := core.NewMemo(cx, func() string { s, _ := l.m.status.Get(); return s.Release + " " + string(s.State) })
	before := "" // the state when the stream was started

	// Each run of the effect cancels the stream of the one before, and leaving the logs cancels the last.
	cx.Effect(func() {
		opts := deployer.LogOptions{Follow: follow.Get()}
		if d := since.Get(); d > 0 {
			opts.Since = cx.WallTime().Add(-d)
		}
		restart.Get()
		before = state.GetUntracked()
		kept.Set(lines{})
		broke.Set("")
		reading.Set(true)
		l.read(cx, cx.Context(), opts, func(more []deployer.LogLine) {
			kept.Update(func(k lines) lines { return k.with(more) })
		}, func(err error) {
			broke.Set(l.m.errorText(err))
			reading.Set(false)
		})
	})
	// A stream ends without an error when nothing runs. What is deployed later is followed too.
	cx.Effect(func() {
		if now := state.Get(); follow.Get() && !reading.Get() && broke.Get() == "" && now != before {
			restart.Update(func(n int) int { return n + 1 })
		}
	})

	at := func(i int) deployer.LogLine {
		if all := kept.Get().all; i < len(all) {
			return all[i]
		}
		return deployer.LogLine{}
	}
	return core.View{Style: ui.FillRest, Children: []core.Node{
		row(10, core.Symmetric(10, gutter),
			ui.Select[time.Duration]{Label: l.msgs.Since(), TestID: "since", Style: core.Style{Width: core.Pt(150)}, Value: since.Get, OnChange: since.Set, Options: []ui.Option[time.Duration]{
				{Value: 15 * time.Minute, Label: l.msgs.Since15m()},
				{Value: time.Hour, Label: l.msgs.Since1h()},
				{Value: 24 * time.Hour, Label: l.msgs.Since24h()},
				{Value: 0, Label: l.msgs.SinceAll()},
			}},
			ui.Switch{Checked: follow.Get, OnChange: follow.Set, Label: l.msgs.Follow(), Size: ui.SizeSmall, TestID: "follow"},
			core.Text{Content: l.msgs.Follow(), Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorText}},
			core.View{Style: core.Style{FlexGrow: 1}},
			copyButton{l.view, l.msgs.CopyLogs(), func() string { return kept.GetUntracked().text() }},
			ui.IconButton{Icon: lucide.RotateCw, Label: l.msgs.Reload(), OnPress: func() { restart.Update(func(n int) int { return n + 1 }) }, TestID: "reload-logs"},
		),
		core.Show{
			When: func() bool { return broke.Get() != "" },
			Then: func(*core.Scope) core.Node {
				return core.View{Style: core.Style{Padding: core.Edges{Left: gutter, Right: gutter, Bottom: 10}}, Children: []core.Node{l.banner(bad, l.msgs.LogsFailed(), broke.Get())}}
			},
		},
		core.List{TestID: "logs", Style: ui.FillRest.Merge(core.Style{Padding: core.Edges{Left: gutter, Right: gutter, Bottom: 12}}), Alignment: core.ListAlignEnd, EstimatedSize: 18,
			Count: func() int { return len(kept.Get().all) },
			Key:   func(i int) any { return kept.Get().first + i },
			Empty: core.Dynamic(func(*core.Scope) core.Node {
				if reading.Get() {
					return l.note(l.msgs.WaitingForLogs())
				}
				return l.note(l.msgs.NoLogs())
			}),
			Row: func(_ *core.Scope, r core.ListRow) core.Node {
				return core.View{Style: core.Style{Direction: core.Row, Gap: 10, Padding: core.Symmetric(1, 0)}, Children: []core.Node{
					core.Text{ContentFunc: func() string { return clock(at(r.Index()).Time) }, Style: ui.TypeCode.Merge(core.Style{FlexShrink: core.NoShrink, Color: core.ColorTextMuted})},
					core.Show{
						When: func() bool { return kept.Get().several },
						Then: func(*core.Scope) core.Node {
							return core.Text{ContentFunc: func() string { return at(r.Index()).Instance }, MaxLines: 1, EllipsizeMode: core.EllipsizeMiddle, Style: ui.TypeCode.Merge(core.Style{Width: core.Pt(130), FlexShrink: core.NoShrink, Color: core.ColorTextMuted})}
						},
					},
					core.Text{ContentFunc: func() string { return at(r.Index()).Text }, Style: ui.TypeCode.Merge(core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Color: core.ColorText}), Selectable: core.SelectableOn},
				}}
			}},
	}}
}

// text is every line kept, as copied.
func (l lines) text() string {
	var b strings.Builder
	for _, line := range l.all {
		if !line.Time.IsZero() {
			b.WriteString(line.Time.Format(time.RFC3339))
			b.WriteByte(' ')
		}
		b.WriteString(line.Instance)
		b.WriteByte(' ')
		b.WriteString(line.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// read streams the app's log lines until ctx ends, and calls more and ended on the engine. What arrives after ctx ended belongs to a stream nobody looks at any more and is dropped.
func (v *view) read(cx *core.Scope, ctx context.Context, opts deployer.LogOptions, more func([]deployer.LogLine), ended func(error)) {
	post := func(fn func()) {
		cx.Post(func() {
			if ctx.Err() == nil {
				fn()
			}
		})
	}
	m := v.m
	go func() {
		t := tail{hidden: m.hidden}
		var failed error
		for line, err := range m.target.Logs(ctx, m.app.Name, opts) {
			if err != nil {
				failed = err
				break
			}
			if t.add(line) {
				post(func() { more(t.take()) })
			}
		}
		post(func() { ended(failed) })
	}()
}
