package deployview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// review shows a plan from the moment it is asked for until its outcome is read.
func (v *view) review(r *review) core.Node {
	return core.View{Style: ui.FillRest, TestID: "review", Children: []core.Node{
		core.Dynamic(func(*core.Scope) core.Node {
			body := v.phase(r, r.phase.Get())
			return core.Scroll{Style: ui.FillRest, Children: []core.Node{
				core.View{Style: core.Style{Padding: core.Edges{Top: 4, Bottom: 20, Left: gutter, Right: gutter}, Gap: 14}, Children: append([]core.Node{v.title(r)}, body...)},
			}}
		}),
		core.View{Style: core.Style{Gap: 8, Padding: core.Symmetric(12, gutter), Borders: core.Edges{Top: 1}}, StyleFunc: v.hairline, Children: []core.Node{
			// The project file chose this place, so it stands beside the button that acts on it. One too long for a line stays above the button as a block and reads from the left like any other text.
			core.Show{When: func() bool { return v.m.Destination != "" && r.phase.Get() == ready && !r.made.Empty() }, Then: func(*core.Scope) core.Node {
				return core.Text{Content: printable.Text(v.m.Destination, ""), TestID: "destination", Style: ui.TypeBody.Merge(core.Style{AlignSelf: core.AlignEnd, MaxWidth: core.Pct(100), Color: core.ColorText}), Selectable: core.SelectableOn}
			}},
			row(8, core.Edges{}, v.leave(r), core.Dynamic(func(*core.Scope) core.Node {
				actions := v.actions(r, r.phase.Get())
				return core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8, FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)}, Children: actions}
			})),
		}},
	}}
}

// leave is the button out of the review, or the one that stops the apply. It stays the same button when a plan arrives, for one made anew would lose the press of a user who is just then cancelling.
func (v *view) leave(r *review) core.Node {
	return core.Show{When: func() bool { return r.phase.Get() == applying },
		Then: func(*core.Scope) core.Node {
			return ui.Button{TextFunc: func() string {
				if r.stopping.Get() {
					return v.msgs.Stopping()
				}
				return v.msgs.StopWaiting()
			}, Disabled: r.stopping.Get, Variant: ui.ButtonSecondary, OnPress: r.stop, TestID: "stop"}
		},
		Else: func(*core.Scope) core.Node {
			variant := ui.ButtonSecondary
			if r.phase.GetUntracked() == applied {
				variant = ui.ButtonPrimary
			}
			return ui.Button{TextFunc: func() string {
				if p := r.phase.Get(); p == planning || p == ready && !r.made.Empty() {
					return v.msgs.Cancel()
				}
				return v.msgs.Close()
			}, Variant: variant, OnPress: v.m.close, TestID: "leave"}
		}}
}

// title says what the plan is for. Its size tells the user how much is about to change before they read it.
func (v *view) title(r *review) core.Node {
	name, title := v.m.app.Name, ""
	switch r.kind {
	case Deploy:
		title = v.msgs.PlanDeploy(name)
		if r.adopt {
			title = v.msgs.PlanTakeOver(name)
		}
	case Rollback:
		title = v.msgs.PlanRollback(name, printable.Text(r.release.ID, ""))
	case Destroy:
		title = v.msgs.PlanDestroy(name)
	}
	children := []core.Node{core.Text{Content: title, Role: core.RoleHeader, TestID: "review-title", Style: ui.TypeTitle.Merge(core.Style{FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)})}}
	if r.made != nil && !r.made.Empty() {
		children = append(children, core.Text{Content: v.msgs.ChangeCount(len(r.made.Changes)), Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}})
	}
	return row(10, core.Edges{}, children...)
}

// phase is what a review shows in p.
func (v *view) phase(r *review, p phase) []core.Node {
	switch p {
	case planning:
		return []core.Node{v.busy(v.msgs.Planning())}
	case planFailed:
		return []core.Node{v.banner(bad, v.msgs.PlanFailed(), v.m.errorText(r.err))}
	case ready:
		return v.plan(r)
	case applying:
		return v.progress(r)
	}

	var result core.Node
	switch {
	case p == applied:
		done := v.msgs.Deployed()
		switch r.kind {
		case Rollback:
			done = v.msgs.RolledBack()
		case Destroy:
			done = v.msgs.Destroyed()
		}
		result = v.banner(good, done, "")
	case p == pending:
		// Apply puts the changes it made around the reason. The steps show them.
		reason := strings.TrimSuffix(v.m.errorText(errors.Unwrap(r.err)), ": "+deployer.ErrPending.Error())
		result = v.banner(caution, v.msgs.Pending(), reason)
	case p == stopped:
		detail := v.msgs.StoppedDetail()
		// Anything but the plain cancellation can matter, such as a server that did not confirm the stop.
		if !errors.Is(r.err, context.Canceled) {
			detail += "\n" + v.m.errorText(r.err)
		}
		result = v.banner(caution, v.msgs.Stopped(), detail)
	case errors.Is(r.err, deployer.ErrStale):
		result = v.banner(caution, v.msgs.Stale(), v.msgs.StaleDetail()+"\n"+v.m.errorText(r.err))
	case errors.Is(r.err, deployer.ErrUnhealthy):
		result = v.banner(bad, v.msgs.Unhealthy(), v.m.errorText(r.err))
	case errors.Is(r.err, deployer.ErrReleaseCommand):
		result = v.banner(bad, v.msgs.ReleaseCommandFailed(), v.m.errorText(r.err))
	default:
		result = v.banner(bad, v.msgs.ApplyFailed(), v.m.errorText(r.err))
	}
	return append([]core.Node{result}, v.progress(r)...)
}

// busy says what is going on before there is more to show of it.
func (v *view) busy(what string) core.Node {
	return row(10, core.Symmetric(12, 0),
		ui.Spinner{Size: 16, Tint: v.colors.Muted, Label: what},
		core.Text{Content: what, Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}})
}

// actions is what the user can do in p besides leaving. The trailing edge is kept for the button that changes the platform, so that one never appears under a pointer on its way to Cancel, and pressing it twice does not stop what it started.
func (v *view) actions(r *review, p phase) []core.Node {
	switch p {
	case planFailed, pending, stopped, failed:
		again := v.msgs.PlanAgain()
		if p == planFailed {
			again = v.msgs.TryAgain()
		}
		out := []core.Node{ui.Button{Text: again, OnPress: r.plan, TestID: "plan-again"}}
		if p == planFailed && r.adoptable() {
			out = append(out, ui.Button{Text: v.msgs.TakeOver(), Variant: ui.ButtonSecondary, OnPress: r.takeOver, TestID: "take-over"})
		}
		return out
	case ready:
		return v.confirm(r)
	}
	return nil
}

// confirm is how the user agrees to the plan on screen: one press that says how much changes, and for a destroy the app's name typed first.
func (v *view) confirm(r *review) []core.Node {
	gap := core.View{Style: core.Style{FlexGrow: 1}}
	if r.made.Empty() {
		// Applying an empty plan changes nothing and waits, which is how to follow a rollout someone else started, one this app stopped waiting for, or one that has not begun.
		return []core.Node{gap, core.Show{When: func() bool { s, _ := v.m.State(); return s == deployer.Updating || r.notRunning() }, Then: func(*core.Scope) core.Node {
			return ui.Button{Text: v.msgs.WaitHealthy(), OnPress: r.apply, TestID: "apply"}
		}}}
	}
	if r.kind != Destroy {
		return []core.Node{gap, ui.Button{Text: v.msgs.Apply(len(r.made.Changes)), OnPress: r.apply, TestID: "apply"}}
	}
	ask := v.msgs.TypeName(v.m.app.Name)
	return []core.Node{
		gap,
		ui.Input{Value: r.typed.Get, OnChange: r.typed.Set, OnSubmit: func(string) { r.apply() }, Placeholder: ask, Label: ask, TestID: "confirm-name", Style: core.Style{Width: core.Pt(280), FlexShrink: core.Shrink(1), MinWidth: core.Pt(120)}},
		ui.Button{Text: v.msgs.Destroy(), Variant: ui.ButtonDanger, Disabled: func() bool { return !r.allowed() }, OnPress: r.apply, TestID: "apply"},
	}
}

// plan is everything the user agrees to: the warnings, then each change with its old and new values.
func (v *view) plan(r *review) []core.Node {
	var out []core.Node
	warnings := r.made.Warnings
	if r.kind == Rollback && !r.release.Healthy {
		warnings = append([]string{v.msgs.HealthUnknown()}, warnings...)
	}
	if len(warnings) > 0 {
		out = append(out, v.banner(caution, v.msgs.Warnings(), v.joined(warnings)))
	}
	if r.made.Empty() {
		return append(out, core.Show{When: r.notRunning,
			Then: func(*core.Scope) core.Node { return v.banner(caution, v.msgs.NotRunning(), "") },
			Else: func(*core.Scope) core.Node { return v.banner(good, v.msgs.UpToDate(), "") }})
	}
	var changes []core.Node
	for i, c := range r.made.Changes {
		changes = append(changes, change{view: v, c: c, first: i == 0})
	}
	return append(out, core.View{TestID: "changes", StyleFunc: v.card, Children: changes})
}

func (v *view) action(a deployer.Action) (word string, icon func() *core.SVG, tint core.Color) {
	switch a {
	case deployer.Create:
		return v.msgs.Create(), lucide.Plus, core.ColorSuccess
	case deployer.Delete:
		return v.msgs.Delete(), lucide.Minus, core.ColorDanger
	default:
		return v.msgs.Update(), lucide.Pencil, ui.ColorInfo
	}
}

// change is one resource of a plan, its native object a press away.
type change struct {
	*view
	c     deployer.Change
	first bool
}

// Render implements core.Node.
func (c change) Render(cx *core.Scope) core.Node {
	open := core.NewSignal(cx, false)
	word, icon, tint := c.action(c.c.Action)
	head := []core.Node{
		core.Icon{SVG: icon(), Style: core.Style{Width: core.Pt(14), Height: core.Pt(14), Color: tint}},
		core.Text{Content: word, Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: tint}},
		core.Text{Content: printable.Text(c.c.Resource, ""), Style: ui.TypeCode.Merge(core.Style{FontWeight: ui.Medium, FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Color: core.ColorText})},
	}
	if len(c.c.Native) > 0 {
		head = append(head, ui.IconButton{Icon: lucide.Braces, Label: c.msgs.ShowNative(printable.Text(c.c.Resource, "")), Selected: open.Get, OnPress: func() { open.Update(func(o bool) bool { return !o }) }, TestID: "native-" + c.c.Resource})
	}
	children := []core.Node{core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 8, MinHeight: core.Pt(28)}, Children: head}}
	for _, f := range c.c.Fields {
		children = append(children, c.field(f))
	}
	children = append(children, core.Show{When: open.Get, Then: func(*core.Scope) core.Node { return native{c.view, c.c} }})
	style := core.Style{Padding: core.Edges{Top: 8, Bottom: 10, Left: 14, Right: 10}, Gap: 4}
	if !c.first {
		style.Borders = core.Edges{Top: 1}
	}
	return core.View{TestID: "change-" + c.c.Resource, Style: style, StyleFunc: c.hairline, Children: children}
}

// pathBreaks lets a field's path wrap at its separators, with zero-width spaces, and not inside a name.
var pathBreaks = strings.NewReplacer(".", ".\u200b", "/", "/\u200b", "[", "\u200b[")

// field is one value that differs, the old one struck through before the new one.
func (v *view) field(f deployer.FieldChange) core.Node {
	before, after := printable.Text(f.Old, ""), printable.Text(f.New, "")
	old := core.Span{Content: before, StyleFunc: func() core.Style {
		return core.Style{Color: v.colors.Muted(), TextDecoration: core.TextDecorationLineThrough}
	}}
	arrow := core.Span{Content: "  \u2192  ", Style: core.Style{Color: ui.ColorFaint}}
	var spans []core.Span
	switch {
	case f.New == "" && f.Old != "":
		spans = []core.Span{old, arrow, {Content: v.msgs.Removed(), Style: core.Style{Color: core.ColorDanger}}}
	case f.Old == "":
		spans = []core.Span{{Content: after}}
	default:
		spans = []core.Span{old, arrow, {Content: after}}
	}
	value := []core.Node{core.Text{Spans: spans, TestID: "value-" + f.Path, Style: ui.TypeCode.Merge(core.Style{FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Color: core.ColorText}), Selectable: core.SelectableOn}}
	if f.Drift {
		value = append(value, ui.Badge{Text: v.msgs.Drift(), Variant: ui.BadgeWarn})
	}
	return core.View{Style: core.Style{Direction: core.Row, Gap: 12, Padding: core.Edges{Left: 22}}, Children: []core.Node{
		core.Text{Content: pathBreaks.Replace(printable.Text(f.Path, "")), Style: ui.TypeCode.Merge(core.Style{Width: core.Pct(34), FlexShrink: core.NoShrink, Color: core.ColorTextMuted})},
		core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Direction: core.Row, Wrap: core.Wrap, AlignItems: core.AlignCenter, Gap: 8}, Children: value},
	}}
}

// native is the object a change sends to the platform.
type native struct {
	*view
	c deployer.Change
}

// Render implements core.Node.
func (n native) Render(cx *core.Scope) core.Node {
	text := string(n.c.Native)
	var out bytes.Buffer
	out.Grow(len(n.c.Native) * 2)
	if json.Indent(&out, n.c.Native, "", "  ") == nil {
		text = out.String()
	}
	// Inside a JSON string an escape still means the same character.
	text = printable.Text(text, "\n\t")
	return core.View{Style: core.Style{CornerRadius: 6, Margin: core.Edges{Top: 6, Left: 22, Right: 4}, Background: ui.ColorInset}, Children: []core.Node{
		core.Scroll{Style: core.Style{MaxHeight: core.Pt(280)}, Children: []core.Node{
			core.View{Style: core.Style{Padding: core.All(12)}, Children: []core.Node{
				core.Text{Content: text, TestID: "native-object", Style: ui.TypeCode.Merge(core.Style{Color: core.ColorText}), Selectable: core.SelectableOn},
			}},
		}},
		core.View{Style: core.Style{Position: core.Absolute, Top: core.Pt(6), Right: core.Pt(6)}, Children: []core.Node{
			copyButton{n.view, n.msgs.Copy(), func() string { return text }},
		}},
	}}
}

// copyButton copies text and shows that it did.
type copyButton struct {
	*view
	label string
	text  func() string
}

// Render implements core.Node.
func (b copyButton) Render(cx *core.Scope) core.Node {
	copied := core.NewSignal(cx, false)
	return ui.IconButton{Label: b.label, TestID: "copy",
		Icon: func() *core.SVG {
			if copied.Get() {
				return lucide.Check()
			}
			return lucide.Copy()
		},
		OnPress: func() {
			cx.SetClipboard(b.text())
			copied.Set(true)
			cx.Run(func() { cx.AfterFunc(1500*time.Millisecond, func() { copied.Set(false) }) })
		}}
}

// progress is how far applying got, step by step, over what the platform said on the way.
func (v *view) progress(r *review) []core.Node {
	var steps []core.Node
	for i, c := range r.made.Changes {
		word, _, _ := v.action(c.Action)
		steps = append(steps, v.step(r, i, word, c.Resource))
	}
	if r.kind != Destroy {
		steps = append(steps, v.step(r, len(r.made.Changes), v.msgs.Waiting(), ""))
	}
	at := func(i int) deployer.Event {
		if events := r.events.Get(); i < len(events) {
			return events[i]
		}
		return deployer.Event{}
	}
	return []core.Node{
		core.Show{When: func() bool { return r.unknown.Get() && r.phase.Get() == applying }, Then: func(*core.Scope) core.Node { return v.busy(v.msgs.Applying()) }},
		core.View{TestID: "steps", Style: core.Style{Padding: core.Symmetric(6, 0)}, StyleFunc: v.card, Children: steps},
		core.Show{
			When: func() bool { return len(r.events.Get()) > 0 },
			Then: func(cx *core.Scope) core.Node {
				// Messages that wrap need more than a line each. The list says how high its content is, but never less than itself, so another width starts anew once everything fits.
				content, width := core.NewSignal(cx, core.Points(0)), core.Points(0)
				height := func() core.Points {
					return min(200, max(content.Get(), 20+18*core.Points(len(r.events.Get()))))
				}
				return core.List{TestID: "events", Alignment: core.ListAlignEnd, EstimatedSize: 18,
					OnContentSizeChange: func(s core.Size) {
						if s.Width != width && s.Height <= height() {
							s.Height = 0
						}
						width = s.Width
						content.Set(s.Height)
					},
					Style: core.Style{CornerRadius: 8, Padding: core.Symmetric(10, 14)},
					// It grows with the first lines, then keeps the newest in view.
					StyleFunc: func() core.Style {
						return core.Style{Background: v.colors.Inset(), Height: core.Pt(height())}
					},
					Count: func() int { return len(r.events.Get()) },
					Row: func(_ *core.Scope, row core.ListRow) core.Node {
						return core.View{Style: core.Style{Direction: core.Row, Gap: 10}, Children: []core.Node{
							core.Text{ContentFunc: func() string { return clock(at(row.Index()).Time) }, Style: ui.TypeCode.Merge(core.Style{FlexShrink: core.NoShrink, Color: core.ColorTextMuted})},
							core.Text{ContentFunc: func() string { return at(row.Index()).Message }, Style: ui.TypeCode.Merge(core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Color: core.ColorText}), Selectable: core.SelectableOn},
						}}
					}}
			},
		},
	}
}

func clock(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	h, m, s := t.Local().Clock()
	var buf [8]byte
	buf[0] = byte('0' + h/10)
	buf[1] = byte('0' + h%10)
	buf[2] = ':'
	buf[3] = byte('0' + m/10)
	buf[4] = byte('0' + m%10)
	buf[5] = ':'
	buf[6] = byte('0' + s/10)
	buf[7] = byte('0' + s%10)
	return string(buf[:])
}

// step is change i while it is applied, or the wait after the last one.
func (v *view) step(r *review, i int, word, resource string) core.Node {
	mark := core.Dynamic(func(*core.Scope) core.Node {
		phase, done, current := r.phase.Get(), r.done.Get(), r.step() == i
		finished := i < len(done) && done[i] || i == len(done) && phase == applied
		glyph := func(icon func() *core.SVG, tint core.Color, label string) core.Node {
			return core.Icon{SVG: icon(), Label: label, Style: core.Style{Width: core.Pt(16), Height: core.Pt(16), Color: tint}}
		}
		switch {
		case r.unknown.Get():
			return core.View{Style: core.Style{Width: core.Pt(16), Height: core.Pt(16)}}
		case finished:
			return glyph(lucide.CircleCheck, core.ColorSuccess, v.msgs.Done())
		case current && phase == applying:
			return ui.Spinner{Size: 16, Tint: v.colors.Info, Label: v.msgs.Applying()}
		case current && phase == failed && !errors.Is(r.err, deployer.ErrStale):
			return glyph(lucide.CircleX, core.ColorDanger, v.msgs.NotDone())
		}
		return glyph(lucide.Circle, ui.ColorFaint, v.msgs.NotDone())
	})
	text := []core.Node{mark, core.Text{Content: word, Style: core.Style{FontSize: 13, FontWeight: ui.Regular}, StyleFunc: func() core.Style {
		step := r.step()
		if step == i && r.phase.Get() == applying && !r.unknown.Get() || i < step {
			return core.Style{Color: core.ColorText}
		}
		return core.Style{Color: core.ColorTextMuted}
	}}}
	if resource != "" {
		text = append(text, core.Text{Content: printable.Text(resource, ""), Style: ui.TypeCode.Merge(core.Style{FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Color: core.ColorText})})
	}
	return row(8, core.Symmetric(5, 14), text...)
}
