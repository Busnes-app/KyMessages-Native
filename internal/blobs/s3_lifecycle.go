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

// hideUnder lists every version under prefix (only the exact key when exact), then writes a
// delete marker over each key whose current entry holds data. It returns how many data versions
// the listing saw, current or not. Markers are not data. The listing finishes before any hide,
// so a new marker never moves a page cursor; no hide starts once ctx ends.
func (o *S3Store) hideUnder(ctx context.Context, prefix string, exact bool) (int, error) {
	var data int
	var current []string
	cursor := s3.VersionCursor{}
	for {
		page, err := o.client.ListObjectVersions(ctx, prefix, cursor)
		if err != nil {
			return 0, err
		}
		for _, v := range page.Objects {
			if (exact && v.Key != prefix) || v.DeleteMarker {
				continue
			}
			data++
			if v.IsLatest {
				current = append(current, v.Key)
			}
		}
		if page.Next == (s3.VersionCursor{}) {
			break
		}
		cursor = page.Next
	}
	for _, key := range current {
		if err := ctx.Err(); err != nil {
			return data, err
		}
		if _, err := o.client.Delete(ctx, key, ""); err != nil && !errors.Is(err, s3.ErrNotFound) {
			return data, err
		}
	}
	return data, nil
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
