package build

import (
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

// A build is never granted an entitlement. Without
// security.insecure and network.host, `RUN --security=insecure` and
// `RUN --network=host` fail in BuildKit. The two places an entitlement could
// come from are the client's AllowedEntitlements and a frontend attribute.
func TestSolveOptGrantsNoEntitlement(t *testing.T) {
	for _, mode := range []contracts.BuildMode{contracts.BuildModeDockerfile, contracts.BuildModeRailpack} {
		o, err := SolveOpt(SolveParams{
			Addr: "unix:///x", Mode: mode, ContextDir: t.TempDir(), PlanDir: t.TempDir(),
			PushRef: "registry:5000/p/a:" + strings.Repeat("a", 40), RegistryHost: "registry:5000",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(o.AllowedEntitlements) != 0 {
			t.Errorf("%s: AllowedEntitlements = %v, want none", mode, o.AllowedEntitlements)
		}
		for k, v := range o.FrontendAttrs {
			l := strings.ToLower(k + "=" + v)
			if strings.Contains(l, "entitlement") || strings.Contains(l, "insecure") || strings.Contains(l, "network.host") || strings.HasPrefix(k, "build-arg:") || strings.HasPrefix(k, "context:") || k == "cgroup-parent" {
				t.Errorf("%s: frontend attr %q=%q could widen the build", mode, k, v)
			}
		}
		if len(o.CacheExports)+len(o.CacheImports) != 0 {
			t.Errorf("%s: unexpected cache import/export %v %v", mode, o.CacheImports, o.CacheExports)
		}
	}
}
