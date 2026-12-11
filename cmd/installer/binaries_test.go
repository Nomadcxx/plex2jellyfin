package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallSourceBinaries(t *testing.T) {
	for _, scenario := range []struct {
		name, failure, version string
		restarts               int
	}{
		{"upgrade", "", "new", 1},
		{"build fails", "build", "old", 0},
		{"restart fails", "restart", "old", 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			bin, stubs := t.TempDir(), t.TempDir()
			t.Setenv("PATH", stubs+":"+os.Getenv("PATH"))
			t.Setenv("AUDIT_BIN", bin)
			t.Setenv("AUDIT_FAIL", scenario.failure)
			t.Setenv("AUDIT_LOG", filepath.Join(stubs, "restarts"))
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), 0755); err != nil {
					t.Fatal(err)
				}
			}
			binaries := []string{"plex2jellyfin", "plex2jellyfin-daemon", "plex2jellyfin-web", "plex2jellyfin-installer"}
			for _, name := range binaries {
				write(filepath.Join(bin, name), "old\n")
			}
			write(filepath.Join(stubs, "go"), "#!/bin/sh\n"+
				"if [ \"$AUDIT_FAIL\" = build ] && [ \"$4\" = ./cmd/installer ]; then exit 5; fi\n"+
				"printf 'new\\n' > \"$3\"\nchmod 755 \"$3\"\n")
			write(filepath.Join(stubs, "systemctl"), "#!/bin/sh\n"+
				"if [ \"$1\" = is-active ]; then\n"+
				"    if [ \"$3\" = plex2jellyfin-daemon.service ]; then exit 0; fi\n"+
				"    exit 3\nfi\n"+
				"printf '%s\\n' \"$*\" >> \"$AUDIT_LOG\"\n"+
				"if [ \"$AUDIT_FAIL\" = restart ] && grep -qx new \"$AUDIT_BIN/plex2jellyfin-daemon\"; then exit 1; fi\n")

			err := installSourceBinaries(stubs, bin, true, nil)
			if (err != nil) != (scenario.failure != "") {
				t.Fatalf("install error = %v", err)
			}
			for _, name := range binaries {
				got, err := os.ReadFile(filepath.Join(bin, name))
				if err != nil || string(got) != scenario.version+"\n" {
					t.Fatalf("%s = %q, %v", name, got, err)
				}
			}
			calls, err := os.ReadFile(filepath.Join(stubs, "restarts"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			want := strings.Repeat("--job-mode=ignore-dependencies restart plex2jellyfin-daemon.service\n", scenario.restarts)
			if string(calls) != want {
				t.Fatalf("restart calls = %q, want %q", calls, want)
			}
		})
	}
}
