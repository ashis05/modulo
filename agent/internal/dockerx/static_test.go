package dockerx

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Static checks that tie the compose file and the firewall to the Go constants.

func read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile("../../../" + rel)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestComposePublishesOnlyTheRegistryOnLoopback(t *testing.T) {
	compose := read(t, "deploy/compose.yml")
	var ports []string
	for _, l := range strings.Split(compose, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "ports:") {
			ports = append(ports, t)
		}
	}
	if len(ports) != 1 || !strings.Contains(ports[0], `"127.0.0.1:5000:5000"`) {
		t.Fatalf("ports: %v (only the registry may publish one, on loopback)", ports)
	}
}

func TestConnectNetworkAndFirewallAgree(t *testing.T) {
	compose, fw := read(t, "deploy/compose.yml"), read(t, "deploy/firewall/modulo-firewall.nft")
	if !regexp.MustCompile(`name: ` + ConnectNetworkName + `[\s\S]*?subnet: ` + regexp.QuoteMeta(ConnectSubnet)).MatchString(compose) {
		t.Fatalf("compose does not define %s on %s", ConnectNetworkName, ConnectSubnet)
	}
	// Both drop rules (input and forward) must name the connector subnet.
	if n := strings.Count(fw, ConnectSubnet); n < 3 {
		t.Fatalf("the firewall names %s %d times, want the input rule, the forward rule and the 10/8 rule", ConnectSubnet, n)
	}
	for _, l := range strings.Split(fw, "\n") {
		if strings.Contains(l, "counter drop") && strings.Contains(l, "ip saddr {") && !strings.Contains(l, ConnectSubnet) {
			t.Fatalf("a drop rule without the connector subnet: %s", l)
		}
	}
	// Connectors never join modulo_edge: it is Traefik's (and the cloudflared's) network.
	if ConnectNetwork() == "modulo_edge" {
		t.Fatal("the connector must not be on modulo_edge")
	}
	// Traefik keeps its default route on modulo_edge (see the compose comment).
	if !regexp.MustCompile(`modulo_edge:[\s\S]{0,600}?gw_priority:\s*\d+`).MatchString(compose) {
		t.Fatal("traefik needs gw_priority on modulo_edge")
	}
}

// Only database_delete may remove a database or its volume. The
// database packages must never reach the calls that can lose data.
func TestDatabasePackagesNeverRemoveVolumes(t *testing.T) {
	banned := []string{"VolumesPrune", "ContainerRemove(", "RemoveVolumes: true", "RemoveVolumes:true"}
	removeCall := regexp.MustCompile(`\.Remove\(`)
	removeVolume := regexp.MustCompile(`\.RemoveVolume\(`)
	for _, dir := range []string{"dbmgr", "dbbrowser", "dbaccess"} {
		entries, err := os.ReadDir("../" + dir)
		if os.IsNotExist(err) {
			continue // the package does not exist yet
		}
		if err != nil {
			t.Fatalf("package agent/internal/%s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			src := read(t, "agent/internal/"+dir+"/"+name)
			for _, b := range banned {
				if strings.Contains(src, b) {
					t.Errorf("%s/%s contains %q", dir, name, b)
				}
			}
			// os.Remove and os.RemoveAll are fine (files); the Docker Remove is not.
			plain := strings.NewReplacer("os.RemoveAll(", "", "os.Remove(", "").Replace(src)
			isDelete := dir == "dbmgr" && name == "delete.go"
			if removeCall.MatchString(plain) && !isDelete {
				t.Errorf("%s/%s calls Remove( (only dbmgr/delete.go may; use RemoveKeepVolumes)", dir, name)
			}
			if removeVolume.MatchString(src) && !isDelete {
				t.Errorf("%s/%s calls RemoveVolume( (only dbmgr/delete.go may)", dir, name)
			}
		}
	}
}
