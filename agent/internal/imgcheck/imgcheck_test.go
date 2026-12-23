package imgcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func dig(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// fakeReg serves manifests by tag or digest and HEAD for blobs.
type fakeReg struct {
	manifests map[string][]byte // key: tag or digest
	blobSize  map[string]int64  // blob digest -> HEAD Content-Length
	blobGets  atomic.Int64
	user      string
}

func (f *fakeReg) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u, _, ok := r.BasicAuth(); !ok || u != f.user {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v2/"), "/")
	kind, ref := parts[len(parts)-2], parts[len(parts)-1]
	switch kind {
	case "manifests":
		b, ok := f.manifests[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		_, _ = w.Write(b)
	case "blobs":
		if r.Method == http.MethodGet {
			f.blobGets.Add(1)
		}
		n, ok := f.blobSize[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(n))
	}
}

func imageManifest(cfgDigest string, size int64) []byte {
	return []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, cfgDigest, size))
}

func setup(t *testing.T, f *fakeReg) *Checker {
	t.Helper()
	f.user = "modulo"
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &Checker{Base: srv.URL, User: "modulo", Hosts: []string{"registry:5000", "127.0.0.1:5000"}}
}

const ref = "registry:5000/proj/app:abc123"

func TestSmallImagePasses(t *testing.T) {
	f := &fakeReg{manifests: map[string][]byte{"abc123": imageManifest("sha256:cfg", 4096)}, blobSize: map[string]int64{"sha256:cfg": 4096}}
	c := setup(t, f)
	if err := chk(c, ref); err != nil {
		t.Fatal(err)
	}
	// The pull host form works too, and the config is never fetched.
	if err := chk(c, "127.0.0.1:5000/proj/app:abc123"); err != nil {
		t.Fatal(err)
	}
	if f.blobGets.Load() != 0 {
		t.Fatal("the config blob was downloaded")
	}
}

func TestAtTheLimitPassesOverFails(t *testing.T) {
	for _, tc := range []struct {
		size int64
		over bool
	}{{MaxConfigBytes, false}, {MaxConfigBytes + 1, true}, {64 << 20, true}} {
		f := &fakeReg{manifests: map[string][]byte{"abc123": imageManifest("sha256:cfg", tc.size)}, blobSize: map[string]int64{"sha256:cfg": tc.size}}
		err := chk(setup(t, f), ref)
		var tl *TooLargeError
		if tc.over != errors.As(err, &tl) || (!tc.over && err != nil) {
			t.Fatalf("size %d: err=%v", tc.size, err)
		}
		if tc.over && !strings.Contains(err.Error(), "too large") {
			t.Fatalf("unclear message: %v", err)
		}
	}
}

func TestManifestLiesAboutSizeHeadCatchesIt(t *testing.T) {
	f := &fakeReg{manifests: map[string][]byte{"abc123": imageManifest("sha256:cfg", 100)}, blobSize: map[string]int64{"sha256:cfg": 64 << 20}}
	var tl *TooLargeError
	if err := chk(setup(t, f), ref); !errors.As(err, &tl) {
		t.Fatalf("want TooLarge, got %v", err)
	}
}

// Every entry of an index is checked, attestations and platform variants
// included: Docker may run any of them.
func TestIndexChecksEveryEntry(t *testing.T) {
	small := imageManifest("sha256:small", 2000)
	small2 := imageManifest("sha256:small2", 2100)
	big := imageManifest("sha256:big", 5<<20)
	att := imageManifest("sha256:att", 900)
	entry := func(d, os, arch, variant string, attest bool) string {
		a := ""
		if attest {
			a = `,"annotations":{"vnd.docker.reference.type":"attestation-manifest"}`
		}
		v := ""
		if variant != "" {
			v = `,"variant":"` + variant + `"`
		}
		return fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":1,"platform":{"os":%q,"architecture":%q%s}%s}`, d, os, arch, v, a)
	}
	index := func(es ...string) []byte {
		return []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Join(es, ",") + `]}`)
	}
	reg := func(top []byte) *fakeReg {
		return &fakeReg{
			manifests: map[string][]byte{"abc123": top, dig(small): small, dig(small2): small2, dig(big): big, dig(att): att},
			blobSize:  map[string]int64{"sha256:small": 2000, "sha256:small2": 2100, "sha256:big": 5 << 20, "sha256:att": 900},
		}
	}
	// A normal BuildKit push: image plus its attestation. Passes, and returns the index digest.
	top := index(entry(dig(small), "linux", "amd64", "", false), entry(dig(att), "unknown", "unknown", "", true))
	c := setup(t, reg(top))
	d, err := c.Check(context.Background(), ref)
	if err != nil || d != dig(top) {
		t.Fatalf("normal index: %q %v", d, err)
	}
	var tl *TooLargeError
	// A small amd64/v2 then a huge plain amd64: Docker may run either.
	c = setup(t, reg(index(entry(dig(small), "linux", "amd64", "v2", false), entry(dig(big), "linux", "amd64", "", false))))
	if err := chk(c, ref); !errors.As(err, &tl) {
		t.Fatalf("variant trick: %v", err)
	}
	// A huge attestation entry is refused too.
	c = setup(t, reg(index(entry(dig(small), "linux", "amd64", "", false), entry(dig(big), "unknown", "unknown", "", true))))
	if err := chk(c, ref); !errors.As(err, &tl) {
		t.Fatalf("attestation: %v", err)
	}
	// More than 8 entries.
	var many []string
	for i := 0; i < MaxIndexEntries+1; i++ {
		many = append(many, entry(dig(small), "linux", "amd64", fmt.Sprint("v", i), false))
	}
	var ud *UndeterminedError
	if err := chk(setup(t, reg(index(many...))), ref); !errors.As(err, &ud) {
		t.Fatalf("too many entries: %v", err)
	}
	// Exactly 8 pass.
	if err := chk(setup(t, reg(index(many[:MaxIndexEntries]...))), ref); err != nil {
		t.Fatalf("8 entries: %v", err)
	}
	// A nested index.
	nested := index(entry(dig(small), "linux", "amd64", "", false))
	r := reg(index(entry(dig(nested), "linux", "amd64", "", false)))
	r.manifests[dig(nested)] = nested
	if err := chk(setup(t, r), ref); !errors.As(err, &ud) {
		t.Fatalf("nested: %v", err)
	}
}

func TestDigestFollowsTheTag(t *testing.T) {
	a := imageManifest("sha256:cfg", 100)
	f := &fakeReg{manifests: map[string][]byte{"abc123": a}, blobSize: map[string]int64{"sha256:cfg": 100}}
	c := setup(t, f)
	d1, err := c.Check(context.Background(), ref)
	if err != nil || d1 != dig(a) {
		t.Fatal(d1, err)
	}
	f.manifests["abc123"] = imageManifest("sha256:cfg", 101)
	if d2, _ := c.Digest(context.Background(), ref); d2 == d1 {
		t.Fatal("the digest did not change with the tag")
	}
}

func TestIndexChildWithWrongDigestIsRefused(t *testing.T) {
	small := imageManifest("sha256:small", 2000)
	index := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"digest":%q,"size":1,"platform":{"os":"linux","architecture":"amd64"}}]}`, "sha256:"+strings.Repeat("0", 64))
	f := &fakeReg{manifests: map[string][]byte{"abc123": []byte(index), "sha256:" + strings.Repeat("0", 64): small}, blobSize: map[string]int64{"sha256:small": 2000}}
	var ud *UndeterminedError
	if err := chk(setup(t, f), ref); !errors.As(err, &ud) {
		t.Fatalf("want fail closed, got %v", err)
	}
}

func TestFailClosed(t *testing.T) {
	huge := []byte(`{"config":{"digest":"sha256:c","size":10},"pad":"` + strings.Repeat("x", MaxManifestBytes) + `"}`)
	for name, f := range map[string]*fakeReg{
		"missing manifest": {manifests: map[string][]byte{}},
		"malformed":        {manifests: map[string][]byte{"abc123": []byte("{not json")}},
		"no config":        {manifests: map[string][]byte{"abc123": []byte(`{"schemaVersion":2}`)}},
		"zero size":        {manifests: map[string][]byte{"abc123": imageManifest("sha256:cfg", 0)}},
		"negative size":    {manifests: map[string][]byte{"abc123": imageManifest("sha256:cfg", -5)}},
		"oversized":        {manifests: map[string][]byte{"abc123": huge}, blobSize: map[string]int64{"sha256:c": 10}},
		"blob missing":     {manifests: map[string][]byte{"abc123": imageManifest("sha256:cfg", 10)}, blobSize: map[string]int64{}},
	} {
		err := chk(setup(t, f), ref)
		if err == nil {
			t.Errorf("%s: passed", name)
			continue
		}
		if name == "missing manifest" {
			if !errors.Is(err, ErrNotInRegistry) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		var ud *UndeterminedError
		var tl *TooLargeError
		if !errors.As(err, &ud) && !errors.As(err, &tl) {
			t.Errorf("%s: not a refusal: %v", name, err)
		}
	}
}

func TestOversizedManifestIsNotFullyRead(t *testing.T) {
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// No Content-Length: a streamed, endless body.
		chunk := []byte(strings.Repeat("x", 64<<10))
		for i := 0; i < 1000; i++ {
			n, err := w.Write(chunk)
			sent.Add(int64(n))
			if err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()
	c := &Checker{Base: srv.URL, Hosts: []string{"registry:5000"}}
	var ud *UndeterminedError
	if err := chk(c, ref); !errors.As(err, &ud) {
		t.Fatalf("got %v", err)
	}
	// The reader stops at 1 MiB, but the server can write ahead into loopback socket
	// buffers before it sees the close (8.5 MB seen under load). The stream is 64 MiB,
	// so anything under half of it proves the body was not read to the end.
	if sent.Load() > 32<<20 {
		t.Fatalf("server wrote %d bytes before the reader gave up", sent.Load())
	}
}

func TestRegistryDownIsNotARefusalButNeverPasses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	c := &Checker{Base: srv.URL, Hosts: []string{"registry:5000"}}
	err := chk(c, ref)
	if err == nil || IsRefusal(err) {
		t.Fatalf("want a retryable error, got %v", err)
	}
}

func TestForeignHostAndBadRef(t *testing.T) {
	c := &Checker{Base: "http://x", Hosts: []string{"registry:5000"}}
	for _, r := range []string{"evil.example/proj/app:x", "registry:5000/proj/app", "registry:5000/proj/app:", "registry:5000/proj/app@sha256:abc"} {
		var ud *UndeterminedError
		if err := chk(c, r); !errors.As(err, &ud) {
			t.Errorf("%s: %v", r, err)
		}
	}
}

func TestPasswordNeverInErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer srv.Close()
	c := &Checker{Base: srv.URL, User: "u", Hosts: []string{"registry:5000"}}
	if err := chk(c, ref); err == nil || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("err %v", err)
	}
}

func chk(c *Checker, ref string) error { _, err := c.Check(context.Background(), ref); return err }
