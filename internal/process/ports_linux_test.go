//go:build linux

package process

import (
	"context"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestPortsProcTableParser(t *testing.T) {
	tcp := []byte("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 12345\n" +
		"   1: 0100007F:1F91 00000000:0000 01 00000000:00000000 00:00000000 00000000 1000 0 12346\n")
	rows, err := parseProcTCPTable(tcp, "tcp")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows["12345"] != (procListener{address: "127.0.0.1", port: 8080}) {
		t.Fatalf("parsed IPv4 listeners = %#v", rows)
	}

	tcp6 := []byte("sl local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n" +
		"0: 00000000000000000000000001000000:1F91 00000000000000000000000000000000:0000 0A 0 0 00:0 0 0 12347\n")
	rows, err = parseProcTCPTable(tcp6, "tcp6")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows["12347"] != (procListener{address: "::1", port: 8081}) {
		t.Fatalf("parsed IPv6 listeners = %#v", rows)
	}
}

func TestPortsSharedSocketAggregationKeepsEveryPID(t *testing.T) {
	builder := make(portBuilder)
	builder.add("net:[1]:42", "0.0.0.0", 5000, 27)
	builder.add("net:[1]:42", "0.0.0.0", 5000, 13)
	listeners := builder.listeners()
	if len(listeners) != 1 || listeners[0].Transport != "tcp" || !reflect.DeepEqual(listeners[0].PIDs, []int{13, 27}) {
		t.Fatalf("aggregated listeners = %#v, want one shared socket with sorted holders", listeners)
	}
	builder.add("net:[1]:43", "0.0.0.0", 5000, 41)
	if listeners = builder.listeners(); len(listeners) != 2 {
		t.Fatalf("distinct sockets on same endpoint collapsed: %#v", listeners)
	}
}

func TestInspectGroupPortsSkipsForeignUIDPermissionErrors(t *testing.T) {
	t.Parallel()

	tcpTable := []byte("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 12345\n")

	pfs := linuxProcFS{
		listProcPIDs: func() ([]int, error) { return []int{1, 2, 100}, nil },
		geteuid:      func() int { return 1000 },
		procUID: func(pid int) (uint32, error) {
			switch pid {
			case 1, 2:
				return 0, nil
			default:
				return 1000, nil
			}
		},
		readProcStat: func(pid int) (procStat, error) {
			switch pid {
			case 1:
				return procStat{}, &os.PathError{Op: "open", Path: "/proc/1/stat", Err: syscall.EPERM}
			case 2:
				return procStat{}, &os.PathError{Op: "open", Path: "/proc/2/stat", Err: syscall.EACCES}
			case 100:
				return procStat{state: "S", pgid: 100, identity: "procfs:boot:100"}, nil
			default:
				return procStat{}, os.ErrNotExist
			}
		},
		readNetNS: func(pid int) (string, error) {
			if pid == 100 {
				return "net:[1]", nil
			}
			return "", os.ErrNotExist
		},
		readSocketInodes: func(_ context.Context, pid int) (map[string]struct{}, []string, bool) {
			if pid == 100 {
				return map[string]struct{}{"12345": {}}, nil, false
			}
			return nil, nil, false
		},
		readTCPTable: func(_ int, table string) ([]byte, error) {
			if table == "tcp" {
				return tcpTable, nil
			}
			return nil, os.ErrNotExist
		},
	}

	for _, cached := range []bool{false, true} {
		name := "uncached"
		ctx := context.Background()
		if cached {
			name = "cached"
			ctx = WithPortLookupCache(ctx)
		}
		t.Run(name, func(t *testing.T) {
			got := inspectGroupPortsWithFS(ctx, 100, 100, "procfs:boot:100", pfs)
			want := PortsResult{
				State: PortsAvailable,
				Listeners: []Port{
					{Transport: "tcp", Address: "127.0.0.1", Port: 8080, PIDs: []int{100}},
				},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("inspectGroupPortsWithFS = %#v, want %#v", got, want)
			}
		})
	}
}

func TestInspectGroupPortsSameUIDPermissionErrorReportsDeniedOrPartial(t *testing.T) {
	t.Parallel()

	tcpTable := []byte("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 12345\n")

	t.Run("denied when current-user member is unreadable and no listeners found", func(t *testing.T) {
		pfs := linuxProcFS{
			listProcPIDs: func() ([]int, error) { return []int{100}, nil },
			geteuid:      func() int { return 1000 },
			procUID:      func(int) (uint32, error) { return 1000, nil },
			readProcStat: func(pid int) (procStat, error) {
				if pid == 100 {
					return procStat{}, &os.PathError{Op: "open", Path: "/proc/100/stat", Err: syscall.EPERM}
				}
				return procStat{}, os.ErrNotExist
			},
		}
		got := inspectGroupPortsWithFS(context.Background(), 100, 100, "procfs:boot:100", pfs)
		if got.State != PortsDenied || len(got.Listeners) != 0 || got.Diagnostic == "" {
			t.Fatalf("inspectGroupPortsWithFS = %#v, want denied with diagnostic", got)
		}
	})

	t.Run("partial when one member listens and another current-user member is unreadable", func(t *testing.T) {
		pfs := linuxProcFS{
			listProcPIDs: func() ([]int, error) { return []int{100, 101}, nil },
			geteuid:      func() int { return 1000 },
			procUID:      func(int) (uint32, error) { return 1000, nil },
			readProcStat: func(pid int) (procStat, error) {
				switch pid {
				case 100:
					return procStat{state: "S", pgid: 100, identity: "procfs:boot:100"}, nil
				case 101:
					return procStat{state: "S", pgid: 100, identity: "procfs:boot:101"}, nil
				default:
					return procStat{}, os.ErrNotExist
				}
			},
			readNetNS: func(pid int) (string, error) {
				switch pid {
				case 100:
					return "net:[1]", nil
				case 101:
					return "", &os.PathError{Op: "readlink", Path: "/proc/101/ns/net", Err: syscall.EPERM}
				default:
					return "", os.ErrNotExist
				}
			},
			readSocketInodes: func(_ context.Context, pid int) (map[string]struct{}, []string, bool) {
				if pid == 100 {
					return map[string]struct{}{"12345": {}}, nil, false
				}
				return nil, nil, false
			},
			readTCPTable: func(_ int, table string) ([]byte, error) {
				if table == "tcp" {
					return tcpTable, nil
				}
				return nil, os.ErrNotExist
			},
		}
		got := inspectGroupPortsWithFS(context.Background(), 100, 100, "procfs:boot:100", pfs)
		if got.State != PortsPartial || len(got.Listeners) != 1 || got.Listeners[0].Port != 8080 || got.Diagnostic == "" {
			t.Fatalf("inspectGroupPortsWithFS = %#v, want partial with listener on 8080 and diagnostic", got)
		}
	})
}

func TestInspectGroupPortsLookupCacheDeduplicatesProcScans(t *testing.T) {
	t.Parallel()

	tcpTable := []byte("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 12345\n" +
		"   1: 0100007F:1F91 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 12346\n")

	var procDirReads, tcpTableReads atomic.Int32
	pfs := linuxProcFS{
		listProcPIDs: func() ([]int, error) {
			procDirReads.Add(1)
			return []int{100, 200, 300}, nil
		},
		geteuid: func() int { return 1000 },
		procUID: func(int) (uint32, error) { return 1000, nil },
		readProcStat: func(pid int) (procStat, error) {
			switch pid {
			case 100:
				return procStat{state: "S", pgid: 100, identity: "procfs:boot:100"}, nil
			case 200:
				return procStat{state: "S", pgid: 200, identity: "procfs:boot:200"}, nil
			case 300:
				return procStat{state: "S", pgid: 300, identity: "procfs:boot:300"}, nil
			default:
				return procStat{}, os.ErrNotExist
			}
		},
		readNetNS: func(int) (string, error) { return "net:[1]", nil },
		readSocketInodes: func(_ context.Context, pid int) (map[string]struct{}, []string, bool) {
			switch pid {
			case 100:
				return map[string]struct{}{"12345": {}}, nil, false
			case 200:
				return map[string]struct{}{"12346": {}}, nil, false
			default:
				return nil, nil, false
			}
		},
		readTCPTable: func(_ int, table string) ([]byte, error) {
			tcpTableReads.Add(1)
			if table == "tcp" {
				return tcpTable, nil
			}
			return nil, os.ErrNotExist
		},
	}

	ctx := WithPortLookupCache(context.Background())
	results := make([]PortsResult, 3)
	var wg sync.WaitGroup
	groups := []struct {
		pgid int
		id   string
	}{
		{100, "procfs:boot:100"},
		{200, "procfs:boot:200"},
		{300, "procfs:boot:300"},
	}
	for i, group := range groups {
		wg.Add(1)
		go func(index, pgid int, identity string) {
			defer wg.Done()
			results[index] = inspectGroupPortsWithFS(ctx, pgid, pgid, identity, pfs)
		}(i, group.pgid, group.id)
	}
	wg.Wait()

	if procDirReads.Load() != 1 {
		t.Fatalf("/proc ReadDir calls = %d, want 1", procDirReads.Load())
	}
	// One read each for tcp and tcp6 across all 3 groups in the shared netns.
	if tcpTableReads.Load() != 2 {
		t.Fatalf("TCP table reads = %d, want 2 (tcp + tcp6 once)", tcpTableReads.Load())
	}
	if results[0].State != PortsAvailable || len(results[0].Listeners) != 1 || results[0].Listeners[0].Port != 8080 {
		t.Fatalf("group 100 result = %#v, want port 8080", results[0])
	}
	if results[1].State != PortsAvailable || len(results[1].Listeners) != 1 || results[1].Listeners[0].Port != 8081 {
		t.Fatalf("group 200 result = %#v, want port 8081", results[1])
	}
	if results[2].State != PortsAvailable || len(results[2].Listeners) != 0 {
		t.Fatalf("group 300 result = %#v, want available with 0 listeners", results[2])
	}
}
