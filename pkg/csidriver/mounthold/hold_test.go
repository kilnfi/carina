package mounthold

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mountutil "k8s.io/mount-utils"
)

const (
	testVolume = "volume-pvc-1"
	testDevice = "/dev/carina/volume-pvc-1"
)

// newTestHold returns a hold and the target of a pod that has the volume mounted.
func newTestHold(t *testing.T) (*MountHold, *mountutil.FakeMounter, string) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	target := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(target, 0755))
	mounter := mountutil.NewFakeMounter([]mountutil.MountPoint{{Device: testDevice, Path: target}})
	return New(filepath.Join(root, "hold"), mounter), mounter, target
}

func requireHeld(t *testing.T, h *MountHold, want bool) {
	t.Helper()
	held, err := h.isHeld(testVolume)
	require.NoError(t, err)
	require.Equal(t, want, held)
	if !want {
		require.NoDirExists(t, filepath.Join(h.dir, testVolume))
	}
}

func setAge(t *testing.T, h *MountHold, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(filepath.Join(h.dir, testVolume), at, at))
}

func TestHoldAndDropAreIdempotent(t *testing.T) {
	h, mounter, target := newTestHold(t)

	require.NoError(t, h.Hold(testVolume, target))
	require.NoError(t, h.Hold(testVolume, target))
	requireHeld(t, h, true)
	require.Len(t, mounter.MountPoints, 2, "a second hold must not stack mounts")

	require.NoError(t, h.Drop(testVolume))
	require.NoError(t, h.Drop(testVolume))
	requireHeld(t, h, false)
	require.Len(t, mounter.MountPoints, 1, "the pod mount must stay")
}

func TestReuse(t *testing.T) {
	h, mounter, target := newTestHold(t)

	reused, err := h.Reuse(testVolume, testDevice, target, "ext4", nil)
	require.NoError(t, err)
	require.False(t, reused, "nothing is held")

	require.NoError(t, h.Hold(testVolume, target))
	require.NoError(t, mounter.Unmount(target))
	reused, err = h.Reuse(testVolume, testDevice, target, "ext4", nil)
	require.NoError(t, err)
	require.True(t, reused)
	requireHeld(t, h, true)
}

func TestReadOnlyIsNeitherHeldNorReused(t *testing.T) {
	h, mounter, target := newTestHold(t)
	require.NoError(t, h.Hold(testVolume, target))
	require.NoError(t, mounter.Unmount(target))

	mounter.ResetLog()
	reused, err := h.Reuse(testVolume, testDevice, target, "ext4", []string{"ro"})
	require.NoError(t, err)
	require.False(t, reused)
	requireHeld(t, h, false)
	for _, action := range mounter.GetLog() {
		require.NotEqual(t, mountutil.FakeActionMount, action.Action, "a mount that must fail is not tried")
	}

	require.NoError(t, mounter.Mount(testDevice, target, "ext4", []string{"ro"}))
	require.NoError(t, h.Hold(testVolume, target))
	requireHeld(t, h, false)
}

func TestReuseFallsBackWhenTargetIsNotWritable(t *testing.T) {
	h, mounter, target := newTestHold(t)
	require.NoError(t, h.Hold(testVolume, target))
	require.NoError(t, mounter.Unmount(target))

	// chmod fails on the missing directory, like on a broken filesystem
	require.NoError(t, os.Remove(target))
	reused, err := h.Reuse(testVolume, testDevice, target, "ext4", nil)
	require.NoError(t, err)
	require.False(t, reused)
	requireHeld(t, h, false)
	require.Empty(t, mounter.MountPoints, "the caller mounts on a clean target")
}

func TestSweep(t *testing.T) {
	h, mounter, target := newTestHold(t)
	h.Sweep(time.Hour) // the directory does not exist yet

	require.NoError(t, h.Hold(testVolume, target))
	setAge(t, h, 59*time.Minute)
	h.Sweep(time.Hour)
	requireHeld(t, h, true)

	// a driver restart keeps the age
	h = New(h.dir, mounter)
	setAge(t, h, 61*time.Minute)
	h.Sweep(time.Hour)
	requireHeld(t, h, false)

	// a new hold restarts the period
	require.NoError(t, h.Hold(testVolume, target))
	setAge(t, h, 2*time.Hour)
	require.NoError(t, h.Hold(testVolume, target))
	h.Sweep(time.Hour)
	requireHeld(t, h, true)

	// 0 drains everything
	h.Sweep(0)
	requireHeld(t, h, false)
}

func TestSweepRemovesDirectoriesLeftByAReboot(t *testing.T) {
	h, mounter, target := newTestHold(t)
	require.NoError(t, h.Hold(testVolume, target))
	mounter.MountPoints = nil
	setAge(t, h, 2*time.Hour)

	h.Sweep(time.Hour)
	requireHeld(t, h, false)
}

func TestLockedVolumeIsLeftAlone(t *testing.T) {
	h, _, target := newTestHold(t)
	require.NoError(t, h.Hold(testVolume, target))
	require.True(t, h.Locks.TryAcquire(testVolume))

	h.Sweep(0)
	require.Error(t, h.Release(testVolume), "a deletion must be retried, not go on")
	requireHeld(t, h, true)

	h.Locks.Release(testVolume)
	require.NoError(t, h.Release(testVolume))
	requireHeld(t, h, false)
}

func TestDropNeverRemovesData(t *testing.T) {
	h, mounter, target := newTestHold(t)
	require.NoError(t, h.Hold(testVolume, target))
	file := filepath.Join(h.path(testVolume), "data")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0600))

	mounter.UnmountFunc = func(string) error { return errors.New("busy") }
	require.Error(t, h.Release(testVolume))
	require.FileExists(t, file)

	// even if the mount table wrongly says that it is unmounted
	mounter.MountPoints = nil
	require.Error(t, h.Release(testVolume))
	require.FileExists(t, file)
}
