package fly

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/oneoff"
)

// pin returns the image of a release by digest, so a tag that moved does not bring back something else. Fly keeps the resolved digest with the version; exact is false if it did not.
func (t *Target) pin(ctx context.Context, app string, r *release) (image string, exact bool, err error) {
	ref, err := name.ParseReference(r.Image)
	if err != nil {
		return "", false, err
	}
	tag, tagged := ref.(name.Tag)
	if !tagged {
		return r.Image, true, nil
	}
	old := new(machine)
	if err := t.c.flaps.GetMachineVersion(ctx, app, r.machine, r.version, old); err != nil && status(err) != http.StatusNotFound {
		return "", false, err
	}
	if old.ImageRef.Digest == "" {
		return r.Image, false, nil
	}
	return strings.TrimSuffix(r.Image, ":"+tag.TagStr()) + "@" + old.ImageRef.Digest, true, nil
}

// gone asks the image's registry whether it still has the image. Fly may delete an image no Machine uses at any time.
func (t *Target) gone(ctx context.Context, image string) (bool, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	opts := []remote.Option{remote.WithContext(ctx), remote.WithTransport(t.c.base), remote.WithUserAgent(userAgent)}
	if ref.Context().RegistryStr() == "registry.fly.io" {
		if err := t.c.renew.do(ctx); err != nil {
			return false, err
		}
		// The same login flyctl uses: any name, with the token as the password.
		opts = append(opts, remote.WithAuth(&authn.Basic{Username: "x", Password: t.c.tokens.Docker()}))
	}
	_, err = remote.Head(ref, opts...)
	if te, ok := errors.AsType[*transport.Error](err); ok && te.StatusCode == http.StatusNotFound {
		return true, nil
	}
	return false, err
}

// PlanRollback brings back the Machine config of an earlier release, with today's secrets and the current number of replicas.
func (t *Target) PlanRollback(ctx context.Context, app, id string) (*deployer.Plan, error) {
	p, err := t.planRollback(ctx, app, id)
	return p, t.redactor().Error(err)
}

func (t *Target) planRollback(ctx context.Context, app, id string) (*deployer.Plan, error) {
	s, err := t.owned(ctx, app)
	if err != nil {
		return nil, err
	}
	all, err := t.history(ctx, s)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(all, func(r *release) bool { return r.ID == id })
	if i < 0 {
		return nil, fmt.Errorf("%w: Fly has no release %q of %s", deployer.ErrNoRelease, id, app)
	}
	r := all[i]
	var warnings []string
	if slices.ContainsFunc(all[:i], func(r *release) bool { return metaOf(r.config, metaRan) != "" }) {
		warnings = append(warnings, oneoff.Stays)
	}
	image, exact, err := t.pin(ctx, app, r)
	if err != nil {
		return nil, err
	}
	if !exact {
		warnings = append(warnings, fmt.Sprintf("Fly did not keep the digest of %s; if the tag was moved, this brings back something else", image))
	}
	gone, err := t.gone(ctx, image)
	if gone {
		return nil, fmt.Errorf("%w: the image %s no longer exists", deployer.ErrNoRelease, image)
	}
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("could not check that the image %s still exists: %v", image, err))
	}

	// Today's secrets: every one a Machine was started with, as far as Fly still has it.
	needed := map[string]bool{}
	for _, m := range s.ours {
		for k := range recorded[map[string]string](m.Config, metaSecrets) {
			needed[k] = true
		}
	}
	for k := range recorded[map[string]string](r.config, metaSecrets) {
		needed[k] = true
		if s.secrets[k] == "" {
			warnings = append(warnings, "the release used the secret "+k+", which is no longer on Fly")
		}
	}
	declared := slices.DeleteFunc(sortedKeys(needed), func(k string) bool { return s.secrets[k] == "" })
	env := recorded[[]string](r.config, metaEnv)
	for _, k := range declared {
		if _, plain := object(r.config["env"])[k]; plain {
			warnings = append(warnings, k+" was a plain env variable in that release and is a secret now; the secret is used")
		}
	}
	patched := recorded[[]string](r.config, metaPatch)
	for _, m := range s.ours {
		patched = append(patched, recorded[[]string](m.Config, metaPatch)...)
	}
	j := &job{
		t: t, app: app, snap: s, warnings: warnings, rollback: true, declared: declared, patched: patched, command: metaOf(r.config, metaCommand) != "" || empty(object(r.config["init"])["cmd"]),
		env: slices.DeleteFunc(env, func(k string) bool { return contains(declared, k) }),
		want: func(m *machine) (map[string]any, error) {
			cfg, err := clone(r.config)
			if err != nil {
				return nil, err
			}
			for _, k := range declared {
				remove(cfg, []string{"env", k})
			}
			cfg["image"] = image
			if same, _ := m.Config["image"].(string); same == r.Image && (m.ImageRef.Digest == "" || strings.HasSuffix(image, m.ImageRef.Digest)) {
				cfg["image"] = same
			}
			// A volume belongs to the Machine, not to the release, and an update cannot change it.
			for _, k := range []string{"mounts", "standbys"} {
				delete(cfg, k)
				if v := m.Config[k]; v != nil {
					cfg[k] = v
				}
			}
			return cfg, nil
		},
	}
	if err := j.build(ctx, nil); err != nil {
		return nil, err
	}
	return j.plan(), nil
}
