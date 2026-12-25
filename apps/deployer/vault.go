package main

import (
	"sync"
)

// secretStore is where credentials are kept: the system's, as core.Secrets reaches it. Its functions may wait for the user to unlock it, so they are called away from the engine's goroutine.
type secretStore interface {
	Get(account string) (value string, ok bool, err error)
	Set(account, value string) error
	Delete(account string) error
}

// vault is the secret store, except that a login the system does not keep stays in memory. A login changes as it is renewed, away from the engine's goroutine, so it cannot be in app.memory.
type vault struct {
	secretStore
	refused func() // called, on any goroutine, when a login is held
	mu      sync.Mutex
	held    map[string]string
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

// keep saves a login, or holds it where the store does not take it, for whatever reason.
func (v *vault) keep(account, value string) error {
	err := v.Set(account, value)
	v.mu.Lock()
	if err == nil {
		// One held since the store was away would win over the one just saved.
		delete(v.held, account)
	} else {
		v.held[account] = value
	}
	v.mu.Unlock()
	if err != nil {
		v.refused()
	}
	return nil
}

// holding reports whether a login is only in memory.
func (v *vault) holding() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.held) > 0
}

// storeError is a failure of the system's secret store rather than of the platform.
type storeError struct{ error }
