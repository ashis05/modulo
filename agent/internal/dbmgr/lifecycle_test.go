package dbmgr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

var allKinds = []struct{ kind, version string }{
	{"postgres", "17"}, {"postgres", "18"}, {"redis", "7"}, {"redis", "8"},
}

// The offered versions must equal the image table, both ways.
func TestOfferedVersionsEqualImagesTable(t *testing.T) {
	for _, k := range []contracts.DatabaseKind{contracts.DatabasePostgres, contracts.DatabaseRedis} {
		offered := map[string]bool{}
		for _, v := range contracts.DatabaseVersions(k) {
			offered[v] = true
			if _, err := ImageFor(string(k), v); err != nil {
				t.Errorf("%s %s is offered but has no image: %v", k, v, err)
			}
		}
		for _, im := range Images {
			if im.Kind == k && !offered[im.Version] {
				t.Errorf("%s %s has an image but is not offered", k, im.Version)
			}
		}
	}
	for _, im := range Images {
		if !strings.Contains(im.Ref, "@sha256:") {
			t.Errorf("%s is not pinned by digest", im.Ref)
		}
		if dockerx.IsRootUser(im.User) || !strings.Contains(im.User, ":") {
			t.Errorf("%s user %q", im.Ref, im.User)
		}
		want := "/data"
		if im.Kind == contracts.DatabasePostgres {
			want = "/var/lib/postgresql"
			if im.Version == "17" {
				want = "/var/lib/postgresql/data"
			}
		}
		if im.Mount != want {
			t.Errorf("%s mount %s, want %s", im.Ref, im.Mount, want)
		}
	}
}

func TestSpecTable(t *testing.T) {
	for _, k := range allKinds {
		for _, mem := range []int32{512, 256} {
			f := newFixture(t, k.kind, k.version)
			f.row.MemoryMb = mem
			img, _ := ImageFor(k.kind, k.version)
			spec := BuildSpec(f.row, img, Creds{PGThrowaway: "x", AdminHash: "a", AppHash: "b", RoHash: "c", RwHash: "d"})
			if p := CheckSpec(spec, img); len(p) > 0 {
				t.Fatalf("%s %s %d: %v", k.kind, k.version, mem, p)
			}
			if spec.Mounts[0].Target != img.Mount || spec.Mounts[0].Source != f.row.VolumeName.String {
				t.Errorf("mount %+v", spec.Mounts)
			}
			if spec.Name != f.row.ContainerName.String || spec.Aliases[0] != "main-db" || spec.Aliases[1] != spec.Name {
				t.Errorf("names %q %v", spec.Name, spec.Aliases)
			}
			if _, has := spec.Labels[contracts.LabelApp]; has {
				t.Error("a database must not carry modulo.app")
			}
			if spec.Network != dockerx.NetworkName(f.row.ProjectID.String()) || spec.Memory != int64(mem)<<20 {
				t.Errorf("network/memory %q %d", spec.Network, spec.Memory)
			}
			if spec.Healthcheck == nil || spec.StopTimeout == nil || spec.RestartPolicy != "unless-stopped" {
				t.Error("health check, stop timeout or restart policy missing")
			}
			joined := strings.Join(spec.Cmd, " ")
			if k.kind == "postgres" {
				wantShared, wantConn := "shared_buffers=128MB", "max_connections=50"
				if mem == 256 {
					wantShared, wantConn = "shared_buffers=64MB", "max_connections=30"
				}
				if !strings.Contains(joined, wantShared) || !strings.Contains(joined, wantConn) {
					t.Errorf("postgres cmd for %d MB: %s", mem, joined)
				}
				if spec.ShmSize != 64<<20 || spec.Tmpfs["/var/run/postgresql"] == "" {
					t.Error("postgres needs shm and the socket tmpfs")
				}
			} else {
				want := "--maxmemory 384mb" // 75% of the limit
				if mem == 256 {
					want = "--maxmemory 192mb"
				}
				if !strings.Contains(joined, want) || !strings.Contains(joined, "--appendonly yes") {
					t.Errorf("redis cmd for %d MB: %s", mem, joined)
				}
				if !strings.Contains(spec.Env[0], "user default off") || strings.Contains(spec.Env[0], "nopass +") {
					t.Error("redis ACL")
				}
				if !strings.Contains(joined, AppHashFile) {
					t.Error("redis start command must apply the rotated app hash")
				}
			}
		}
	}
}

// A mount at the wrong target (or none) must be reported, because Docker would
// create an anonymous volume that holds the data.
func TestCheckSpecCatchesWrongMount(t *testing.T) {
	f := newFixture(t, "redis", "8")
	img, _ := ImageFor("redis", "8")
	spec := BuildSpec(f.row, img, Creds{})
	spec.Mounts[0].Target = "/somewhere"
	if len(CheckSpec(spec, img)) == 0 {
		t.Fatal("wrong target not caught")
	}
	spec.Mounts = nil
	if len(CheckSpec(spec, img)) == 0 {
		t.Fatal("no mount not caught")
	}
}

func TestRedisACLHoldsHashesOnly(t *testing.T) {
	acl := RedisACL(Creds{AdminHash: sha256Hex("p1"), AppHash: sha256Hex("p2"), RoHash: sha256Hex("p3"), RwHash: sha256Hex("p4")})
	for _, p := range []string{"p1", "p2", "p3", "p4"} {
		if strings.Contains(acl, ">"+p) || strings.Contains(acl, " "+p+" ") {
			t.Fatalf("plaintext %s in ACL", p)
		}
	}
	for _, want := range []string{"user default off", "user app on #", "user modulo_ro on #", "user modulo_rw on #", "user modulo_health on nopass resetkeys -@all +ping", "-@admin -debug"} {
		if !strings.Contains(acl, want) {
			t.Errorf("ACL lacks %q", want)
		}
	}
	if strings.Contains(acl, "+info") {
		t.Error("modulo_ro must not have +info")
	}
}

func TestCreateHappyPath(t *testing.T) {
	for _, k := range allKinds {
		f := newFixture(t, k.kind, k.version)
		if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
			t.Fatal(err)
		}
		f.requireStatus("ready")
		row := f.st.snapshot()
		if row.Health.String != "healthy" || !row.ImageRef.Valid || row.SealedPassword == nil || row.SealedRoPassword == nil || row.SealedRwPassword == nil {
			t.Fatalf("row after create: %+v", row)
		}
		if (k.kind == "redis") != (row.SealedAdminPassword != nil) {
			t.Fatal("only redis stores an admin password")
		}
		c := f.dk.Containers[row.ContainerName.String]
		if c == nil || !c.Running {
			t.Fatal("container not running")
		}
		if !strings.Contains(c.Spec.Image, "@sha256:") {
			t.Error("image not digest-pinned")
		}
		if _, ok := f.dk.Volumes[row.VolumeName.String]; !ok || f.dk.Volumes[row.VolumeName.String].Labels[contracts.LabelDatabase] != row.ID.String() {
			t.Error("volume missing or unlabelled")
		}
		if len(f.dk.ExecCalls) == 0 {
			t.Fatal("init did not run")
		}
		if k.kind == "postgres" {
			in := f.dk.ExecCalls[0].Stdin
			if !strings.Contains(in, "CREATE DATABASE app OWNER app") || !strings.Contains(in, "ALTER ROLE modulo_admin PASSWORD NULL") {
				t.Errorf("init script: %s", in)
			}
		}
		f.assertNoSecretInArgvOrEnv()
		if len(f.st.audits) != 1 || f.st.audits[0].Action != "database.created" || !f.st.audits[0].ActorID.Valid {
			t.Errorf("audit %+v", f.st.audits)
		}
		if len(f.dk.VolumesRemovedByRemove) != 0 || f.count("Remove") != 0 {
			t.Fatal("create used Remove")
		}
	}
}

func TestCreateTwiceIsIdempotent(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	ctx := context.Background()
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	first := f.st.snapshot().SealedPassword
	if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	if f.count("CreateAndStart") != 1 || !bytes.Equal(first, f.st.snapshot().SealedPassword) || len(f.st.audits) != 1 {
		t.Fatal("a second create on a ready database did something")
	}
}

// The central property: kill the job at ANY Docker or store call, run it again,
// and it converges without ever touching the volume's data.
func TestCreateCrashAtEveryStepConverges(t *testing.T) {
	docker := []string{"EnsureNetwork", "ConnectNetwork", "EnsureVolume", "PullImage", "InspectImageUser", "ListByLabel", "RemoveKeepVolumes", "CreateAndStart", "InspectState", "Exec"}
	for _, k := range allKinds {
		for _, m := range docker {
			f := newFixture(t, k.kind, k.version)
			f.dk.Fail = map[string]error{m: errors.New("boom")}
			err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
			if err == nil {
				t.Fatalf("%s %s: no error when %s fails", k.kind, k.version, m)
			}
			if st := f.st.snapshot().Status; st != "error" {
				t.Fatalf("%s: status after a failed create is %q", m, st)
			}
			if strings.Contains(f.st.snapshot().Error.String, "boom") {
				t.Fatal("the error text of Docker leaked into databases.error")
			}
			pwBefore := f.passwords()
			f.dk.Fail = map[string]error{}
			if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
				t.Fatalf("%s %s: retry after %s: %v", k.kind, k.version, m, err)
			}
			f.requireStatus("ready")
			if got := f.passwords(); len(pwBefore) > 0 && strings.Join(got, ",") != strings.Join(pwBefore, ",") {
				t.Fatalf("%s: the retry changed the sealed passwords", m)
			}
			if len(f.dk.VolumesRemovedByRemove) != 0 || f.count("Remove") != 0 {
				t.Fatalf("%s: Remove was called", m)
			}
			if _, ok := f.dk.Volumes[f.row.VolumeName.String]; !ok {
				t.Fatalf("%s: the volume is gone", m)
			}
			f.assertNoSecretInArgvOrEnv()
		}
	}
}

func TestCreateCrashAfterSealingReusesPasswords(t *testing.T) {
	f := newFixture(t, "postgres", "17")
	f.dk.Fail = map[string]error{"PullImage": errors.New("registry down")}
	_ = f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	sealed := f.st.snapshot().SealedPassword
	if sealed == nil {
		t.Fatal("passwords must be stored before any container exists")
	}
	if f.count("CreateAndStart") != 0 {
		t.Fatal("a container exists before the passwords were stored")
	}
	f.dk.Fail = nil
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sealed, f.st.snapshot().SealedPassword) {
		t.Fatal("retry generated new passwords")
	}
}

func TestCreateLostCompareAndSetReloads(t *testing.T) {
	f := newFixture(t, "postgres", "17")
	// Another attempt wins the compare-and-set between our read and write.
	other := &fakeSealer{n: 100}
	for i, set := range []*[]byte{&f.st.row.SealedPassword, &f.st.row.SealedRoPassword, &f.st.row.SealedRwPassword} {
		b, k, _ := other.SealOwn([]byte{byte('a' + i)})
		*set = b
		f.st.row.KeyID = pgtype.Text{String: k, Valid: true}
	}
	img, _ := ImageFor("postgres", "17")
	f.st.row.ImageRef = pgtype.Text{String: img.Ref, Valid: true}
	stale := f.row // no secrets: what the loser read
	got, err := f.svc.ensureSecrets(context.Background(), stale, img)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.SealedPassword, f.st.row.SealedPassword) {
		t.Fatal("the loser did not adopt the winner's passwords")
	}
}

func TestCreateKeepsAHealthyContainerOnRetry(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	f.st.failOn["TransitionDatabaseStatus"] = errors.New("db blip") // dies at the very last step
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err == nil {
		t.Fatal("expected an error")
	}
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	if f.count("CreateAndStart") != 1 || f.count("RemoveKeepVolumes") != 1 {
		// RemoveKeepVolumes is called once on the first run (nothing there yet).
		t.Fatalf("a working database was recreated: create %d, removeKeep %d", f.count("CreateAndStart"), f.count("RemoveKeepVolumes"))
	}
}

func TestCreateRecreatesAContainerWithAnotherImageButKeepsTheVolume(t *testing.T) {
	f := newFixture(t, "redis", "7")
	img, _ := ImageFor("redis", "7")
	// A leftover container of ours, running something else, on our labelled volume.
	_ = f.dk.EnsureVolume(context.Background(), f.row.VolumeName.String, map[string]string{contracts.LabelDatabase: f.row.ID.String()})
	f.dk.Networks = map[string]dockerx.NetworkSpec{dockerx.NetworkName(f.row.ProjectID.String()): {}}
	_, _ = f.dk.CreateAndStart(context.Background(), dockerx.ContainerSpec{
		Name: f.row.ContainerName.String, Image: "redis:old",
		Network: dockerx.NetworkName(f.row.ProjectID.String()),
		Labels:  map[string]string{contracts.LabelDatabase: f.row.ID.String()},
		Mounts:  []dockerx.Mount{{Source: f.row.VolumeName.String, Target: img.Mount}},
	})
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.dk.Volumes[f.row.VolumeName.String]; !ok || len(f.dk.VolumesRemovedByRemove) != 0 {
		t.Fatal("recreating the container lost the volume")
	}
	if f.dk.Containers[f.row.ContainerName.String].Spec.Image != img.Ref {
		t.Fatal("not recreated from the table image")
	}
}

func TestCreateUnhealthyIsAHandledError(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	f.dk.Health = map[string]string{f.row.ContainerName.String: "unhealthy"}
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatalf("an unhealthy container is a handled result, got %v", err)
	}
	f.requireStatus("error")
	if !strings.Contains(f.st.snapshot().Error.String, "healthy") {
		t.Errorf("error text %q", f.st.snapshot().Error.String)
	}
	if _, ok := f.dk.Containers[f.row.ContainerName.String]; !ok {
		t.Fatal("the container must stay for inspection")
	}
	if _, ok := f.dk.Volumes[f.row.VolumeName.String]; !ok {
		t.Fatal("a failed create removed the volume")
	}
	// Retry works once it is healthy.
	f.dk.Health = nil
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
}

func TestCreateRootImageRefused(t *testing.T) {
	saved := Images[0]
	defer func() { Images[0] = saved }()
	Images[0].User = "0:0"
	f := newFixture(t, "postgres", "17")
	err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("want a permanent refusal, got %v", err)
	}
	if f.count("CreateAndStart") != 0 {
		t.Fatal("a root container was started")
	}
}

func TestCreateDoesNotOverwriteDeleting(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	f.st.beforeTransition = func(s *fakeStore, to string) {
		if to == "ready" {
			s.mu.Lock()
			s.row.Status = "deleting" // the panel marked it while we were creating
			s.mu.Unlock()
		}
	}
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("deleting")
	if len(f.st.audits) != 0 {
		t.Fatal("audited a creation that did not happen")
	}
}

func TestCreateAuthorization(t *testing.T) {
	// viewer refused
	f := newFixture(t, "postgres", "18")
	f.st.role = "viewer"
	err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	if err == nil || !queue.IsPermanent(err) || f.count("CreateAndStart") != 0 {
		t.Fatalf("viewer: %v", err)
	}
	// no requester and not modulo.yml: refused
	f = newFixture(t, "postgres", "18")
	if err := f.svc.HandleCreate(context.Background(), f.systemJob(contracts.JobDatabaseCreate)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("system job on a panel database: %v", err)
	}
	// modulo.yml with a source app: allowed, audit has no actor and says via
	f = newFixture(t, "redis", "7")
	f.st.row.CreatedVia = "modulo_yml"
	f.st.row.SourceAppID.Valid = true
	if err := f.svc.HandleCreate(context.Background(), f.systemJob(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	if f.st.audits[0].ActorID.Valid || !strings.Contains(string(f.st.audits[0].Metadata), `"via":"modulo_yml"`) {
		t.Fatalf("audit %+v", f.st.audits[0])
	}
	// modulo.yml without a source app: refused
	f = newFixture(t, "redis", "7")
	f.st.row.CreatedVia = "modulo_yml"
	if err := f.svc.HandleCreate(context.Background(), f.systemJob(contracts.JobDatabaseCreate)); err == nil {
		t.Fatal("modulo_yml without source app was accepted")
	}
}

func TestMissingRowIsNotAnError(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	f.st.row = nil
	for _, h := range []queue.Handler{f.svc.HandleCreate, f.svc.HandleRestart, f.svc.HandleDelete, f.svc.HandleRotate} {
		if err := h(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestart(t *testing.T) {
	for _, k := range []string{"postgres", "redis"} {
		f := newFixture(t, k, map[string]string{"postgres": "18", "redis": "8"}[k])
		ctx := context.Background()
		if err := f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate)); err != nil {
			t.Fatal(err)
		}
		f.st.role = "developer"
		if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err != nil {
			t.Fatal(err)
		}
		f.requireStatus("ready")
		if f.count("Stop") != 1 || f.count("StartContainer") != 1 || f.count("CreateAndStart") != 1 || f.count("Remove") != 0 {
			t.Fatalf("%s: stop %d start %d create %d", k, f.count("Stop"), f.count("StartContainer"), f.count("CreateAndStart"))
		}
		f.assertNoSecretInArgvOrEnv()
	}
}

func TestRestartAuthorizationAndState(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	_ = f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	f.st.role = "viewer"
	if err := f.svc.HandleRestart(context.Background(), f.job(contracts.JobDatabaseRestart)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("viewer restart: %v", err)
	}
	f.st.role = "owner"
	f.st.row.Status = "deleting"
	if err := f.svc.HandleRestart(context.Background(), f.job(contracts.JobDatabaseRestart)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("restart of a deleting database: %v", err)
	}
	f.requireStatus("deleting")
}

func TestRestartCrashEverywhereConverges(t *testing.T) {
	for _, m := range []string{"InspectState", "Stop", "StartContainer", "Exec"} {
		f := newFixture(t, "redis", "7")
		ctx := context.Background()
		_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
		f.dk.Fail = map[string]error{m: errors.New("boom")}
		if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err == nil {
			t.Fatalf("%s: no error", m)
		}
		f.requireStatus("error")
		f.dk.Fail = nil
		if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err != nil {
			t.Fatalf("%s retry: %v", m, err)
		}
		f.requireStatus("ready")
		if len(f.dk.VolumesRemovedByRemove) != 0 {
			t.Fatal("volume removed")
		}
	}
	// A job that died while 'restarting' is retried to completion.
	f := newFixture(t, "postgres", "18")
	_ = f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	f.st.row.Status = "restarting"
	if err := f.svc.HandleRestart(context.Background(), f.job(contracts.JobDatabaseRestart)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
}

func TestRestartRecreatesAMissingContainerOnTheSameVolume(t *testing.T) {
	f := newFixture(t, "postgres", "17")
	ctx := context.Background()
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	delete(f.dk.Containers, f.row.ContainerName.String) // the container is gone, the volume is not
	if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err != nil {
		t.Fatal(err)
	}
	f.requireStatus("ready")
	if f.count("CreateAndStart") != 2 || len(f.dk.VolumesRemovedByRemove) != 0 {
		t.Fatal("not recreated on the existing volume")
	}
}

// A missing volume means the data is gone. Never paper over it with an empty database.
func TestRestartWithMissingVolumeDoesNotCreateAnEmptyDatabase(t *testing.T) {
	f := newFixture(t, "postgres", "17")
	ctx := context.Background()
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	delete(f.dk.Containers, f.row.ContainerName.String)
	delete(f.dk.Volumes, f.row.VolumeName.String)
	before := f.count("CreateAndStart")
	if err := f.svc.HandleRestart(ctx, f.job(contracts.JobDatabaseRestart)); err == nil {
		t.Fatal("expected a refusal")
	}
	f.requireStatus("error")
	if f.count("CreateAndStart") != before || f.count("EnsureVolume") != 1 {
		t.Fatal("an empty database was created in place of the lost one")
	}
}

func TestDeleteLeavesNothing(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	ctx := context.Background()
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	f.st.row.Status = "deleting"
	if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err != nil {
		t.Fatal(err)
	}
	if !f.st.deleted || len(f.dk.Containers) > 1 { // the fake keeps a stub for traefik
		t.Fatalf("row deleted %v, containers %v", f.st.deleted, f.dk.RunningNames())
	}
	if _, ok := f.dk.Containers[f.row.ContainerName.String]; ok {
		t.Fatal("container left")
	}
	if len(f.dk.Volumes) != 0 || len(f.dk.Networks) != 0 || !f.st.cleared {
		t.Fatalf("volumes %v networks %v subnet freed %v", f.dk.Volumes, f.dk.Networks, f.st.cleared)
	}
	if len(f.rev.calls) != 1 || f.rev.calls[0] != f.row.ID.String() {
		t.Fatal("desktop logins were not revoked")
	}
	if f.st.audits[len(f.st.audits)-1].Action != "database.deleted" {
		t.Fatal("no delete audit")
	}
}

func TestDeleteRefusals(t *testing.T) {
	// not marked deleting: the job is a request, not a command
	f := newFixture(t, "postgres", "18")
	ctx := context.Background()
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("delete of a ready database: %v", err)
	}
	// admin (not owner) refused
	f.st.row.Status = "deleting"
	for _, role := range []string{"admin", "developer", "viewer"} {
		f.st.role = role
		if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err == nil || !queue.IsPermanent(err) {
			t.Fatalf("%s delete: %v", role, err)
		}
	}
	// no requester refused
	if err := f.svc.HandleDelete(ctx, f.systemJob(contracts.JobDatabaseDelete)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("system delete: %v", err)
	}
	if _, ok := f.dk.Volumes[f.row.VolumeName.String]; !ok || f.st.deleted || f.count("Remove") != 0 {
		t.Fatal("a refused delete touched data")
	}
	// a platform admin passes
	f.st.hasRole, f.st.admin = false, true
	if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteCrashAtEveryStepConverges(t *testing.T) {
	for _, m := range []string{"Stop", "Remove", "RemoveVolume", "ListByLabel", "RemoveNetwork", "DisconnectNetwork"} {
		f := newFixture(t, "redis", "7")
		ctx := context.Background()
		_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
		f.st.row.Status = "deleting"
		f.dk.Fail = map[string]error{m: errors.New("boom")}
		if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err == nil {
			t.Fatalf("%s: no error", m)
		}
		f.requireStatus("deleting") // stays for the queue's retry
		f.dk.Fail = nil
		if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err != nil {
			t.Fatalf("%s retry: %v", m, err)
		}
		if !f.st.deleted || len(f.dk.Volumes) != 0 {
			t.Fatalf("%s: not fully deleted", m)
		}
	}
	// the row is deleted last: if that fails nothing else is left to do
	f := newFixture(t, "redis", "7")
	_ = f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	f.st.row.Status = "deleting"
	f.st.failOn["DeleteDatabase"] = errors.New("boom")
	if err := f.svc.HandleDelete(context.Background(), f.job(contracts.JobDatabaseDelete)); err == nil {
		t.Fatal("expected error")
	}
	if err := f.svc.HandleDelete(context.Background(), f.job(contracts.JobDatabaseDelete)); err != nil || !f.st.deleted {
		t.Fatalf("retry after row delete failed: %v", err)
	}
}

// Only a volume labelled for THIS database can go.
func TestDeleteRefusesAVolumeWithAnotherLabel(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	ctx := context.Background()
	_ = f.svc.HandleCreate(ctx, f.job(contracts.JobDatabaseCreate))
	// (The fake's Remove mirrors the worst case and would drop the volume; the real
	// one removes anonymous volumes only. Take the container out of the picture.)
	delete(f.dk.Containers, f.row.ContainerName.String)
	f.dk.Volumes[f.row.VolumeName.String] = dockerx.FakeVolume{Labels: map[string]string{contracts.LabelDatabase: "someone-else"}}
	f.st.row.Status = "deleting"
	if err := f.svc.HandleDelete(ctx, f.job(contracts.JobDatabaseDelete)); err == nil {
		t.Fatal("deleted a volume that is not ours")
	}
	if f.st.deleted {
		t.Fatal("row deleted although the volume was kept")
	}
}

// Nothing but delete.go may remove a container with its volumes, or a volume.
func TestOnlyDeleteGoRemoves(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	remove := regexp.MustCompile(`\.Remove\(|\.RemoveVolume\(|VolumesPrune|ContainerRemove`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "delete.go" {
			continue
		}
		b, _ := os.ReadFile(f)
		if remove.Match(b) {
			t.Errorf("%s calls a data-removing Docker method", f)
		}
	}
}

func TestInitScriptsNeverDestroy(t *testing.T) {
	s := PostgresInitScript("a", "b", "c")
	for _, bad := range []string{"DROP ", "TRUNCATE", "DELETE ", "REASSIGN", "CASCADE"} {
		if strings.Contains(strings.ToUpper(s), bad) {
			t.Errorf("init script contains %s", bad)
		}
	}
	for _, want := range []string{`\gexec`, "NOT EXISTS (SELECT FROM pg_catalog.pg_database", "NOT EXISTS (SELECT FROM pg_catalog.pg_roles", "ALTER ROLE modulo_admin PASSWORD NULL"} {
		if !strings.Contains(s, want) {
			t.Errorf("init script lacks %s", want)
		}
	}
	// The three passwords appear only inside ALTER ROLE ... PASSWORD.
	if strings.Count(s, "PASSWORD '") != 3 {
		t.Error("password statements")
	}
}

func TestAdminExecErrorsNeverCarryTheScript(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	_ = f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	f.dk.ExecFunc = func(c dockerx.FakeExec) (int, string, error) {
		return 3, "ERROR:  42710\nERROR:  role \"x\" PASSWORD 'secret' already exists\nLINE 1: ALTER ROLE app PASSWORD 'secret'", nil
	}
	_, err := adminExec(context.Background(), f.dk, f.seals, f.st.snapshot(), "ALTER ROLE app PASSWORD 'secret';")
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "42710") {
		t.Fatalf("error: %v", err)
	}
}

func TestCreateRefusesAVolumeWithTheRightNameButNotOurLabel(t *testing.T) {
	f := newFixture(t, "postgres", "17")
	_ = f.dk.EnsureVolume(context.Background(), f.row.VolumeName.String, map[string]string{contracts.LabelDatabase: uuid.NewString()})
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err == nil {
		t.Fatal("a volume labelled for another database must be refused")
	}
	if f.count("CreateAndStart") != 0 {
		t.Fatal("a container was started on a foreign volume")
	}
}

func TestPostgresLogsAreTerse(t *testing.T) {
	f := newFixture(t, "postgres", "17")
	if err := f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(f.dk.Specs[0].Cmd, " "), "log_error_verbosity=terse") {
		t.Fatal("postgres may log row values in DETAIL lines")
	}
}
