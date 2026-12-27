package store

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
)

func cpuNow() time.Duration {
	var u syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// REV_DB names a ledger: made (empty, migrated) where it is not there, measured where it is.
func TestRev317Scale(t *testing.T) {
	path := os.Getenv("REV_DB")
	if path == "" {
		t.Skip("REV_DB is not set")
	}
	_, statErr := os.Stat(path)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if statErr != nil {
		return
	}
	ctx := context.Background()
	var rows, failed int
	if err := s.db.QueryRow(`SELECT count(*), sum(status = 'failed') FROM jobs`).Scan(&rows, &failed); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		at, cpu := time.Now(), cpuNow()
		got, err := s.HeldPaths(ctx, 3)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%d rows, %d failed: HeldPaths %d paths, %v cpu, %v wall", rows, failed, len(got), cpuNow()-cpu, time.Since(at))
	}
	at, cpu := time.Now(), cpuNow()
	const reads = 2000
	for i := range reads {
		if _, err := s.RefusesClaim(ctx, fmt.Sprintf("/srv/other/tv/%d.mkv", i), "1:1", 3, sameConfig); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("RefusesClaim of an absent row: %v cpu, %v wall each", (cpuNow()-cpu)/reads, time.Since(at)/reads)
}
