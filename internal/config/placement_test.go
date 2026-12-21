package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func loadTOML(t *testing.T, content string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPlacementDefaultsWhenSectionAbsent(t *testing.T) {
	cfg := loadTOML(t, "[libraries]\nmovies = [\"/m\"]\n")
	if cfg.Placement.Policy != "even_fill" || cfg.Placement.HighWaterPercent != 92 ||
		!cfg.Placement.GroupFranchises || len(cfg.Placement.NoNewContent) != 0 {
		t.Fatalf("defaults = %+v", cfg.Placement)
	}
}

func TestPlacementValidate(t *testing.T) {
	ok := DefaultPlacementConfig()
	for name, mut := range map[string]func(*PlacementConfig){
		"unknown policy":   func(p *PlacementConfig) { p.Policy = "random" },
		"high water low":   func(p *PlacementConfig) { p.HighWaterPercent = 49 },
		"high water high":  func(p *PlacementConfig) { p.HighWaterPercent = 100 },
		"relative flagged": func(p *PlacementConfig) { p.NoNewContent = []string{"mnt/STORAGE8"} },
	} {
		p := ok
		mut(&p)
		if p.Validate() == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestPlacementRoundTripsThroughTOML(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Placement = PlacementConfig{Policy: "fill_in_order", HighWaterPercent: 88, GroupFranchises: false, NoNewContent: []string{"/mnt/STORAGE8"}}
	got := loadTOML(t, cfg.ToTOML())
	if !reflect.DeepEqual(got.Placement, cfg.Placement) {
		t.Fatalf("round trip = %+v", got.Placement)
	}
}

func TestInvalidPlacementOnLoadFallsBackToDefault(t *testing.T) {
	cfg := loadTOML(t, "[placement]\npolicy = \"random\"\nhigh_water_percent = 92\n")
	if cfg.Placement.Policy != "even_fill" {
		t.Fatalf("policy = %q, want fallback even_fill", cfg.Placement.Policy)
	}
}

func TestSetSectionPlacementRejectsInvalid(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetSection(cfg, "placement", json.RawMessage(`{"policy":"random","high_water_percent":92}`)); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestNZBduckConfigRoundTrips(t *testing.T) {
	cfg := DefaultConfig()
	cfg.NZBduck = NZBduckConfig{Enabled: true, URL: "http://127.0.0.1:8080", APIKey: "key"}
	if got := loadTOML(t, cfg.ToTOML()).NZBduck; got != cfg.NZBduck {
		t.Fatalf("nzbduck section did not survive a save: %+v", got)
	}
}
