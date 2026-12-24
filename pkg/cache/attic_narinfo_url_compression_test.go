package cache_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/nix-community/go-nix/pkg/narinfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kalbasit/ncps/pkg/cache"
	"github.com/kalbasit/ncps/pkg/cache/upstream"
	"github.com/kalbasit/ncps/pkg/lock/local"
	"github.com/kalbasit/ncps/pkg/nar"
	"github.com/kalbasit/ncps/pkg/zstd"
	"github.com/kalbasit/ncps/testdata"
	"github.com/kalbasit/ncps/testhelper"
)

// TestAtticNarInfoURLWithoutCompressionExtension reproduces GitHub issue #1470
// ("rc16 serves raw NAR while narinfo declares zstd when upstream URL ends in
// .nar").
//
// Upstream shape (Attic, verbatim from attic's object.rs::to_nar_info):
//
//	url:         "nar/<storePathHash>.nar"  — ALWAYS a bare ".nar", the store
//	                                          path hash is 32 chars so it is not
//	                                          a valid nar hash either
//	compression: "zstd"                     — the ONLY statement of compression
//	file_hash:   None                       — attic leaves both unset, marked
//	file_size:   None                          unfinished in its own source
//
// The bug this pins (fixed; the test guards against its return): ncps used to
// derive a NAR's compression exclusively from the URL's file extension, so it
// read `none` here and never reconciled that against the narinfo's
// `Compression:` header. Because the 32-char store path hash fails ValidateHash,
// the URL takes the opaque branch of pullNarInfo's normalization switch, which
// then preserved the URL-derived `none` while leaving narInfo.Compression at
// "zstd"; storeInDatabase re-parsed that rewritten URL to build the nar_file row,
// writing it with compression=none. nar.ParseUpstreamURL now takes the declared
// compression and applies it when the URL carries no extension.
//
// The user-visible contract this breaks: the bytes ncps serves for the URL in
// its OWN narinfo must decode under the Compression that same narinfo declares.
// When they do not, nix fails with "input compression not recognized" — the
// error libarchive raises when it detects no compression filter at all on a
// stream the narinfo said was compressed.
//
// The two subtests differ only in where the upstream states its zstd:
//
//   - CONTENT level (plain attic): the response body is the zstd stream and
//     there is no Content-Encoding header. The desync is still created, but the
//     served bytes happen to survive it — one zstd layer reaches the client, so
//     nix decodes successfully. Broken bookkeeping, working bytes.
//   - TRANSPORT level: the same NAR is served with Content-Encoding: zstd over
//     an uncompressed body, the shape NixOS/nix#10275 describes for caches
//     behind compressing reverse proxies. ncps transparently strips that
//     encoding on ingest (upstream/cache.go:598) and is left holding the RAW
//     NAR, which it then serves while still advertising Compression: zstd.
//
// The reporter of #1470 turned out to be on the CONTENT-level variant, and the
// compression-resolution fix cured them. The TRANSPORT-level variant was never
// their failure mode, but it was a real gap of its own and is now closed too:
// ncps no longer requests transport zstd for a NAR the narinfo already declares
// compressed, so the proxy modelled below has nothing to wrap and ncps keeps the
// upstream's own compressed bytes.
func TestAtticNarInfoURLWithoutCompressionExtension(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// transportEncoding sends the identical zstd body but labels it
		// Content-Encoding: zstd, which ncps unwraps on ingest.
		transportEncoding bool
	}{
		{name: "content-level zstd (plain attic)", transportEncoding: false},
		{name: "transport-level zstd (Content-Encoding over a raw body)", transportEncoding: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const (
				// Attic addresses NARs by the 32-char store path hash, which is
				// neither a 52-char nix32 nor a 64-char hex nar hash.
				storePathHash = "0123456789abcdfghijklmnpqrsvwxyz"
				// The narinfo NarHash. ncps keys its own storage off this when the
				// upstream URL is opaque.
				narHash = "188g68hrjilbsjifcj70k8729zqhm9sl1q336vg5wxwzw0qp0sk4"

				atticURL  = "nar/" + storePathHash + ".nar"
				atticPath = "/" + atticURL
			)

			// The NAR payload as nix will see it after decompressing per the
			// narinfo's Compression, and the zstd bytes attic actually stores.
			payload := testhelper.MustRandString(50000)
			zstdBody := zstdCompress(t, []byte(payload))

			// No FileHash/FileSize: attic omits both.
			narInfoText := fmt.Sprintf(`StorePath: /nix/store/%s-attic-1.0
URL: %s
Compression: zstd
NarHash: sha256:%s
NarSize: %d
References: %s-attic-1.0
`, storePathHash, atticURL, narHash, len(payload), storePathHash)

			ts := testdata.NewTestServer(t, 40)
			t.Cleanup(ts.Close)

			ts.AddMaybeHandler(func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/" + storePathHash + ".narinfo":
					_, _ = w.Write([]byte(narInfoText))

					return true
				case atticPath:
					// Model a real compressing proxy (Caddy `encode zstd`, nginx, a
					// CDN): it applies the encoding only when the client advertises
					// it. That is precisely what made ncps's formerly-unconditional
					// Accept-Encoding: zstd the trigger — nix's own curl frequently
					// is not built with zstd, so the proxy compressed for ncps alone
					// and the same path substituted fine directly.
					if tt.transportEncoding && strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
						w.Header().Set("Content-Encoding", "zstd")
					}

					w.Header().Set("Content-Length", strconv.Itoa(len(zstdBody)))
					_, _ = w.Write(zstdBody)

					return true
				}

				return false
			})

			c, dbClient, _, _, rebind, cleanup := setupSQLiteFactory(t)
			t.Cleanup(cleanup)

			// No public keys: the crafted narinfo is unsigned for our keys and the
			// bug under test is in compression resolution, not signatures.
			uc, err := upstream.New(newContext(), testhelper.MustParseURL(t, ts.URL), &upstream.Options{})
			require.NoError(t, err)

			c.AddUpstreamCaches(newContext(), uc)
			c.SetRecordAgeIgnoreTouch(0)

			<-c.GetHealthChecker().Trigger()

			ctx := context.Background()

			ni, err := c.GetNarInfo(ctx, storePathHash)
			require.NoError(t, err, "an attic-shaped narinfo must not fail outright")

			t.Logf("ncps serves: URL=%q Compression=%q FileSize=%d", ni.URL, ni.Compression, ni.FileSize)

			assert.Equal(t, "nar/"+narHash+".nar.zst", ni.URL,
				"the re-served URL must bear the resolved compression's extension")

			// (1) The reported symptom: the narinfo row and the nar_file row it links
			// to disagree about the compression of the very same NAR.
			var narInfoComp, narFileComp string

			err = dbClient.DB().QueryRowContext(ctx, rebind(`
				SELECT ni.compression, nf.compression
				FROM narinfos ni
				JOIN narinfo_nar_files nnf ON nnf.narinfo_id = ni.id
				JOIN nar_files nf ON nf.id = nnf.nar_file_id
				WHERE ni.hash = ?`), storePathHash).Scan(&narInfoComp, &narFileComp)
			require.NoError(t, err, "the narinfo must be linked to a nar_file")

			assert.Equal(t, narInfoComp, narFileComp,
				"narinfo.compression (%q) and the linked nar_file.compression (%q) must agree; "+
					"they desync because the compression is taken from the URL extension and never "+
					"reconciled with the narinfo's Compression: header",
				narInfoComp, narFileComp)

			// (2) The contract nix enforces: fetch the URL ncps advertises and decode
			// it with the Compression ncps advertises. Anything else is the
			// "input compression not recognized" failure.
			reqURL, err := nar.ParseURL(ni.URL)
			require.NoError(t, err)

			nu, _, rc, err := c.GetNar(ctx, reqURL)
			require.NoError(t, err, "the NAR advertised by the narinfo must be fetchable")

			t.Cleanup(func() { _ = rc.Close() })

			body, err := io.ReadAll(rc)
			require.NoError(t, err)

			// GetNar may hand back a transport-zstd stream when the caller opted in;
			// this test never sets TransparentZstd, so it must not.
			require.False(t, nu.TransparentZstd,
				"the test did not request a transport-zstd stream")

			t.Logf("served %d bytes; classification: %s", len(body), classifyZstdLayers(body))

			assert.Equal(t, payload, string(decodeAs(t, ni.Compression, body)),
				"the served bytes must decode to the NAR payload under the Compression the "+
					"narinfo declares (%q); nix reports 'input compression not recognized' when "+
					"they do not", ni.Compression)

			// (3) The same contract on a cold read. The first GetNar may piggyback on
			// the in-flight upstream download; this one is served from what ncps
			// actually persisted, which is where the re-compress-as-zstd decision
			// (cache.go:2237, taken because the URL said none) shows up.
			nu2, _, rc2, err := c.GetNar(ctx, reqURL)
			require.NoError(t, err, "the stored NAR must remain fetchable")

			t.Cleanup(func() { _ = rc2.Close() })

			require.False(t, nu2.TransparentZstd,
				"the test did not request a transport-zstd stream")

			stored, err := io.ReadAll(rc2)
			require.NoError(t, err)

			t.Logf("cold read served %d bytes; classification: %s", len(stored), classifyZstdLayers(stored))

			assert.Equal(t, payload, string(decodeAs(t, ni.Compression, stored)),
				"the stored NAR must also decode under the advertised Compression (%q)",
				ni.Compression)
		})
	}
}

// zstdCompress returns data compressed as a single zstd frame.
func zstdCompress(t *testing.T, data []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := zstd.NewPooledWriter(&buf)

	_, err := zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	return buf.Bytes()
}

// zstdDecompress reports whether data is a zstd stream and, if so, its contents.
func zstdDecompress(data []byte) ([]byte, bool) {
	zr, err := zstd.NewPooledReader(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}

	defer zr.Close()

	out, err := io.ReadAll(zr)
	if err != nil {
		return nil, false
	}

	return out, true
}

// decodeAs interprets body the way nix would, given the Compression a narinfo
// declares.
func decodeAs(t *testing.T, compression string, body []byte) []byte {
	t.Helper()

	switch compression {
	case "", nar.CompressionTypeNone.String():
		return body
	case nar.CompressionTypeZstd.String():
		out, ok := zstdDecompress(body)
		require.True(t, ok,
			"narinfo declares Compression: zstd but the served body is not a zstd stream "+
				"(this is exactly what makes nix report 'input compression not recognized')")

		return out
	default:
		t.Fatalf("unexpected advertised compression %q", compression)

		return nil
	}
}

// classifyZstdLayers reports how many nested zstd frames wrap the body, which
// distinguishes "ncps stored the raw NAR" from "ncps double-compressed it".
func classifyZstdLayers(body []byte) string {
	layers := 0
	cur := body

	for {
		out, ok := zstdDecompress(cur)
		if !ok {
			break
		}

		layers++
		cur = out
	}

	switch layers {
	case 0:
		return "raw (no zstd framing) — nix would fail with 'input compression not recognized'"
	case 1:
		return "single zstd frame"
	default:
		return fmt.Sprintf("%d nested zstd frames — double-compressed on ingest", layers)
	}
}

// TestBareNarURLWithConventionalHashResolvesCompression covers the same defect on
// the NON-opaque path. Attic reaches the desync only because its 32-char store
// path hash fails ValidateHash and takes the opaque branch. A conforming upstream
// that serves `nar/<52-char-narhash>.nar` with `Compression: zstd` takes the
// conventional fast path instead, where no branch of pullNarInfo's normalization
// switch rewrites the URL — so the bare URL is re-parsed by storeInDatabase as
// `none` and desyncs from the narinfo just the same.
func TestBareNarURLWithConventionalHashResolvesCompression(t *testing.T) {
	t.Parallel()

	const (
		narInfoHash = "0123456789abcdfghijklmnpqrsvwxyz"
		// A valid 52-char nix32 nar hash, so the URL is NOT opaque.
		narHash = "188g68hrjilbsjifcj70k8729zqhm9sl1q336vg5wxwzw0qp0sk4"

		bareURL  = "nar/" + narHash + ".nar"
		barePath = "/" + bareURL
	)

	payload := testhelper.MustRandString(50000)
	zstdBody := zstdCompress(t, []byte(payload))

	narInfoText := fmt.Sprintf(`StorePath: /nix/store/%s-conventional-1.0
URL: %s
Compression: zstd
NarHash: sha256:%s
NarSize: %d
References: %s-conventional-1.0
`, narInfoHash, bareURL, narHash, len(payload), narInfoHash)

	ts := testdata.NewTestServer(t, 40)
	t.Cleanup(ts.Close)

	ts.AddMaybeHandler(func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/" + narInfoHash + ".narinfo":
			_, _ = w.Write([]byte(narInfoText))

			return true
		case barePath:
			w.Header().Set("Content-Length", strconv.Itoa(len(zstdBody)))
			_, _ = w.Write(zstdBody)

			return true
		}

		return false
	})

	c, dbClient, _, _, rebind, cleanup := setupSQLiteFactory(t)
	t.Cleanup(cleanup)

	uc, err := upstream.New(newContext(), testhelper.MustParseURL(t, ts.URL), &upstream.Options{})
	require.NoError(t, err)

	c.AddUpstreamCaches(newContext(), uc)
	c.SetRecordAgeIgnoreTouch(0)

	<-c.GetHealthChecker().Trigger()

	ctx := context.Background()

	ni, err := c.GetNarInfo(ctx, narInfoHash)
	require.NoError(t, err)

	t.Logf("ncps serves: URL=%q Compression=%q", ni.URL, ni.Compression)

	// The advertised URL must carry the resolved compression's extension, so a
	// client fetching it receives bytes matching the advertised Compression.
	assert.Equal(t, "nar/"+narHash+".nar.zst", ni.URL,
		"the re-served URL must bear the resolved compression's extension")

	// The original extension-less upstream path must be preserved for the upstream
	// GET and persisted for re-fetch after eviction. The fake upstream serves the
	// NAR ONLY at the bare path, so a regression here also fails the fetch below.
	var upstreamURL sql.NullString

	err = dbClient.DB().QueryRowContext(ctx,
		rebind("SELECT upstream_url FROM narinfos WHERE hash = ?"), narInfoHash).
		Scan(&upstreamURL)
	require.NoError(t, err)
	assert.True(t, upstreamURL.Valid, "the original upstream path must be persisted")
	assert.Equal(t, bareURL, upstreamURL.String,
		"the persisted path must be the upstream's extension-less URL, not ncps's re-serve URL")

	var narInfoComp, narFileComp string

	err = dbClient.DB().QueryRowContext(ctx, rebind(`
		SELECT ni.compression, nf.compression
		FROM narinfos ni
		JOIN narinfo_nar_files nnf ON nnf.narinfo_id = ni.id
		JOIN nar_files nf ON nf.id = nnf.nar_file_id
		WHERE ni.hash = ?`), narInfoHash).Scan(&narInfoComp, &narFileComp)
	require.NoError(t, err, "the narinfo must be linked to a nar_file")

	assert.Equal(t, narInfoComp, narFileComp,
		"narinfo.compression (%q) and the linked nar_file.compression (%q) must agree "+
			"on the conventional hash-named path too", narInfoComp, narFileComp)

	reqURL, err := nar.ParseURL(ni.URL)
	require.NoError(t, err)

	nu, _, rc, err := c.GetNar(ctx, reqURL)
	require.NoError(t, err)

	t.Cleanup(func() { _ = rc.Close() })

	require.False(t, nu.TransparentZstd)

	body, err := io.ReadAll(rc)
	require.NoError(t, err)

	t.Logf("served %d bytes; classification: %s", len(body), classifyZstdLayers(body))

	assert.Equal(t, payload, string(decodeAs(t, ni.Compression, body)),
		"served bytes must decode under the advertised Compression (%q)", ni.Compression)
}

// TestBareNarURLWithQueryPreservesQuery guards a regression the compression
// resolution introduced: marking a conventional hash-named URL "opaque" (so its
// extension-less upstream path survives for the upstream GET) previously routed
// it through the branch that DROPS the query, because that branch exists for
// truly opaque URLs whose query belongs only to the upstream GET.
//
// A hash-named URL owns its query — nar_file rows are keyed by
// (hash, compression, query) — so dropping it changes both the re-served URL and
// the NAR's storage identity.
func TestBareNarURLWithQueryPreservesQuery(t *testing.T) {
	t.Parallel()

	const (
		narInfoHash = "0123456789abcdfghijklmnpqrsvwxyz"
		narHash     = "188g68hrjilbsjifcj70k8729zqhm9sl1q336vg5wxwzw0qp0sk4"

		bareURL  = "nar/" + narHash + ".nar?x=y"
		barePath = "/nar/" + narHash + ".nar"
	)

	payload := testhelper.MustRandString(20000)
	zstdBody := zstdCompress(t, []byte(payload))

	narInfoText := fmt.Sprintf(`StorePath: /nix/store/%s-query-1.0
URL: %s
Compression: zstd
NarHash: sha256:%s
NarSize: %d
References: %s-query-1.0
`, narInfoHash, bareURL, narHash, len(payload), narInfoHash)

	ts := testdata.NewTestServer(t, 40)
	t.Cleanup(ts.Close)

	ts.AddMaybeHandler(func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/" + narInfoHash + ".narinfo":
			_, _ = w.Write([]byte(narInfoText))

			return true
		case barePath:
			// The upstream GET must carry the original query verbatim.
			if r.URL.Query().Get("x") != "y" {
				w.WriteHeader(http.StatusNotFound)

				return true
			}

			w.Header().Set("Content-Length", strconv.Itoa(len(zstdBody)))
			_, _ = w.Write(zstdBody)

			return true
		}

		return false
	})

	c, dbClient, _, _, rebind, cleanup := setupSQLiteFactory(t)
	t.Cleanup(cleanup)

	uc, err := upstream.New(newContext(), testhelper.MustParseURL(t, ts.URL), &upstream.Options{})
	require.NoError(t, err)

	c.AddUpstreamCaches(newContext(), uc)
	c.SetRecordAgeIgnoreTouch(0)

	<-c.GetHealthChecker().Trigger()

	ctx := context.Background()

	ni, err := c.GetNarInfo(ctx, narInfoHash)
	require.NoError(t, err)

	t.Logf("ncps serves: URL=%q Compression=%q", ni.URL, ni.Compression)

	assert.Equal(t, "nar/"+narHash+".nar.zst?x=y", ni.URL,
		"a hash-named URL owns its query, so it must survive the compression rewrite")

	var narFileQuery string

	err = dbClient.DB().QueryRowContext(ctx, rebind(`
		SELECT nf.query
		FROM narinfos ni
		JOIN narinfo_nar_files nnf ON nnf.narinfo_id = ni.id
		JOIN nar_files nf ON nf.id = nnf.nar_file_id
		WHERE ni.hash = ?`), narInfoHash).Scan(&narFileQuery)
	require.NoError(t, err)
	assert.Equal(t, "x=y", narFileQuery,
		"nar_file rows are keyed by (hash, compression, query); dropping the query changes NAR identity")

	reqURL, err := nar.ParseURL(ni.URL)
	require.NoError(t, err)

	_, _, rc, err := c.GetNar(ctx, reqURL)
	require.NoError(t, err)

	t.Cleanup(func() { _ = rc.Close() })

	body, err := io.ReadAll(rc)
	require.NoError(t, err)

	assert.Equal(t, payload, string(decodeAs(t, ni.Compression, body)))
}

func TestMigrateNarInfoAtticURL(t *testing.T) {
	t.Parallel()

	const (
		storeHash   = "0123456789abcdfghijklmnpqrsvwxyz"
		narHash     = "188g68hrjilbsjifcj70k8729zqhm9sl1q336vg5wxwzw0qp0sk4"
		upstreamURL = "nar/" + storeHash + ".nar"
	)

	ni, err := narinfo.Parse(strings.NewReader(fmt.Sprintf(`StorePath: /nix/store/%s-attic-1.0
URL: %s
Compression: zstd
NarHash: sha256:%s
NarSize: 123
`, storeHash, upstreamURL, narHash)))
	require.NoError(t, err)

	db, cleanup := testhelper.SetupSQLite(t)
	t.Cleanup(cleanup)

	ctx := t.Context()
	require.NoError(t, cache.MigrateNarInfo(ctx, local.NewLocker(), db, nil, storeHash, ni))

	row, err := db.Ent().NarInfo.Query().Only(ctx)
	require.NoError(t, err)
	require.NotNil(t, row.URL)
	require.NotNil(t, row.UpstreamURL)
	assert.Equal(t, "nar/"+narHash+".nar.zst", *row.URL)
	assert.Equal(t, upstreamURL, *row.UpstreamURL)
	assert.Equal(t, upstreamURL, ni.URL)

	file, err := db.Ent().NarFile.Query().Only(ctx)
	require.NoError(t, err)
	assert.Equal(t, narHash, file.Hash)
	assert.Equal(t, "zstd", file.Compression)
}
