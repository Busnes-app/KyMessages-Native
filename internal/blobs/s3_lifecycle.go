package blobs

import (
	"context"
	"errors"

	"github.com/Busnes-app/ky-primitives/s3"
)

// ErrErasurePending means an erase or prefix delete hid every current object (a delete marker)
// but data versions remain for the bucket's lifecycle rule to remove. The caller keeps the work
// pending and asks again later; nil from Erase or DeletePrefix means no data version is left.
var ErrErasurePending = errors.New("blobs: erasure pending: hidden, waiting for the bucket lifecycle")

// ErrUnknownCell means the org's storage address (its home cell) is not recorded, so nothing
// about its objects can be read or confirmed absent.
var ErrUnknownCell = errors.New("blobs: the org's storage cell is unknown")

// ObjectOpTimeout bounds one object operation when the caller gives no deadline. An upload's
// object write may land this long after the request that started it gave up.
const ObjectOpTimeout = s3OpTimeout

// ContextPrefixDeleter is DeletePrefix bounded by the caller's context (S3Store).
type ContextPrefixDeleter interface {
	DeletePrefixContext(ctx context.Context, tenantID string) error
}

var _ ContextPrefixDeleter = (*S3Store)(nil)

// S3Option configures an S3Store.
type S3Option func(*S3Store)

// WithLifecycleErasure is the hosted erasure contract: the app key may write delete markers but
// never delete a version (ky-kubernetes docs/HOSTED-BACKUPS.md section 2), so Erase and
// DeletePrefix hide whatever is current and report ErrErasurePending until a version listing
// shows no data left. They never issue a version delete.
func WithLifecycleErasure() S3Option {
	return func(o *S3Store) { o.lifecycle = true }
}

// LifecycleErasure reports whether this store erases through the bucket lifecycle.
func (o *S3Store) LifecycleErasure() bool { return o.lifecycle }

// hideUnder lists every version under prefix (only the exact key when exact) page by page and,
// on each page, writes a delete marker over every key whose current entry holds data. It
// returns how many data versions the listing saw, current or not; markers are not data. A
// marker only adds a newer version to a key the cursor has already passed, so it never moves a
// page boundary, and work done before ctx ends stays done. No hide starts once ctx ends.
func (o *S3Store) hideUnder(ctx context.Context, prefix string, exact bool) (int, error) {
	var data int
	cursor := s3.VersionCursor{}
	for {
		page, err := o.client.ListObjectVersions(ctx, prefix, cursor)
		if err != nil {
			return data, err
		}
		for _, v := range page.Objects {
			if (exact && v.Key != prefix) || v.DeleteMarker {
				continue
			}
			data++
			if !v.IsLatest {
				continue
			}
			if err := ctx.Err(); err != nil {
				return data, err
			}
			if _, err := o.client.Delete(ctx, v.Key, ""); err != nil && !errors.Is(err, s3.ErrNotFound) {
				return data, err
			}
		}
		if page.Next == (s3.VersionCursor{}) {
			return data, nil
		}
		cursor = page.Next
	}
}

// lifecycleErase is Erase under the hosted contract.
func (o *S3Store) lifecycleErase(ctx context.Context, object string) error {
	data, err := o.hideUnder(ctx, object, true)
	if err != nil {
		return err
	}
	if data > 0 {
		return ErrErasurePending
	}
	return nil
}
