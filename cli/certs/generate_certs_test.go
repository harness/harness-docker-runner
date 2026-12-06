// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package certs

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestGenerateCertCreatesOwnerOnlyDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs")
	if err := generateCert("localhost", dir); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("expected certificate directory mode 0700, got %v", info.Mode().Perm())
	}
	for _, name := range []string{"ca-cert.pem", "ca-key.pem", "server-cert.pem", "server-key.pem"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: expected 0600, got %v", name, fi.Mode().Perm())
		}
	}
}
