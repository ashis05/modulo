package cratemgr

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/garage"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
)

// keyRef is a row's key: the public id, the sealed secret and the agent key id it was
// sealed with.
type keyRef struct {
	GarageID string
	Sealed   []byte
	KeyID    string
}

// resealer stores a fresh sealed key in the row with a compare-and-set against the
// garage_key_id the row has now (expected, "" for none). won is false when another
// attempt got there first; the row's current key comes back either way.
type resealer func(ctx context.Context, expected string, next keyRef) (cur keyRef, won bool, err error)

// errKeyIDUnusable means Garage will never accept this id with this secret: it was
// deleted once (409 forever), or it exists with another secret, or it is malformed.
// The caller replaces the key with a fresh id.
var errKeyIDUnusable = errors.New("the key id cannot be used")

// provisionKey makes sure the row holds a sealed key and that key exists in Garage.
// It is the ONLY place a key is imported, and it always seals first:
//
//  1. no key in the row (or an unusable one): generate a fresh id and secret, seal the
//     secret and store it in the row in one compare-and-set; only then
//  2. open the sealed secret and import the key (a retry after a crash finds the key
//     already there and checks its secret with GetKeyInfo, never logging it).
//
// So a crash at any point leaves either nothing in Garage or a key whose secret is in
// the row. A deleted id is never reused: the key is replaced under a fresh id.
func (s *Service) provisionKey(ctx context.Context, name string, cur keyRef, reseal resealer) (keyRef, secrets.Secret, error) {
	replace := cur.GarageID == "" || len(cur.Sealed) == 0
	for attempt := 0; attempt < 4; attempt++ {
		if replace {
			id, secret, err := newKey()
			if err != nil {
				return cur, secrets.Secret{}, err
			}
			sealed, keyID, err := s.Sealer.SealOwn([]byte(secret))
			if err != nil {
				return cur, secrets.Secret{}, fmt.Errorf("seal key: %w", err)
			}
			got, won, err := reseal(ctx, cur.GarageID, keyRef{GarageID: id, Sealed: sealed, KeyID: keyID})
			if err != nil {
				return cur, secrets.Secret{}, fmt.Errorf("store sealed key: %w", err)
			}
			cur = got
			if !won {
				// Another attempt stored a key first: use that one if it is usable.
				replace = cur.GarageID == "" || len(cur.Sealed) == 0
				continue
			}
			replace = false
		}
		sec, err := s.Sealer.OpenSealed(cur.Sealed, cur.KeyID)
		if err != nil {
			return cur, secrets.Secret{}, queue.Permanent(errors.New("the sealed key cannot be opened (did the agent key change?)"))
		}
		// Already in Garage (the usual case on a repeat and in every reconcile pass):
		// nothing to import, but only if it is OUR key (same secret). The secret from
		// Garage stays in memory and is compared in constant time, never logged.
		k, gerr := s.Garage.GetKey(ctx, cur.GarageID, true)
		switch {
		case gerr == nil && k.HasSecret && sameSecret(k.Secret.Value(), sec.Value()):
			return cur, sec, nil
		case gerr == nil:
			replace = true // the id is used by another secret: never ours to take over
			continue
		case !garage.IsNotFound(gerr):
			return cur, secrets.Secret{}, gerr
		}
		err = s.importKey(ctx, name, cur.GarageID, sec)
		switch {
		case err == nil:
			return cur, sec, nil
		case errors.Is(err, errKeyIDUnusable):
			replace = true
		default:
			return cur, secrets.Secret{}, err
		}
	}
	return cur, secrets.Secret{}, errors.New("could not provision a key after several fresh ids")
}

// importKey imports one key. Callers go through provisionKey, which has already
// sealed the secret into the row (a test enforces that this is the only call).
func (s *Service) importKey(ctx context.Context, name, id string, secret secrets.Secret) error {
	if !ValidKeyID(id) || !ValidKeySecret(secret.Value()) {
		return errKeyIDUnusable
	}
	err := s.Garage.ImportKey(ctx, name, id, secret)
	if err == nil {
		return nil
	}
	if !garage.IsConflict(err) {
		return err
	}
	// The id is used. If it is OUR key (a retry after a crash between the import and
	// whatever came next), its stored secret matches. A deleted id answers 404 here and
	// can never be imported again.
	k, gerr := s.Garage.GetKey(ctx, id, true)
	if garage.IsNotFound(gerr) {
		return errKeyIDUnusable
	}
	if gerr != nil {
		return gerr
	}
	if k.HasSecret && sameSecret(k.Secret.Value(), secret.Value()) {
		return nil
	}
	return errKeyIDUnusable
}
