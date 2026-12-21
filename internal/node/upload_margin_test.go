package node

import (
	"math"
	"net/http"
	"testing"

	"github.com/NSchatz/holdfast/internal/store"
)

// The upload's free-space re-check leaves job_min_free_gb free (Options.MinFree), as a
// local job's admission does (engine reserveRoom): the free space must cover the declared
// length PLUS the margin, and a sum too large to represent refuses. Each refusal is the
// same 503 no_room the check has always given, and leaves nothing behind.

const testMargin = 1 << 30 // job_min_free_gb: 1, in bytes

// uploadWithFree grants a lease on a 1000-byte source in a hub leaving margin free, sets
// the free space the filesystem reports, and uploads the 600-byte output.
func uploadWithFree(t *testing.T, margin, free uint64) (*fixture, string, *engineCall, reply) {
	t.Helper()
	f := newFixture(t, func(o *Options) { o.MinFree = margin })
	a, call := f.grant("node-a", f.job("film", 1000))
	f.space.set(free, nil)
	return f, a.LeaseID, call, f.put(a.LeaseID, a.Epoch, output, digestOf(output))
}

// refusedAndClean asserts the 503 no_room and that the refusal wrote nothing, recorded
// nothing and ended nothing.
func refusedAndClean(t *testing.T, what string, f *fixture, id string, call *engineCall, r reply) {
	t.Helper()
	is503(t, what, r, errNoRoom)
	f.onlySources("film")
	if row := f.row(id); row.State != store.LeaseGranted || row.OutputBytes != 0 || row.OutputDigest != "" {
		t.Errorf("%s: the refusal changed the lease: %+v", what, row)
	}
	if call.returned() {
		t.Errorf("%s: the refusal ended the lease", what)
	}
}

// TestUploadMargin_FitsWithoutTheMarginButNotWithItIsRefused: room for the output alone
// (and a byte to spare) but one byte short of output plus margin refuses. Before the margin
// applied to uploads, this was admitted and could take the filesystem to near zero.
func TestUploadMargin_FitsWithoutTheMarginButNotWithItIsRefused(t *testing.T) {
	t.Parallel()
	f, id, call, r := uploadWithFree(t, testMargin, uint64(len(output))+testMargin-1)
	refusedAndClean(t, "an upload one byte short of its length plus job_min_free_gb", f, id, call, r)

	g, id, call, r := uploadWithFree(t, testMargin, uint64(len(output)))
	refusedAndClean(t, "an upload with exactly its length free and a margin to keep", g, id, call, r)
}

// TestUploadMargin_ExactlyLengthPlusMarginIsAdmitted: the bound is inclusive, as a local
// job's is.
func TestUploadMargin_ExactlyLengthPlusMarginIsAdmitted(t *testing.T) {
	t.Parallel()
	f, id, _, r := uploadWithFree(t, testMargin, uint64(len(output))+testMargin)
	if r.status != http.StatusOK {
		t.Fatalf("an upload with exactly its length plus the margin free answered %d %s, want 200", r.status, r.body)
	}
	if row := f.row(id); row.OutputBytes != int64(len(output)) {
		t.Errorf("the admitted upload recorded %d bytes, want %d", row.OutputBytes, len(output))
	}
}

// TestUploadMargin_ZeroMarginKeepsTheLengthOnlyCheck: job_min_free_gb 0 admits an output
// exactly the size of the free space and refuses one a byte larger, as before.
func TestUploadMargin_ZeroMarginKeepsTheLengthOnlyCheck(t *testing.T) {
	t.Parallel()
	if _, _, _, r := uploadWithFree(t, 0, uint64(len(output))); r.status != http.StatusOK {
		t.Fatalf("margin 0, exactly the length free answered %d %s, want 200", r.status, r.body)
	}
	f, id, call, r := uploadWithFree(t, 0, uint64(len(output))-1)
	refusedAndClean(t, "margin 0, one byte short of the length", f, id, call, r)
}

// TestUploadMargin_AnOverflowingNeedRefusesEvenAtMaxUint64Free: a length plus margin past
// MaxUint64 is more than any filesystem can report, so it refuses even beside a free figure
// of MaxUint64, rather than wrapping to a small need or saturating to one that is met.
func TestUploadMargin_AnOverflowingNeedRefusesEvenAtMaxUint64Free(t *testing.T) {
	t.Parallel()
	margin := uint64(math.MaxUint64) - uint64(len(output)) + 1 // length + margin = 2^64
	f, id, call, r := uploadWithFree(t, margin, math.MaxUint64)
	refusedAndClean(t, "an upload whose length plus margin overflows", f, id, call, r)

	// One byte less of margin is exactly MaxUint64, which a MaxUint64 free figure meets.
	if _, _, _, r := uploadWithFree(t, margin-1, math.MaxUint64); r.status != http.StatusOK {
		t.Fatalf("length plus margin of exactly MaxUint64 beside MaxUint64 free answered %d %s, want 200", r.status, r.body)
	}
}
