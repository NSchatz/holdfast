package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
)

// Property and fuzz tests for the free-space admission (reserveRoom): the per-job check
// both sourceRoomFor and scratchRoomFor take, its job_min_free_gb margin, the per-filesystem
// account of what the jobs in flight hold, and the wait for a sibling to give its hold back.
//
// The oracle never reuses the code under test: the margin is recomputed from the configured
// GiB figure and every comparison is made in arbitrary precision, so a sum that wraps in
// uint64 in the engine cannot wrap in the oracle the same way.

// roomFS is the one filesystem identity these tests hold against.
const roomFS = "fs:fuzz"

// errRoomRefused is the refusal the tests' roomCheck returns, so a refusal is told apart from
// a context error and from anything else by identity, not by wording.
var errRoomRefused = errors.New("refused: no room")

// oracleMargin is job_min_free_gb in bytes, computed independently of config.JobMinFreeBytes:
// nothing below one GiB is a margin, and a figure too large for a uint64 is every byte there is.
func oracleMargin(gb int) *big.Int {
	if gb <= 0 {
		return new(big.Int)
	}
	m := new(big.Int).Lsh(big.NewInt(int64(gb)), 30)
	if maxU := new(big.Int).SetUint64(math.MaxUint64); m.Cmp(maxU) > 0 {
		return maxU
	}
	return m
}

// heldOn is the engine's account for fs, and whether it has an entry at all.
func heldOn(e *Engine, fs string) (uint64, bool) {
	e.room.mu.Lock()
	defer e.room.mu.Unlock()
	v, ok := e.room.held[fs]
	return v, ok
}

// FuzzReserveRoom drives ONE job through the admission against an account that may already
// hold bytes on its filesystem, with a context that is already cancelled, so every outcome is
// immediate and decided by the figures alone:
//
//   - the lookup failed: admitted, holding its source's size, the failure said exactly once,
//     never refused and never made to wait (a write that then fails is an ordinary encode
//     failure, which leaves the source untouched);
//   - avail < size + margin, in exact arithmetic: refused, holding nothing, the refusal
//     carrying the three figures it was refused on - a sum too large for a uint64 refuses;
//   - it fits alone but not beside what is held: it waits, and the cancelled context returns
//     ctx.Err() holding nothing;
//   - otherwise: admitted, holding exactly its source's size (never size + margin), and its
//     release returns the account to what it was, a second release changing nothing.
func FuzzReserveRoom(f *testing.F) {
	const gib = uint64(1) << 30
	maxU := uint64(math.MaxUint64)
	maxI := int64(math.MaxInt64)
	// sourceBytes, avail, job_min_free_gb, bytes already held, lookup fails
	f.Add(int64(0), uint64(0), int64(0), uint64(0), false)
	f.Add(int64(0), uint64(0), int64(0), uint64(0), true)
	f.Add(int64(-1), uint64(0), int64(0), uint64(0), false)
	f.Add(int64(math.MinInt64), uint64(1), int64(-1), uint64(0), false)
	f.Add(int64(1), uint64(0), int64(0), uint64(0), false)
	f.Add(int64(1), uint64(1), int64(0), uint64(0), false)
	f.Add(int64(5_000_000), uint64(5_000_000), int64(1), uint64(0), false)
	f.Add(int64(5_000_000), 5_000_000+gib, int64(1), uint64(0), false)
	f.Add(int64(5_000_000), 5_000_000+gib-1, int64(1), uint64(0), false)
	f.Add(int64(5_000_000), 5_000_000+gib, int64(1), uint64(1), false)
	f.Add(int64(5_000_000), 10_000_000+gib, int64(1), uint64(5_000_000), false)
	f.Add(int64(5_000_000), 10_000_000+gib-1, int64(1), uint64(5_000_000), false)
	f.Add(int64(5_000_000), uint64(0), int64(1), uint64(5_000_000), true)
	f.Add(maxI, maxU, int64(0), uint64(0), false)
	f.Add(maxI, maxU, int64(0), maxU-uint64(maxI)+1, false)
	f.Add(maxI, maxU, int64(0), maxU-uint64(maxI), false)
	f.Add(maxI, maxU, int64(math.MaxInt64), uint64(0), false)
	f.Add(maxI, maxU, int64(1)<<34, uint64(0), false)
	f.Add(maxI, maxU, int64(1)<<34-1, uint64(0), false)
	f.Add(int64(1), maxU, int64(1)<<34-1, uint64(0), false)
	f.Add(int64(1)<<30-1, maxU, int64(1)<<34-1, uint64(0), false)
	f.Add(int64(1)<<30, maxU, int64(1)<<34-1, uint64(0), false)
	f.Add(int64(0), maxU, int64(1)<<34, uint64(0), false)
	f.Add(int64(1), maxU, int64(1)<<34, uint64(0), false)
	f.Add(int64(0), maxU, int64(0), maxU, false)
	f.Add(int64(1), maxU, int64(0), maxU, false)
	f.Add(maxI, uint64(0), int64(math.MaxInt64), uint64(0), true)
	f.Add(maxI, maxU, int64(math.MaxInt64), uint64(1), false) // the known bug, waiting rather than admitted
	// size + margin wraps to a small figure: only the overflow guard refuses these.
	f.Add(int64(1), uint64(0), int64(1)<<34, uint64(0), false)
	f.Add(int64(1)<<30, uint64(5), int64(1)<<34-1, uint64(0), false)

	f.Fuzz(func(t *testing.T, sourceBytes int64, avail uint64, gb int64, others uint64, lookupFails bool) {
		size := uint64(0)
		if sourceBytes > 0 {
			size = uint64(sourceBytes)
		}
		if lookupFails && others > math.MaxUint64-size {
			// A failed lookup admits without comparing, so the account takes size on top of
			// whatever it holds. The account is a sum of int64 source sizes of jobs running at
			// once, which cannot approach 2^64; an account that already does is not a state
			// the engine can reach.
			others = math.MaxUint64 - size
		}

		lookupErr := errors.New("statfs: synthetic failure")
		e := &Engine{
			Log: discardLogger(),
			Cfg: config.Config{JobMinFreeGB: int(gb)},
			freeBytes: func(string) (uint64, error) {
				if lookupFails {
					return 0, lookupErr
				}
				return avail, nil
			},
			fsID: func(string) (string, error) { return roomFS, nil },
		}
		if others > 0 {
			e.room.held = map[string]uint64{roomFS: others}
		}
		waits := 0
		e.hookRoomWait = func(string) { waits++ }

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		dir := filepath.Join("/fuzz", "library") // never touched: both lookups go through the seams
		var refusedWith [3]uint64
		said := 0
		release, err := e.reserveRoom(ctx, filepath.Join(dir, "film.mkv"), sourceBytes, roomCheck{
			dir: dir,
			refuse: func(a, s, m uint64) error {
				refusedWith = [3]uint64{a, s, m}
				return errRoomRefused
			},
			lookupFailed: func(got error) {
				said++
				if !errors.Is(got, lookupErr) {
					t.Errorf("lookupFailed was told %v, not the lookup's own error", got)
				}
			},
		})

		bAvail := new(big.Int).SetUint64(avail)
		bSize := new(big.Int).SetUint64(size)
		bOthers := new(big.Int).SetUint64(others)
		bMargin := oracleMargin(int(gb))
		need := new(big.Int).Add(bSize, bMargin)
		fitsAlone := bAvail.Cmp(need) >= 0
		fitsBeside := bAvail.Cmp(new(big.Int).Add(need, bOthers)) >= 0

		wantSaid := 0
		if lookupFails {
			wantSaid = 1
		}
		if said != wantSaid {
			t.Errorf("lookupFailed said %d time(s), want %d (lookup fails = %v)", said, wantSaid, lookupFails)
		}

		unchanged := func(why string) {
			t.Helper()
			got, ok := heldOn(e, roomFS)
			if got != others || ok != (others > 0) {
				t.Fatalf("%s: the account holds %d (entry %v), want it as it was, %d", why, got, ok, others)
			}
		}

		switch {
		case lookupFails || fitsBeside:
			if err != nil {
				t.Fatalf("refused (%v) a %d-byte source with %d free, a %v-byte margin and %d held "+
					"(lookup fails = %v)", err, size, avail, bMargin, others, lookupFails)
			}
			if waits != 0 {
				t.Errorf("an admitted job was made to wait %d time(s)", waits)
			}
			if got, _ := heldOn(e, roomFS); got != others+size {
				t.Fatalf("an admitted %d-byte source left the account at %d, want %d + %d: a job holds its "+
					"source's size, and the margin is left once per filesystem", size, got, others, size)
			}
			release()
			unchanged("after the release")
			release()
			unchanged("after a second release")
		case !fitsAlone:
			if release != nil {
				release()
			}
			if (err == nil || errors.Is(err, context.Canceled)) && avail == math.MaxUint64 && need.BitLen() > 64 {
				t.Fatalf("KNOWN BUG (see TestReserveRoom_BugSaturatedNeedIsAdmittedAtMaxUint64Free): a %d-byte "+
					"source with a %v-byte margin needs %v bytes, more than a uint64 holds, and with %d free and "+
					"%d held it was %s instead of refused: the overflow guard saturates need to MaxUint64, which a "+
					"figure of MaxUint64 free satisfies, so the documented 'a sum too large to represent refuses' "+
					"does not hold there", size, bMargin, need, avail, others, map[bool]string{true: "ADMITTED",
					false: "made to WAIT"}[err == nil])
			}
			if !errors.Is(err, errRoomRefused) {
				t.Fatalf("got (%v), want the refusal: a %d-byte source does not fit %d free with a %v-byte margin",
					err, size, avail, bMargin)
			}
			if want := [3]uint64{avail, size, e.Cfg.JobMinFreeBytes()}; refusedWith != want {
				t.Errorf("refused on (avail, size, margin) = %v, want %v", refusedWith, want)
			}
			if new(big.Int).SetUint64(refusedWith[2]).Cmp(bMargin) != 0 {
				t.Errorf("refused naming a %d-byte margin, want %v", refusedWith[2], bMargin)
			}
			if waits != 0 {
				t.Errorf("a job that cannot fit even alone was made to wait")
			}
			unchanged("after a refusal")
		default:
			if release != nil {
				release()
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got (%v), want the cancelled context's error: a %d-byte source fits %d free with a "+
					"%v-byte margin alone, but not beside %d held", err, size, avail, bMargin, others)
			}
			if waits != 1 {
				t.Errorf("the wait was announced %d time(s), want once", waits)
			}
			unchanged("after a cancelled wait")
		}
	})
}

// KNOWN BUG, left failing on purpose and not fixed here: reserveRoom documents that "a sum too
// large to represent is every byte there is, which refuses", but its overflow guard saturates
// need to math.MaxUint64, and the refusal is avail < need. A free-space figure of exactly
// math.MaxUint64 is therefore NOT less than the saturated need, and the job is admitted although
// its source and margin together exceed every byte a uint64 can count; with any bytes already
// held on the filesystem the same job WAITS instead of being refused. It needs a margin of
// about 2^34 GiB or a source near 2^63 bytes beside a large margin, so it is a boundary defect
// rather than one a real library meets; the fix (refuse whenever the sum overflowed) is the
// owner's call. This reds until it is fixed.
func TestReserveRoom_BugSaturatedNeedIsAdmittedAtMaxUint64Free(t *testing.T) {
	e := &Engine{
		Log:       discardLogger(),
		Cfg:       config.Config{JobMinFreeGB: 1 << 34}, // saturates: job_min_free_gb is every byte there is
		freeBytes: func(string) (uint64, error) { return math.MaxUint64, nil },
		fsID:      func(string) (string, error) { return roomFS, nil },
	}
	dir := filepath.Join("/bug", "library")
	release, err := e.reserveRoom(context.Background(), filepath.Join(dir, "film.mkv"), 1, roomCheck{
		dir:          dir,
		refuse:       func(uint64, uint64, uint64) error { return errRoomRefused },
		lookupFailed: func(err error) { t.Errorf("the lookup cannot fail here: %v", err) },
	})
	if err == nil {
		release()
		t.Fatalf("KNOWN BUG: a 1-byte source with a %d-byte margin (2^64 bytes needed) was admitted with %d "+
			"byte(s) free; a sum too large to represent must refuse", e.Cfg.JobMinFreeBytes(), uint64(math.MaxUint64))
	}
	if !errors.Is(err, errRoomRefused) {
		t.Fatalf("got %v, want the refusal", err)
	}
}

// roomJob is one job of TestRoomProperty_ConcurrentJobsOnOneFilesystem.
type roomJob struct {
	id      int
	src     string
	size    uint64
	ctx     context.Context
	cancel  context.CancelFunc
	waiting chan struct{} // closed when the engine says the job is waiting
	done    chan roomResult
	state   string // "new", "waiting", "admitted", "refused", "cancelled", "released"
	release func()
}

type roomResult struct {
	release func()
	err     error
}

// TestRoomProperty_ConcurrentJobsOnOneFilesystem runs a few hundred random sequences of jobs on
// one filesystem with a fixed free-space figure and margin, starting, releasing and cancelling
// them in a seeded random order, and holds the admission to a model:
//
//   - a job that does not fit even alone is refused at once and holds nothing;
//   - a job that fits beside what is held is admitted at once and holds its size;
//   - a job that fits alone but not beside what is held waits;
//   - after every release, every waiting job that now fits is admitted (no lost wakeup, no
//     deadlock: each job's context carries a deadline, and the test waits a bounded time), and
//     those still waiting do not fit;
//   - at every settled point the account equals the sizes of the admitted jobs, and that sum
//     never exceeds avail - margin;
//   - a waiting job whose context is cancelled returns ctx.Err() and holds nothing;
//   - when every job is released or cancelled the account is empty.
func TestRoomProperty_ConcurrentJobsOnOneFilesystem(t *testing.T) {
	const (
		gib        = uint64(1) << 30
		iterations = 300
		settleFor  = 2 * time.Second
	)
	rng := rand.New(rand.NewSource(0x5eed_0163))
	for it := 0; it < iterations; it++ {
		gb := rng.Intn(3)
		margin := uint64(gb) * gib
		avail := margin + uint64(rng.Int63n(int64(8*gib)))
		if rng.Intn(10) == 0 {
			avail = uint64(rng.Int63n(int64(margin + 1))) // sometimes nothing fits
		}
		nJobs := 2 + rng.Intn(6)
		dir := filepath.Join("/property", fmt.Sprint(it)) // never touched: both lookups go through the seams

		e := &Engine{
			Log:       discardLogger(),
			Cfg:       config.Config{JobMinFreeGB: gb},
			freeBytes: func(string) (uint64, error) { return avail, nil },
			fsID:      func(string) (string, error) { return roomFS, nil },
		}
		var bySrc sync.Map // src -> *roomJob
		e.hookRoomWait = func(src string) {
			if j, ok := bySrc.Load(src); ok {
				close(j.(*roomJob).waiting)
			}
		}
		check := roomCheck{
			dir:          dir,
			refuse:       func(uint64, uint64, uint64) error { return errRoomRefused },
			lookupFailed: func(err error) { t.Errorf("iteration %d: the lookup cannot fail here: %v", it, err) },
		}

		jobs := make([]*roomJob, nJobs)
		for i := range jobs {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			jobs[i] = &roomJob{
				id: i, src: filepath.Join(dir, fmt.Sprintf("job%d.mkv", i)),
				size: 1 + uint64(rng.Int63n(int64(3*gib))), ctx: ctx, cancel: cancel,
				waiting: make(chan struct{}), done: make(chan roomResult, 1), state: "new",
			}
			bySrc.Store(jobs[i].src, jobs[i])
		}
		fail := func(format string, args ...any) {
			t.Helper()
			for _, j := range jobs {
				j.cancel()
			}
			t.Fatalf("iteration %d (avail %d, margin %d): %s", it, avail, margin, fmt.Sprintf(format, args...))
		}

		admittedSum := func() uint64 {
			var n uint64
			for _, j := range jobs {
				if j.state == "admitted" {
					n += j.size
				}
			}
			return n
		}
		fitsBeside := func(j *roomJob, held uint64) bool { return avail >= j.size+margin+held }
		// invariants: the account is exactly the admitted jobs' sizes, within avail - margin.
		invariants := func(when string) {
			t.Helper()
			held, _ := heldOn(e, roomFS)
			if sum := admittedSum(); held != sum {
				fail("%s: the account holds %d, the admitted jobs hold %d", when, held, sum)
			}
			if held > 0 && held+margin > avail {
				fail("%s: %d held exceeds the %d byte(s) free less the %d-byte margin", when, held, avail, margin)
			}
		}
		// settle waits until every waiting job that fits beside the admitted ones has been
		// admitted and the account agrees with them, failing if that does not happen in time.
		settle := func(when string) {
			t.Helper()
			deadline := time.Now().Add(settleFor)
			for {
				for _, j := range jobs {
					if j.state != "waiting" {
						continue
					}
					select {
					case r := <-j.done:
						if r.err != nil {
							fail("%s: job %d left its wait with %v, but nothing cancelled it", when, j.id, r.err)
						}
						j.state, j.release = "admitted", r.release
					default:
					}
				}
				held, _ := heldOn(e, roomFS)
				sum := admittedSum()
				if held > 0 && held+margin > avail {
					fail("%s: %d held exceeds the %d byte(s) free less the %d-byte margin", when, held, avail, margin)
				}
				stuck := -1
				for _, j := range jobs {
					if j.state == "waiting" && fitsBeside(j, sum) {
						stuck = j.id
					}
				}
				if held == sum && stuck < 0 {
					invariants(when)
					return
				}
				if time.Now().After(deadline) {
					fail("%s: not settled after %v: account %d, admitted %d, job %d still waits though it fits",
						when, settleFor, held, sum, stuck)
				}
				time.Sleep(50 * time.Microsecond)
			}
		}

		start := func(j *roomJob) {
			held := admittedSum()
			go func() {
				release, err := e.reserveRoom(j.ctx, j.src, int64(j.size), check)
				j.done <- roomResult{release, err}
			}()
			var r roomResult
			select {
			case r = <-j.done:
			case <-j.waiting:
				j.state = "waiting"
			case <-time.After(settleFor):
				fail("job %d neither returned nor waited within %v", j.id, settleFor)
			}
			switch {
			case avail < j.size+margin:
				if j.state == "waiting" || !errors.Is(r.err, errRoomRefused) {
					fail("job %d (%d bytes) cannot fit even alone: state %s, err %v, want a refusal", j.id, j.size, j.state, r.err)
				}
				j.state = "refused"
			case fitsBeside(j, held):
				if j.state == "waiting" || r.err != nil {
					fail("job %d (%d bytes) fits beside %d held: state %s, err %v, want admitted", j.id, j.size, held, j.state, r.err)
				}
				j.state, j.release = "admitted", r.release
			default:
				if j.state != "waiting" {
					fail("job %d (%d bytes) fits alone but not beside %d held: err %v, want it to wait", j.id, j.size, held, r.err)
				}
			}
			invariants(fmt.Sprintf("after starting job %d", j.id))
		}

		pick := func(state string) *roomJob {
			var in []*roomJob
			for _, j := range jobs {
				if j.state == state {
					in = append(in, j)
				}
			}
			if len(in) == 0 {
				return nil
			}
			return in[rng.Intn(len(in))]
		}

		for steps := 0; steps < 4*nJobs; steps++ {
			switch op := rng.Intn(10); {
			case op < 5:
				if j := pick("new"); j != nil {
					start(j)
				}
			case op < 9:
				if j := pick("admitted"); j != nil {
					j.release()
					j.state = "released"
					settle(fmt.Sprintf("after releasing job %d", j.id))
					j.release() // a second release gives back nothing
					settle(fmt.Sprintf("after releasing job %d again", j.id))
				}
			default:
				if j := pick("waiting"); j != nil {
					before, _ := heldOn(e, roomFS)
					j.cancel()
					select {
					case r := <-j.done:
						if !errors.Is(r.err, context.Canceled) || r.release != nil {
							fail("cancelled job %d returned (%v, release %v), want context.Canceled and no release",
								j.id, r.err, r.release != nil)
						}
					case <-time.After(settleFor):
						fail("cancelled job %d did not return within %v", j.id, settleFor)
					}
					j.state = "cancelled"
					if after, _ := heldOn(e, roomFS); after != before {
						fail("cancelling waiting job %d moved the account from %d to %d", j.id, before, after)
					}
					invariants(fmt.Sprintf("after cancelling job %d", j.id))
				}
			}
		}

		// Wind down: release the admitted, which admits waiters, until none are left; then
		// cancel whatever still waits.
		for {
			j := pick("admitted")
			if j == nil {
				break
			}
			j.release()
			j.state = "released"
			settle(fmt.Sprintf("winding down, after releasing job %d", j.id))
		}
		for _, j := range jobs {
			if j.state == "waiting" {
				fail("job %d still waits with nothing held: it fits alone, so it should have been admitted", j.id)
			}
			j.cancel()
		}
		e.room.mu.Lock()
		left := len(e.room.held)
		e.room.mu.Unlock()
		if left != 0 {
			fail("the account is not empty after every job ended: %v", holdsNow(e))
		}
	}
}
