package database

import (
	"cmp"
	"context"
	"strconv"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"unknwon.dev/git-lfs-server/lfs"
)

var _ lfs.Store = (*DB)(nil)

type Object struct {
	ID         int64      `gorm:"column:id;primaryKey"`
	OID        string     `gorm:"column:oid;uniqueIndex;not null"`
	Size       *int64     `gorm:"column:size"`
	ObjectURI  *string    `gorm:"column:object_uri"`
	RepoCount  int64      `gorm:"column:repo_count;not null;default:0"`
	CreatedAt  time.Time  `gorm:"column:created_at;not null;default:now()"`
	VerifiedAt *time.Time `gorm:"column:verified_at"`
}

var ErrObjectNotFound = errors.New("database: object not found")

// LinkObject is the storage.Proxier verify-equivalent path: bytes are already
// stored, write a fully-populated (verified) objects row and link it to
// repoName in one transaction. Returns the canonical object_uri (which may
// differ from the just-uploaded URI if another concurrent upload won the
// race, and caller MUST compare and clean up).
func (d *DB) LinkObject(ctx context.Context, repoName, oid string, size int64, objectURI string) (storedURI string, err error) {
	err = d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var object Object
		if err := tx.Raw(`
INSERT INTO objects (oid, size, object_uri, repo_count, created_at, verified_at)
VALUES (@oid, @size, @objectURI, 0, now(), now())
ON CONFLICT (oid) DO UPDATE SET
	size        = COALESCE(objects.size, EXCLUDED.size),
	object_uri  = COALESCE(objects.object_uri, EXCLUDED.object_uri),
	verified_at = COALESCE(objects.verified_at, EXCLUDED.verified_at)
RETURNING *`,
			map[string]any{"oid": oid, "size": size, "objectURI": objectURI},
		).Scan(&object).Error; err != nil {
			return errors.Wrap(err, "upsert object")
		}
		if storedSize := *cmp.Or(object.Size, new(int64(-1))); storedSize != size {
			return errors.Newf("oid %q already stored with size %d (request claimed %d)", oid, storedSize, size)
		}
		storedURI = *cmp.Or(object.ObjectURI, new(""))
		if storedURI == "" {
			return errors.Newf("oid %q upserted without object_uri", oid)
		}

		res := tx.Exec(`
INSERT INTO repo_objects (repo_name, object_id, created_at)
VALUES (@repoName, @objectID, now())
ON CONFLICT (repo_name, object_id) DO NOTHING`,
			map[string]any{"repoName": repoName, "objectID": object.ID},
		)
		if res.Error != nil {
			return errors.Wrap(res.Error, "upsert repo object")
		}
		if res.RowsAffected > 0 {
			if err := tx.Exec(`
UPDATE objects
SET repo_count = (SELECT COUNT(*) FROM repo_objects WHERE object_id = @id)
WHERE id = @id`,
				map[string]any{"id": object.ID},
			).Error; err != nil {
				return errors.Wrap(err, "update repo_count")
			}
		}
		return nil
	})
	if err != nil {
		return "", errors.Wrap(err, "link object")
	}
	return storedURI, nil
}

// InsertPendingObject inserts a row with NULL size/object_uri/verified_at only if
// no row exists for oid. An existing pending row gets a new created_at, so that
// SweepOrphanObjects does not delete the content of an upload in progress.
func (d *DB) InsertPendingObject(ctx context.Context, oid string) error {
	if err := d.db.WithContext(ctx).Exec(`
INSERT INTO objects (oid, repo_count, created_at)
VALUES (@oid, 0, now())
ON CONFLICT (oid) DO UPDATE SET created_at = now()
WHERE objects.verified_at IS NULL`,
		map[string]any{"oid": oid},
	).Error; err != nil {
		return errors.Wrap(err, "insert pending object")
	}
	return nil
}

// VerifyObject marks the pending object for oid as verified and links to the
// given repository. Returns the canonical object_uri (which may differ from
// the just-uploaded URI if another concurrent verify won the race, and caller
// MUST compare and clean up).
func (d *DB) VerifyObject(ctx context.Context, repoName, oid string, size int64, objectURI string) (storedURI string, err error) {
	err = d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
UPDATE objects
SET size = @size, object_uri = @objectURI, verified_at = now()
WHERE oid = @oid AND verified_at IS NULL`,
			map[string]any{"oid": oid, "size": size, "objectURI": objectURI},
		).Error; err != nil {
			return errors.Wrap(err, "mark object verified")
		}

		var object Object
		if err := tx.Raw(
			`SELECT * FROM objects WHERE oid = @oid LIMIT 1`,
			map[string]any{"oid": oid},
		).Scan(&object).Error; err != nil {
			return errors.Wrap(err, "reload verified object")
		}
		if object.ID == 0 {
			return errors.WithStack(ErrObjectNotFound)
		}
		if storedSize := *cmp.Or(object.Size, new(int64(-1))); storedSize != size {
			return errors.Newf("oid %q stored with size %d (verify claimed %d)", oid, storedSize, size)
		}
		storedURI = *cmp.Or(object.ObjectURI, new(""))
		if storedURI == "" {
			return errors.Newf("oid %q verified without object_uri", oid)
		}

		res := tx.Exec(`
INSERT INTO repo_objects (repo_name, object_id, created_at)
VALUES (@repoName, @objectID, now())
ON CONFLICT (repo_name, object_id) DO NOTHING`,
			map[string]any{"repoName": repoName, "objectID": object.ID},
		)
		if res.Error != nil {
			return errors.Wrap(res.Error, "upsert repo object")
		}
		if res.RowsAffected > 0 {
			if err := tx.Exec(`
UPDATE objects
SET repo_count = (SELECT COUNT(*) FROM repo_objects WHERE object_id = @id)
WHERE id = @id`,
				map[string]any{"id": object.ID},
			).Error; err != nil {
				return errors.Wrap(err, "update repo_count")
			}
		}
		return nil
	})
	if err != nil {
		return "", errors.Wrap(err, "verify object")
	}
	return storedURI, nil
}

// GetRepoObjects fetches verified objects for the given OIDs that are linked to
// the repository. Results are keyed by OID, silently dropping missing OIDs.
func (d *DB) GetRepoObjects(ctx context.Context, repoName string, oids []string) (map[string]lfs.Object, error) {
	if len(oids) == 0 {
		return map[string]lfs.Object{}, nil
	}
	var rows []Object
	err := d.db.WithContext(ctx).Raw(`
SELECT objects.*
FROM objects
JOIN repo_objects ON repo_objects.object_id = objects.id
WHERE
	repo_objects.repo_name = @repoName
AND objects.oid = ANY(@oids)
AND objects.verified_at IS NOT NULL`,
		map[string]any{"repoName": repoName, "oids": pq.Array(oids)},
	).Scan(&rows).Error
	if err != nil {
		return nil, errors.Wrap(err, "select repo objects by OIDs")
	}
	return verifiedObjectsByOID(rows), nil
}

// verifiedObjectsByOID converts verified rows, whose size and object_uri are
// guaranteed non-null by the check_verified_consistency constraint.
func verifiedObjectsByOID(rows []Object) map[string]lfs.Object {
	out := make(map[string]lfs.Object, len(rows))
	for _, r := range rows {
		out[r.OID] = lfs.Object{
			OID:  r.OID,
			Size: *cmp.Or(r.Size, new(int64(-1))),
			URI:  *cmp.Or(r.ObjectURI, new("")),
		}
	}
	return out
}

// DeleteContentFunc deletes the stored content of objects, and returns the
// objects whose content is deleted.
type DeleteContentFunc func(objects []Object) (deleted []Object)

// SweepOrphanObjects deletes up to limit pending objects (verified_at IS NULL)
// whose created_at is older than orphanAge, after deleteContent deletes their
// content. Selection uses FOR UPDATE SKIP LOCKED so multiple lfsd instances
// running the janitor concurrently never contend on the same rows.
//
// deleteContent runs while the transaction holds the row locks, so an upload
// that records the same object waits until the content is gone, and then
// stores the content again. Rows whose content fails to be deleted are kept for
// the next sweep. It returns the number of deleted rows.
func (d *DB) SweepOrphanObjects(ctx context.Context, orphanAge time.Duration, limit int, deleteContent DeleteContentFunc) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	var deletedCount int
	err := d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []Object
		if err := tx.Raw(`
SELECT *
FROM objects
WHERE verified_at IS NULL
  AND created_at < now() - CAST(@age AS interval)
ORDER BY created_at
LIMIT @limit
FOR UPDATE SKIP LOCKED`,
			map[string]any{
				"age":   formatPGInterval(orphanAge),
				"limit": limit,
			},
		).Scan(&rows).Error; err != nil {
			return errors.Wrap(err, "select orphan objects")
		}
		var err error
		deletedCount, err = deleteObjectRows(tx, deleteContent(rows))
		return errors.Wrap(err, "delete orphan objects")
	})
	if err != nil {
		return 0, errors.Wrap(err, "sweep orphan objects")
	}
	return deletedCount, nil
}

// SweepUnreferencedObjects deletes up to limit verified objects whose
// repo_count has dropped to zero, after deleteContent deletes their content
// like in SweepOrphanObjects. It returns the number of deleted rows.
//
// Selection uses FOR UPDATE SKIP LOCKED. LinkObject's upsert takes the same
// row lock before touching repo_objects, so a relink that started before our
// lock will have committed (and bumped repo_count off zero) before we acquire,
// and a relink that starts after will block on our lock until we commit.
func (d *DB) SweepUnreferencedObjects(ctx context.Context, limit int, deleteContent DeleteContentFunc) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	var deletedCount int
	err := d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidates []Object
		if err := tx.Raw(`
SELECT *
FROM objects
WHERE verified_at IS NOT NULL
  AND repo_count = 0
ORDER BY verified_at
LIMIT @limit
FOR UPDATE SKIP LOCKED`,
			map[string]any{
				"limit": limit,
			},
		).Scan(&candidates).Error; err != nil {
			return errors.Wrap(err, "select unreferenced objects")
		}
		var err error
		deletedCount, err = deleteObjectRows(tx, deleteContent(candidates))
		return errors.Wrap(err, "delete unreferenced objects")
	})
	if err != nil {
		return 0, errors.Wrap(err, "sweep unreferenced objects")
	}
	return deletedCount, nil
}

func deleteObjectRows(tx *gorm.DB, objects []Object) (int, error) {
	if len(objects) == 0 {
		return 0, nil
	}
	ids := make([]int64, len(objects))
	for i, o := range objects {
		ids[i] = o.ID
	}
	res := tx.Exec(
		`DELETE FROM objects WHERE id = ANY(@ids)`,
		map[string]any{"ids": pq.Array(ids)},
	)
	if res.Error != nil {
		return 0, errors.Wrap(res.Error, "delete objects")
	}
	return int(res.RowsAffected), nil
}

// formatPGInterval renders a Go duration as a Postgres interval literal in
// seconds. The numeric form sidesteps locale-sensitive parsing of strings
// like "24 hours".
func formatPGInterval(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64) + " seconds"
}
