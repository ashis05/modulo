package garage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/secrets"
)

// Fake is an in-memory Garage for unit tests: the admin API and the S3 helper.
// It copies the Garage behaviours that matter to the crate manager: a
// deleted key id can never be imported again, CORS needs owner, a non-empty bucket
// is not deleted, quotas are approximate.
type Fake struct {
	mu sync.Mutex
	// Down makes every call fail with KindUnavailable.
	Down bool
	// BeforeImportKey runs before each ImportKey (tests assert the id was sealed first).
	BeforeImportKey func(id string) error
	// Calls is the log of operations, in order ("ImportKey GK...", "DeleteKey GK...").
	Calls []string

	layout  int
	node    string
	buckets map[string]*fakeBucket // by id
	keys    map[string]*fakeKey    // by id
	burned  map[string]bool        // deleted key ids
}

type fakeBucket struct {
	id      string
	alias   string
	maxSize *int64
	maxObj  *int64
	perms   map[string]Permissions
	objects map[string]int64
	uploads []fakeUpload
	cors    []string
}

type fakeUpload struct {
	Upload
	bytes int64
}

type fakeKey struct {
	name   string
	secret string
}

// NewFake returns an empty Fake with one node and no layout.
func NewFake() *Fake {
	return &Fake{
		node:    strings.Repeat("ab", 32),
		buckets: map[string]*fakeBucket{},
		keys:    map[string]*fakeKey{},
		burned:  map[string]bool{},
	}
}

var (
	_ Admin    = (*Fake)(nil)
	_ S3Opener = (*Fake)(nil)
)

func (f *Fake) enter(call string) error {
	f.Calls = append(f.Calls, call)
	if f.Down {
		return &Error{Op: call, Kind: KindUnavailable}
	}
	return nil
}

func (f *Fake) ClusterStatus(context.Context) (ClusterStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ClusterStatus"); err != nil {
		return ClusterStatus{}, err
	}
	return ClusterStatus{LayoutVersion: f.layout, NodeID: f.node, HasRole: f.layout > 0, DataAvailable: 100 << 30, DataTotal: 128 << 30}, nil
}

func (f *Fake) ApplySingleNodeLayout(_ context.Context, nodeID string, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ApplySingleNodeLayout"); err != nil {
		return err
	}
	if nodeID != f.node {
		return &Error{Op: "UpdateClusterLayout", Kind: KindBadRequest}
	}
	f.layout++
	return nil
}

func (f *Fake) needLayout(op string) error {
	if f.layout == 0 {
		return &Error{Op: op, Kind: KindUnavailable, Status: 500}
	}
	return nil
}

func (f *Fake) bucketOut(b *fakeBucket) Bucket {
	out := Bucket{ID: b.id, GlobalAliases: []string{b.alias}, MaxSize: b.maxSize, MaxObjects: b.maxObj}
	for _, sz := range b.objects {
		out.Objects++
		out.Bytes += sz
	}
	for _, u := range b.uploads {
		out.UnfinishedMultipartUploads++
		out.UnfinishedMultipartUploadBytes += u.bytes
	}
	ids := make([]string, 0, len(b.perms))
	for id := range b.perms {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out.Keys = append(out.Keys, BucketKey{AccessKeyID: id, Name: f.keys[id].name, Perms: b.perms[id]})
	}
	return out
}

func (f *Fake) CreateBucket(_ context.Context, alias string) (Bucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("CreateBucket " + alias); err != nil {
		return Bucket{}, err
	}
	if err := f.needLayout("CreateBucket"); err != nil {
		return Bucket{}, err
	}
	for _, b := range f.buckets {
		if b.alias == alias {
			return Bucket{}, &Error{Op: "CreateBucket", Kind: KindConflict, Status: 409}
		}
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	b := &fakeBucket{id: hex.EncodeToString(raw), alias: alias, perms: map[string]Permissions{}, objects: map[string]int64{}}
	f.buckets[b.id] = b
	return f.bucketOut(b), nil
}

func (f *Fake) GetBucket(_ context.Context, id string) (Bucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("GetBucket"); err != nil {
		return Bucket{}, err
	}
	b, ok := f.buckets[id]
	if !ok {
		return Bucket{}, &Error{Op: "GetBucketInfo", Kind: KindNotFound, Status: 404}
	}
	return f.bucketOut(b), nil
}

func (f *Fake) GetBucketByAlias(_ context.Context, alias string) (Bucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("GetBucketByAlias"); err != nil {
		return Bucket{}, err
	}
	for _, b := range f.buckets {
		if b.alias == alias {
			return f.bucketOut(b), nil
		}
	}
	return Bucket{}, &Error{Op: "GetBucketInfo", Kind: KindNotFound, Status: 404}
}

func (f *Fake) SetQuotas(_ context.Context, id string, maxSize, maxObjects *int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("SetQuotas"); err != nil {
		return err
	}
	b, ok := f.buckets[id]
	if !ok {
		return &Error{Op: "UpdateBucket", Kind: KindNotFound, Status: 404}
	}
	b.maxSize, b.maxObj = maxSize, maxObjects
	return nil
}

func (f *Fake) DeleteBucket(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("DeleteBucket"); err != nil {
		return err
	}
	b, ok := f.buckets[id]
	if !ok {
		return &Error{Op: "DeleteBucket", Kind: KindNotFound, Status: 404}
	}
	if len(b.objects) > 0 {
		return &Error{Op: "DeleteBucket", Kind: KindBucketNotEmpty, Status: 400}
	}
	delete(f.buckets, id)
	return nil
}

func (f *Fake) ImportKey(_ context.Context, name, id string, secret secrets.Secret) error {
	f.mu.Lock()
	hook := f.BeforeImportKey
	f.mu.Unlock()
	if hook != nil {
		if err := hook(id); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ImportKey " + id); err != nil {
		return err
	}
	if _, ok := f.keys[id]; ok || f.burned[id] {
		return &Error{Op: "ImportKey", Kind: KindConflict, Status: 409}
	}
	f.keys[id] = &fakeKey{name: name, secret: secret.Value()}
	return nil
}

func (f *Fake) GetKey(_ context.Context, id string, withSecret bool) (Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("GetKey " + id); err != nil {
		return Key{}, err
	}
	k, ok := f.keys[id]
	if !ok {
		return Key{}, &Error{Op: "GetKeyInfo", Kind: KindNotFound, Status: 404}
	}
	out := Key{AccessKeyID: id, Name: k.name}
	if withSecret {
		out.Secret, out.HasSecret = secrets.NewSecret(k.secret), true
	}
	for bid, b := range f.buckets {
		if _, ok := b.perms[id]; ok {
			out.Buckets = append(out.Buckets, bid)
		}
	}
	return out, nil
}

func (f *Fake) ListKeys(context.Context) ([]KeySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ListKeys"); err != nil {
		return nil, err
	}
	if err := f.needLayout("ListKeys"); err != nil {
		return nil, err
	}
	out := make([]KeySummary, 0, len(f.keys))
	for id, k := range f.keys {
		out = append(out, KeySummary{ID: id, Name: k.name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *Fake) DeleteKey(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("DeleteKey " + id); err != nil {
		return err
	}
	if _, ok := f.keys[id]; !ok {
		return &Error{Op: "DeleteKey", Kind: KindNotFound, Status: 404}
	}
	delete(f.keys, id)
	f.burned[id] = true
	for _, b := range f.buckets {
		delete(b.perms, id)
	}
	return nil
}

func (f *Fake) AllowBucketKey(_ context.Context, bucketID, keyID string, p Permissions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("AllowBucketKey " + keyID); err != nil {
		return err
	}
	b, ok := f.buckets[bucketID]
	if !ok || f.keys[keyID] == nil {
		return &Error{Op: "AllowBucketKey", Kind: KindNotFound, Status: 404}
	}
	cur := b.perms[keyID]
	cur.Read, cur.Write, cur.Owner = cur.Read || p.Read, cur.Write || p.Write, cur.Owner || p.Owner
	b.perms[keyID] = cur
	return nil
}

func (f *Fake) DenyBucketKey(_ context.Context, bucketID, keyID string, p Permissions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("DenyBucketKey " + keyID); err != nil {
		return err
	}
	b, ok := f.buckets[bucketID]
	if !ok || f.keys[keyID] == nil {
		return &Error{Op: "DenyBucketKey", Kind: KindNotFound, Status: 404}
	}
	cur := b.perms[keyID]
	cur.Read, cur.Write, cur.Owner = cur.Read && !p.Read, cur.Write && !p.Write, cur.Owner && !p.Owner
	b.perms[keyID] = cur
	return nil
}

// ---- test helpers (not part of Admin) ----

// Wipe forgets every bucket and key but keeps the layout and burned ids: a restored
// system database in front of an empty Garage volume.
func (f *Fake) Wipe() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buckets, f.keys = map[string]*fakeBucket{}, map[string]*fakeKey{}
}

// WipeAll is Wipe on a machine that never had the keys: deleted ids are forgotten too
// (a fresh Garage volume, as after a restore on a new machine).
func (f *Fake) WipeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buckets, f.keys, f.burned = map[string]*fakeBucket{}, map[string]*fakeKey{}, map[string]bool{}
}

// PutObject stores an object of size bytes (no quota check).
func (f *Fake) PutObject(alias, key string, size int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.byAlias(alias); b != nil {
		b.objects[key] = size
	}
}

// AddUpload adds an unfinished multipart upload of size bytes started at at.
func (f *Fake) AddUpload(alias, key, uploadID string, at time.Time, size int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.byAlias(alias); b != nil {
		b.uploads = append(b.uploads, fakeUpload{Upload: Upload{Key: key, UploadID: uploadID, Initiated: at}, bytes: size})
	}
}

// CORSOrigins returns the origins of the bucket's CORS rule.
func (f *Fake) CORSOrigins(alias string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.byAlias(alias); b != nil {
		return append([]string(nil), b.cors...)
	}
	return nil
}

// Perms returns a key's permissions on a bucket (by alias).
func (f *Fake) Perms(alias, keyID string) (Permissions, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.byAlias(alias); b != nil {
		p, ok := b.perms[keyID]
		return p, ok
	}
	return Permissions{}, false
}

// HasKey reports whether the key exists.
func (f *Fake) HasKey(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.keys[id] != nil
}

// KeyCount is the number of keys.
func (f *Fake) KeyCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.keys)
}

// Reset clears the call log.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = nil
}

func (f *Fake) byAlias(alias string) *fakeBucket {
	for _, b := range f.buckets {
		if b.alias == alias {
			return b
		}
	}
	return nil
}

// ---- S3 ----

// Open checks the key like Garage would (it must exist and the secret must match).
func (f *Fake) Open(accessKeyID string, secret secrets.Secret) (S3, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Down {
		return nil, &Error{Op: "S3Open", Kind: KindUnavailable}
	}
	return &fakeS3{f: f, key: accessKeyID, secret: secret.Value()}, nil
}

type fakeS3 struct {
	f           *Fake
	key, secret string
}

// auth returns the bucket when the key may do what perm names.
func (s *fakeS3) auth(op, alias string, need func(Permissions) bool) (*fakeBucket, error) {
	if s.f.Down {
		return nil, &Error{Op: op, Kind: KindUnavailable}
	}
	k := s.f.keys[s.key]
	if k == nil || k.secret != s.secret {
		return nil, &Error{Op: op, Kind: KindUnauthorized, Status: 403}
	}
	b := s.f.byAlias(alias)
	if b == nil {
		return nil, &Error{Op: op, Kind: KindNotFound, Status: 404}
	}
	if !need(b.perms[s.key]) {
		return nil, &Error{Op: op, Kind: KindUnauthorized, Status: 403}
	}
	return b, nil
}

func (s *fakeS3) SetCORS(_ context.Context, bucket string, origins []string) error {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	b, err := s.auth("PutBucketCors", bucket, func(p Permissions) bool { return p.Owner })
	if err != nil {
		return err
	}
	b.cors = append([]string(nil), origins...)
	return nil
}

func (s *fakeS3) ListUploads(_ context.Context, bucket string) ([]Upload, error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	b, err := s.auth("ListMultipartUploads", bucket, func(p Permissions) bool { return p.Read })
	if err != nil {
		return nil, err
	}
	out := make([]Upload, len(b.uploads))
	for i, u := range b.uploads {
		out[i] = u.Upload
	}
	return out, nil
}

func (s *fakeS3) AbortUpload(_ context.Context, bucket, key, uploadID string) error {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	b, err := s.auth("AbortMultipartUpload", bucket, func(p Permissions) bool { return p.Write })
	if err != nil {
		return err
	}
	for i, u := range b.uploads {
		if u.Key == key && u.UploadID == uploadID {
			b.uploads = append(b.uploads[:i], b.uploads[i+1:]...)
			return nil
		}
	}
	return &Error{Op: "AbortMultipartUpload", Kind: KindNotFound, Status: 404}
}

func (s *fakeS3) EmptyBucket(_ context.Context, bucket string) (int, error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	b, err := s.auth("DeleteObjects", bucket, func(p Permissions) bool { return p.Write })
	if err != nil {
		return 0, err
	}
	n := len(b.objects)
	b.objects = map[string]int64{}
	return n, nil
}
