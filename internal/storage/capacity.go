package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"syscall"
)

var errReserve = errors.New("disk reserve reached")

func IsCapacityError(err error) bool {
	return errors.Is(err, errReserve) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

type diskBudget struct {
	mu                  sync.Mutex
	pending             uint64
	minBytes, minInodes uint64
}

var volume = diskBudget{minBytes: 64 << 20, minInodes: 128}

func PositiveLimit(name string, fallback uint64) (uint64, error) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return fallback, nil
	}
	value, err := strconv.ParseUint(raw, 10, 63)
	if err != nil || value == 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return value, nil
}

// ConfigureDiskReserve runs once, before starting any requests or workers.
func ConfigureDiskReserve() error {
	minBytes, err := PositiveLimit("MIN_FREE_BYTES", 64<<20)
	if err != nil {
		return err
	}
	minInodes, err := PositiveLimit("MIN_FREE_INODES", 128)
	if err != nil {
		return err
	}
	volume.minBytes, volume.minInodes = minBytes, minInodes
	return nil
}

func fitsVolume(stat syscall.Statfs_t, minBytes, minInodes, pending uint64) bool {
	available := stat.Bavail * uint64(stat.Bsize)
	return available >= minBytes && available-minBytes >= pending && (stat.Files == 0 || stat.Ffree >= minInodes)
}

// Count in-flight writes until the filesystem can account for the allocation.
// This also covers unknown-length streams and simultaneous staging copies.
func (b *diskBudget) reserve(file *os.File, n uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var stat syscall.Statfs_t
	if err := syscall.Fstatfs(int(file.Fd()), &stat); err != nil {
		return err
	}
	if !fitsVolume(stat, b.minBytes, b.minInodes, b.pending+n) {
		return errReserve
	}
	b.pending += n
	return nil
}

type budgetWriter struct{ file *os.File }

func BudgetWriter(file *os.File) io.Writer { return budgetWriter{file} }

func (w budgetWriter) Write(p []byte) (int, error) {
	n := uint64(len(p))
	if err := volume.reserve(w.file, n); err != nil {
		return 0, err
	}
	count, err := w.file.Write(p)
	volume.mu.Lock()
	volume.pending -= n
	volume.mu.Unlock()
	return count, err
}

type DiskCapacity struct {
	AvailableBytes      uint64
	AvailableInodes     int64
	MinBytes, MinInodes uint64
}

// Both roots live on one data volume. Require enough headroom on each
// even if an operator provisioned separate mounts.
func CheckDiskCapacity(required uint64) (DiskCapacity, error) {
	result := DiskCapacity{AvailableBytes: ^uint64(0), AvailableInodes: -1, MinBytes: volume.minBytes, MinInodes: volume.minInodes}
	for _, root := range []string{ObjectsRoot, UploadsRoot} {
		var stat syscall.Statfs_t
		if err := syscall.Statfs(root, &stat); err != nil {
			return DiskCapacity{}, err
		}
		result.AvailableBytes = min(result.AvailableBytes, stat.Bavail*uint64(stat.Bsize))
		if stat.Files != 0 && (result.AvailableInodes < 0 || stat.Ffree < uint64(result.AvailableInodes)) {
			result.AvailableInodes = int64(stat.Ffree)
		}
	}
	if result.AvailableBytes < result.MinBytes || result.AvailableBytes-result.MinBytes < required || result.AvailableInodes >= 0 && uint64(result.AvailableInodes) < result.MinInodes {
		return result, errReserve
	}
	return result, nil
}

// Verify directory access, file creation and actual I/O. A read-only mount
// can have plenty of free space and still reject every incoming upload.
func ProbeVolume(root string) error {
	file, err := os.CreateTemp(root, ".ready-*")
	if err != nil {
		return err
	}
	return probeAndClose(file)
}

func probeAndClose(file *os.File) error {
	if err := os.Remove(file.Name()); err != nil {
		return errors.Join(err, file.Close())
	}
	_, err := file.Write([]byte{0})
	return errors.Join(err, file.Close())
}
