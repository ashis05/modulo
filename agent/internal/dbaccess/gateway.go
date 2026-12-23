package dbaccess

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"sort"
	"strings"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// The gateway container. One per database, only while a window is open.
// It lives on the project network and nowhere else, carries no modulo.app label
// (so deploy reconcile and app delete never treat it as an app) and no
// modulo.database label (so database reconcile never reports it as an orphan
// database). modulo.project keeps RemoveProjectNetworkIfUnused from removing the
// network under it.
const (
	// LabelGateway holds the database id.
	LabelGateway = "modulo.gateway"
	// KindGateway is the value of modulo.kind on gateway containers.
	KindGateway = "gateway"
	// labelSpec holds a hash of what the container was made from, so a changed
	// image or setting recreates it.
	labelSpec = "modulo.gateway.spec"

	gatewayListen = ":8080"
)

type grantRow = db.ListOpenGrantsForDatabaseRow

func uuidNull() uuid.NullUUID { return uuid.NullUUID{} }

// GatewayName is the container name of a database's gateway.
func GatewayName(databaseID uuid.UUID) string { return "modulo-dbgate-" + shortID(databaseID) }

// upstreamFor is the one fixed address the gateway dials.
func upstreamFor(row db.Database) (string, error) {
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		return row.ContainerName.String + ":5432", nil
	case contracts.DatabaseRedis:
		return row.ContainerName.String + ":6379", nil
	}
	return "", fmt.Errorf("unknown database kind %q", row.Kind)
}

// BuildGatewaySpec builds the gateway's spec from the database row and the
// agent's configuration, and checks it with GatewayHardeningProblems. The env is
// exactly the four settings the gateway needs: no secret, no credential.
func (s *Service) BuildGatewaySpec(row db.Database) (dockerx.ContainerSpec, error) {
	if s.Routes == nil {
		return dockerx.ContainerSpec{}, ErrNotConfigured
	}
	upstream, err := upstreamFor(row)
	if err != nil {
		return dockerx.ContainerSpec{}, err
	}
	env := []string{
		"ACCESS_AUD=" + s.Cfg.AccessAUD,
		"ACCESS_ISSUER=https://" + s.Cfg.AccessTeamDomain,
		"GATEWAY_HOST=" + s.Routes.Host(row.GatewayLabel),
		"UPSTREAM=" + upstream,
	}
	sort.Strings(env)
	spec := dockerx.ContainerSpec{
		Name:            GatewayName(row.ID),
		Image:           s.Cfg.DBGateImage,
		User:            "65534:65534",
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       dockerx.GatewayPids,
		Memory:          dockerx.GatewayMemory,
		NanoCPUs:        dockerx.GatewayNanoCPUs,
		Network:         dockerx.NetworkName(row.ProjectID.String()),
		Env:             env,
		LogConfig:       deploy.LogConfig(),
		Mounts: []dockerx.Mount{{
			Source: s.volume(), Target: "/grants", ReadOnly: true, Subpath: row.GatewayLabel,
		}},
		RestartPolicy: "unless-stopped",
	}
	sum := sha256.Sum256([]byte(spec.Image + "\x00" + strings.Join(env, "\x00") + "\x00" + spec.Network + "\x00" + row.GatewayLabel))
	spec.Labels = map[string]string{
		contracts.LabelProject: row.ProjectID.String(),
		contracts.LabelKind:    KindGateway,
		LabelGateway:           row.ID.String(),
		labelSpec:              hex.EncodeToString(sum[:8]),
	}
	if p := dockerx.GatewayHardeningProblems(spec); len(p) > 0 {
		return spec, fmt.Errorf("internal error: the gateway spec is not hardened: %v", p)
	}
	for _, l := range []string{contracts.LabelApp, contracts.LabelDeployment, contracts.LabelDatabase} {
		if contracts.HasLabel(spec.Labels, l) {
			return spec, fmt.Errorf("internal error: the gateway must not carry label %s", l)
		}
	}
	return spec, nil
}

// convergeGateway makes the grants file, the gateway container and the route
// exist exactly while a window is open, from the rows alone.
func (s *Service) convergeGateway(ctx context.Context, row db.Database, grants []grantRow) error {
	if len(grants) == 0 {
		return s.removeGateway(ctx, row)
	}
	return s.ensureGateway(ctx, row, grants)
}

func (s *Service) ensureGateway(ctx context.Context, row db.Database, grants []grantRow) error {
	spec, err := s.BuildGatewaySpec(row)
	if err != nil {
		return err
	}
	certs, err := s.certsBody(ctx)
	if err != nil {
		return err
	}
	list := make([]Grant, 0, len(grants))
	for _, g := range grants {
		if _, ok := NormEmail(g.Email); !ok {
			continue // never in the file: HandleOpen fails such a window
		}
		list = append(list, grantFor(g))
	}
	// Files first: the gateway refuses everything until it has both.
	if err := s.Files.WriteCerts(row.GatewayLabel, certs); err != nil {
		return err
	}
	if err := s.Files.WriteGrants(row.GatewayLabel, list); err != nil {
		return err
	}
	idx, err := s.AssignSubnet(ctx, row.ProjectID)
	if err != nil {
		return fmt.Errorf("project network: %w", err)
	}
	if _, _, err := deploy.EnsureProjectNetwork(ctx, s.Docker, s.Cfg.TraefikContainer, row.ProjectID, idx); err != nil {
		return err
	}
	if err := s.ensureContainer(ctx, row, spec); err != nil {
		return err
	}
	// The route last: it only ever points at a gateway that exists.
	return s.Routes.Write(ctx, row.GatewayLabel, spec.Name)
}

func (s *Service) ensureContainer(ctx context.Context, row db.Database, spec dockerx.ContainerSpec) error {
	infos, err := s.Docker.ListByLabel(ctx, map[string]string{LabelGateway: row.ID.String()})
	if err != nil {
		return fmt.Errorf("list gateways: %w", err)
	}
	for _, c := range infos {
		keep := c.Name == spec.Name && c.Running && c.Image == spec.Image &&
			contracts.LabelValueOf(c.Labels, labelSpec) == spec.Labels[labelSpec] && len(c.Networks) == 1 && c.Networks[0] == spec.Network
		if keep {
			return nil
		}
	}
	if err := s.Docker.RemoveKeepVolumes(ctx, spec.Name); err != nil {
		return fmt.Errorf("remove old gateway: %w", err)
	}
	for _, c := range infos {
		if c.Name != spec.Name {
			if err := s.Docker.RemoveKeepVolumes(ctx, c.Name); err != nil {
				return fmt.Errorf("remove old gateway: %w", err)
			}
		}
	}
	// The image is pinned by digest and normally already on the host (its
	// `docker compose pull`). The agent holds no registry login, so a private
	// image cannot be pulled here: pull only when it is truly absent.
	if ok, err := s.Docker.ImageExists(ctx, spec.Image); err != nil || !ok {
		if err := s.Docker.PullImage(ctx, spec.Image, dockerx.PullAuth{}); err != nil {
			return fmt.Errorf("pull gateway image: %w", err)
		}
	}
	if _, err := s.Docker.CreateAndStart(ctx, spec); err != nil {
		return fmt.Errorf("start gateway: %w", err)
	}
	return nil
}

// removeGateway takes everything down, in the order that cuts access fastest:
// the route (no new connections), an empty grants file (the gateway cuts live
// ones within seconds), the container, then the files. Every step is safe to
// repeat and works whether or not the desktop settings are present.
func (s *Service) removeGateway(ctx context.Context, row db.Database) error {
	var errs []error
	if s.Routes != nil {
		if err := s.Routes.Delete(ctx, row.GatewayLabel); err != nil {
			errs = append(errs, err)
		}
	}
	if s.Files.Exists(row.GatewayLabel) {
		if err := s.Files.WriteGrants(row.GatewayLabel, nil); err != nil {
			errs = append(errs, err)
		}
	}
	if err := s.removeContainers(ctx, row.ID); err != nil {
		errs = append(errs, err)
	} else if err := s.Files.Delete(row.GatewayLabel); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// removeContainers removes every gateway container of the database, found by
// label and by the derived name. It never removes a volume.
func (s *Service) removeContainers(ctx context.Context, databaseID uuid.UUID) error {
	if s.Docker == nil {
		return nil
	}
	infos, err := s.Docker.ListByLabel(ctx, map[string]string{LabelGateway: databaseID.String()})
	if err != nil {
		return fmt.Errorf("list gateways: %w", err)
	}
	names := map[string]bool{}
	for _, c := range infos {
		names[c.Name] = true
	}
	var errs []error
	for n := range names {
		if err := s.Docker.RemoveKeepVolumes(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("remove gateway: %w", err))
		}
	}
	return errors.Join(errs...)
}

// volume is the grants volume name (a test points it at its own volume).
func (s *Service) volume() string {
	if s.Volume != "" {
		return s.Volume
	}
	return runtimenames.Get().GrantsVolume
}

// certsBody returns the Access certs to hand to a gateway: the last good copy,
// fetched now if there is none yet. A gateway without certs refuses everything,
// so there is no point starting one.
func (s *Service) certsBody(ctx context.Context) ([]byte, error) {
	if s.Certs == nil {
		return nil, errors.New("no Access certs source is set")
	}
	if b := s.Certs.Current(); b != nil {
		return b, nil
	}
	b, err := s.Certs.Refresh(ctx)
	if err != nil && b == nil {
		return nil, fmt.Errorf("the Access certs are not available: %w", err)
	}
	return b, nil
}
