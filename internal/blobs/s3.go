package blobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/s3"
	"github.com/Busnes-app/ky_server_base/internal/config"
)

var (
	errObjectIntegrity = errors.New("blobs: object integrity check failed")
	errObjectReceipt   = errors.New("blobs: object store returned no version (bucket versioning must be on)")
)

// s3OpTimeout bounds one object operation.
const s3OpTimeout = 2 * time.Minute

// S3Store is the multi-mode Backend: each blob is one AES-256-GCM sealed object at
// <app>/cells/<cell>/orgs/<tenant_id>/att/<key> in a versioned bucket, where app is the
// per-app prefix (KY_ATTACHMENTS_S3_PREFIX) and cell is the org's fixed KyIdentity home region
// (C1, C4), so apps and cells can share a bucket and a deployment can split later without
// moving objects. Delete leaves the bucket's retained version; Erase and
// DeletePrefix remove every version.
type S3Store struct {
	client   *s3.Client
	app      string
	sealer   *Sealer
	cellOf   CellFunc
	scratch  string
	maxBytes int64
	memory   *memoryGate
	// lifecycle: erase by delete markers and the bucket's lifecycle rule (WithLifecycleErasure).
	lifecycle bool
}

var _ Backend = (*S3Store)(nil)

// CellFunc returns an org's fixed home cell. It honours ctx, so a caller's deadline bounds the
// lookup as well as the object operation that needs it.
type CellFunc func(ctx context.Context, tenantID string) (string, error)

// NewS3Store needs the app's key prefix, a 32-byte seal key that never goes in the bucket,
// the org's cell (cellOf), and a private local scratch directory for staging uploads and
// verified downloads.
func NewS3Store(client *s3.Client, app string, sealKey []byte, cellOf CellFunc, scratch string, maxBytes int64, opts ...S3Option) (*S3Store, error) {
	if client == nil || !config.ValidAppPrefix(app) || cellOf == nil || maxBytes <= 0 || maxBytes > config.MaxAllowedUploadBytes {
		return nil, errors.New("blobs: invalid object store configuration")
	}
	sealer, err := NewSealer(sealKey)
	if err != nil {
		return nil, err
	}
	if _, err := NewStore(scratch); err != nil {
		return nil, err
	}
	o := &S3Store{client: client, app: app, sealer: sealer, cellOf: cellOf, scratch: scratch, maxBytes: maxBytes, memory: newMemoryGate()}
	for _, opt := range opts {
		opt(o)
	}
	return o, nil
}

func (o *S3Store) objectPath(ctx context.Context, tenantID, key string) (string, error) {
	if !ValidKey(key) {
		return "", ErrInvalidKey
	}
	prefix, err := o.orgPrefix(ctx, tenantID)
	if err != nil {
		return "", err
	}
	return prefix + "att/" + key, nil
}

// orgPrefix is the org's whole namespace. An org without a known cell has none.
func (o *S3Store) orgPrefix(ctx context.Context, tenantID string) (string, error) {
	if !config.IsCanonicalUUID(tenantID) {
		return "", ErrInvalidKey
	}
	cell, err := o.cellOf(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if !config.ValidCell(cell) {
		return "", ErrInvalidKey
	}
	return o.app + "/cells/" + cell + "/orgs/" + tenantID + "/", nil
}

// Put stages and sniffs the upload exactly as the disk store does, seals it and writes it
// once with If-None-Match (keys are never reused). When the write may have landed but gave
// no usable receipt, every version of the key is erased, so no unaccounted object remains.
func (o *S3Store) Put(ctx context.Context, tenantID, key string, r io.Reader, maxBytes int64, opts PutOptions) (PutResult, error) {
	object, err := o.objectPath(ctx, tenantID, key)
	if err != nil {
		return PutResult{}, err
	}
	if maxBytes > o.maxBytes {
		maxBytes = o.maxBytes
	}
	// Each upload stages in its own directory, so concurrent uploads never share a file.
	dir, err := os.MkdirTemp(o.scratch, ".upload-")
	if err != nil {
		return PutResult{}, err
	}
	defer os.RemoveAll(dir)
	stage, err := NewStore(dir)
	if err != nil {
		return PutResult{}, err
	}
	meta, err := stage.Put(ctx, tenantID, key, r, maxBytes, opts)
	if err != nil {
		return PutResult{}, err
	}
	release, err := o.memory.acquire(ctx, opts.Person, meta.SizeBytes+SealedOverhead)
	if err != nil {
		return PutResult{}, err
	}
	defer release()
	staged, err := os.Open(filepath.Join(dir, key))
	if err != nil {
		return PutResult{}, err
	}
	buf := make([]byte, sealNonceSize+meta.SizeBytes, meta.SizeBytes+SealedOverhead)
	_, err = io.ReadFull(staged, buf[sealNonceSize:])
	staged.Close()
	if err != nil {
		return PutResult{}, err
	}
	sealed, err := o.sealer.sealInPlace(object, buf)
	if err != nil {
		return PutResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, s3OpTimeout)
	defer cancel()
	remote, err := o.client.PutIfAbsent(ctx, object, bytes.NewReader(sealed), int64(len(sealed)))
	// "null" is what a bucket with versioning suspended answers: no version to retain.
	if err == nil && (remote.VersionID == "" || remote.VersionID == "null") {
		err = errObjectReceipt
	}
	if err != nil {
		if !errors.Is(err, s3.ErrAlreadyExists) {
			// Under lifecycle erasure this hides the object; the upload's queued intent keeps
			// the key pending until the bucket has removed it.
			if eraseErr := o.Erase(tenantID, key); eraseErr != nil && !errors.Is(eraseErr, ErrErasurePending) {
				log.Printf("[ATTACHMENTS] object %s may be orphaned after a failed write: %v", key, eraseErr)
			}
		}
		return PutResult{}, err
	}
	meta.VersionID = remote.VersionID
	return meta, nil
}

// Open fetches the whole current version and verifies its GCM tag, bound to this org and key,
// before any byte is readable. The object must be exactly sizeBytes (the attachment's recorded
// size, at most the fixed hard maximum) plus the seal: a lowered upload limit restricts new
// writes, never existing files. It serves ranges from a private local copy that Close removes.
func (o *S3Store) Open(ctx context.Context, tenantID, key string, sizeBytes int64, person string) (io.ReadSeekCloser, int64, error) {
	object, err := o.objectPath(ctx, tenantID, key)
	if err != nil {
		return nil, 0, err
	}
	if sizeBytes <= 0 || sizeBytes > config.MaxAllowedUploadBytes {
		return nil, 0, errObjectIntegrity
	}
	want := sizeBytes + SealedOverhead
	release, err := o.memory.acquire(ctx, person, want)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, s3OpTimeout)
	defer cancel()
	body, meta, err := o.client.Get(ctx, object, "")
	if err != nil {
		return nil, 0, err // s3.ErrNotFound is os.ErrNotExist
	}
	defer body.Close()
	if meta.Size != want {
		return nil, 0, errObjectIntegrity
	}
	sealed := make([]byte, want)
	if _, err := io.ReadFull(body, sealed); errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, 0, errObjectIntegrity
	} else if err != nil {
		return nil, 0, err
	}
	if n, _ := io.ReadFull(body, make([]byte, 1)); n != 0 {
		return nil, 0, errObjectIntegrity
	}
	plain, err := o.sealer.Open(object, sealed)
	if err != nil {
		return nil, 0, errObjectIntegrity
	}
	f, err := createVerified(o.scratch, ".verified-")
	if err != nil {
		return nil, 0, err
	}
	if _, err = f.Write(plain); err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, 0, err
	}
	return &verifiedObject{File: f}, int64(len(plain)), nil
}

// createVerified makes the private copy a download is served from (a test seam).
var createVerified = os.CreateTemp

type verifiedObject struct{ *os.File }

func (f *verifiedObject) Close() error {
	return errors.Join(f.File.Close(), os.Remove(f.File.Name()))
}

// Delete is a user's own delete: it hides the current version and the bucket keeps the
// previous one as its backup copy, which the store keeps charged to the org (§9.4).
func (o *S3Store) Delete(tenantID, key string) error {
	return o.Hide(context.Background(), tenantID, key)
}

// Hide writes a delete marker over the current version (Delete) within ctx and s3OpTimeout,
// the cell lookup included.
func (o *S3Store) Hide(ctx context.Context, tenantID, key string) error {
	ctx, cancel := context.WithTimeout(ctx, s3OpTimeout)
	defer cancel()
	object, err := o.objectPath(ctx, tenantID, key)
	if err != nil {
		return err
	}
	_, err = o.client.Delete(ctx, object, "")
	if errors.Is(err, s3.ErrNotFound) {
		return nil
	}
	return err
}

// Erase removes every version and delete marker of one object (erasure, purge, rollback). Under
// lifecycle erasure it instead hides the object and returns ErrErasurePending until no data
// version is left.
func (o *S3Store) Erase(tenantID, key string) error {
	return o.EraseContext(context.Background(), tenantID, key)
}

// EraseContext is Erase within ctx and s3OpTimeout, the cell lookup included.
func (o *S3Store) EraseContext(ctx context.Context, tenantID, key string) error {
	ctx, cancel := context.WithTimeout(ctx, s3OpTimeout)
	defer cancel()
	object, err := o.objectPath(ctx, tenantID, key)
	if err != nil {
		return err
	}
	if o.lifecycle {
		return o.lifecycleErase(ctx, object)
	}
	return o.client.DeleteAllVersions(ctx, object)
}

// VersionState is what a versioned bucket holds under one key, relative to a recorded version.
type VersionState struct {
	RecordedPresent bool // the recorded version still exists, current or not
	RecordedCurrent bool // the recorded version is the key's current version (not hidden)
	OtherVersions   int  // other versions with data under the key (delete markers excluded)
	OtherCurrent    bool // one of those is current: a restore or a rewrite replaced the recorded one
}

// Versions is the read-only, version-aware view of an object store. Hosted app keys may write
// delete markers but never delete a version (ky-kubernetes docs/HOSTED-BACKUPS.md section 2), so
// expiry reconciliation reads state here and only ever hides (Delete) a current object.
type Versions interface {
	VersionState(ctx context.Context, tenantID, key, versionID string) (VersionState, error)
	Hide(ctx context.Context, tenantID, key string) error
}

// ContextEraser is Erase bounded by the caller's context (S3Store). The disk store's Erase is
// local and needs none.
type ContextEraser interface {
	EraseContext(ctx context.Context, tenantID, key string) error
}

var _ ContextEraser = (*S3Store)(nil)

var _ Versions = (*S3Store)(nil)

// versionStatePages bounds one key's version listing; a write-once key has one version and a
// marker, so a longer history is refused rather than read without limit.
const versionStatePages = 4

// VersionState lists the versions and delete markers of one object (ListBucketVersions, read-only)
// and reports where versionID stands. A listing longer than versionStatePages fails.
func (o *S3Store) VersionState(ctx context.Context, tenantID, key, versionID string) (VersionState, error) {
	if versionID == "" {
		return VersionState{}, ErrInvalidKey
	}
	ctx, cancel := context.WithTimeout(ctx, s3OpTimeout)
	defer cancel()
	object, err := o.objectPath(ctx, tenantID, key)
	if err != nil {
		return VersionState{}, err
	}
	var st VersionState
	cursor := s3.VersionCursor{}
	for range versionStatePages {
		page, err := o.client.ListObjectVersions(ctx, object, cursor)
		if err != nil {
			return VersionState{}, err
		}
		for _, v := range page.Objects {
			if v.Key != object || v.DeleteMarker {
				continue // a longer key sharing the prefix, or a marker
			}
			if v.VersionID == versionID {
				st.RecordedPresent, st.RecordedCurrent = true, v.IsLatest
				continue
			}
			st.OtherVersions++
			st.OtherCurrent = st.OtherCurrent || v.IsLatest
		}
		if page.Next == (s3.VersionCursor{}) {
			return st, nil
		}
		cursor = page.Next
	}
	return VersionState{}, errors.New("blobs: version listing too long")
}

// DeletePrefix removes every version of every object of one org, orphans included. Under
// lifecycle erasure it hides every current object under the org's prefix and returns
// ErrErasurePending until a listing shows no data version left.
func (o *S3Store) DeletePrefix(tenantID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return o.DeletePrefixContext(ctx, tenantID)
}

// DeletePrefixContext is DeletePrefix within ctx, the cell lookup included; work done before
// ctx ends stays done, so a rerun continues it.
func (o *S3Store) DeletePrefixContext(ctx context.Context, tenantID string) error {
	prefix, err := o.orgPrefix(ctx, tenantID)
	if err != nil {
		return err
	}
	if o.lifecycle {
		data, err := o.hideUnder(ctx, prefix, false)
		if err == nil && data > 0 {
			err = ErrErasurePending
		}
		return err
	}
	return o.client.DeletePrefix(ctx, prefix)
}

// SweepStaleTemps removes staging directories and verified copies a crash left behind.
func (o *S3Store) SweepStaleTemps(olderThan time.Duration) int {
	entries, err := os.ReadDir(o.scratch)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-olderThan)
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, ".upload-") && !strings.HasPrefix(name, ".verified-") {
			continue
		}
		if info, err := e.Info(); err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if os.RemoveAll(filepath.Join(o.scratch, name)) == nil {
			removed++
		}
	}
	return removed
}
