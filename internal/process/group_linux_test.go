//go:build linux

package process

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestProcessGroupAliveESRCHSkipsProcScan(t *testing.T) {
	t.Parallel()

	procScanned := false
	pfs := linuxProcFS{
		killGroup: func(pgid int) error {
			if pgid != 4242 {
				t.Fatalf("killGroup pgid = %d, want 4242", pgid)
			}
			return syscall.ESRCH
		},
		listProcPIDs: func() ([]int, error) {
			procScanned = true
			return nil, errors.New("unexpected /proc scan")
		},
	}

	alive, err := processGroupAliveWithFS(4242, pfs)
	if err != nil || alive {
		t.Fatalf("processGroupAliveWithFS = (%v, %v), want (false, nil)", alive, err)
	}
	if procScanned {
		t.Fatal("ESRCH fast path unexpectedly scanned /proc")
	}
}

func TestProcessGroupAliveSkipsForeignUIDPermissionErrors(t *testing.T) {
	t.Parallel()

	const targetPGID = 200
	base := linuxProcFS{
		killGroup: func(int) error { return nil },
		geteuid:   func() int { return 1000 },
		procUID: func(pid int) (uint32, error) {
			switch pid {
			case 1, 2:
				return 0, nil
			default:
				return 1000, nil
			}
		},
	}

	t.Run("zombie only with foreign EPERM returns not alive", func(t *testing.T) {
		pfs := base
		pfs.listProcPIDs = func() ([]int, error) { return []int{1, 2, 200}, nil }
		pfs.readProcStatRaw = func(pid int) ([]byte, error) {
			switch pid {
			case 1:
				return nil, &os.PathError{Op: "open", Path: "/proc/1/stat", Err: syscall.EPERM}
			case 2:
				return nil, &os.PathError{Op: "open", Path: "/proc/2/stat", Err: syscall.EACCES}
			case 200:
				return []byte("200 (worker) Z 100 200 200 0 -1\n"), nil
			default:
				return nil, os.ErrNotExist
			}
		}

		alive, err := processGroupAliveWithFS(targetPGID, pfs)
		if err != nil || alive {
			t.Fatalf("processGroupAliveWithFS = (%v, %v), want (false, nil)", alive, err)
		}
	})

	t.Run("live member with foreign EPERM returns alive", func(t *testing.T) {
		pfs := base
		pfs.listProcPIDs = func() ([]int, error) { return []int{1, 201}, nil }
		pfs.readProcStatRaw = func(pid int) ([]byte, error) {
			switch pid {
			case 1:
				return nil, &os.PathError{Op: "open", Path: "/proc/1/stat", Err: syscall.EPERM}
			case 201:
				return []byte("201 (worker) S 100 200 200 0 -1\n"), nil
			default:
				return nil, os.ErrNotExist
			}
		}

		alive, err := processGroupAliveWithFS(targetPGID, pfs)
		if err != nil || !alive {
			t.Fatalf("processGroupAliveWithFS = (%v, %v), want (true, nil)", alive, err)
		}
	})
}

func TestProcessGroupAliveErrorsOnSameUIDPermissionError(t *testing.T) {
	t.Parallel()

	pfs := linuxProcFS{
		killGroup:    func(int) error { return nil },
		listProcPIDs: func() ([]int, error) { return []int{300}, nil },
		geteuid:      func() int { return 1000 },
		procUID:      func(int) (uint32, error) { return 1000, nil },
		readProcStatRaw: func(int) ([]byte, error) {
			return nil, &os.PathError{Op: "open", Path: "/proc/300/stat", Err: syscall.EPERM}
		},
	}

	alive, err := processGroupAliveWithFS(300, pfs)
	if err == nil || alive {
		t.Fatalf("processGroupAliveWithFS = (%v, %v), want (false, non-nil error)", alive, err)
	}
	if !isPermissionError(err) {
		t.Fatalf("error = %v, want permission error", err)
	}
}
