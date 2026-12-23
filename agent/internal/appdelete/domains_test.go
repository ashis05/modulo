package appdelete

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type fakeDomains struct {
	steps *[]string
	err   error
	slugs []string
}

func (d *fakeDomains) RemoveAllForApp(_ context.Context, _ uuid.UUID, slug string, _ uuid.NullUUID) error {
	*d.steps = append(*d.steps, "RemoveDomains")
	d.slugs = append(d.slugs, slug)
	return d.err
}

// Custom domains are cleaned up after the app's own route goes and before the row does.
func TestCustomDomainsAreCleanedBeforeTheRowGoes(t *testing.T) {
	f := newFixture(t)
	dm := &fakeDomains{steps: &f.steps}
	f.h.Domains = dm
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if len(dm.slugs) != 1 || dm.slugs[0] != "web" {
		t.Fatalf("calls: %v", dm.slugs)
	}
	at, del := -1, -1
	for i, s := range f.steps {
		switch s {
		case "RemoveDomains":
			at = i
		case "DeleteApp":
			del = i
		}
	}
	if at < 0 || del < 0 || at > del {
		t.Fatalf("order: %v", f.steps)
	}
}

// If Cloudflare is down the job fails, the app row stays 'deleting' and nothing is deleted.
func TestCloudflareFailureKeepsTheAppRow(t *testing.T) {
	f := newFixture(t)
	f.h.Domains = &fakeDomains{steps: &f.steps, err: errors.New("cloudflare down")}
	if err := f.run(t); err == nil {
		t.Fatal("want the error so the job retries")
	}
	if f.st.deleted != 0 || f.st.app == nil {
		t.Fatal("the app row must stay")
	}
}
