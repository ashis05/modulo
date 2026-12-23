package backup

import (
	"errors"

	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/secrets"
)

// New builds the backup service from the agent's shared toolbox.
func New(d deps.Deps) *Service {
	s := &Service{Q: d.Q, Log: d.Log, DB: d.Q, Pool: d.Pool, Docker: d.Docker, MaxBytes: d.Config.BackupMaxBytes}
	if ex, ok := d.Docker.(StreamExecer); ok && d.Docker != nil {
		s.Exec = ex
	}
	s.Sys = SystemConfig{DBContainer: d.Config.DBContainer, DBUser: d.Config.DBUser, DBName: d.Config.DBName, KeysDir: d.Config.KeysDir,
		SecretsDir: d.Config.SecretsDir, RoutesDir: d.Config.TraefikRoutesDir}
	if d.Q != nil {
		s.SQ = d.Q
		s.Schedule = &Schedule{Q: d.Q, Log: d.Log}
		if d.Pool != nil {
			s.Schedule.Register(s.ProjectSource())
			s.Schedule.Register(s.RestoreSweepSource())
		}
	}
	if d.Secrets != nil {
		s.Open = d.Secrets.OpenSealed
	} else {
		s.Open = func([]byte, string) (secrets.Secret, error) { return secrets.Secret{}, errors.New("no agent key") }
	}
	return s
}
