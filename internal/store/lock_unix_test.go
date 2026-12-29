//go:build !windows

package store

import "testing"

func TestAcquireLockForExcludesASecondLaunch(t *testing.T) {
	profile, archive := t.TempDir(), t.TempDir()+"/archive.db"
	release, err := AcquireLockFor(profile, archive)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLockFor(profile, archive); !writerLocked(err) {
		t.Fatalf("second launch on the same profile: %v", err)
	}
	release()
	again, err := AcquireLockFor(profile, archive)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	again()
}
