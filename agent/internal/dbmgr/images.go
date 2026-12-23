package dbmgr

import (
	"fmt"

	"github.com/ashis05/modulo/contracts"
)

// Image is one row of the static per-version table. The mount path is NEVER
// read from the image (redis:8 declares no VOLUME): a wrong target makes Docker
// create an anonymous volume that silently holds the data. The user is always
// set explicitly too, because these images start as root and drop privileges
// in their entrypoint.
type Image struct {
	Kind    contracts.DatabaseKind
	Version string
	// Ref is "<name>:<tag>@sha256:<digest>".
	Ref string
	// User is the explicit "uid:gid" the container runs as.
	User string
	// Mount is where the one named data volume is mounted.
	Mount string
}

// Images is the table. Digests change only by a
// reviewed edit here; a row records its Ref at creation, so a recreate uses
// the same image.
var Images = []Image{
	{contracts.DatabasePostgres, "17", "postgres:17-alpine@sha256:f9cf3e1f0066f0eb0c48707d864f0ac5941e9ff454a072077d97a4d278d07d73", "70:70", "/var/lib/postgresql/data"},
	{contracts.DatabasePostgres, "18", "postgres:18-alpine@sha256:4239b4eefbca93fc6c8acc998198c6fdccfdf74d1c05f4aebf882998bdc01411", "70:70", "/var/lib/postgresql"},
	{contracts.DatabaseRedis, "7", "redis:7-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe", "999:1000", "/data"},
	{contracts.DatabaseRedis, "8", "redis:8-alpine@sha256:87c61606a75b9881ae72965b6c1e3a6d676294877cad108035812c34b06b7434", "999:1000", "/data"},
}

// ImageFor returns the table row for a kind and major version.
func ImageFor(kind, version string) (Image, error) {
	for _, im := range Images {
		if string(im.Kind) == kind && im.Version == version {
			return im, nil
		}
	}
	return Image{}, fmt.Errorf("no image for %s %s", kind, version)
}
