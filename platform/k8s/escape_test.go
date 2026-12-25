package k8s

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/nsgo-dev/nsgo-deployer"
)

// kubelet returns the plain variables as a container gets them, by the rules in the documentation of EnvVar.Value. Like the real one before Kubernetes 1.36, it takes the byte after a $ for a whole letter.
func kubelet(env []corev1.EnvVar) map[string]string {
	got := map[string]string{}
	for _, e := range env {
		if e.ValueFrom != nil {
			continue
		}
		var out strings.Builder
		for v := e.Value; v != ""; {
			if strings.HasPrefix(v, "$$") {
				out.WriteByte('$')
				v = v[2:]
				continue
			}
			if name, rest, closed := strings.Cut(v, ")"); closed && strings.HasPrefix(v, "$(") {
				if ref, known := got[name[2:]]; known {
					out.WriteString(ref)
				} else {
					out.WriteString(name + ")")
				}
				v = rest
				continue
			}
			if len(v) > 1 && v[0] == '$' && v[1] >= utf8.RuneSelf {
				out.WriteString("$" + string(rune(v[1])))
				v = v[2:]
				continue
			}
			out.WriteByte(v[0])
			v = v[1:]
		}
		got[e.Name] = out.String()
	}
	return got
}

// awkward are values that Kubernetes would change.
var awkward = map[string]string{"V_DOUBLE": "a$$b", "V_REF": "$(PORT) $$(PORT) $$$(PORT)", "V_SHELL": "$HOME ${HOME} $$ %PATH% ${{X}} $", "V_OPEN": "$(PORT $", "V_LETTER": "$é $$é $中"}

func TestEscape(t *testing.T) {
	for name, v := range awkward {
		env := []corev1.EnvVar{{Name: "PORT", Value: "8080"}, {Name: name, Value: escape(v)}}
		if got := kubelet(env)[name]; got != v {
			t.Errorf("%q reaches the app as %q", v, got)
		}
		if got, ok := literal(escape(v)); got != v || !ok {
			t.Errorf("%q comes back as %q, %v", v, got, ok)
		}
	}
	for _, v := range []string{"", "plain", "$HOME ${HOME} 5$"} {
		if got := escape(v); got != v {
			t.Errorf("%q needs no change and becomes %q", v, got)
		}
	}
	for _, v := range []string{"postgres://$(PGUSER)@db", "$$$(PGUSER)", "$(a$$b)"} {
		if _, ok := literal(v); ok {
			t.Errorf("the reference in %q counts as a literal value", v)
		}
	}
	// Without the closing parenthesis it is no reference.
	for v, want := range map[string]string{"x$(y": "x$(y", "a) $(y": "a) $(y", "$$(y)": "$(y)", "$": "$"} {
		if got, ok := literal(v); got != want || !ok {
			t.Errorf("%q is read as %q, %v", v, got, ok)
		}
	}
}

// A value reaches the app as declared, although Kubernetes gives $ a meaning.
func TestDollarSigns(t *testing.T) {
	c := newCluster(t)
	c.controllers()
	target := c.target()
	app := web(func(a *deployer.App) { maps.Copy(a.Env, awkward) })
	check := func(what string) {
		t.Helper()
		got := kubelet(c.deployment().Spec.Template.Spec.Containers[0].Env)
		for name, v := range app.Env {
			if got[name] != v {
				t.Errorf("%s: %s is %q, want %q", what, name, got[name], v)
			}
		}
	}
	c.deploy(app)
	check("deployed")
	if p := c.plan(target, app); !p.Empty() {
		t.Errorf("then plans %+v", p.Changes)
	}
	first := c.deployment().Spec.Template.Annotations[releaseAnnotation]
	changed := web(func(a *deployer.App) {
		maps.Copy(a.Env, awkward)
		a.Env["V_DOUBLE"] = "$$"
	})
	p := c.plan(target, changed)
	if f := field(p, "env[V_DOUBLE].value"); f == nil || f.Old != "a$$b" || f.New != "$$" || f.Drift {
		t.Errorf("the plan shows %+v", f)
	}
	c.apply(p, nil)
	c.apply(target.PlanRollback(t.Context(), "web", first))
	check("rolled back")
	if p := c.plan(target, app); !p.Empty() {
		t.Errorf("after the rollback it plans %+v", p.Changes)
	}

	// None of this applies to a secret, so a plain value that becomes one loses its escapes.
	secret := web(func(a *deployer.App) {
		for name := range awkward {
			a.Secrets[name] = deployer.Secret{}
		}
	})
	c.deploy(secret)
	for name, v := range awkward {
		if got := string(c.secrets()[0].Data[name]); got != v {
			t.Errorf("the secret %s is %q, want %q", name, got, v)
		}
	}
	c.edit(func(d *appsv1.Deployment) {
		box := &d.Spec.Template.Spec.Containers[0]
		box.Env = append(box.Env, corev1.EnvVar{Name: "THEIRS", Value: "postgres://$(MODE)@db"})
	})
	secret.Secrets["THEIRS"] = deployer.Secret{}
	if _, err := target.Plan(t.Context(), secret); err == nil || !strings.Contains(err.Error(), "THEIRS") || !strings.Contains(err.Error(), "refers to other variables") {
		t.Errorf("a reference as a secret: %v", err)
	}
	secret.Secrets["THEIRS"] = deployer.NewSecret("given")
	c.deploy(secret)

	// A secret inside a plain value is hidden however it is written.
	password := "pa$$" + marker + "$(x)"
	p = c.plan(target, web(func(a *deployer.App) {
		a.Env["URL"] = "postgres://u:" + password + "@db"
		a.Secrets["KEY"] = deployer.NewSecret(password)
	}))
	if text, _ := json.Marshal(p.Changes); strings.Contains(string(text), marker) {
		t.Errorf("%s", text)
	}
	if f := field(p, "env[URL].value"); f == nil || f.New != "postgres://u:[secret]@db" {
		t.Errorf("the plan shows %+v", f)
	}
}
