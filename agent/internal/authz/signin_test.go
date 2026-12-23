package authz

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type kindsFake struct {
	kinds []string
	err   error
}

func (f kindsFake) GetUserAccessKinds(context.Context, uuid.UUID) ([]string, error) {
	return f.kinds, f.err
}

func TestCheckSignIn(t *testing.T) {
	tests := []struct {
		name  string
		kinds []string
		want  Access
	}{
		{"allow rule", []string{"allow"}, AccessAllowed},
		{"block wins over allow", []string{"allow", "block"}, AccessBlocked},
		{"block alone", []string{"block"}, AccessBlocked},
		{"no rule (allow rule removed, or user gone)", nil, AccessNotAllowlisted},
	}
	for _, tt := range tests {
		got, err := CheckSignIn(context.Background(), kindsFake{kinds: tt.kinds}, uuid.New())
		if err != nil || got != tt.want {
			t.Errorf("%s: got %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
	got, err := CheckSignIn(context.Background(), kindsFake{err: errors.New("db down")}, uuid.New())
	if err == nil || got == AccessAllowed {
		t.Errorf("query error: got %q, %v; must be an error and never allowed", got, err)
	}
}
