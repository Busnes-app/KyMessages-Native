package blobs

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Busnes-app/ky-primitives/s3"
)

// OrgFiles is every attachment object of one org.
type OrgFiles struct {
	TenantID string
	// Cell is the one the objects are under. Known is false when it is not the org's: no download
	// finds them there.
	Cell  string
	Known bool
	// NoCell: the database records no cell for the org, so it does not know the org.
	NoCell bool
	// Files is by key: the current version and its size without the seal, or an empty version when
	// only hidden versions are left.
	Files map[string]FileVersion
}

type FileVersion struct {
	VersionID string
	SizeBytes int64
}

// EachOrg lists every attachment object under the app's prefix, read-only, and hands them over org by
// org. other counts objects that are at no attachment's address. A file whose current version has no
// number of its own is an error.
func (o *S3Store) EachOrg(ctx context.Context, each func(OrgFiles) error) (other int, err error) {
	root := o.app + "/cells/"
	var org OrgFiles
	done := map[string]bool{}
	flush := func() error {
		if org.Files == nil {
			return nil
		}
		place := org.Cell + "/" + org.TenantID
		if done[place] { // never judge an org by a part of its files
			return fmt.Errorf("blobs: the bucket does not list its objects in order (%s)", place)
		}
		done[place] = true
		cell, err := o.cellOf(ctx, org.TenantID)
		if err != nil && !errors.Is(err, ErrUnknownCell) {
			return err
		}
		org.Known, org.NoCell = err == nil && cell == org.Cell, err != nil
		return each(org)
	}
	cursor := s3.VersionCursor{}
	for {
		pctx, cancel := context.WithTimeout(ctx, s3OpTimeout)
		page, err := o.client.ListObjectVersions(pctx, root, cursor)
		cancel()
		if err != nil {
			return other, err
		}
		for _, v := range page.Objects {
			if v.DeleteMarker {
				continue
			}
			// <cell>/orgs/<tenant>/att/<key>
			p := strings.Split(strings.TrimPrefix(v.Key, root), "/")
			if len(p) != 5 || p[1] != "orgs" || p[3] != "att" || !ValidKey(p[4]) {
				other++
				continue
			}
			if org.Files == nil || org.Cell != p[0] || org.TenantID != p[2] {
				if err := flush(); err != nil {
					return other, err
				}
				org = OrgFiles{Cell: p[0], TenantID: p[2], Files: map[string]FileVersion{}}
			}
			if v.IsLatest {
				// Stored while the bucket kept no versions: there is no number to record, and hiding
				// it would delete it. One underneath a proper version does no harm.
				if v.VersionID == "" || v.VersionID == "null" {
					return other, fmt.Errorf("blobs: %s was stored while versioning was off. Turn versioning on for the bucket and copy the files again", v.Key)
				}
				org.Files[p[4]] = FileVersion{VersionID: v.VersionID, SizeBytes: v.Size - SealedOverhead}
			} else if _, there := org.Files[p[4]]; !there {
				org.Files[p[4]] = FileVersion{}
			}
		}
		if page.Next == (s3.VersionCursor{}) {
			return other, flush()
		}
		cursor = page.Next
	}
}
