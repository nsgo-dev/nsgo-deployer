package fly

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/superfly/fly-go"

	"github.com/nsgo-dev/nsgo-deployer"
)

const (
	// leaseTTL is how long a crashed deploy keeps others out.
	leaseTTL     = 30 * time.Second
	leaseRefresh = 10 * time.Second
	// maxLeaseWait covers Fly's default lease of 60 seconds.
	maxLeaseWait = 61 * time.Second
)

// leases holds the Machine leases of one apply and keeps them alive.
type leases struct {
	mu     sync.Mutex
	nonces map[string]string
	stop   context.CancelFunc
	idle   chan struct{}
}

func (l *leases) nonce(id string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nonces[id]
}

func (l *leases) forget(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.nonces, id)
}

func (l *leases) hold(ctx context.Context, c *client, app, id, nonce string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nonces == nil {
		l.nonces = map[string]string{}
		ctx, l.stop = context.WithCancel(ctx)
		l.idle = make(chan struct{})
		go l.refresh(ctx, c, app)
	}
	l.nonces[id] = nonce
}

func (l *leases) held() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.nonces)
}

func (l *leases) refresh(ctx context.Context, c *client, app string) {
	defer close(l.idle)
	for sleep(ctx, leaseRefresh) == nil {
		for id, nonce := range l.held() {
			lease, err := lease(ctx, c, app, id, nonce)
			if err != nil || lease.Data == nil {
				continue // the next round tries again; current_version still guards every update
			}
			l.mu.Lock()
			// A lease that ran out is replaced by a new one with another nonce.
			if _, still := l.nonces[id]; still {
				l.nonces[id] = lease.Data.Nonce
			}
			l.mu.Unlock()
		}
	}
}

// release gives the leases back, also after ctx was cancelled.
func (l *leases) release(ctx context.Context, c *client, app string) {
	if l.stop == nil {
		return
	}
	l.stop()
	<-l.idle
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for id, nonce := range l.held() {
		_ = c.flaps.ReleaseLease(write(ctx), app, id, nonce) // it runs out by itself otherwise
	}
}

// lease takes a lease, or extends the one nonce belongs to. fly-go's AcquireLease is not used because it keeps trying for a minute while someone else holds the lease.
func lease(ctx context.Context, c *client, app, id, nonce string) (*fly.MachineLease, error) {
	out := new(fly.MachineLease)
	return out, c.call(ctx, http.MethodPost, appPath(app, "machines", id, "lease"), map[string]any{"ttl": int(leaseTTL.Seconds()), "description": "deploy by nsgo-deployer"}, out, nonce)
}

func (j *job) lockAll(ctx context.Context) error {
	for _, m := range j.snap.ours {
		if err := j.lock(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// lock leases one planned Machine and checks that it is still the version the plan saw. A deploy that crashed leaves a lease nobody refreshes, so a held lease is waited out once.
func (j *job) lock(ctx context.Context, m *machine) error {
	c := j.t.c
	got, err := lease(ctx, c, j.app, m.ID, "")
	if status(err) == http.StatusConflict {
		held, findErr := c.flaps.FindLease(ctx, j.app, m.ID)
		if findErr != nil && status(findErr) != http.StatusNotFound {
			return findErr
		}
		if findErr == nil && held.Data != nil {
			until := time.Unix(held.Data.ExpiresAt+1, 0)
			if time.Until(until) > maxLeaseWait {
				return j.refused(err)
			}
			j.say(-1, "%s is leased by another deploy until %s; waiting", m.resource(), until.Format(time.TimeOnly))
			if err := sleep(ctx, time.Until(until)); err != nil {
				return err
			}
		}
		got, err = lease(ctx, c, j.app, m.ID, "")
	}
	if err != nil {
		return j.refused(fmt.Errorf("lease %s: %w", m.resource(), err))
	}
	if got.Data == nil {
		return fmt.Errorf("lease %s: Fly sent no lease", m.resource())
	}
	j.leases.hold(ctx, c, j.app, m.ID, got.Data.Nonce)
	if v := got.Data.Version; v != "" && v != m.version() {
		return fmt.Errorf("%w: %s was changed", deployer.ErrStale, m.resource())
	}
	return nil
}
