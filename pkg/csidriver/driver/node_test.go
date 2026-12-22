package driver

import (
	"os"
	"path/filepath"
	"testing"

	mountutil "k8s.io/mount-utils"
)

func TestCleanupDeletedVolume(t *testing.T) {
	for name, tc := range map[string]struct {
		exists, mounted, hasData, wantErr bool
	}{
		"target already gone":        {},
		"empty directory":            {exists: true},
		"still mounted":              {exists: true, mounted: true},
		"unmounted directory + data": {exists: true, hasData: true, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "mount")
			if tc.exists {
				if err := os.Mkdir(target, 0755); err != nil {
					t.Fatal(err)
				}
			}
			data := filepath.Join(target, "data")
			if tc.hasData {
				if err := os.WriteFile(data, []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var mounts []mountutil.MountPoint
			if tc.mounted {
				mounts = append(mounts, mountutil.MountPoint{Device: "/dev/x", Path: target})
			}
			fake := mountutil.NewFakeMounter(mounts)
			s := &nodeService{mounter: mountutil.SafeFormatAndMount{Interface: fake}}

			err := s.cleanupDeletedVolume("volume-test", target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if left, _ := fake.List(); len(left) != 0 {
				t.Errorf("still mounted: %v", left)
			}
			if tc.hasData {
				if _, err := os.Stat(data); err != nil {
					t.Errorf("data was removed: %v", err)
				}
			} else if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Errorf("target still exists: %v", err)
			}
		})
	}
}
