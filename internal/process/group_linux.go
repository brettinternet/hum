//go:build linux

package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type linuxProcFS struct {
	killGroup        func(pgid int) error
	listProcPIDs     func() ([]int, error)
	readProcStatRaw  func(pid int) ([]byte, error)
	readProcStat     func(pid int) (procStat, error)
	procUID          func(pid int) (uint32, error)
	geteuid          func() int
	readNetNS        func(pid int) (string, error)
	readSocketInodes func(ctx context.Context, pid int) (map[string]struct{}, []string, bool)
	readTCPTable     func(pid int, table string) ([]byte, error)
}

func defaultLinuxProcFS() linuxProcFS {
	return linuxProcFS{
		killGroup:       func(pgid int) error { return syscall.Kill(-pgid, 0) },
		listProcPIDs:    defaultListProcPIDs,
		readProcStatRaw: func(pid int) ([]byte, error) { return os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")) },
		readProcStat:    readProcStat,
		procUID:         defaultProcUID,
		geteuid:         os.Geteuid,
		readNetNS: func(pid int) (string, error) {
			return os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "ns", "net"))
		},
		readSocketInodes: linuxSocketInodes,
		readTCPTable: func(pid int, table string) ([]byte, error) {
			return readProcTCPTable(filepath.Join("/proc", strconv.Itoa(pid), "net", table))
		},
	}
}

func defaultListProcPIDs() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(entries))
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func defaultProcUID(pid int) (uint32, error) {
	info, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid)))
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("procfs stat metadata unavailable")
	}
	return stat.Uid, nil
}

func isPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}

func (pfs linuxProcFS) isForeignProcPID(pid int) (foreign bool, gone bool) {
	if pfs.procUID == nil || pfs.geteuid == nil {
		return false, false
	}
	uid, err := pfs.procUID(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, true
		}
		return false, false
	}
	euid := pfs.geteuid()
	if euid < 0 {
		return false, false
	}
	return uid != uint32(euid), false
}

func processGroupAlive(pgid int) (bool, error) {
	return processGroupAliveWithFS(pgid, defaultLinuxProcFS())
}

func processGroupAliveWithFS(pgid int, pfs linuxProcFS) (bool, error) {
	if pgid <= 0 {
		return false, nil
	}
	if err := pfs.killGroup(pgid); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		if !isPermissionError(err) {
			return false, fmt.Errorf("signal process group %d: %w", pgid, err)
		}
	}
	pids, err := pfs.listProcPIDs()
	if err != nil {
		return false, fmt.Errorf("read procfs: %w", err)
	}
	for _, pid := range pids {
		data, err := pfs.readProcStatRaw(pid)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if isPermissionError(err) {
				foreign, gone := pfs.isForeignProcPID(pid)
				if gone || foreign {
					continue
				}
			}
			return false, fmt.Errorf("read procfs stat for pid %d: %w", pid, err)
		}
		closeParen := strings.LastIndexByte(string(data), ')')
		if closeParen < 0 || closeParen+1 >= len(data) {
			continue
		}
		fields := strings.Fields(string(data[closeParen+1:]))
		if len(fields) < 3 {
			continue
		}
		memberPGID, err := strconv.Atoi(fields[2])
		if err == nil && memberPGID == pgid && fields[0] != "Z" && fields[0] != "X" {
			return true, nil
		}
	}

	return false, nil
}
