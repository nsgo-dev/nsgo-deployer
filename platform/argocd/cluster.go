package argocd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/nsgo-dev/nsgo-deployer"
	"github.com/nsgo-dev/nsgo-deployer/internal/kube"
	"github.com/nsgo-dev/nsgo-deployer/internal/printable"
	"github.com/nsgo-dev/nsgo-deployer/internal/redact"
	"github.com/nsgo-dev/nsgo-deployer/platform/k8s"
)

// k8s reads the Deployments of a namespace. It never changes them.
func (t *Target) k8s(namespace string) (*k8s.Target, error) {
	return k8s.New(k8s.Config{REST: t.conn, Namespace: namespace})
}

// deployment returns nil if it does not exist.
func (t *Target) deployment(ctx context.Context, r resource) (*appsv1.Deployment, error) {
	u, err := t.client.Resource(deployments).Namespace(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d := &appsv1.Deployment{}
	return d, decode(u, d)
}

// ofDeployment lists the objects that the selector of d finds.
func ofDeployment[T any](ctx context.Context, t *Target, kind schema.GroupVersionResource, d *appsv1.Deployment) ([]T, error) {
	all, err := t.client.Resource(kind).Namespace(d.Namespace).List(ctx, metav1.ListOptions{LabelSelector: metav1.FormatLabelSelector(d.Spec.Selector)})
	if err != nil {
		return nil, err
	}
	out := make([]T, len(all.Items))
	for i := range all.Items {
		if err := decode(&all.Items[i], &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// mask makes the words of the cluster, the repository and git safe to show.
type mask struct {
	t      *Target
	of     []resource // the Deployments whose Secrets a message may repeat
	hidden []string   // the values known so far; one that was replaced may still stand in a message
	red    *redact.Redactor
	shown  map[string]string // by the cluster's own words
}

func (t *Target) mask(of ...resource) *mask {
	return &mask{t: t, of: of, red: t.red, shown: map[string]string{}}
}

// text hides what is known to be secret, logins in addresses included, and escapes what a terminal would not show as itself.
func (m *mask) text(s string) string {
	return printable.Text(userinfo.ReplaceAllString(m.red.String(s), "$1"), "\n")
}

// message is for what the cluster says about the app. It may repeat a secret of the pods.
func (m *mask) message(ctx context.Context, s string) string {
	if out, ok := m.shown[s]; ok || s == "" {
		return out
	}
	if err := m.learn(ctx); err != nil {
		return "a message that is not shown, because it may repeat a secret and the Secrets could not be read"
	}
	m.shown[s] = strings.TrimSpace(m.text(s))
	return m.shown[s]
}

func (m *mask) learn(ctx context.Context) error {
	for _, r := range m.of {
		d, err := m.t.deployment(ctx, r)
		if err != nil {
			return err
		}
		if d == nil {
			continue
		}
		all, err := ofDeployment[corev1.Pod](ctx, m.t, pods, d)
		if err != nil {
			return err
		}
		names := kube.SecretNames(d.Spec.Template.Spec)
		for i := range all {
			names = append(names, kube.SecretNames(all[i].Spec)...)
		}
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			u, err := m.t.client.Resource(secrets).Namespace(r.Namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			var s corev1.Secret
			if err := decode(u, &s); err != nil {
				return err
			}
			for _, v := range s.Data {
				m.hidden = append(m.hidden, string(v))
			}
		}
	}
	slices.Sort(m.hidden)
	m.hidden = slices.Compact(m.hidden)
	m.red = redact.New(append(m.t.private(), m.hidden...)...)
	return nil
}

// private are the credentials of the connection.
func (t *Target) private() []string { return []string{t.conn.BearerToken, t.conn.Password} }

// error is err with a text that is safe to show. errors.Is and errors.As still see the original, but unwrapping does not lead to it.
func (m *mask) error(err error) error {
	if err == nil {
		return nil
	}
	if text := m.text(err.Error()); text != err.Error() {
		return &masked{text, err}
	}
	return err
}

type masked struct {
	text string
	err  error
}

func (e *masked) Error() string        { return e.text }
func (e *masked) Is(target error) bool { return errors.Is(e.err, target) }
func (e *masked) As(target any) bool   { return errors.As(e.err, target) }

// evidence is what the cluster and the app itself said about a pod that failed. It is part of an error, so nothing here can fail.
func (t *Target) evidence(ctx context.Context, r resource, p *corev1.Pod) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	k, err := t.k8s(r.Namespace)
	if err != nil {
		return ""
	}
	const lines, size = 20, 16 << 10
	var tail []string
	for l, err := range k.Logs(ctx, r.Name, deployer.LogOptions{Since: p.CreationTimestamp.Time}) {
		if err != nil {
			break
		}
		if l.Instance != p.Name {
			continue
		}
		if tail = append(tail, printable.LogLine(l.Text[:min(len(l.Text), size/lines)])); len(tail) > lines {
			tail = tail[1:]
		}
	}
	if len(tail) == 0 {
		return ""
	}
	return "\nlast log lines:\n" + strings.Join(tail, "\n")
}
