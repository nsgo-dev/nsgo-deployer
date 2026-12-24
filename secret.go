package deployer

import (
	"fmt"
	"io"
	"log/slog"
)

const hidden = "[secret]"

// Secret hides its value from fmt, slog and JSON. The zero value means "keep what is already on the platform".
type Secret struct{ value *string }

// NewSecret wraps a value to set on the platform.
func NewSecret(value string) Secret { return Secret{&value} }

// Reveal returns the value, and false if the secret is to be kept as it is. It is for Target implementations.
func (s Secret) Reveal() (value string, ok bool) {
	if s.value == nil {
		return "", false
	}
	return *s.value, true
}

// Format implements fmt.Formatter for every verb, so %#v and %x cannot print the value either.
func (s Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, hidden) }

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value { return slog.StringValue(hidden) }

// MarshalJSON implements json.Marshaler.
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + hidden + `"`), nil }
