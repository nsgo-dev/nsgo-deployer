package main

import (
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/ui"
)

// theme is ink on paper: surfaces apart by a hairline rather than a shadow, the main action filled with the text's color, and color left to what has a state. The values follow Vercel's design language, whose screens are deployments too.
func theme() *core.Theme {
	t := core.DefaultTheme()
	t.Light = palette(t.Light, tones{
		page: 0xffffff, surface: 0xffffff, inset: 0xfafafa, field: 0xffffff,
		text: 0x171717, muted: 0x5c5c5c, faint: 0x8f8f8f, border: 0xebebeb, line: 0xf2f2f2, edge: 0xdedede,
		hover: 0x383838, pressed: 0x4d4d4d,
		danger: 0xd3202a, warning: 0x936400, success: 0x1a7f3c, info: 0x0068d6,
	})
	t.Dark = palette(t.Dark, tones{
		page: 0x0a0a0a, surface: 0x111111, inset: 0x161616, field: 0x0f0f0f,
		text: 0xededed, muted: 0xa1a1a1, faint: 0x737373, border: 0x2a2a2a, line: 0x202020, edge: 0x383838,
		hover: 0xcccccc, pressed: 0xb0b0b0,
		danger: 0xff6166, warning: 0xffb224, success: 0x4cc38a, info: 0x52a8ff,
	})
	return t
}

type tones struct {
	page, surface, inset, field            uint32
	text, muted, faint, border, line, edge uint32
	hover, pressed                         uint32 // the main action's fill under the pointer and held down
	danger, warning, success, info         uint32
}

func palette(p core.Palette, t tones) core.Palette {
	text, page := core.RGB(t.text), core.RGB(t.page)
	p.Background, p.Surface = page, core.RGB(t.surface)
	p.SurfaceHover, p.SurfacePressed = text.Faded(0.06), text.Faded(0.1)
	p.Border, p.Text, p.TextMuted = core.RGB(t.border), text, core.RGB(t.muted)
	p.Accent, p.AccentHover, p.AccentPressed, p.AccentText = text, core.RGB(t.hover), core.RGB(t.pressed), page
	p.Danger, p.Warning, p.Success = core.RGB(t.danger), core.RGB(t.warning), core.RGB(t.success)
	p.Selection, p.Focus, p.Scrollbar = ui.Alpha(core.RGB(t.info), 0.24), ui.Alpha(core.RGB(t.info), 0.6), text.Faded(0.28)
	for name, c := range map[string]core.Color{
		"inset": core.RGB(t.inset), "raised": core.RGB(t.surface), "field": core.RGB(t.field), "fieldBorder": core.RGB(t.edge),
		"line": core.RGB(t.line), "faint": core.RGB(t.faint), "accentFill": text, "light": text, "onLight": page, "code": text, "knob": page,
		"info": core.RGB(t.info), "down": core.RGB(t.danger),
	} {
		p.SetColor(name, c)
	}
	return p
}
