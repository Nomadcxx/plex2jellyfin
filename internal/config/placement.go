package config

import (
	"fmt"
	"path/filepath"
)

// PlacementConfig controls which library root receives new movies and new
// shows. Existing shows always stay on their drive.
type PlacementConfig struct {
	Policy           string   `mapstructure:"policy"`
	HighWaterPercent int      `mapstructure:"high_water_percent"`
	GroupFranchises  bool     `mapstructure:"group_franchises"`
	NoNewContent     []string `mapstructure:"no_new_content"`
}

func DefaultPlacementConfig() PlacementConfig {
	return PlacementConfig{
		Policy:           "even_fill",
		HighWaterPercent: 92,
		GroupFranchises:  true,
		NoNewContent:     []string{},
	}
}

func (p PlacementConfig) Validate() error {
	switch p.Policy {
	case "even_fill", "most_free", "fill_in_order":
	default:
		return fmt.Errorf("placement.policy %q must be even_fill, most_free or fill_in_order", p.Policy)
	}
	if p.HighWaterPercent < 50 || p.HighWaterPercent > 99 {
		return fmt.Errorf("placement.high_water_percent %d must be between 50 and 99", p.HighWaterPercent)
	}
	for _, path := range p.NoNewContent {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("placement.no_new_content entry %q must be an absolute path", path)
		}
	}
	return nil
}
