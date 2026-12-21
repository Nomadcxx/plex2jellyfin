package library

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/Nomadcxx/plex2jellyfin/internal/config"
)

const (
	MiB = int64(1) << 20
	GiB = int64(1) << 30
)

func drive(totalGiB, freeGiB int64) Drive { return Drive{Total: totalGiB * GiB, Free: freeGiB * GiB} }

func fakeStat(drives map[string]Drive) DriveStatFunc {
	return func(path string) (Drive, error) {
		d, ok := drives[path]
		if !ok {
			return Drive{}, fmt.Errorf("%s is not mounted", path)
		}
		return d, nil
	}
}

func TestChooseEvenFillPicksLowestProjectedFill(t *testing.T) {
	stat := fakeStat(map[string]Drive{"/a": drive(1000, 300), "/b": drive(4000, 2000), "/c": drive(2000, 600)})
	got, reason, err := choose(Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}, []string{"/a", "/b", "/c"}, stat, 5*GiB)
	if err != nil || got.Library != "/b" || !strings.HasPrefix(reason, "even_fill: /b") {
		t.Fatalf("got %v %q %v", got.Library, reason, err)
	}
}

func TestChooseMostFreePicksMostBytes(t *testing.T) {
	// /b is the fullest by percentage but has the most free bytes.
	stat := fakeStat(map[string]Drive{"/a": drive(1000, 500), "/b": drive(8000, 2000), "/c": drive(2000, 1000)})
	got, reason, err := choose(Placement{Policy: PolicyMostFree, HighWaterPercent: 92}, []string{"/a", "/b", "/c"}, stat, 5*GiB)
	if err != nil || got.Library != "/b" || !strings.HasPrefix(reason, "most_free: /b") {
		t.Fatalf("got %v %q %v", got.Library, reason, err)
	}
}

func TestChooseFillInOrderPicksFirstEligible(t *testing.T) {
	stat := fakeStat(map[string]Drive{"/a": drive(1000, 300), "/b": drive(1000, 900)})
	got, reason, err := choose(Placement{Policy: PolicyFillInOrder, HighWaterPercent: 92}, []string{"/a", "/b"}, stat, 5*GiB)
	if err != nil || got.Library != "/a" || !strings.HasPrefix(reason, "fill_in_order: /a") {
		t.Fatalf("got %v %q %v", got.Library, reason, err)
	}
}

func TestChooseTieBreaksByConfiguredOrder(t *testing.T) {
	stat := fakeStat(map[string]Drive{"/a": drive(1000, 500), "/b": drive(1000, 500)})
	for _, policy := range []Policy{PolicyEvenFill, PolicyMostFree, PolicyFillInOrder} {
		for _, libs := range [][]string{{"/a", "/b"}, {"/b", "/a"}} {
			got, _, err := choose(Placement{Policy: policy, HighWaterPercent: 92}, libs, stat, GiB)
			if err != nil || got.Library != libs[0] {
				t.Fatalf("%s %v: got %v %v", policy, libs, got.Library, err)
			}
		}
	}
}

func TestChooseExcludesOverHighWater(t *testing.T) {
	stat := fakeStat(map[string]Drive{"/a": drive(1000, 70), "/b": drive(1000, 50)}) // 93% and 95% used
	_, _, err := choose(Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}, []string{"/a", "/b"}, stat, GiB)
	var ise *InsufficientSpaceError
	if !errors.As(err, &ise) || !strings.Contains(ise.Context, "/a: over high-water 93.1% > 92%") || !strings.Contains(ise.Context, "/b: over high-water") {
		t.Fatalf("err = %v", err)
	}
}

func TestChooseExcludesFlaggedRootTrailingSlashAndExact(t *testing.T) {
	stat := fakeStat(map[string]Drive{
		"/mnt/S8/MOVIES": drive(1000, 900), "/mnt/S9/MOVIES": drive(1000, 900),
		"/mnt/S10/MOVIES": drive(1000, 100), "/mnt/S80/MOVIES": drive(1000, 100),
	})
	p := Placement{Policy: PolicyEvenFill, HighWaterPercent: 95, NoNewContent: []string{"/mnt/S8/", "/mnt/S9/MOVIES"}}
	libs := []string{"/mnt/S8/MOVIES", "/mnt/S9/MOVIES", "/mnt/S80/MOVIES", "/mnt/S10/MOVIES"}
	got, _, err := choose(p, libs, stat, GiB)
	if err != nil || got.Library != "/mnt/S80/MOVIES" {
		t.Fatalf("got %v %v", got.Library, err)
	}
	if !p.Flagged("/mnt/S8/MOVIES") || !p.Flagged("/mnt/S9/MOVIES/") || p.Flagged("/mnt/S80/MOVIES") {
		t.Fatal("Flagged must match by path containment, not string prefix")
	}
	_, _, err = choose(p, libs[:2], stat, GiB)
	var ise *InsufficientSpaceError
	if !errors.As(err, &ise) || !strings.Contains(ise.Context, "/mnt/S8/MOVIES: no new content") || !strings.Contains(ise.Context, "/mnt/S9/MOVIES: no new content") {
		t.Fatalf("err = %v", err)
	}
}

func TestChooseExcludesUnavailableRoot(t *testing.T) {
	stat := fakeStat(map[string]Drive{"/b": drive(1000, 300)})
	got, _, err := choose(Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}, []string{"/a", "/b"}, stat, GiB)
	if err != nil || got.Library != "/b" {
		t.Fatalf("got %v %v", got.Library, err)
	}
	_, _, err = choose(Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}, []string{"/a"}, stat, GiB)
	var ise *InsufficientSpaceError
	if !errors.As(err, &ise) || !strings.Contains(ise.Context, "/a: unavailable") {
		t.Fatalf("err = %v", err)
	}
}

func TestChooseFileLargerThanAnyDrive(t *testing.T) {
	stat := fakeStat(map[string]Drive{"/a": drive(1000, 900), "/b": drive(4000, 3000)})
	_, _, err := choose(Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}, []string{"/a", "/b"}, stat, 5000*GiB)
	var ise *InsufficientSpaceError
	if !errors.As(err, &ise) || ise.Available != 3000*GiB || !strings.Contains(ise.Context, "/b: insufficient space") {
		t.Fatalf("err = %v", err)
	}
}

func TestStatDriveRejectsZeroTotal(t *testing.T) {
	stat := fakeStat(map[string]Drive{"/fuse": {Total: 0, Free: 0}, "/b": drive(1000, 500)})
	got, _, err := choose(Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}, []string{"/fuse", "/b"}, stat, GiB)
	if err != nil || got.Library != "/b" {
		t.Fatalf("got %v %v", got.Library, err)
	}
	_, _, err = choose(Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}, []string{"/fuse"}, stat, GiB)
	var ise *InsufficientSpaceError
	if !errors.As(err, &ise) || !strings.Contains(ise.Context, "/fuse: unavailable") {
		t.Fatalf("err = %v", err)
	}
}

func TestStatDriveReadsRealFilesystem(t *testing.T) {
	d, err := StatDrive(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if d.Total <= 0 || d.Free < 0 || d.Free > d.Total || d.Device == 0 {
		t.Fatalf("drive = %+v", d)
	}
}

func TestPlacementSourceNilGetReturnsDefaults(t *testing.T) {
	var src *PlacementSource
	got := src.Get()
	if got.Policy != PolicyEvenFill || got.HighWaterPercent != 92 || !got.GroupFranchises {
		t.Fatalf("nil Get = %+v", got)
	}
	src = NewPlacementSource(Placement{Policy: PolicyMostFree, HighWaterPercent: 80})
	src.Set(Placement{Policy: PolicyFillInOrder, HighWaterPercent: 85})
	if got := src.Get(); got.Policy != PolicyFillInOrder || got.HighWaterPercent != 85 {
		t.Fatalf("Set/Get = %+v", got)
	}
}

func TestPlacementFromConfig(t *testing.T) {
	got := PlacementFromConfig(config.PlacementConfig{Policy: "most_free", HighWaterPercent: 88, GroupFranchises: true, NoNewContent: []string{"/mnt/S8"}})
	if got.Policy != PolicyMostFree || got.HighWaterPercent != 88.0 || !got.GroupFranchises || len(got.NoNewContent) != 1 || got.NoNewContent[0] != "/mnt/S8" {
		t.Fatalf("got %+v", got)
	}
}

func TestEvenFillConverges(t *testing.T) {
	libs := []string{"/s3", "/s10", "/s4", "/s6"}
	drives := map[string]Drive{
		"/s3":  drive(2000, 2000*52/100),
		"/s10": drive(2700, 2700*49/100),
		"/s4":  drive(1800, 1800*33/100),
		"/s6":  drive(5500, 5500*13/100),
	}
	spread := func() float64 {
		lo, hi := 100.0, 0.0
		for _, d := range drives {
			f := d.FillAfter(0)
			lo, hi = min(lo, f), max(hi, f)
		}
		return hi - lo
	}
	start := spread()
	p := Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 100; i++ {
		size := (2 + rng.Int63n(39)) * GiB
		got, _, err := choose(p, libs, fakeStat(drives), size)
		if err != nil {
			t.Fatalf("placement %d: %v", i, err)
		}
		d := drives[got.Library]
		d.Free -= size
		drives[got.Library] = d
		if f := d.FillAfter(0); f > 92 {
			t.Fatalf("placement %d pushed %s to %.1f%%", i, got.Library, f)
		}
	}
	if end := spread(); end >= start {
		t.Fatalf("spread did not narrow: %.1f -> %.1f", start, end)
	}
}
