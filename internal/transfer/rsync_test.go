package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestRsyncRejectsMediaNamedDirectory(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "release.mkv")
	dst := filepath.Join(dir, "movie.mkv")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "video.mkv"), []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	opts := DefaultOptions()
	opts.SkipHealthCheck = true
	opts.RetryAttempts = 0
	// Validation must happen before launching a subprocess.
	result, err := NewRsyncTransferer("").Move(src, dst, opts)
	if !errors.Is(err, ErrSourceNotRegular) || result.Attempts != 0 {
		t.Fatalf("Move = %+v, %v, want rejection before transfer", result, err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid source produced a destination: %v", err)
	}
}

func TestRsyncCopyReportsVerifiedChecksum(t *testing.T) {
	rsPath, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("rsync is not installed")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "source.mkv")
	dst := filepath.Join(dir, "library", "movie.mkv")
	content := []byte("checksum this transfer")
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}

	opts := DefaultOptions()
	opts.Checksum = true
	opts.SkipHealthCheck = true
	opts.RetryAttempts = 0
	result, err := NewRsyncTransferer(rsPath).Copy(src, dst, opts)
	if err != nil {
		t.Fatalf("Copy: %v", err)
	}
	want := sha256.Sum256(content)
	if result.Checksum != hex.EncodeToString(want[:]) {
		t.Fatalf("checksum = %q, want %x", result.Checksum, want)
	}
}

func TestBuildArgsAddsNoTimesByDefault(t *testing.T) {
	r := &RsyncTransferer{}
	args := r.buildArgs(TransferOptions{})
	if !slices.Contains(args, "--no-times") {
		t.Fatalf("expected --no-times in default args, got %v", args)
	}
}

func TestBuildArgsOmitsNoTimesWhenPreserveTimes(t *testing.T) {
	r := &RsyncTransferer{}
	args := r.buildArgs(TransferOptions{PreserveTimes: true})
	if slices.Contains(args, "--no-times") {
		t.Fatalf("expected no --no-times when PreserveTimes=true, got %v", args)
	}
}
