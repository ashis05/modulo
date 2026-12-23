package dbaccess

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
)

func TestEnsureContainerPullsOnlyAnAbsentImage(t *testing.T) {
	for _, present := range []bool{true, false} {
		s, row := testService(t)
		spec, err := s.BuildGatewaySpec(row)
		if err != nil {
			t.Fatal(err)
		}
		fake := s.Docker.(*dockerx.Fake)
		fake.Networks = map[string]dockerx.NetworkSpec{spec.Network: {}}
		fake.Images = map[string]bool{spec.Image: present}
		if err := s.ensureContainer(context.Background(), row, spec); err != nil {
			t.Fatal(err)
		}
		if got := len(fake.Pulled); (got == 0) != present {
			t.Fatalf("image present=%v but pulled %v", present, fake.Pulled)
		}
		if len(fake.CallsTo("CreateAndStart")) != 1 {
			t.Fatal("the gateway was not started")
		}
	}
}

func TestEnsureContainerAbsentImageAndFailedPullChangesNothingElse(t *testing.T) {
	s, row := testService(t)
	spec, _ := s.BuildGatewaySpec(row)
	fake := s.Docker.(*dockerx.Fake)
	fake.Networks = map[string]dockerx.NetworkSpec{spec.Network: {}}
	fake.Fail = map[string]error{"PullImage": errors.New("unauthorized")}
	err := s.ensureContainer(context.Background(), row, spec)
	if err == nil || !strings.Contains(err.Error(), "pull gateway image") || len(fake.CallsTo("CreateAndStart")) != 0 {
		t.Fatalf("err=%v", err)
	}
}
