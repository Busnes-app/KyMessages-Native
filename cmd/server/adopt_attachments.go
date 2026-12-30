package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const adoptUsage = `Usage: kymessages adopt-attachments -replicas-stopped [-verify] [-confirm [-hide-without-row <number>]]

Run it after every restore of the database, before the first replica starts: it finds the files
that were sent after the backup. If the attachments were copied into another bucket, run it once
every file is there: a copied object has a new version number, and this records the new ones.

  -replicas-stopped  confirms that every replica is stopped, including any that still uses the
                     database this one replaces
  -verify            read every file and compare it with its recorded checksum, instead of one per
                     organization
  -confirm           record the numbers, and hide the files of messages and organizations deleted
                     before (without it, only compare)
  -hide-without-row  also hide the files the database does not know, such as those sent after the
                     backup. Give the number this command showed: it refuses any other, and refuses
                     when no file shows that this is the right bucket and seal key
`

// adoption is what one pass over the bucket found.
type adoption struct {
	orgs, found, renumbered, missing, hidden, wrongSize, unreadable, deleted, withoutRow, withoutRowHidden, otherOrgs, elsewhere int

	unknown map[string][]string // the files without a row by org, sorted
	readErr error               // of the first unreadable file
	proof   *unknownFile        // one file without a row
}

type unknownFile struct {
	org, key string
	size     int64
}

// runAdoptAttachments is the multi-mode restore step after the attachments moved to another bucket.
func runAdoptAttachments(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("adopt-attachments", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	stopped := flags.Bool("replicas-stopped", false, "")
	verify := flags.Bool("verify", false, "")
	confirm := flags.Bool("confirm", false, "")
	hide := flags.Int("hide-without-row", -1, "")
	err := flags.Parse(args)
	counted := false
	flags.Visit(func(f *flag.Flag) { counted = counted || f.Name == "hide-without-row" })
	if err != nil || !*stopped || flags.NArg() > 0 || (counted && (*hide < 0 || !*confirm)) {
		return errors.New(adoptUsage)
	}
	cfg, err := config.LoadForMaintenance()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}
	if !cfg.Tenancy.IsMultiTenant() || cfg.Attachments.ObjectStore == nil {
		return errors.New("adopt-attachments is for multi mode with object storage: other installs use restore-attachments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // the scratch directory goes even then
	defer stop()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return fmt.Errorf("DB error: %w", err)
	}
	defer st.Close()
	scratch, err := os.MkdirTemp("", "kymessages-adopt-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	files, err := api.OpenObjectStore(cfg, st, scratch)
	if err != nil {
		return err
	}
	return adoptAttachments(ctx, st, files, cfg.Attachments.ObjectStore, out, *verify, *confirm, *hide)
}

func adoptAttachments(ctx context.Context, st store.Store, files *blobs.S3Store, at *config.ObjectStoreConfig, out io.Writer, verify, confirm bool, hide int) error {
	fmt.Fprintf(out, "Bucket: %s\nPrefix: %s\n\n", at.S3.Bucket, at.Prefix)
	a, err := adoptPass(ctx, st, files, verify, false, nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, `Organizations:                              %d
Files found:                                %d
Version numbers to record:                  %d
Deleted before, to hide:                    %d
Files missing in the bucket:                %d
Files there but hidden:                     %d
Files of another size than recorded:        %d
Files that could not be read or differ:     %d
Files the database does not know:           %d
Files of organizations it does not know:    %d
Objects that are no attachment's:           %d
`, a.orgs, a.found, a.renumbered, a.deleted, a.missing, a.hidden, a.wrongSize, a.unreadable, a.withoutRow, a.otherOrgs, a.elsewhere)
	if a.unreadable > 0 {
		return fmt.Errorf("nothing changed: some files can't be read (%w). Check KY_ATTACHMENTS_S3_SEAL_KEY_FILE, KY_ATTACHMENTS_S3_PREFIX and the copy", a.readErr)
	}
	// With -hide-without-row one of the other files has to show below that this is the right bucket.
	if a.found == 0 && a.missing+a.hidden+a.wrongSize > 0 && hide <= 0 {
		return errors.New("nothing changed: the bucket has none of the files the database knows. Check KY_ATTACHMENTS_S3_BUCKET and KY_ATTACHMENTS_S3_PREFIX. If they are right and all of these files were deleted after the backup, go on with -confirm -hide-without-row")
	}
	if hide >= 0 && hide != a.withoutRow {
		return fmt.Errorf("nothing changed: -hide-without-row %d, but the database does not know %d files", hide, a.withoutRow)
	}
	if hide > 0 && a.found == 0 { // no file the database knows is left: one of the others opens only with the right key at the right address
		r, _, err := files.Open(ctx, a.proof.org, a.proof.key, a.proof.size, "")
		if err != nil {
			return fmt.Errorf("nothing changed: no file the database knows is there, and one that it does not know can't be opened (%w). Check KY_ATTACHMENTS_S3_BUCKET, KY_ATTACHMENTS_S3_PREFIX and KY_ATTACHMENTS_S3_SEAL_KEY_FILE", err)
		}
		r.Close()
	}
	if confirm {
		var unknown map[string][]string
		if hide > 0 {
			unknown = a.unknown // no others: a file may have come since
		}
		if a, err = adoptPass(ctx, st, files, false, true, unknown); err != nil {
			return fmt.Errorf("not finished, run it again: %w", err)
		}
		if err := st.Audit().LogAudit(ctx, &store.AuditRecord{Action: "restore.attachments_adopted", Resource: "attachments",
			Details: fmt.Sprintf("renumbered=%d deleted_hidden=%d missing=%d hidden=%d wrong_size=%d without_row=%d without_row_hidden=%d", a.renumbered, a.deleted, a.missing, a.hidden, a.wrongSize, a.withoutRow, a.withoutRowHidden)}); err != nil {
			return err
		}
		fmt.Fprintln(out, "Recorded.")
	} else {
		fmt.Fprintln(out, "Nothing changed: run it again with -confirm.")
	}
	if n := a.missing + a.hidden + a.wrongSize; n > 0 {
		return fmt.Errorf("%d files are not there as recorded: their downloads will fail. Copy them and run this again; go on without them only if they are lost", n)
	}
	return nil
}

// adoptPass goes through every org's files once. With apply it records the versions and hides what
// was deleted before, and of the files without a row those in hide, by org.
func adoptPass(ctx context.Context, st store.Store, files *blobs.S3Store, verify, apply bool, hide map[string][]string) (adoption, error) {
	a := adoption{unknown: map[string][]string{}}
	rest, err := st.Chat().FileOrgs(ctx)
	if err != nil {
		return a, err
	}
	org := func(tenantID string, stored map[string]blobs.FileVersion) error {
		a.orgs++
		got, err := st.Chat().AdoptFiles(ctx, tenantID, stored, apply)
		if err != nil {
			return fmt.Errorf("organization %s: %w", tenantID, err)
		}
		a.found += len(got.Found)
		a.renumbered += got.Renumbered
		a.missing += got.Missing
		a.hidden += got.Hidden
		a.wrongSize += got.WrongSize
		a.deleted += len(got.Deleted)
		a.withoutRow += len(got.WithoutRow)
		if len(got.WithoutRow) > 0 {
			a.unknown[tenantID] = got.WithoutRow
			if a.proof == nil {
				key := got.WithoutRow[0]
				a.proof = &unknownFile{tenantID, key, stored[key].SizeBytes}
			}
		}
		if apply {
			gone := got.Deleted
			for _, key := range got.WithoutRow {
				if _, seen := slices.BinarySearch(hide[tenantID], key); seen {
					gone = append(gone, key)
					a.withoutRowHidden++
				}
			}
			for _, key := range gone {
				if err := files.Hide(ctx, tenantID, key); err != nil {
					return fmt.Errorf("organization %s: hiding a file: %w", tenantID, err)
				}
			}
			return nil
		}
		check := got.Found
		if !verify {
			check = check[:min(1, len(check))] // one shows that the seal key and the address are right
		}
		for _, f := range check {
			if err := verifyFile(ctx, files, tenantID, f); err != nil {
				if ctx.Err() != nil {
					return err
				}
				a.unreadable++
				if a.readErr == nil {
					a.readErr = err
				}
			}
		}
		return nil
	}
	elsewhere, err := files.EachOrg(ctx, func(o blobs.OrgFiles) error {
		if o.NoCell { // newer than the backup: the directory brings it back when a replica starts
			for _, f := range o.Files {
				if f.VersionID != "" {
					a.otherOrgs++
				}
			}
			return nil
		}
		if !o.Known { // not where a download looks: its rows, if any, are missing their files
			a.elsewhere += len(o.Files)
			return nil
		}
		rest = slices.DeleteFunc(rest, func(id string) bool { return id == o.TenantID })
		return org(o.TenantID, o.Files)
	})
	if err != nil {
		return a, err
	}
	a.elsewhere += elsewhere
	for _, tenantID := range rest {
		if err := org(tenantID, nil); err != nil {
			return a, err
		}
	}
	return a, nil
}

func verifyFile(ctx context.Context, files *blobs.S3Store, tenantID string, f store.AttachmentFile) error {
	r, _, err := files.Open(ctx, tenantID, f.BlobKey, f.SizeBytes, "")
	if err != nil {
		return err
	}
	defer r.Close()
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != f.SHA256Hex {
		return errors.New("another checksum than recorded")
	}
	return nil
}
