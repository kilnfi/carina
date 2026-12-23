package mounthold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	mountutil "k8s.io/mount-utils"
)

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	require.NoError(t, err, "%s %v: %s", name, args, out)
	return strings.TrimSpace(string(out))
}

// TestRealFilesystems checks the kernel behaviour the hold relies on, with loop devices.
func TestRealFilesystems(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to mount loop devices")
	}
	for _, fsType := range []string{"ext4", "xfs"} {
		t.Run(fsType, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "target")
			require.NoError(t, os.Mkdir(target, 0755))
			image := filepath.Join(root, "image")
			run(t, "truncate", "-s", "512M", image)
			device := run(t, "losetup", "-f", "--show", image)
			t.Cleanup(func() { run(t, "losetup", "-d", device) })
			run(t, "mkfs."+fsType, device)

			mounter := mountutil.New("")
			h := New(filepath.Join(root, "hold"), mounter)
			t.Cleanup(func() {
				_ = mounter.Unmount(target)
				_ = h.Drop(testVolume)
			})
			stop := func() {
				t.Helper()
				require.NoError(t, h.Hold(testVolume, target))
				require.NoError(t, mounter.Unmount(target))
			}
			reuse := func(options ...string) bool {
				t.Helper()
				require.NoError(t, h.DropBroken(testVolume))
				reused, err := h.Reuse(testVolume, device, target, fsType, options)
				require.NoError(t, err)
				return reused
			}
			// The kernel lists a filesystem here for as long as it is alive
			alive := func() bool {
				_, err := os.Stat(filepath.Join("/sys/fs", fsType, filepath.Base(device)))
				return err == nil
			}

			file := filepath.Join(target, "data")
			require.NoError(t, mounter.Mount(device, target, fsType, nil))
			require.NoError(t, os.WriteFile(file, []byte("x"), 0600))

			// A restarted pod gets the same live filesystem, with its own per-mount options
			stop()
			require.True(t, alive())
			require.True(t, reuse("noatime"))
			require.NoError(t, h.Drop(testVolume))
			require.FileExists(t, file)
			require.Contains(t, run(t, "findmnt", "-n", "-o", "OPTIONS", target), "noatime")

			// Read-only after read-write needs a real unmount, and a read-only mount is not held
			stop()
			require.False(t, reuse("ro"))
			require.False(t, alive())
			require.NoError(t, mounter.Mount(device, target, fsType, []string{"ro"}))
			stop()
			require.False(t, alive())
			require.False(t, reuse())
			require.NoError(t, mounter.Mount(device, target, fsType, nil))

			// A filesystem that was shut down while held is mounted again, and works
			stop()
			run(t, "xfs_io", "-x", "-c", "shutdown", h.path(testVolume))
			require.False(t, reuse())
			require.False(t, alive())
			require.NoError(t, mounter.Mount(device, target, fsType, nil))
			require.FileExists(t, file)
			require.NoError(t, os.WriteFile(file, []byte("y"), 0600))

			// Dropping the hold frees the device, so that the volume can be removed
			stop()
			require.NoError(t, h.Release(testVolume))
			require.False(t, alive())
		})
	}
}
