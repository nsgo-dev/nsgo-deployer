package main

import (
	"errors"
	"sync"

	"github.com/nsgo-dev/nsgo/core"
)

// secretStore is where credentials are kept: the system's, as core.Secrets reaches it. Its functions may wait for the user to unlock it, so they are called away from the engine's goroutine.
type secretStore interface {
	Get(account string) (value string, ok bool, err error)
	Set(account, value string) error
	Delete(account string) error
}

// vault is the secret store, except that a login stays in memory where the system keeps no secrets. A login changes as it is renewed, away from the engine's goroutine, so it cannot be in app.memory.
type vault struct {
	secretStore
	mu   sync.Mutex
	held map[string]string
}

func (v *vault) Get(account string) (string, bool, error) {
	v.mu.Lock()
	value, ok := v.held[account]
	v.mu.Unlock()
	if ok {
		return value, true, nil
	}
	return v.secretStore.Get(account)
}

func (v *vault) Delete(account string) error {
	v.mu.Lock()
	delete(v.held, account)
	v.mu.Unlock()
	return v.secretStore.Delete(account)
}

// keep saves a login.
func (v *vault) keep(account, value string) error {
	err := v.Set(account, value)
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case err == nil:
		// One held since the store was away would win over the one just saved.
		delete(v.held, account)
	case errors.Is(err, core.ErrSecretsUnavailable):
		v.held[account] = value
	default:
		return err
	}
	return nil
}

// storeError is a failure of the system's secret store rather than of the platform.
type storeError struct{ error }
