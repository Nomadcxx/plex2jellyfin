package reload

import (
	"context"

	"github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/library"
)

type placementReloadable struct {
	src *library.PlacementSource
}

func NewPlacementReloadable(src *library.PlacementSource) Reloadable {
	return &placementReloadable{src: src}
}

func (r *placementReloadable) Name() string { return "placement" }

func (r *placementReloadable) Prepare(ctx context.Context, oldCfg, newCfg *config.Config) (Commit, Rollback, error) {
	if err := newCfg.Placement.Validate(); err != nil {
		return nil, nil, err
	}
	target := library.PlacementFromConfig(newCfg.Placement)
	prev := r.src.Get()
	return func() error {
			r.src.Set(target)
			return nil
		}, func() {
			r.src.Set(prev)
		}, nil
}
