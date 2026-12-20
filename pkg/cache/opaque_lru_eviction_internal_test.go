package cache

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	entnarinfo "github.com/kalbasit/ncps/ent/narinfo"

	"github.com/kalbasit/ncps/pkg/cache/upstream"
	"github.com/kalbasit/ncps/pkg/nar"
	"github.com/kalbasit/ncps/pkg/storage/chunk"
	"github.com/kalbasit/ncps/testdata"
	"github.com/kalbasit/ncps/testhelper"
)

// opaqueLRUFixture is an upstream that, like Attic or Cachix, serves its NARs
// only under an opaque path that cannot be derived from the NarHash.
type opaqueLRUFixture struct {
	narInfoHash string
	narHash     string
	narBody     string
	opaqueHits  atomic.Int32
}

func newOpaqueLRUFixture(t *testing.T, c *Cache) *opaqueLRUFixture {
	t.Helper()

	const (
		narSize    = 50308
		opaqueURL  = "nar/0123456789abcdfghijklmnpqrsvwxyz.nar"
		opaquePath = "/" + opaqueURL
	)

	// A real zstd body whose NarSize matches, so eager CDC can decompress and
	// chunk it.
	f := &opaqueLRUFixture{
		narInfoHash: "0123456789abcdfghijklmnpqrsvwxyz",
		narHash:     "188g68hrjilbsjifcj70k8729zqhm9sl1q336vg5wxwzw0qp0sk4",
		narBody:     compressZstd(t, testhelper.MustRandString(narSize)),
	}

	// Attic-style narinfo: the NAR lives at nar/<storeHash>.nar, which ncps
	// rewrites to nar/<NarHash>.nar.zst for its clients.
	narInfoText := fmt.Sprintf(`StorePath: /nix/store/%s-opaque-1.0
URL: %s
Compression: zstd
FileHash: sha256:1xqqdh1yn5sz3d6wcz3qz3azm5mbypwq6mv8g2dal1v042h0sprf
FileSize: %d
NarHash: sha256:%s
NarSize: %d
References: %s-opaque-1.0
`, f.narInfoHash, opaqueURL, len(f.narBody), f.narHash, narSize, f.narInfoHash)

	ts := testdata.NewTestServer(t, 40)
	t.Cleanup(ts.Close)

	ts.AddMaybeHandler(func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/" + f.narInfoHash + ".narinfo":
			_, _ = w.Write([]byte(narInfoText))

			return true
		case opaquePath:
			if r.Method == http.MethodGet {
				f.opaqueHits.Add(1)
			}

			w.Header().Set("Content-Length", strconv.Itoa(len(f.narBody)))
			_, _ = w.Write([]byte(f.narBody))

			return true
		}

		return false
	})

	uc, err := upstream.New(newContext(), testhelper.MustParseURL(t, ts.URL), &upstream.Options{})
	require.NoError(t, err)

	c.AddUpstreamCaches(newContext(), uc)
	c.SetRecordAgeIgnoreTouch(0)

	<-c.GetHealthChecker().Trigger()

	return f
}

func (f *opaqueLRUFixture) requireNarServed(t *testing.T, c *Cache, narURL nar.URL, msg string) {
	t.Helper()

	_, _, rc, err := c.GetNar(newContext(), narURL)
	require.NoError(t, err, msg)

	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	assert.Equal(t, []byte(f.narBody), got, msg)
}

func narInfoLinked(t *testing.T, c *Cache, hash string) bool {
	t.Helper()

	linked, err := c.dbClient.Ent().NarInfo.Query().
		Where(entnarinfo.HashEQ(hash), entnarinfo.HasNarInfoNarFiles()).
		Exist(newContext())
	require.NoError(t, err)

	return linked
}

// requireNoUpstreamJob waits until no download of the NAR is in flight, so an
// eviction is not followed by a request served from that finished download's
// state instead of a fresh upstream fetch.
func requireNoUpstreamJob(t *testing.T, c *Cache, narURL nar.URL) {
	t.Helper()

	require.Eventually(t, func() bool {
		return !c.hasUpstreamJob(narURL.Hash)
	}, 10*time.Second, 20*time.Millisecond, "the NAR download must settle before eviction")
}

// ageNarInfo moves the narinfo's last_accessed_at back by age.
func ageNarInfo(t *testing.T, c *Cache, rebind func(string) string, hash string, age time.Duration) {
	t.Helper()

	_, err := c.dbClient.DB().ExecContext(newContext(),
		rebind("UPDATE narinfos SET last_accessed_at = ? WHERE hash = ?"), time.Now().Add(-age), hash)
	require.NoError(t, err)
}

// narInfoRecentlyAccessed reports whether the narinfo was accessed within the
// last hour.
func narInfoRecentlyAccessed(t *testing.T, c *Cache, hash string) bool {
	t.Helper()

	ni, err := c.dbClient.Ent().NarInfo.Query().Where(entnarinfo.HashEQ(hash)).Only(newContext())
	require.NoError(t, err)

	return ni.LastAccessedAt != nil && time.Since(*ni.LastAccessedAt) < time.Hour
}

// testOpaqueNarServedAfterLRUEviction reproduces issue #1565: a Nix client that
// still holds ncps's rewritten narinfo (URL: nar/<NarHash>.nar.zst) in its
// positive cache requests the NAR directly, without fetching the narinfo again,
// after LRU evicted the entry. ncps must still map the rewritten URL back to the
// upstream's opaque path and serve the NAR instead of answering 404.
func testOpaqueNarServedAfterLRUEviction(factory cacheFactory) func(*testing.T) {
	return func(t *testing.T) {
		t.Parallel()

		c, _, _, _, rebind, cleanup := factory(t)
		t.Cleanup(cleanup)

		f := newOpaqueLRUFixture(t, c)
		ctx := newContext()

		ni, err := c.GetNarInfo(ctx, f.narInfoHash)
		require.NoError(t, err)

		narURL, err := nar.ParseURL(ni.URL)
		require.NoError(t, err)
		require.Equal(t, f.narHash, narURL.Hash, "ncps must re-serve the NAR under its own hash-named URL")

		f.requireNarServed(t, c, narURL, "the NAR must be served before eviction")

		require.Eventually(t, func() bool {
			return c.HasNarInStore(ctx, narURL) && narInfoLinked(t, c, f.narInfoHash)
		}, 10*time.Second, 20*time.Millisecond, "the NAR must be stored and linked before eviction")

		requireNoUpstreamJob(t, c, narURL)

		// Evict everything, as an LRU pass on a cache over its max-size does.
		c.SetMaxSize(0)
		c.runLRU(ctx)()

		// The NAR payload and its nar_file row are reclaimed: eviction frees the
		// space it accounts for.
		assert.False(t, c.HasNarInStore(ctx, narURL), "LRU must remove the NAR bytes")

		narFiles, err := c.dbClient.Ent().NarFile.Query().Count(ctx)
		require.NoError(t, err)
		assert.Zero(t, narFiles, "LRU must remove the nar_file rows it accounts for")

		// A second pass (nothing left to reclaim) must not drop the mapping either.
		c.runLRU(ctx)()

		// The client's narinfo was fetched days ago.
		ageNarInfo(t, c, rebind, f.narInfoHash, 72*time.Hour)

		hitsBefore := f.opaqueHits.Load()

		// The client skips the narinfo and asks for the rewritten NAR URL directly.
		f.requireNarServed(t, c, narURL, "an evicted opaque NAR must be re-fetched from upstream, not 404")

		assert.Greater(t, f.opaqueHits.Load(), hitsBefore, "the NAR must be re-fetched from the opaque upstream path")

		// The re-fetched NAR is linked back to its narinfo, so LRU accounts for it
		// and evicts it in order rather than as an orphan.
		require.Eventually(t, func() bool {
			return c.HasNarInStore(ctx, narURL) && narInfoLinked(t, c, f.narInfoHash)
		}, 10*time.Second, 20*time.Millisecond, "the re-fetched NAR must be linked back to its narinfo")

		assert.True(t, narInfoRecentlyAccessed(t, c, f.narInfoHash),
			"relinking must mark the narinfo accessed so the re-fetched NAR is not evicted first")

		// The narinfo itself is still served (re-pulled from upstream).
		ni2, err := c.GetNarInfo(ctx, f.narInfoHash)
		require.NoError(t, err)
		assert.Equal(t, ni.URL, ni2.URL)
	}
}

// testOpaqueNarInfoServedAfterLRUEviction checks the narinfo endpoint for an
// evicted opaque entry: the row LRU keeps behind has no NAR, so it is a cache
// miss that re-pulls the narinfo (and the NAR) from upstream.
func testOpaqueNarInfoServedAfterLRUEviction(factory cacheFactory) func(*testing.T) {
	return func(t *testing.T) {
		t.Parallel()

		c, _, _, _, _, cleanup := factory(t)
		t.Cleanup(cleanup)

		f := newOpaqueLRUFixture(t, c)
		ctx := newContext()

		ni, err := c.GetNarInfo(ctx, f.narInfoHash)
		require.NoError(t, err)

		narURL, err := nar.ParseURL(ni.URL)
		require.NoError(t, err)

		f.requireNarServed(t, c, narURL, "the NAR must be served before eviction")

		require.Eventually(t, func() bool {
			return c.HasNarInStore(ctx, narURL) && narInfoLinked(t, c, f.narInfoHash)
		}, 10*time.Second, 20*time.Millisecond)

		requireNoUpstreamJob(t, c, narURL)

		c.SetMaxSize(0)
		c.runLRU(ctx)()

		require.False(t, c.HasNarInStore(ctx, narURL))

		ni2, err := c.GetNarInfo(ctx, f.narInfoHash)
		require.NoError(t, err, "the narinfo of an evicted opaque entry must be re-pulled, not fail")
		assert.Equal(t, ni.URL, ni2.URL)

		require.Eventually(t, func() bool {
			return narInfoLinked(t, c, f.narInfoHash)
		}, 10*time.Second, 20*time.Millisecond, "the re-pulled narinfo must be linked to its nar_file again")

		f.requireNarServed(t, c, narURL, "the NAR must be served after the narinfo was re-pulled")
	}
}

// testOpaqueNarInfoTombstoneExpiry checks that the rows LRU keeps for evicted
// opaque entries do not accumulate: once older than the retention window (the
// longest a client is expected to cache the narinfo) they are deleted, and an
// entry already that old when evicted is deleted outright.
func testOpaqueNarInfoTombstoneExpiry(factory cacheFactory) func(*testing.T) {
	return func(t *testing.T) {
		t.Parallel()

		c, _, _, _, rebind, cleanup := factory(t)
		t.Cleanup(cleanup)

		ctx := newContext()
		now := time.Now()
		stale := now.Add(-opaqueNarInfoTombstoneRetention - time.Hour)

		const (
			freshHash   = "tombstone-fresh"
			staleHash   = "tombstone-stale"
			oldLiveHash = "opaque-old-live"
			plainHash   = "plain-old-live"
		)

		newTombstone := func(hash string) {
			t.Helper()

			_, err := c.dbClient.Ent().NarInfo.Create().
				SetHash(hash).
				SetURL("nar/" + hash + "-ncps.nar.zst").
				SetUpstreamURL("nar/" + hash + ".nar").
				Save(ctx)
			require.NoError(t, err)
		}

		newTombstone(freshHash)
		newTombstone(staleHash)
		newTombstone(oldLiveHash)

		// oldLiveHash is a regular, linked opaque entry; plainHash a regular
		// hash-named one. Both are older than the retention window.
		ids, err := c.dbClient.Ent().NarInfo.Query().Where(entnarinfo.HashEQ(oldLiveHash)).IDs(ctx)
		require.NoError(t, err)

		nfOld, err := c.dbClient.Ent().NarFile.Create().
			SetHash("old-live").SetCompression("zstd").SetFileSize(100).Save(ctx)
		require.NoError(t, err)

		_, err = c.dbClient.Ent().NarInfoNarFile.Create().SetNarinfoID(ids[0]).SetNarFileID(nfOld.ID).Save(ctx)
		require.NoError(t, err)

		plain, err := c.dbClient.Ent().NarInfo.Create().
			SetHash(plainHash).
			SetURL("nar/plain.nar.xz").
			Save(ctx)
		require.NoError(t, err)

		nfPlain, err := c.dbClient.Ent().NarFile.Create().
			SetHash("plain").SetCompression("xz").SetFileSize(100).Save(ctx)
		require.NoError(t, err)

		_, err = c.dbClient.Ent().NarInfoNarFile.Create().SetNarinfoID(plain.ID).SetNarFileID(nfPlain.ID).Save(ctx)
		require.NoError(t, err)

		for hash, at := range map[string]time.Time{
			freshHash:   now.Add(-time.Hour),
			staleHash:   stale,
			oldLiveHash: stale,
			plainHash:   stale,
		} {
			_, err := c.dbClient.DB().ExecContext(ctx,
				rebind("UPDATE narinfos SET last_accessed_at = ? WHERE hash = ?"), at, hash)
			require.NoError(t, err)
		}

		// Reclaim everything.
		c.SetMaxSize(0)
		c.runLRU(ctx)()

		exists := func(hash string) bool {
			ok, err := c.dbClient.Ent().NarInfo.Query().Where(entnarinfo.HashEQ(hash)).Exist(ctx)
			require.NoError(t, err)

			return ok
		}

		assert.True(t, exists(freshHash), "a recent tombstone must be kept")
		assert.False(t, exists(staleHash), "an expired tombstone must be deleted")
		assert.False(t, exists(oldLiveHash), "an opaque entry evicted after the retention window must be deleted")
		assert.False(t, exists(plainHash), "a hash-named entry must be deleted on eviction")

		narFiles, err := c.dbClient.Ent().NarFile.Query().Count(ctx)
		require.NoError(t, err)
		assert.Zero(t, narFiles)

		// Expiry also runs when the cache is under its max-size.
		_, err = c.dbClient.DB().ExecContext(ctx,
			rebind("UPDATE narinfos SET last_accessed_at = ? WHERE hash = ?"), stale, freshHash)
		require.NoError(t, err)

		c.SetMaxSize(1 << 40)
		c.runLRU(ctx)()

		assert.False(t, exists(freshHash), "an expired tombstone must be deleted even when no eviction is needed")
	}
}

// testOpaqueNarServedAfterLRUEvictionEagerCDC is the eager-CDC variant of
// testOpaqueNarServedAfterLRUEviction: the re-fetched NAR is stored as chunks
// under a compression-none nar_file, which must still be linked back to the
// tombstone (whose URL carries the upstream compression).
func testOpaqueNarServedAfterLRUEvictionEagerCDC(factory cacheFactory) func(*testing.T) {
	return func(t *testing.T) {
		t.Parallel()

		c, _, _, dir, rebind, cleanup := factory(t)
		t.Cleanup(cleanup)

		cs, err := chunk.NewLocalStore(filepath.Join(dir, "chunks-store"))
		require.NoError(t, err)

		c.SetChunkStore(cs)
		require.NoError(t, c.SetCDCConfiguration(true, 1024, 4096, 8192))
		require.True(t, c.isEagerCDC())

		f := newOpaqueLRUFixture(t, c)
		ctx := newContext()

		ni, err := c.GetNarInfo(ctx, f.narInfoHash)
		require.NoError(t, err)

		narURL, err := nar.ParseURL(ni.URL)
		require.NoError(t, err)

		chunked := func() bool {
			ok, err := c.HasNarInChunks(ctx, narURL)
			require.NoError(t, err)

			return ok
		}

		// The narinfo pull prefetches and chunks the NAR. A compressed request is
		// only served from chunks once chunking finished.
		require.Eventually(t, func() bool {
			return chunked() && narInfoLinked(t, c, f.narInfoHash)
		}, 10*time.Second, 20*time.Millisecond, "the NAR must be chunked and linked before eviction")

		f.requireNarServed(t, c, narURL, "the NAR must be served before eviction")
		requireNoUpstreamJob(t, c, narURL)

		c.SetMaxSize(0)
		c.runLRU(ctx)()

		require.False(t, chunked(), "LRU must remove the chunked NAR")
		require.False(t, narInfoLinked(t, c, f.narInfoHash), "LRU must unlink the evicted narinfo")

		ageNarInfo(t, c, rebind, f.narInfoHash, 72*time.Hour)

		hitsBefore := f.opaqueHits.Load()

		f.requireNarServed(t, c, narURL, "an evicted opaque NAR must be re-fetched under eager CDC, not 404")

		assert.Greater(t, f.opaqueHits.Load(), hitsBefore, "the NAR must be re-fetched from the opaque upstream path")

		require.Eventually(t, func() bool {
			return chunked() && narInfoLinked(t, c, f.narInfoHash)
		}, 10*time.Second, 20*time.Millisecond, "the re-chunked NAR must be linked back to its narinfo")

		assert.True(t, narInfoRecentlyAccessed(t, c, f.narInfoHash),
			"relinking must mark the narinfo accessed so the re-chunked NAR is not evicted first")
	}
}

// testOpaqueNarInfoTombstoneRetentionMargin checks that tombstone retention
// covers reads whose touch was suppressed by recordAgeIgnoreTouch: such a read
// served the narinfo up to that interval after last_accessed_at, so a client may
// trust it that much longer than retention measured from last_accessed_at.
func testOpaqueNarInfoTombstoneRetentionMargin(factory cacheFactory) func(*testing.T) {
	return func(t *testing.T) {
		t.Parallel()

		c, _, _, _, rebind, cleanup := factory(t)
		t.Cleanup(cleanup)

		ctx := newContext()
		now := time.Now()

		const touchInterval = 2 * time.Hour

		c.SetRecordAgeIgnoreTouch(touchInterval)

		// Past the retention window, but within the touch-suppression interval of it.
		withinMargin := now.Add(-opaqueNarInfoTombstoneRetention - touchInterval/2)
		// Past both.
		beyondMargin := now.Add(-opaqueNarInfoTombstoneRetention - touchInterval - time.Hour)

		const (
			keptTombstone = "tombstone-within-margin"
			goneTombstone = "tombstone-beyond-margin"
			keptEvicted   = "opaque-evicted-within-margin"
			goneEvicted   = "opaque-evicted-beyond-margin"
		)

		for _, hash := range []string{keptTombstone, goneTombstone, keptEvicted, goneEvicted} {
			_, err := c.dbClient.Ent().NarInfo.Create().
				SetHash(hash).
				SetURL("nar/" + hash + "-ncps.nar.zst").
				SetUpstreamURL("nar/" + hash + ".nar").
				Save(ctx)
			require.NoError(t, err)
		}

		// The *Evicted entries are live (linked) and get evicted by this LRU run.
		for _, hash := range []string{keptEvicted, goneEvicted} {
			ids, err := c.dbClient.Ent().NarInfo.Query().Where(entnarinfo.HashEQ(hash)).IDs(ctx)
			require.NoError(t, err)

			nf, err := c.dbClient.Ent().NarFile.Create().
				SetHash(hash).SetCompression("zstd").SetFileSize(100).Save(ctx)
			require.NoError(t, err)

			_, err = c.dbClient.Ent().NarInfoNarFile.Create().SetNarinfoID(ids[0]).SetNarFileID(nf.ID).Save(ctx)
			require.NoError(t, err)
		}

		for hash, at := range map[string]time.Time{
			keptTombstone: withinMargin,
			goneTombstone: beyondMargin,
			keptEvicted:   withinMargin,
			goneEvicted:   beyondMargin,
		} {
			_, err := c.dbClient.DB().ExecContext(ctx,
				rebind("UPDATE narinfos SET last_accessed_at = ? WHERE hash = ?"), at, hash)
			require.NoError(t, err)
		}

		c.SetMaxSize(0)
		c.runLRU(ctx)()

		exists := func(hash string) bool {
			ok, err := c.dbClient.Ent().NarInfo.Query().Where(entnarinfo.HashEQ(hash)).Exist(ctx)
			require.NoError(t, err)

			return ok
		}

		assert.True(t, exists(keptTombstone), "a tombstone within the touch margin must be kept")
		assert.False(t, exists(goneTombstone), "a tombstone beyond the touch margin must expire")
		assert.True(t, exists(keptEvicted), "an entry evicted within the touch margin must be tombstoned")
		assert.False(t, exists(goneEvicted), "an entry evicted beyond the touch margin must be deleted")
	}
}
