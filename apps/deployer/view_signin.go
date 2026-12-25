package main

import (
	"context"
	"errors"
	"slices"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-deployer/internal/login"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
)

// signInRow offers the ways to sign in without a token, or shows the one that is used.
type signInRow struct {
	c         credentials
	needs     []need
	account   *core.Signal[string]
	signedIn  func() bool
	withToken func() bool
	useToken  func()
	use       func(account string) // takes a login that is there
}

// Render implements core.Node.
func (r signInRow) Render(cx *core.Scope) core.Node {
	v, s, m := r.c.v, r.c.s, r.c.v.msgs
	muted := ui.TypeBody.Merge(core.Style{Color: core.ColorTextMuted})
	waiting, failed := core.NewSignal(cx, false), core.NewSignal(cx, "")
	cancel := func() {}
	owners, expired := map[string]*core.Signal[string]{}, map[string]*core.Signal[bool]{}
	ctx := cx.Context()
	for _, n := range r.needs {
		if n.Kind != needTool {
			continue
		}
		owner, old := core.NewSignal(cx, ""), core.NewSignal(cx, false)
		owners[n.Account], expired[n.Account] = owner, old
		go func() {
			who, err := v.a.backend.Tool(ctx, n.Account)
			cx.Post(func() {
				owner.Set(printable.Text(who, ""))
				old.Set(errors.Is(err, login.ErrExpired))
			})
		}()
	}
	browser := func(n need) {
		var attempt context.Context
		attempt, cancel = context.WithCancel(ctx)
		waiting.Set(true)
		failed.Set("")
		go func() {
			err := s.login(attempt, n, func(page string) {
				cx.Post(func() {
					cx.OpenURL(page, func(opened bool) {
						if !opened {
							failed.Set(m.BrowserFailed())
							cancel()
							waiting.Set(false)
						}
					})
				})
			})
			cx.Post(func() {
				if attempt.Err() != nil {
					return // cancelled, and another attempt may be waiting now
				}
				cancel()
				waiting.Set(false)
				if err != nil {
					failed.Set(printable.Text(err.Error(), "\n\t"))
					return
				}
				r.use(n.Account)
			})
		}()
	}

	var offers, hints []core.Node
	for _, n := range r.needs {
		if n.Kind == needLogin {
			variant := ui.ButtonPrimary
			if r.c.sv.signIn != "" {
				variant = ui.ButtonSecondary
			}
			offers = append(offers, row(8, ui.Button{Text: m.SignInBrowser(), Variant: variant, OnPress: func() { browser(n) }, TestID: "sign-in-" + n.Account}))
			continue
		}
		offers = append(offers, core.Show{When: func() bool { return owners[n.Account].Get() != "" }, Then: func(*core.Scope) core.Node {
			return row(10, ui.Button{Text: m.SignInTool(n.For), Variant: ui.ButtonSecondary, OnPress: func() { r.use(n.Account) }, TestID: "sign-in-" + n.Account},
				core.Text{ContentFunc: owners[n.Account].Get, MaxLines: 1, EllipsizeMode: core.EllipsizeMiddle, Style: muted.Merge(grow)})
		}})
		hints = append(hints, core.Show{When: expired[n.Account].Get, Then: func(*core.Scope) core.Node {
			return core.Text{Content: m.ToolExpired(n.For), Style: muted, TestID: "expired-" + n.Account}
		}})
	}
	hints = append(hints, core.Show{When: func() bool { return !r.withToken() }, Then: func(*core.Scope) core.Node {
		// Its label lines up with the rows above, as nothing shows where the button starts.
		return row(8, ui.Button{Text: m.UseToken(), Variant: ui.ButtonGhost, OnPress: r.useToken, TestID: "use-token", Style: core.Style{Margin: core.Edges{Left: -14}}})
	}})
	return core.Dynamic(func(*core.Scope) core.Node {
		if waiting.Get() {
			return row(10, ui.Spinner{Size: 16, Tint: v.colors.Muted, Label: m.SignInWaiting()}, core.Text{Content: m.SignInWaiting(), Style: muted.Merge(grow)},
				ui.Button{Text: m.Cancel(), Variant: ui.ButtonSecondary, OnPress: func() { cancel(); waiting.Set(false) }, TestID: "cancel-sign-in"})
		}
		if !r.signedIn() {
			children := append(slices.Clone(offers), hints...)
			if why := failed.Get(); why != "" {
				children = slices.Insert(children, 0, v.banner(lucide.CircleX, core.ColorDanger, v.tints.Danger, m.SignInFailed(), why))
			}
			return core.View{Style: core.Style{Gap: 10}, Children: children}
		}
		i := slices.IndexFunc(r.needs, func(n need) bool { return n.Account == r.account.Get() })
		n := r.needs[i]
		text, leave := m.SignedIn, func() { s.forget(n) }
		if n.Kind == needTool {
			text = func() string {
				if who := owners[n.Account].Get(); who != "" {
					return m.ToolLogin(n.For) + " · " + who
				}
				return m.ToolLogin(n.For)
			}
			if !r.c.sv.saved[n.Account] {
				leave = func() { r.account.Set("") } // it was only chosen on this page
			}
		}
		return core.View{Style: core.Style{Gap: 10}, Children: append([]core.Node{v.formRow(m.SignIn(),
			core.Text{ContentFunc: text, MaxLines: 1, EllipsizeMode: core.EllipsizeMiddle, TestID: "signed-in", Style: ui.TypeBody.Merge(grow).Merge(core.Style{Color: core.ColorText})},
			ui.IconButton{Icon: lucide.X, Label: m.Clear(), Size: 24, OnPress: leave, TestID: "clear-" + n.Account})}, hints...)}
	})
}
