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

// eligibleDrives returns, in configured order, the libraries that may take a
// new file of size bytes. When none qualifies the error lists why each
// library was ruled out.
func eligibleDrives(p Placement, libraries []string, stat DriveStatFunc, size int64) ([]placementCandidate, error) {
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
		return nil, &InsufficientSpaceError{
			RequiredBytes: size,
			Available:     maxFree,
			Context:       "placement: " + strings.Join(excluded, "; "),
		}
	}
	return eligible, nil
}

// choose picks the eligible library the placement policy prefers. Ties keep
// the earlier library in configured order.
func choose(p Placement, libraries []string, stat DriveStatFunc, size int64) (placementCandidate, string, error) {
	eligible, err := eligibleDrives(p, libraries, stat, size)
	if err != nil {
		return placementCandidate{}, "", err
	}
	best := pickByPolicy(p.Policy, eligible, size)
	return best, policyReason(p.Policy, best, len(eligible), size), nil
}

func policyReason(policy Policy, c placementCandidate, eligible int, size int64) string {
	return fmt.Sprintf("%s: %s %.1f%% -> %.1f%% (%d eligible)", policyName(policy), c.Library, c.Drive.FillAfter(0), c.Drive.FillAfter(size), eligible)
}

func pickByPolicy(policy Policy, eligible []placementCandidate, size int64) placementCandidate {
	best := eligible[0]
	for _, c := range eligible[1:] {
		switch policyName(policy) {
		case PolicyMostFree:
			if c.Drive.Free > best.Drive.Free {
				best = c
			}
		case PolicyEvenFill:
			if c.Drive.FillAfter(size) < best.Drive.FillAfter(size) {
				best = c
			}
		}
	}
	return best
}

// policyName maps an unset or unknown policy to the default.
func policyName(p Policy) Policy {
	switch p {
	case PolicyMostFree, PolicyFillInOrder:
		return p
	}
	return PolicyEvenFill
}
