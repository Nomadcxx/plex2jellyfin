package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNegativeCache_RecordAndDefer(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "Show.S01.mkv")
	if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	c := NewNegativeCache()
	if d, _, _ := c.IsDeferred(p); d {
		t.Fatal("expected fresh path not deferred")
	}

	c.Record(p, "could not extract TV show info from path")
	deferred, remaining, msg := c.IsDeferred(p)
	if !deferred {
		t.Fatal("expected path deferred after Record")
	}
	if remaining <= 0 || remaining > 30*time.Minute {
		t.Fatalf("unexpected remaining: %v", remaining)
	}
	if msg == "" {
		t.Fatal("expected error message preserved")
	}

	c.Forget(p)
	if d, _, _ := c.IsDeferred(p); d {
		t.Fatal("expected forgotten path not deferred")
	}
}

func TestNegativeCache_EvictsMissingSource(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "missing.mkv")
	if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	c := NewNegativeCache()
	c.Record(p, "obfuscated filename, no episode markers")
	if d, _, _ := c.IsDeferred(p); !d {
		t.Fatal("expected deferred while file present")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if d, _, _ := c.IsDeferred(p); d {
		t.Fatal("expected eviction once source disappears")
	}
}

func TestNegativeCache_BackoffEscalates(t *testing.T) {
	if backoffSchedule(1) != 30*time.Minute {
		t.Fatalf("first failure should defer 30m, got %v", backoffSchedule(1))
	}
	if backoffSchedule(2) != 2*time.Hour {
		t.Fatalf("second failure should defer 2h, got %v", backoffSchedule(2))
	}
	if backoffSchedule(4) != 24*time.Hour {
		t.Fatalf("4th+ failure should defer 24h, got %v", backoffSchedule(4))
	}
	if backoffSchedule(5) != 7*24*time.Hour {
		t.Fatalf("fifth failure should defer 7d, got %v", backoffSchedule(5))
	}
	if backoffSchedule(6) != 30*24*time.Hour {
		t.Fatalf("sixth+ failure should defer 30d, got %v", backoffSchedule(6))
	}
}

func TestNegativeCacheLowSpaceBackoffCapsAtSixHours(t *testing.T) {
	path := filepath.Join(t.TempDir(), "low-space.mkv")
	if err := os.WriteFile(path, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	cache := NewNegativeCache()
	for i := 0; i < 10; i++ {
		cache.Record(path, "insufficient space: need 100 bytes, have 10 bytes")
	}
	deferred, remaining, _ := cache.IsDeferred(path)
	if !deferred {
		t.Fatal("expected low-space source to be deferred")
	}
	if remaining > 6*time.Hour {
		t.Fatalf("low-space defer = %v, want at most 6h", remaining)
	}
	entries := cache.Snapshot()
	if len(entries) != 1 || entries[0].Failures != maxRetryBackoffFailures {
		t.Fatalf("failure count = %#v, want one entry capped at %d", entries, maxRetryBackoffFailures)
	}
}

func TestNegativeCacheResourceFailureWaitsForDestinationSpace(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "low-space.mkv")
	destination := filepath.Join(root, "library")
	if err := os.WriteFile(path, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(destination, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	available := int64(99)
	cache := NewNegativeCache()
	cache.availableSpace = func(got string) (int64, error) {
		if got != destination {
			t.Fatalf("space checked at %q, want destination %q", got, destination)
		}
		return available, nil
	}
	cache.RecordResourceFailure(path, destination, 100, "insufficient space: need 100 bytes, have 99 bytes")

	cache.mu.Lock()
	cache.entries[path].failedAt = time.Now().Add(-24 * time.Hour)
	cache.mu.Unlock()
	deferred, remaining, _ := cache.IsDeferred(path)
	if !deferred {
		t.Fatal("resource failure should stay deferred while destination remains too small")
	}
	if remaining != 0 {
		t.Fatalf("capacity-gated retry should have no time deadline, got %v", remaining)
	}

	available = 100
	if deferred, _, _ := cache.IsDeferred(path); deferred {
		t.Fatal("resource failure should become eligible when destination has enough space")
	}
	if len(cache.Snapshot()) != 0 {
		t.Fatal("eligible retry should clear its stale capacity block")
	}
}

func TestNegativeCacheDoesNotByteGateOtherResourceFailures(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "low-space.mkv")
	destination := filepath.Join(root, "library")
	if err := os.WriteFile(path, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(destination, 0o755); err != nil {
		t.Fatal(err)
	}

	checks := 0
	cache := NewNegativeCache()
	cache.availableSpace = func(string) (int64, error) {
		checks++
		return 100, nil
	}
	cache.RecordResourceFailure(path, destination, 50, "no space left on device")
	if deferred, _, _ := cache.IsDeferred(path); !deferred {
		t.Fatal("non-byte resource failures should retain the bounded retry delay")
	}
	if checks != 0 {
		t.Fatalf("byte capacity was queried for a non-byte error: %d checks", checks)
	}
}

// A drive the kernel remounted read-only refuses every pass, so the file waits
// longer each time instead of failing again on every scan.
func TestNegativeCacheBacksOffReadOnlyDestination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Show.S01E01.mkv")
	if err := os.WriteFile(path, []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	errMsg := "unable to create directories: mkdir /library/Show: read-only file system"
	if !IsFailureWorthBackoff(errMsg) {
		t.Fatal("read-only destination is retried on every scan")
	}
	cache := NewNegativeCache()
	var last time.Duration
	for range 2 {
		cache.RecordResourceFailure(path, "", 0, errMsg)
		deferred, wait, _ := cache.IsDeferred(path)
		if !deferred || wait <= last || wait > 6*time.Hour {
			t.Fatalf("deferred=%v wait=%v after %v", deferred, wait, last)
		}
		last = wait
	}
}

func TestNegativeCacheModifiedFileRetriesImmediately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Show.S01E01.mkv")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	failedAt := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, failedAt.Add(-time.Hour), failedAt.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	cache := NewNegativeCache()
	cache.HydrateEntry(path, "unable to parse TV show name", failedAt, 6)
	if deferred, _, _ := cache.IsDeferred(path); !deferred {
		t.Fatal("expected unchanged file to remain deferred")
	}

	if err := os.Chtimes(path, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if deferred, _, _ := cache.IsDeferred(path); deferred {
		t.Fatal("changed file must get a fresh parse attempt")
	}
}

func TestIsDeterministicUnparseable(t *testing.T) {
	cases := map[string]bool{
		"could not extract TV show info from path: /foo/bar":                                                                                 true,
		"transfer failed: all backends failed: rsync: timed out":                                                                             false,
		"unable to parse TV show name: could not extract TV show info from path (obfuscated filename, no episode markers in parent folders)": true,
		"season_pack_unresolved: /downloads/tv/Supergirl.S03.1080p.BluRay.x264-YELLOWBiRD":                                                   true,
		"extras_unresolved: /downloads/tv/The.Last.Ship.S02.BONUS.2015.BluRay.1080p.AC3.x264-MTeam":                                          true,
		"incoming file quality evidence is unavailable":                                                                                      true,
		"":                           false,
		"open /foo: no such file":    false,
		"unable to parse movie name": true,
	}
	for msg, want := range cases {
		got := IsDeterministicUnparseable(msg)
		if got != want {
			t.Errorf("IsDeterministicUnparseable(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestIsFailureWorthBackoff(t *testing.T) {
	if !IsFailureWorthBackoff("source is not a regular file: /downloads/complete/movie.mkv") {
		t.Fatal("non-regular transfer source should enter backoff")
	}
	if !IsFailureWorthBackoff("movie exists in canonical library /movies but free space is unavailable") {
		t.Fatal("unavailable canonical-library capacity should enter backoff")
	}
}
