package garage

import (
	"context"

	"github.com/ashis05/modulo/agent/internal/secrets"
)

// ClusterStatus is the part of GetClusterStatus the agent uses.
type ClusterStatus struct {
	LayoutVersion int
	// NodeID is the first node's id (single node).
	NodeID string
	// HasRole is true when the node has a layout role assigned.
	HasRole bool
	// DataAvailable and DataTotal are the bytes of the data partition. 0 when unknown.
	DataAvailable int64
	DataTotal     int64
}

// Bucket is the part of a Garage bucket the agent uses.
type Bucket struct {
	ID            string // 64 hex
	GlobalAliases []string
	Objects       int64
	Bytes         int64
	// UnfinishedMultipartUploadBytes counts parts of uploads nobody completed. Garage
	// does not count them in Bytes, and does not check the quota for them either.
	UnfinishedMultipartUploadBytes int64
	UnfinishedMultipartUploads     int64
	MaxSize                        *int64
	MaxObjects                     *int64
	Keys                           []BucketKey
}

// BucketKey is a key listed on a bucket with its permissions there.
type BucketKey struct {
	AccessKeyID string
	Name        string
	Perms       Permissions
}

// Permissions of a key on one bucket.
type Permissions struct {
	Read  bool `json:"read"`
	Write bool `json:"write"`
	Owner bool `json:"owner"`
}

// Key is a Garage access key. Secret is set only when it was asked for.
type Key struct {
	AccessKeyID string
	Name        string
	Secret      secrets.Secret
	HasSecret   bool
	Buckets     []string // bucket ids the key has any permission on
}

// KeySummary is one row of ListKeys.
type KeySummary struct {
	ID   string
	Name string
}

// Admin is the Garage admin API as the crate manager uses it. The real client is
// *Client; Fake is the in-memory double the unit tests use.
type Admin interface {
	ClusterStatus(ctx context.Context) (ClusterStatus, error)
	// ApplySingleNodeLayout stages the node's role (zone dc1, tag modulo) and applies it.
	ApplySingleNodeLayout(ctx context.Context, nodeID string, capacityBytes int64) error

	CreateBucket(ctx context.Context, globalAlias string) (Bucket, error)
	GetBucket(ctx context.Context, id string) (Bucket, error)
	GetBucketByAlias(ctx context.Context, alias string) (Bucket, error)
	// SetQuotas sets maxSize and maxObjects (nil clears one).
	SetQuotas(ctx context.Context, id string, maxSize, maxObjects *int64) error
	// DeleteBucket refuses (KindBucketNotEmpty) while the bucket holds objects.
	DeleteBucket(ctx context.Context, id string) error

	// ImportKey makes a key with a caller-chosen id and secret. A used id (even a
	// deleted one) is KindConflict.
	ImportKey(ctx context.Context, name, id string, secret secrets.Secret) error
	GetKey(ctx context.Context, id string, withSecret bool) (Key, error)
	ListKeys(ctx context.Context) ([]KeySummary, error)
	DeleteKey(ctx context.Context, id string) error

	AllowBucketKey(ctx context.Context, bucketID, keyID string, p Permissions) error
	// DenyBucketKey removes the permissions that are true in p.
	DenyBucketKey(ctx context.Context, bucketID, keyID string, p Permissions) error
}
