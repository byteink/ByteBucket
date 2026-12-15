package storage

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestVolumeBoundaries(t *testing.T) {
	fixture := syscall.Statfs_t{Bsize: 4096, Bavail: 2, Files: 100, Ffree: 2}
	if !fitsVolume(fixture, 4096, 1, 4096) || fitsVolume(fixture, 4096, 1, 4097) || fitsVolume(fixture, 1, 3, 0) {
		t.Fatal("reserve boundaries")
	}
	fixture.Files = 0
	if !fitsVolume(fixture, 1, 3, 0) {
		t.Fatal("inode-free filesystem refused")
	}
	if IsCapacityError(errors.New("no")) || !IsCapacityError(syscall.ENOSPC) || !IsCapacityError(syscall.EDQUOT) {
		t.Fatal("unexpected syscall classification")
	}
}

func TestConcurrentDiskReservation(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}

	var b diskBudget
	if err := b.reserve(file, 1); err != nil {
		t.Fatal(err)
	}
	b.pending = 1 << 62
	if !IsCapacityError(b.reserve(file, 1)) {
		t.Fatal("overcommitted outstanding write")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(b.reserve(file, 1), syscall.EBADF) {
		t.Fatal("closed descriptor did not fail")
	}
}

func TestCapacityWriterAndProbe(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "write")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := BudgetWriter(f).Write([]byte{0}); n != 1 || err != nil {
		t.Fatalf("unexpected write %d %v", n, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := BudgetWriter(f).Write([]byte{1}); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("invalid descriptor %v", err)
	}
	if err := ProbeVolume(f.Name()); err == nil {
		t.Fatal("expected invalid directory error")
	}
	if err := ProbeVolume(dir); err != nil {
		t.Fatal(err)
	}
}

func TestVolumeReserveConfiguration(t *testing.T) {
	origObj, origUp := ObjectsRoot, UploadsRoot
	ObjectsRoot, UploadsRoot = t.TempDir(), t.TempDir()
	t.Cleanup(func() {
		ObjectsRoot, UploadsRoot = origObj, origUp
		if err := ConfigureDiskReserve(); err != nil {
			t.Fatal(err)
		}
	})
	for _, key := range []string{"MIN_FREE_BYTES", "MIN_FREE_INODES"} {
		t.Run(key, func(t *testing.T) {
			checkReserveSetting(t, key)
		})
	}
	t.Setenv("MIN_FREE_BYTES", "1")
	t.Setenv("MIN_FREE_INODES", "1")
	if err := ConfigureDiskReserve(); err != nil {
		t.Fatal(err)
	}
	if stats, err := CheckDiskCapacity(1); err != nil || stats.MinBytes != 1 || stats.MinInodes != 1 {
		t.Fatalf("unexpected capacity %+v %v", stats, err)
	}
	ObjectsRoot = ObjectsRoot + "/missing"
	if _, err := CheckDiskCapacity(1); !os.IsNotExist(err) {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestVolumeProbeFailsClosed(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "probe")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.Name()); err != nil {
		t.Fatal(err)
	}
	if err := probeAndClose(f); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing probe failure, got %v", err)
	}
	if _, err := f.Write([]byte{0}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("probe not closed: %v", err)
	}
}

func checkReserveSetting(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "abc")
	if ConfigureDiskReserve() == nil {
		t.Fatal("bad threshold accepted")
	}
	t.Setenv(key, "9223372036854775807")
	if err := ConfigureDiskReserve(); err != nil {
		t.Fatal(err)
	}
	stats, err := CheckDiskCapacity(1)
	if key == "MIN_FREE_INODES" && stats.AvailableInodes < 0 {
		return
	}
	if !IsCapacityError(err) {
		t.Fatalf("disk threshold ignored %+v %v", stats, err)
	}
}
