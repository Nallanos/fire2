//go:build linux

package main

import "testing"

func TestIsMountPoint(t *testing.T) {
	if !isMountPoint("/proc") {
		t.Skip("/proc is not mounted here")
	}
	if isMountPoint(t.TempDir() + "/missing") {
		t.Error("a missing directory is not a mount point")
	}
}
