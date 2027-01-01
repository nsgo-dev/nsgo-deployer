package deployview

import (
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/deployview/locales"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// gutter is the room between the panel's content and its edges.
const gutter core.Points = 24

// Panel shows a Model and fills its container.
type Panel struct{ Model *Model }

// view is what the panel's parts share.
type view struct {
	m      *Model
	msgs   locales.Messages
	colors ui.Colors
	tints  ui.Tints
}

// statusShown is the status as the panel shows it, compared by value so that reading the same status again leaves the screen alone.
type statusShown struct {
	deployer.Status
	known bool
	err   string
}

func statusShownEqual(a, b statusShown) bool {
	return a.State == b.State &&
		a.Release == b.Release &&
		a.Image == b.Image &&
		a.Ready == b.Ready &&
		a.Wanted == b.Wanted &&
		a.NewerFailed == b.NewerFailed &&
		a.known == b.known &&
		a.err == b.err &&
		(a.URLs == nil) == (b.URLs == nil) && slices.Equal(a.URLs, b.URLs) &&
		(a.Problems == nil) == (b.Problems == nil) && slices.Equal(a.Problems, b.Problems)
}

// Render implements core.Node.
func (p Panel) Render(cx *core.Scope) core.Node {
	m := p.Model
	// What a model bound earlier knows may be old by now.
	cx.Effect(func() {
		cx.Untrack(func() {
			if s := m.status.State(); s == core.ResourceReady || s == core.ResourceErrored {
				m.Refresh()
			}
		})
	})
	cx.Effect(func() {
		if m.status.Loading() {
			return
		}
		if s, _ := m.status.Get(); s.State == deployer.Updating || m.Applying() {
			cx.AfterFunc(pollMoving, m.status.Refetch)
		}
	})
	tab := core.NewSignal(cx, tabReleases)
	status := core.NewMemoFunc(cx, func() statusShown {
		s, ok := m.status.Get()
		return statusShown{s, ok, m.errorText(m.status.Err())}
	}, statusShownEqual)
	return core.Dynamic(func(cx *core.Scope) core.Node {
		// Everything is built again when the language changes, and only then.
		msgs := locales.For(cx)
		var node core.Node
		cx.Untrack(func() {
			v := &view{m, msgs, ui.ColorsOf(cx), ui.TintsOf(cx)}
			node = core.View{Style: ui.FillRest, TestID: "deployview", Children: []core.Node{
				v.header(cx, status.Get),
				core.Dynamic(func(cx *core.Scope) core.Node {
					if r := m.review.Get(); r != nil {
						return v.review(r)
					}
					return v.overview(status.Get, tab)
				}),
			}}
		})
		return node
	})
}

func (m *Model) errorText(err error) string {
	if err == nil {
		return ""
	}
	return printable.Text(m.hidden.String(err.Error()), "\n\t")
}

// Dot is the app's state as a small colored mark, for a host's list of apps.
type Dot struct{ Model *Model }

// Render implements core.Node.
func (d Dot) Render(cx *core.Scope) core.Node {
	v := &view{m: d.Model, colors: ui.ColorsOf(cx)}
	return core.View{Role: core.RoleImage,
		LabelFunc: func() string {
			v.msgs = locales.For(cx)
			s, ok := d.Model.State()
			return v.state(s, ok)
		},
		Style:     core.Style{Width: core.Pt(8), Height: core.Pt(8), CornerRadius: ui.RadiusFull, FlexShrink: core.NoShrink},
		StyleFunc: func() core.Style { return core.Style{Background: v.stateColor(d.Model.State())} }}
}

// state names the app's state. Until a status is read, it tells one that is still on its way from one that could not be read, which stays so while it is read again. The caller follows it.
func (v *view) state(s deployer.State, known bool) string {
	if !known {
		if v.m.status.Err() != nil {
			return v.msgs.Unknown()
		}
		return v.msgs.Loading()
	}
	switch s {
	case deployer.Absent:
		return v.msgs.Absent()
	case deployer.Updating:
		return v.msgs.Updating()
	case deployer.Running:
		return v.msgs.Running()
	case deployer.Idle:
		return v.msgs.Idle()
	case deployer.Failing:
		return v.msgs.Failing()
	}
	return string(s)
}

func (v *view) stateColor(s deployer.State, known bool) core.Color {
	switch {
	case known && s == deployer.Running:
		return core.ColorSuccess
	case known && s == deployer.Updating:
		return ui.ColorInfo
	case known && s == deployer.Failing:
		return core.ColorDanger
	}
	return ui.ColorFaint
}

// header is the app's name and state over everything else, with what the user can start while no plan is open.
func (v *view) header(cx *core.Scope, status func() statusShown) core.Node {
	menu := core.NewSignal(cx, false)
	m := v.m
	// On a phone the state and the buttons go below the name, which would otherwise push them out of the panel.
	return core.View{Style: core.Style{Direction: core.Row, Wrap: core.Wrap, AlignItems: core.AlignCenter, Gap: 12, Padding: core.Edges{Top: 20, Bottom: 16, Left: gutter, Right: gutter}}, Children: []core.Node{
		core.Text{Content: m.app.Name, Role: core.RoleHeader, TestID: "app-name", MaxLines: 1,
			Style: ui.TypeHeading.Merge(core.Style{LetterSpacing: -0.4, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0)})},
		core.View{TestID: "state", Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: 6, FlexShrink: core.NoShrink}, Children: []core.Node{
			Dot{m},
			core.Text{ContentFunc: func() string { s := status(); return v.state(s.State, s.known) }, Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText}},
			core.Show{
				When: func() bool { return status().Wanted > 0 },
				Then: func(*core.Scope) core.Node {
					return core.Text{ContentFunc: func() string { s := status(); return v.msgs.Ready(s.Ready, s.Wanted) }, Style: core.Style{FontSize: 13, FontWeight: ui.Regular, FontVariant: core.FontTabularNums, Color: core.ColorTextMuted}}
				},
			},
		}},
		// As tall as the buttons, so nothing moves when they go.
		core.View{Style: core.Style{FlexGrow: 1, Height: core.Pt(ui.ButtonHeight)}},
		core.Show{
			When: func() bool { return m.review.Get() == nil },
			Then: func(*core.Scope) core.Node {
				return row(8, core.Edges{},
					ui.IconButton{Icon: lucide.RefreshCw, Label: v.msgs.Refresh(), OnPress: m.Refresh, TestID: "refresh"},
					ui.Menu{Open: menu.Get, OnOpenChange: func(open bool, _ base.Reason) { menu.Set(open) }, Label: v.msgs.More(), TestID: "more", Align: core.AlignEnd,
						Trigger: ui.Button{Icon: lucide.Ellipsis, Variant: ui.ButtonGhost},
						Children: []core.Node{
							ui.MenuItem{Text: v.msgs.RollBackLast(), Icon: lucide.Undo2, TestID: "roll-back-last",
								Disabled: func() bool { _, ok := m.lastHealthy(); return !ok },
								OnSelect: func() {
									if to, ok := m.lastHealthy(); ok {
										m.reviewRollback(to)
									}
								}},
							ui.MenuItem{Text: v.msgs.DestroyMenu(), Icon: lucide.Trash, Variant: ui.MenuItemDanger, TestID: "destroy",
								Disabled: func() bool { s := status(); return s.known && s.State == deployer.Absent },
								OnSelect: m.reviewDestroy},
						}},
					ui.Button{Text: v.msgs.ReviewChanges(), OnPress: m.reviewDeploy, TestID: "review-changes"},
				)
			},
		},
	}}
}

const (
	tabReleases = "releases"
	tabLogs     = "logs"
)

// overview is what is running, over the releases or the logs.
func (v *view) overview(status func() statusShown, tab *core.Signal[string]) core.Node {
	return core.View{Style: ui.FillRest, Children: []core.Node{
		core.Dynamic(func(cx *core.Scope) core.Node { return v.facts(status()) }),
		core.View{Style: core.Style{Padding: core.Edges{Left: gutter, Right: gutter}, Borders: core.Edges{Bottom: 1}}, StyleFunc: v.hairline, Children: []core.Node{
			ui.Tabs[string]{Variant: ui.TabsUnderline, Label: v.msgs.Sections(), TestID: "sections",
				Options:        []ui.Option[string]{{Value: tabReleases, Label: v.msgs.Releases(), TestID: "tab-releases"}, {Value: tabLogs, Label: v.msgs.Logs(), TestID: "tab-logs"}},
				Value:          tab.Get,
				OnChange:       tab.Set,
				IndicatorColor: v.colors.Text,
				IndicatorFit:   ui.TabsIndicatorContent,
				Style:          core.Style{AlignSelf: core.AlignStart, Margin: core.Edges{Left: -12}}},
		}},
		core.Show{
			When: func() bool { return tab.Get() == tabLogs },
			Then: func(*core.Scope) core.Node { return logs{v} },
			Else: func(*core.Scope) core.Node { return releases{v} },
		},
	}}
}

func (v *view) facts(s statusShown) core.Node {
	var children []core.Node
	if s.err != "" {
		children = append(children, v.banner(bad, v.msgs.StatusFailed(), s.err))
	}
	if len(s.Problems) > 0 {
		children = append(children, v.banner(bad, v.msgs.Problems(), v.joined(s.Problems)))
	}
	var facts []core.Node
	fact := func(label string, values ...core.Node) {
		facts = append(facts, core.View{Style: core.Style{Direction: core.Row, Gap: 12}, Children: []core.Node{
			core.Text{Content: label, Style: ui.TypeBody.Merge(core.Style{Width: core.Pt(72), FlexShrink: core.NoShrink, Color: core.ColorTextMuted})},
			core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Gap: 2}, Children: values},
		}})
	}
	if s.Image != "" {
		fact(v.msgs.Image(), v.code(s.Image, "image"))
	}
	if s.Release != "" {
		fact(v.msgs.Release(), v.code(s.Release, "release"))
	}
	if len(s.URLs) > 0 {
		var links []core.Node
		for _, u := range s.URLs {
			// Only a web address opens: a platform's answer must not start another program.
			if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") || printable.Text(u, "") != u {
				links = append(links, v.code(u, ""))
				continue
			}
			links = append(links, ui.Link{Text: u, Href: u, Style: ui.TypeBody.Merge(core.Style{AlignSelf: core.AlignStart, MaxWidth: core.Pct(100), TextDecoration: core.TextDecorationUnderline})})
		}
		fact(v.msgs.Address(), links...)
	}
	if len(facts) > 0 {
		children = append(children, core.View{Style: core.Style{Gap: 6}, Children: facts})
	}
	if len(children) == 0 {
		return core.View{}
	}
	return core.View{TestID: "facts", Style: core.Style{Padding: core.Edges{Left: gutter, Right: gutter, Bottom: 12}, Gap: 14}, Children: children}
}

// row is children side by side, centered across.
func row(gap core.Points, padding core.Edges, children ...core.Node) core.Node {
	return core.View{Style: core.Style{Direction: core.Row, AlignItems: core.AlignCenter, Gap: gap, Padding: padding}, Children: children}
}

func (v *view) hairline() core.Style { return core.Style{BorderColor: v.colors.Border()} }

func (v *view) card() core.Style {
	return core.Style{Background: v.colors.Surface(), CornerRadius: 8, BorderWidth: 1, BorderColor: v.colors.Border()}
}

// joined is each text on a line of its own.
func (v *view) joined(texts []string) string {
	out := make([]string, len(texts))
	for i, s := range texts {
		out[i] = printable.Text(v.m.hidden.String(s), "")
	}
	return strings.Join(out, "\n")
}

// code is text from a platform that people copy, such as an image or an ID.
func (v *view) code(s, testID string) core.Node {
	return core.Text{Content: printable.Text(s, ""), TestID: testID, Style: ui.TypeCode.Merge(core.Style{Color: core.ColorText}), Selectable: core.SelectableOn}
}

type tone uint8

const (
	good tone = iota
	caution
	bad
)

// banner is something the user has to know before anything else, with the platform's own words under the title.
func (v *view) banner(t tone, title, detail string) core.Node {
	icon, tint, fill := lucide.CircleCheck, core.ColorSuccess, v.tints.Up
	switch t {
	case caution:
		icon, tint, fill = lucide.TriangleAlert, core.ColorWarning, v.tints.Warn
	case bad:
		icon, tint, fill = lucide.CircleX, core.ColorDanger, v.tints.Danger
	}
	text := []core.Node{core.Text{Content: title, Style: ui.TypeLabel.Merge(core.Style{Color: core.ColorText})}}
	if detail != "" {
		text = append(text, core.Scroll{Style: core.Style{MaxHeight: core.Pt(144)}, Children: []core.Node{
			core.Text{Content: detail, Style: ui.TypeBody.Merge(core.Style{Color: core.ColorText}), Selectable: core.SelectableOn},
		}})
	}
	return core.View{TestID: "banner", Role: core.RoleStatus, Style: core.Style{Direction: core.Row, Gap: 10, Padding: core.Symmetric(10, 12), CornerRadius: 8}, StyleFunc: func() core.Style { return core.Style{Background: fill()} }, Children: []core.Node{
		core.View{Style: core.Style{Padding: core.Edges{Top: 1}}, Children: []core.Node{core.Icon{SVG: icon(), Style: core.Style{Width: core.Pt(16), Height: core.Pt(16), Color: tint}}}},
		core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinWidth: core.Pt(0), Gap: 2}, Children: text},
	}}
}
