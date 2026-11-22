package library

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/Nomadcxx/plex2jellyfin/internal/config"
)

type Policy string

const (
	PolicyEvenFill    Policy = "even_fill"
	PolicyMostFree    Policy = "most_free"
	PolicyFillInOrder Policy = "fill_in_order"
)

// Placement decides which drive receives new movies and new shows.
type Placement struct {
	Policy           Policy
	HighWaterPercent float64
	GroupFranchises  bool
	NoNewContent     []string
}

func PlacementFromConfig(c config.PlacementConfig) Placement {
	return Placement{
		Policy:           Policy(c.Policy),
		HighWaterPercent: float64(c.HighWaterPercent),
		GroupFranchises:  c.GroupFranchises,
		NoNewContent:     c.NoNewContent,
	}
}

// PlacementSource holds the current Placement so a config reload reaches
// every selector that shares it.
type PlacementSource struct {
	p atomic.Pointer[Placement]
}

func NewPlacementSource(p Placement) *PlacementSource {
	s := &PlacementSource{}
	s.Set(p)
	return s
}

// Get returns the current placement; a nil source yields the defaults.
func (s *PlacementSource) Get() Placement {
	if s == nil {
		return PlacementFromConfig(config.DefaultPlacementConfig())
	}
	return *s.p.Load()
}

func (s *PlacementSource) Set(p Placement) { s.p.Store(&p) }

// Flagged reports whether library is, or sits under, a no_new_content entry.
func (p Placement) Flagged(library string) bool {
	lib := filepath.Clean(library)
	for _, entry := range p.NoNewContent {
		rel, err := filepath.Rel(filepath.Clean(entry), lib)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

type placementCandidate struct {
	Library string
	Drive   Drive
}

// choose ranks libraries, in configured order, under the placement policy.
// When none is eligible the error lists why each library was ruled out.
func choose(p Placement, libraries []string, stat DriveStatFunc, size int64) (placementCandidate, string, error) {
	var eligible []placementCandidate
	var excluded []string
	var maxFree int64
	for _, lib := range libraries {
		d, err := stat(lib)
		if err == nil && d.Total <= 0 {
			err = fmt.Errorf("filesystem reports zero size")
		}
		if err != nil {
			excluded = append(excluded, fmt.Sprintf("%s: unavailable: %v", lib, err))
			continue
		}
		maxFree = max(maxFree, d.Free)
		switch {
		case p.Flagged(lib):
			excluded = append(excluded, lib+": no new content")
		case d.Free < size:
			excluded = append(excluded, lib+": insufficient space")
		case d.FillAfter(size) > p.HighWaterPercent:
			excluded = append(excluded, fmt.Sprintf("%s: over high-water %.1f%% > %.0f%%", lib, d.FillAfter(size), p.HighWaterPercent))
		default:
			eligible = append(eligible, placementCandidate{Library: lib, Drive: d})
		}
	}
	if len(eligible) == 0 {
		return placementCandidate{}, "", &InsufficientSpaceError{
			RequiredBytes: size,
			Available:     maxFree,
			Context:       "placement: " + strings.Join(excluded, "; "),
		}
	}

	best := eligible[0]
	for _, c := range eligible[1:] {
		switch p.Policy {
		case PolicyMostFree:
			if c.Drive.Free > best.Drive.Free {
				best = c
			}
		case PolicyFillInOrder:
		default:
			if c.Drive.FillAfter(size) < best.Drive.FillAfter(size) {
				best = c
			}
		}
	}
	policy := p.Policy
	if policy != PolicyMostFree && policy != PolicyFillInOrder {
		policy = PolicyEvenFill
	}
	reason := fmt.Sprintf("%s: %s %.1f%% -> %.1f%% (%d eligible)", policy, best.Library, best.Drive.FillAfter(0), best.Drive.FillAfter(size), len(eligible))
	return best, reason, nil
}
