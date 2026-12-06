// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package setup

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDownloadFileInstallsExecutableAtomically(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("binary-content"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := downloadFile(srv.URL, dir, "tool"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "tool"))
	if err != nil || string(got) != "binary-content" {
		t.Fatalf("unexpected content %q err %v", got, err)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(filepath.Join(dir, "tool"))
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("expected 0755, got %v", info.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("expected only the installed binary, found %d entries", len(entries))
	}
}

func TestDownloadFileFailureLeavesNoPartialFile(t *testing.T) {
	// Advertise more bytes than are sent so the body read fails mid-download.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("partial"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := downloadFile(srv.URL, dir, "tool"); err == nil {
		t.Fatal("expected an error for a truncated download")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("expected no files after a failed download, found %d", len(entries))
	}
}

func TestDownloadFileKeepsExistingBinaryOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "tool")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := downloadFile(srv.URL, dir, "tool"); err == nil {
		t.Fatal("expected an error for a non-200 response")
	}
	if got, _ := os.ReadFile(target); string(got) != "old" {
		t.Fatalf("existing binary was modified: %q", got)
	}
}

func TestDownloadFileUnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listens on this address any more

	dir := t.TempDir()
	if err := downloadFile(url, dir, "tool"); err == nil {
		t.Fatal("expected an error when the server is unreachable")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("expected no files, found %d", len(entries))
	}
}

func TestDownloadFileMissingTargetDir(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()

	if err := downloadFile(srv.URL, filepath.Join(t.TempDir(), "does-not-exist"), "tool"); err == nil {
		t.Fatal("expected an error when the target directory does not exist")
	}
}

func TestDownloadFileCannotReplaceDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rename-over-directory semantics differ on Windows")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	// A non-empty directory at the final path makes the rename fail.
	if err := os.MkdirAll(filepath.Join(dir, "tool", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := downloadFile(srv.URL, dir, "tool"); err == nil {
		t.Fatal("expected an error when the target path is a non-empty directory")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "tool" {
		t.Fatalf("expected the temp file to be cleaned up, found %v", entries)
	}
}
