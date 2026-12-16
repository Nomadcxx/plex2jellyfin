package service

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/Nomadcxx/plex2jellyfin/internal/database"
	"github.com/Nomadcxx/plex2jellyfin/internal/fileidentity"
)

// CleanupService provides operations for cleaning up media libraries
type CleanupService struct {
	db *database.MediaDB
}

// NewCleanupService creates a new cleanup service
func NewCleanupService(db *database.MediaDB) *CleanupService {
	return &CleanupService{db: db}
}

// DeleteFileByID deletes a media file from both the database and filesystem
func (s *CleanupService) DeleteFileByID(fileID int64) error {
	// Get the file first to get its path
	file, err := s.db.GetMediaFileByID(fileID)
	if err != nil {
		return fmt.Errorf("failed to get file: %w", err)
	}
	if file == nil {
		return fmt.Errorf("file not found: %d", fileID)
	}

	// Delete from filesystem first — if this fails, DB stays consistent
	if err := os.Remove(file.Path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete file from filesystem: %w", err)
	}

	// Now remove from database
	if err := s.db.DeleteMediaFileByID(fileID); err != nil {
		return fmt.Errorf("failed to delete file from database (filesystem already deleted): %w", err)
	}

	return nil
}

// DeleteDuplicateFile deletes one file from a live duplicate group. It is
// idempotent for stale UI/API retries where the file has already been removed.
func (s *CleanupService) DeleteDuplicateFile(groupID string, fileID int64) error {
	analysis, err := s.AnalyzeDuplicates()
	if err != nil {
		return fmt.Errorf("failed to analyze duplicates: %w", err)
	}

	var targetGroup *DuplicateGroup
	for i := range analysis.Groups {
		if analysis.Groups[i].ID == groupID {
			targetGroup = &analysis.Groups[i]
			break
		}
	}

	if targetGroup == nil {
		file, err := s.db.GetMediaFileByID(fileID)
		if err != nil {
			return fmt.Errorf("failed to get file: %w", err)
		}
		if file == nil {
			return nil
		}
		return fmt.Errorf("duplicate group not found: %s", groupID)
	}

	for _, file := range targetGroup.Files {
		if file.ID == fileID {
			return s.DeleteFileByID(fileID)
		}
	}

	file, err := s.db.GetMediaFileByID(fileID)
	if err != nil {
		return fmt.Errorf("failed to get file: %w", err)
	}
	if file == nil {
		return nil
	}
	return fmt.Errorf("file %d is not part of duplicate group %s", fileID, groupID)
}

// DeleteDuplicateFiles deletes all files in a duplicate group except the one to keep
func (s *CleanupService) DeleteDuplicateFiles(groupID string, keepFileID int64) (int, int64, error) {
	return s.deleteDuplicates(groupID, keepFileID, nil)
}

func (s *CleanupService) deleteDuplicates(groupID string, keepFileID int64, expected []MediaFile) (int, int64, error) {
	// Find the duplicate group by ID
	analysis, err := s.AnalyzeDuplicates()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to analyze duplicates: %w", err)
	}

	var targetGroup *DuplicateGroup
	for i := range analysis.Groups {
		if analysis.Groups[i].ID == groupID {
			targetGroup = &analysis.Groups[i]
			break
		}
	}

	if targetGroup == nil {
		return 0, 0, fmt.Errorf("duplicate group not found: %s", groupID)
	}

	if expected != nil && !slices.Equal(expected, targetGroup.Files) {
		return 0, 0, fmt.Errorf("duplicate group changed since approval: %s", groupID)
	}
	i := slices.IndexFunc(targetGroup.Files, func(f MediaFile) bool { return f.ID == keepFileID })
	if i < 0 {
		return 0, 0, fmt.Errorf("keeper %d absent from group %s", keepFileID, groupID)
	}
	keeper := targetGroup.Files[i]
	var deleted int
	var reclaimed int64
	for _, file := range targetGroup.Files {
		if file.ID == keepFileID {
			continue
		}
		if err := s.removeDuplicate(file, keeper); err != nil {
			return deleted, reclaimed, err
		}
		deleted++
		reclaimed += file.Size
	}
	return deleted, reclaimed, nil
}

// Take the victim out of the way first. Aliases of the same directory entry
// must not fool the final keeper check.
func (s *CleanupService) removeDuplicate(file, keeper MediaFile) error {
	for _, f := range []MediaFile{file, keeper} {
		info, err := os.Lstat(f.Path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size || f.Size <= 0 || !fileidentity.MatchesLstat(f.Path, f.identity) {
			return fmt.Errorf("unverified duplicate file %d at %s", f.ID, f.Path)
		}
	}
	// The keeper must be readable, not merely present.
	keep, err := os.Open(keeper.Path)
	if err != nil {
		return err
	}
	keep.Close()
	tmp, err := fileidentity.NewQuarantinePath(file.Path)
	if err != nil {
		return err
	}
	if err = fileidentity.MoveToQuarantine(file.Path, tmp, file.identity, true); err != nil {
		return err
	}
	if !fileidentity.MatchesLstat(keeper.Path, keeper.identity) {
		err = fmt.Errorf("keeper changed at %s", keeper.Path)
	} else {
		err = fileidentity.RemoveQuarantine(tmp, file.identity, true)
	}
	if err != nil {
		return errors.Join(err, fileidentity.RestoreQuarantine(tmp, file.Path, file.identity, true))
	}
	if err := s.db.DeleteMediaFileByID(file.ID); err != nil {
		return fmt.Errorf("deleted duplicate %s but kept its database row %d: %w", file.Path, file.ID, err)
	}
	return nil
}
