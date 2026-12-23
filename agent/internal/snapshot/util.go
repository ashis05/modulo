package snapshot

import (
	"encoding/hex"

	"github.com/jackc/pgx/v5"

	"github.com/ashis05/modulo/agent/internal/backup"
)

var pgxNoRows = pgx.ErrNoRows

func hexs(b []byte) string { return hex.EncodeToString(b) }

func fingerprint(recipient string) string { return backup.Fingerprint(recipient) }
