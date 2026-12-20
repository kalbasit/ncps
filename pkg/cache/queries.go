package cache

import (
	"context"
	"database/sql"

	entchunk "github.com/kalbasit/ncps/ent/chunk"
	entnarfile "github.com/kalbasit/ncps/ent/narfile"
	entnarinfo "github.com/kalbasit/ncps/ent/narinfo"

	"github.com/kalbasit/ncps/ent"
	"github.com/kalbasit/ncps/ent/predicate"
)

// narInfoByHash returns the single narinfo row with the given hash. q may
// be either c.dbClient.Ent().NarInfo or a transaction's tx.NarInfo — both
// are *ent.NarInfoClient — so the same helper serves transactional and
// non-transactional callers. When no row matches it returns an error for
// which ent.IsNotFound reports true, identical to the inline
// Query().Where(HashEQ).Only(ctx) it replaces.
func narInfoByHash(ctx context.Context, q *ent.NarInfoClient, hash string) (*ent.NarInfo, error) {
	return q.Query().Where(entnarinfo.HashEQ(hash)).Only(ctx)
}

// OpaqueNarInfoTombstone matches the narinfo rows LRU keeps for evicted
// opaque-upstream entries: a narinfo whose upstream NAR path is opaque (Attic,
// Cachix) and that no nar_file links. The row is the only record of the
// opaque path, so a client still holding the rewritten narinfo can have the
// NAR re-fetched (issue #1565). It holds no bytes, is never an LRU candidate,
// is relinked when its NAR is fetched again, and expires after
// opaqueNarInfoTombstoneRetention. fsck must not treat it as corruption.
func OpaqueNarInfoTombstone() predicate.NarInfo {
	return entnarinfo.And(
		entnarinfo.UpstreamURLNotNil(),
		entnarinfo.UpstreamURLNEQ(""),
		entnarinfo.Not(entnarinfo.HasNarInfoNarFiles()),
	)
}

// chunksByHashes returns every chunk row whose hash is in hashes. q may be
// a client or transaction chunk client. An empty hashes slice returns no
// rows without issuing a query — both avoiding a needless round-trip and
// sidestepping the dialect-specific pitfalls of an empty SQL `IN ()`.
func chunksByHashes(ctx context.Context, q *ent.ChunkClient, hashes []string) ([]*ent.Chunk, error) {
	if len(hashes) == 0 {
		return nil, nil
	}

	return q.Query().Where(entchunk.HashIn(hashes...)).All(ctx)
}

// totalNarFileSize returns the sum of file_size across all nar_files rows,
// or 0 when the table is empty (or the SUM is SQL NULL). It performs no
// logging; callers apply their own error-handling policy.
func totalNarFileSize(ctx context.Context, q *ent.NarFileClient) (int64, error) {
	var rows []struct {
		Sum sql.NullInt64 `sql:"sum"`
	}

	if err := q.Query().
		Aggregate(ent.Sum(entnarfile.FieldFileSize)).
		Scan(ctx, &rows); err != nil {
		return 0, err
	}

	if len(rows) > 0 && rows[0].Sum.Valid {
		return rows[0].Sum.Int64, nil
	}

	return 0, nil
}
