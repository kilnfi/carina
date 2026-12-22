// Package mounthold keeps the filesystem of a stopped pod mounted for a while, so that
// stopping the pod does not wait for the page cache to be freed and its replacement reuses it.
//
// A held volume is a bind mount at <dir>/<volumeID>/mnt. The modification time of
// <dir>/<volumeID> is the start of the hold, so it survives a driver restart.
package mounthold

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	mountutil "k8s.io/mount-utils"

	"github.com/carina-io/carina/utils/log"
	"github.com/carina-io/carina/utils/mutx"
)

// DefaultDir must be on a volume with Bidirectional propagation, and outside the CSI socket
// directory: the sidecars mount that one privately and would keep their own copy of the mounts.
const DefaultDir = "/var/lib/kubelet/plugins/carina-mount-hold"

// MountHold manages the held mounts of a node.
type MountHold struct {
	// Locks holds the per-volume locks. Hold, Reuse, DropBroken and Drop expect the caller
	// to own the lock of the volume, Release and Sweep take it.
	Locks   *mutx.GlobalLocks
	dir     string
	mounter mountutil.Interface
}

// New returns a MountHold that keeps its mounts under dir.
func New(dir string, mounter mountutil.Interface) *MountHold {
	return &MountHold{Locks: mutx.NewGlobalLocks(), dir: dir, mounter: mounter}
}

func (h *MountHold) path(volumeID string) string {
	return filepath.Join(h.dir, volumeID, "mnt")
}

// isHeld reads the mount table only: a stat fails when the held filesystem is broken.
func (h *MountHold) isHeld(volumeID string) (bool, error) {
	mounts, err := h.mounter.List()
	return slices.ContainsFunc(mounts, func(m mountutil.MountPoint) bool {
		return m.Path == h.path(volumeID)
	}), err
}

func (h *MountHold) isReadOnly(target string) (bool, error) {
	mounts, err := h.mounter.List()
	return slices.ContainsFunc(mounts, func(m mountutil.MountPoint) bool {
		return m.Path == target && slices.Contains(m.Opts, "ro")
	}), err
}

// Hold keeps the filesystem mounted on target alive after target is unmounted.
// It does nothing for a read-only mount, which Reuse could not use.
func (h *MountHold) Hold(volumeID, target string) error {
	path := h.path(volumeID)
	readOnly, err := h.isReadOnly(target)
	if err != nil {
		return err
	}
	if readOnly {
		log.Infof("volume %s is mounted read-only, its mount is not held", volumeID)
		return nil
	}
	held, err := h.isHeld(volumeID)
	if err != nil {
		return err
	}
	if !held {
		if err := os.MkdirAll(path, 0750); err != nil {
			return err
		}
		if err := h.mounter.Mount(target, path, "", []string{"bind"}); err != nil {
			return err
		}
	}
	now := time.Now()
	return os.Chtimes(filepath.Dir(path), now, now)
}

// Reuse mounts device on target if its filesystem is held. It returns false when the caller
// has to do a normal mount, in which case the volume is not held anymore.
func (h *MountHold) Reuse(volumeID, device, target, fsType string, options []string) (bool, error) {
	held, err := h.isHeld(volumeID)
	if err != nil || !held {
		return false, err
	}

	// The kernel refuses to mount a filesystem read-only while it is held read-write
	if slices.Contains(options, "ro") {
		log.Infof("volume %s is now read-only, dropping its held mount", volumeID)
		return false, h.Drop(volumeID)
	}

	// Not FormatAndMount: fsck must not run on a live filesystem.
	err = h.mounter.Mount(device, target, fsType, options)
	if err == nil {
		// This write also detects a filesystem that is read-only or was shut down after an error.
		if err = os.Chmod(target, 0777|os.ModeSetgid); err == nil {
			return true, nil
		}
		if umountErr := h.mounter.Unmount(target); umountErr != nil {
			return false, errors.Join(err, umountErr)
		}
	}
	log.Warnf("held mount of volume %s not reused, doing a normal mount instead: %v", volumeID, err)
	return false, h.Drop(volumeID)
}

// DropBroken drops the hold if its filesystem does not answer anymore.
func (h *MountHold) DropBroken(volumeID string) error {
	held, err := h.isHeld(volumeID)
	if err != nil || !held {
		return err
	}
	if _, err := os.Stat(h.path(volumeID)); err != nil {
		log.Warnf("held mount of volume %s is broken: %v", volumeID, err)
		return h.Drop(volumeID)
	}
	return nil
}

// Drop ends the hold. This is slow if nothing else has the filesystem mounted.
func (h *MountHold) Drop(volumeID string) error {
	path := h.path(volumeID)
	held, err := h.isHeld(volumeID)
	if err != nil {
		return err
	}
	if held {
		if err := h.mounter.Unmount(path); err != nil {
			return err
		}
	}
	// Never RemoveAll: it would erase the volume if it were still mounted.
	for _, dir := range []string{path, filepath.Dir(path)} {
		if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Release drops the hold of a volume that is about to be deleted.
func (h *MountHold) Release(volumeID string) error {
	if !h.Locks.TryAcquire(volumeID) {
		return fmt.Errorf("an operation with the given volume %s already exists", volumeID)
	}
	defer h.Locks.Release(volumeID)
	return h.Drop(volumeID)
}

// Sweep drops the holds that are at least maxAge old.
func (h *MountHold) Sweep(maxAge time.Duration) {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Errorf("list held mounts failed: %v", err)
		}
		return
	}
	for _, entry := range entries {
		h.sweepVolume(entry.Name(), maxAge)
	}
}

func (h *MountHold) sweepVolume(volumeID string, maxAge time.Duration) {
	if !h.Locks.TryAcquire(volumeID) {
		return
	}
	defer h.Locks.Release(volumeID)

	info, err := os.Stat(filepath.Join(h.dir, volumeID))
	if err != nil || time.Since(info.ModTime()) < maxAge {
		return
	}
	log.Infof("drop held mount of volume %s", volumeID)
	if err := h.Drop(volumeID); err != nil {
		log.Errorf("drop held mount of volume %s failed: %v", volumeID, err)
	}
}
