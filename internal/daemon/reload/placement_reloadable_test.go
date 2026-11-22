package reload

import (
	"context"
	"testing"

	"github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/library"
)

func TestPlacementReloadableCommitAndRollback(t *testing.T) {
	src := library.NewPlacementSource(library.PlacementFromConfig(config.DefaultPlacementConfig()))
	oldCfg, newCfg := config.DefaultConfig(), config.DefaultConfig()
	newCfg.Placement.Policy = "most_free"
	r := NewPlacementReloadable(src)
	if r.Name() != "placement" {
		t.Fatalf("name = %q", r.Name())
	}
	commit, rollback, err := r.Prepare(context.Background(), oldCfg, newCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := commit(); err != nil || src.Get().Policy != library.PolicyMostFree {
		t.Fatalf("commit: %v %v", err, src.Get())
	}
	rollback()
	if src.Get().Policy != library.PolicyEvenFill {
		t.Fatalf("rollback: %v", src.Get())
	}
}
