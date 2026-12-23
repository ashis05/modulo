// Package secrets holds the agent's keypair and opens the sealed env var
// values the panel stores. Only this process can decrypt them; a value
// never leaves it except as a container env var.
package secrets

import "log/slog"

// Secret is an opened env var value. It prints as [redacted] however it is
// formatted or logged; call Value where the real string is needed.
type Secret struct{ v string }

// NewSecret wraps a string.
func NewSecret(v string) Secret { return Secret{v: v} }

// Value returns the real string. Use it only to build the container env.
func (s Secret) Value() string { return s.v }

func (Secret) String() string               { return "[redacted]" }
func (Secret) GoString() string             { return "[redacted]" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue("[redacted]") }
