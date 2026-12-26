package deployview

import (
	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// releases is what ran before, newest first, each a press away from the plan that brings it back.
type releases struct{ *view }

func releasesEqual(a, b []deployer.Release) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].Image != b[i].Image ||
			a[i].Current != b[i].Current ||
			a[i].Healthy != b[i].Healthy ||
			a[i].NoRollback != b[i].NoRollback ||
			!a[i].Time.Equal(b[i].Time) {
			return false
		}
	}
	return true
}

// Render implements core.Node.
func (r releases) Render(cx *core.Scope) core.Node {
	list := core.NewMemoFunc(cx, func() []deployer.Release { l, _ := r.m.releases.Get(); return l }, releasesEqual)
	last := core.NewMemo(cx, func() string { l, _ := r.m.lastHealthy(); return l.ID })
	// Where a newer release failed and the current one still serves, going back to the current one takes the newer one away.
	failed := core.NewMemo(cx, func() bool {
		l, _ := r.m.releases.Get()
		s, _ := r.m.status.Get()
		return s.NewerFailed && !outdated(l, s)
	})
	return core.List{TestID: "releases", Style: ui.FillRest, EstimatedSize: 60,
		Count: func() int { return len(list.Get()) },
		Key:   func(i int) any { return list.Get()[i].ID },
		Header: core.Show{
			When: func() bool { return r.m.releases.Err() != nil },
			Then: func(*core.Scope) core.Node {
				return core.View{Style: core.Style{Padding: core.Edges{Top: 16, Bottom: 8, Left: gutter, Right: gutter}}, Children: []core.Node{
					core.Dynamic(func(*core.Scope) core.Node {
						return r.banner(bad, r.msgs.ReleasesFailed(), r.m.errorText(r.m.releases.Err()))
					}),
				}}
			},
		},
		Empty: core.Dynamic(func(*core.Scope) core.Node {
			switch _, ok := r.m.releases.Get(); {
			case ok:
				return r.note(r.msgs.NoReleases())
			case r.m.releases.Loading():
				return r.note(r.msgs.Loading())
			}
			return core.View{}
		}),
		Row: func(_ *core.Scope, row core.ListRow) core.Node {
			return core.Dynamic(func(*core.Scope) core.Node {
				if l := list.Get(); row.Index() < len(l) {
					return r.release(l[row.Index()], last.Get(), failed.Get())
				}
				return core.View{}
			})
		}}
}

func (r releases) release(rel deployer.Release, last string, newerFailed bool) core.Node {
	icon, tint, health := lucide.Circle, ui.ColorFaint, r.msgs.Unverified()
	if rel.Healthy {
		icon, tint, health = lucide.CircleCheck, core.ColorSuccess, r.msgs.Healthy()
	}
	top := []core.Node{core.Text{Content: printable.Text(rel.Image, ""), MaxLines: 1, EllipsizeMode: core.EllipsizeMiddle, Style: ui.TypeCode.Merge(core.Style{FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Color: core.ColorText})}}
	if rel.Current {
		top = append(top, ui.Badge{Text: r.msgs.Current(), Variant: ui.BadgeAccent})
	} else if rel.ID == last {
		top = append(top, ui.Badge{Text: r.msgs.LastHealthy(), Variant: ui.BadgeSuccess})
	}
	detail := printable.Text(rel.ID, "")
	if !rel.Time.IsZero() {
		detail += "  \u00b7  " + r.msgs.ReleaseTime(rel.Time.Local())
	}
	children := []core.Node{
		core.Icon{SVG: icon(), Label: health, Style: core.Style{Width: core.Pt(16), Height: core.Pt(16), FlexShrink: core.NoShrink, Color: tint}},
		core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Gap: 3}, Children: []core.Node{
			row(8, core.Edges{}, top...),
			core.Text{Content: detail, MaxLines: 1, Style: ui.TypeCaption.Merge(core.Style{Color: core.ColorTextMuted})},
		}},
	}
	switch {
	case rel.Current && !newerFailed:
	case rel.NoRollback != "":
		children = append(children, core.Text{Content: printable.Text(rel.NoRollback, ""), MaxLines: 2, Style: ui.TypeCaption.Merge(core.Style{MaxWidth: core.Pt(220), TextAlign: core.TextAlignEnd, Color: core.ColorTextMuted})})
	default:
		children = append(children, ui.Button{Text: r.msgs.RollBack(), Variant: ui.ButtonOutline, Size: ui.SizeSmall, OnPress: func() { r.m.reviewRollback(rel) }, TestID: "roll-back"})
	}
	return core.View{TestID: "release-" + rel.ID, Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 12, Padding: core.Symmetric(11, gutter), Borders: core.Edges{Bottom: 1}}, StyleFunc: r.hairline, Children: children}
}

// note is why a list has nothing to show.
func (v *view) note(s string) core.Node {
	return core.View{Style: core.Style{Padding: core.Symmetric(28, gutter), AlignItems: core.AlignCenter}, Children: []core.Node{core.Text{Content: s, Style: core.Style{FontSize: 13, FontWeight: ui.Regular, Color: core.ColorTextMuted}}}}
}
