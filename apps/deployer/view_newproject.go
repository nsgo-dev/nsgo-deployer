package main

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// projectForm is a new project file being described.
type projectForm struct {
	platform *core.Signal[string]
	fields   map[string]*core.Signal[string] // by field name
	public   *core.Signal[bool]
	folder   *core.Signal[string]
	busy     *core.Signal[bool]
	err      *core.Signal[error]
}

// The fields every platform has. The others go by the name of the platform's own setting.
const (
	fieldTarget = "target"
	fieldApp    = "app"
	fieldImage  = "image"
	fieldPort   = "port"
	fieldHealth = "healthPath"
)

type field struct {
	name, placeholder string
	optional          bool
}

var platformFields = map[string][]field{
	platformFly:        {{name: "org", placeholder: "personal"}, {name: "region", placeholder: "nrt"}},
	platformKubernetes: {{name: "context", optional: true}, {name: "namespace", optional: true}},
	platformRailway:    {{name: "project"}, {name: "environment", placeholder: "production"}},
	platformDocker:     {{name: "host"}, {name: "user", placeholder: "root"}, {name: "domain", placeholder: "app.example.com", optional: true}},
	platformArgoCD:     {{name: "repository", placeholder: "git@github.com:acme/deploy.git"}, {name: "application", optional: true}, {name: "deployment", optional: true}, {name: "context", optional: true}},
}

// describe opens the form for a new project file.
func (a *app) describe() {
	if a.form.GetUntracked() != nil {
		return
	}
	f := &projectForm{fields: map[string]*core.Signal[string]{}}
	a.cx.Run(func() {
		f.platform = core.NewSignal(a.cx, platformFly)
		f.public, f.busy = core.NewSignal(a.cx, true), core.NewSignal(a.cx, false)
		f.folder = core.NewSignal(a.cx, "")
		f.err = core.NewSignalFunc[error](a.cx, nil, nil)
		for _, name := range []string{fieldTarget, fieldApp, fieldImage, fieldPort, fieldHealth} {
			f.fields[name] = core.NewSignal(a.cx, "")
		}
		for _, fields := range platformFields {
			for _, d := range fields {
				f.fields[d.name] = core.NewSignal(a.cx, "")
			}
		}
	})
	f.fields[fieldTarget].Set("production")
	a.form.Set(f)
}

func (f *projectForm) value(name string) string { return strings.TrimSpace(f.fields[name].Get()) }

// hasPort reports whether the platform takes a port and a health path. With Argo CD the manifests in Git say both. The caller follows it.
func (f *projectForm) hasPort() bool { return f.platform.Get() != platformArgoCD }

// port is the port typed, 0 for none, and whether it is one.
func (f *projectForm) port() (int, bool) {
	text := f.value(fieldPort)
	if text == "" || !f.hasPort() {
		return 0, true
	}
	n, err := strconv.Atoi(text)
	return n, err == nil && n > 0 && n < 65536
}

// canBePublic reports whether the platform can give the app an address, which needs a port to send its visitors to; the caller follows it.
func (f *projectForm) canBePublic() bool {
	port, ok := f.port()
	return ok && port > 0 && offersAddress(f.platform.Get())
}

func offersAddress(platform string) bool {
	return platform == platformFly || platform == platformRailway
}

// complete reports whether every value that is needed is there; the caller follows it.
func (f *projectForm) complete() bool {
	if _, ok := f.port(); !ok || f.folder.Get() == "" {
		return false
	}
	for _, name := range []string{fieldTarget, fieldApp, fieldImage} {
		if f.value(name) == "" {
			return false
		}
	}
	for _, d := range platformFields[f.platform.Get()] {
		if !d.optional && f.value(d.name) == "" {
			return false
		}
	}
	return true
}

func (f *projectForm) file() string { return filepath.Join(f.folder.Get(), fileName) }

func (f *projectForm) project() newProject {
	port, _ := f.port()
	p := newProject{Target: f.value(fieldTarget), Platform: f.platform.Get(), Settings: map[string]string{},
		App: deployer.App{Name: f.value(fieldApp), Image: f.value(fieldImage), Port: port}}
	if f.hasPort() {
		p.App.HealthPath = f.value(fieldHealth)
	}
	for _, d := range platformFields[p.Platform] {
		if v := f.value(d.name); v != "" {
			p.Settings[d.name] = v
		}
	}
	if f.canBePublic() && f.public.Get() {
		p.Settings["public"] = "true"
	}
	return p
}

// create writes the file and shows its target.
func (a *app) create(f *projectForm) {
	if f.busy.GetUntracked() || !core.Untracked(a.cx, f.complete) {
		return
	}
	f.busy.Set(true)
	f.err.Set(nil)
	file, p := core.Untracked(a.cx, f.file), core.Untracked(a.cx, f.project)
	go func() {
		err := a.backend.Create(file, p)
		a.cx.Post(func() {
			f.busy.Set(false)
			if err != nil {
				f.err.Set(err)
				return
			}
			a.form.Set(nil)
			a.add(file)
		})
	}()
}

func (v *view) newProject() core.Node {
	a, m := v.a, v.msgs
	form := func(show func(f *projectForm) core.Node) core.Node {
		return core.Dynamic(func(*core.Scope) core.Node {
			if f := a.form.Get(); f != nil {
				return show(f)
			}
			return core.View{}
		})
	}
	return ui.Dialog{Open: func() bool { return a.form.Get() != nil }, OnOpenChange: func(open bool, _ base.Reason) {
		if !open {
			a.form.Set(nil)
		}
	}, NoCloseOnBackdropPress: true, Title: m.FormTitle(), TestID: "new-project-form", Style: core.Style{Width: core.Pt(580)},
		Children: []core.Node{
			// Scrolls in a window too low for every field. The room at the sides keeps the focus rings whole, which the scroll's edges would cut, and on the right the scrollbar off the fields.
			core.Scroll{TestID: "form-fields", Style: core.Style{FlexShrink: core.Shrink(1), MinHeight: core.Pt(0), Margin: core.Edges{Left: -4, Right: -16}}, Children: []core.Node{
				core.View{Style: core.Style{Padding: core.Edges{Left: 4, Right: 16, Top: 2, Bottom: 2}}, Children: []core.Node{form(v.projectFields)}},
			}},
		},
		Footer: []core.Node{
			ui.Button{Text: m.Cancel(), Variant: ui.ButtonSecondary, OnPress: func() { a.form.Set(nil) }, TestID: "cancel-create"},
			form(func(f *projectForm) core.Node {
				return ui.Button{Text: m.Create(), Disabled: func() bool { return !f.complete() }, Busy: f.busy.Get, OnPress: func() { a.create(f) }, TestID: "create"}
			}),
		}}
}

func (v *view) projectFields(f *projectForm) core.Node {
	a, m := v.a, v.msgs
	titles := map[string]string{
		fieldTarget: m.TargetName(), fieldApp: m.NameLabel(), fieldImage: m.Image(), fieldPort: m.Port(), fieldHealth: m.HealthPath(),
		"org": m.Organization(), "region": m.Region(), "context": m.Context(), "namespace": m.Namespace(), "project": m.Project(), "environment": m.Environment(), "host": m.Host(), "user": m.User(), "domain": m.Domain(),
		"repository": m.Repository(), "application": m.Application(), "deployment": m.Deployment(),
	}
	input := func(d field) core.Node {
		sig, title := f.fields[d.name], titles[d.name]
		if d.placeholder == "" && d.optional {
			d.placeholder = m.Optional()
		}
		return v.formRow(title, ui.Input{Value: sig.Get, OnChange: sig.Set, Placeholder: d.placeholder, Label: title, NoAutoCorrect: true, AutoCapitalize: core.AutoCapitalizeNone, TestID: "field-" + d.name, Style: grow})
	}
	group := func(title string, rows ...core.Node) core.Node {
		return core.View{Style: core.Style{Gap: 8}, Children: append([]core.Node{core.Text{Content: title, Style: core.Style{FontSize: 13, FontWeight: ui.Medium, Color: core.ColorText}}}, rows...)}
	}
	return core.View{Style: core.Style{Gap: 20}, Children: []core.Node{
		group(m.FormApp(),
			input(field{name: fieldApp, placeholder: "web"}),
			input(field{name: fieldImage, placeholder: "ghcr.io/acme/web@sha256:…"}),
			core.Show{When: f.hasPort, Then: func(*core.Scope) core.Node {
				return core.View{Style: core.Style{Gap: 8}, Children: []core.Node{
					input(field{name: fieldPort, optional: true}),
					core.Show{When: func() bool { _, ok := f.port(); return !ok }, Then: func(*core.Scope) core.Node {
						return core.Text{Content: m.PortInvalid(), Style: core.Style{FontSize: 12, FontWeight: ui.Regular, Color: core.ColorDanger}}
					}},
					input(field{name: fieldHealth, placeholder: "/healthz", optional: true}),
				}}
			}}),
		group(m.FormTarget(),
			input(field{name: fieldTarget}),
			v.formRow(m.Platform(), ui.Tabs[string]{Label: m.Platform(), Value: f.platform.Get, OnChange: f.platform.Set, TestID: "platform", Options: []ui.Option[string]{
				{Value: platformFly, Label: "Fly", TestID: "platform-fly"}, {Value: platformKubernetes, Label: "Kubernetes", TestID: "platform-kubernetes"}, {Value: platformRailway, Label: "Railway", TestID: "platform-railway"}, {Value: platformDocker, Label: "Docker", TestID: "platform-docker"}, {Value: platformArgoCD, Label: "Argo CD", TestID: "platform-argocd"},
			}}),
			core.Dynamic(func(*core.Scope) core.Node {
				platform := f.platform.Get()
				var rows []core.Node
				for _, d := range platformFields[platform] {
					rows = append(rows, input(d))
				}
				if offersAddress(platform) {
					rows = append(rows, v.formRow(m.PublicAddress(), ui.Switch{Checked: func() bool { return f.public.Get() && f.canBePublic() }, Disabled: func() bool { return !f.canBePublic() }, OnChange: f.public.Set, Label: m.PublicAddress(), TestID: "field-public"}))
				}
				return core.View{Style: core.Style{Gap: 8}, Children: rows}
			})),
		v.formRow(m.Folder(), v.chosen(func() string { return printable.Text(f.folder.Get(), "") }, "", "folder"), ui.Button{Text: m.Choose(), Variant: ui.ButtonSecondary, TestID: "choose-folder", OnPress: func() {
			a.cx.PickDirectories(core.PickDirectoriesOptions{Title: m.Folder(), Write: true}, func(dirs []core.Directory, err error) {
				if err != nil {
					f.err.Set(err)
				} else if len(dirs) > 0 {
					f.err.Set(nil)
					f.folder.Set(dirs[0].Path)
				}
			})
		}}),
		core.Dynamic(func(*core.Scope) core.Node {
			err := f.err.Get()
			switch {
			case err == nil:
				return core.View{}
			case errors.Is(err, fs.ErrExist):
				return core.View{Style: core.Style{Gap: 10}, Children: []core.Node{
					v.banner(lucide.TriangleAlert, core.ColorWarning, v.tints.Warn, m.CreateExists(), ""),
					row(0, ui.Button{Text: m.OpenExisting(), Variant: ui.ButtonSecondary, TestID: "open-existing", OnPress: func() {
						file := core.Untracked(a.cx, f.file)
						a.form.Set(nil)
						a.add(file)
					}}),
				}}
			}
			return v.banner(lucide.CircleX, core.ColorDanger, v.tints.Danger, printable.Text(err.Error(), "\n\t"), "")
		}),
	}}
}
