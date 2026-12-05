//go:build linux

package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

type linuxMember struct {
	pid      int
	identity string
	netns    string
}

type linuxProcScan struct {
	byPGID      map[int]map[int]procStat
	diagnostics []string
	denied      bool
}

type cachedListenTable struct {
	rows        map[string]procListener
	diagnostics []string
	denied      bool
}

type linuxLookupCache struct {
	mu           sync.Mutex
	scan         *linuxProcScan
	scanning     chan struct{}
	tables       map[string]cachedListenTable
	tableLoading map[string]chan struct{}
}

func newLinuxLookupCache() *linuxLookupCache {
	return &linuxLookupCache{
		tables:       make(map[string]cachedListenTable),
		tableLoading: make(map[string]chan struct{}),
	}
}

func (c *linuxLookupCache) procSnapshot(ctx context.Context, pfs linuxProcFS) (*linuxProcScan, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.scan != nil {
			scan := c.scan
			c.mu.Unlock()
			return scan, nil
		}
		if c.scanning != nil {
			wait := c.scanning
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		c.scanning = done
		c.mu.Unlock()

		scan, err := scanProcMembers(ctx, pfs)

		c.mu.Lock()
		if err == nil && ctx.Err() == nil {
			c.scan = scan
		}
		c.scanning = nil
		close(done)
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return scan, nil
	}
}

func (c *linuxLookupCache) listenRows(ctx context.Context, netns string, pid int, pfs linuxProcFS) (map[string]procListener, bool, []string, bool) {
	for {
		if ctx.Err() != nil {
			return nil, false, nil, false
		}
		c.mu.Lock()
		if entry, ok := c.tables[netns]; ok {
			c.mu.Unlock()
			return entry.rows, true, entry.diagnostics, entry.denied
		}
		if wait, ok := c.tableLoading[netns]; ok {
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, false, nil, false
			}
		}
		done := make(chan struct{})
		c.tableLoading[netns] = done
		c.mu.Unlock()

		rows, read, diagnostics, denied := linuxListenRows(pid, pfs)

		c.mu.Lock()
		if read {
			c.tables[netns] = cachedListenTable{
				rows:        rows,
				diagnostics: diagnostics,
				denied:      denied,
			}
		}
		delete(c.tableLoading, netns)
		close(done)
		c.mu.Unlock()
		return rows, read, diagnostics, denied
	}
}

func inspectGroupPorts(ctx context.Context, pgid, leaderPID int, leaderIdentity string) PortsResult {
	return inspectGroupPortsWithFS(ctx, pgid, leaderPID, leaderIdentity, defaultLinuxProcFS())
}

func inspectGroupPortsWithFS(ctx context.Context, pgid, leaderPID int, leaderIdentity string, pfs linuxProcFS) PortsResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if pgid <= 0 || leaderPID <= 0 || leaderIdentity == "" {
		return emptyPorts(PortsUnavailable, "launch identity is unavailable")
	}
	cache, _ := portLookupCacheFromContext(ctx, func() any {
		return newLinuxLookupCache()
	}).(*linuxLookupCache)

	var (
		members     map[int]linuxMember
		diagnostics []string
		denied      bool
		err         error
	)
	if cache != nil {
		var scan *linuxProcScan
		scan, err = cache.procSnapshot(ctx, pfs)
		if err != nil {
			if isPermissionError(err) {
				return emptyPorts(PortsDenied, err.Error())
			}
			return emptyPorts(PortsUnavailable, err.Error())
		}
		members, diagnostics, denied = linuxGroupMembersFromScan(ctx, pfs, scan, pgid)
	} else {
		members, diagnostics, denied, err = linuxGroupMembers(ctx, pfs, pgid)
		if err != nil {
			if denied {
				return emptyPorts(PortsDenied, err.Error())
			}
			return emptyPorts(PortsUnavailable, err.Error())
		}
	}
	if member, ok := members[leaderPID]; ok && member.identity != leaderIdentity {
		return emptyPorts(PortsUnavailable, "launch identity changed during listener inspection")
	}
	if len(members) == 0 {
		state, diagnostic := finishPortInspection(ctx, nil, diagnostics, denied)
		return emptyPorts(state, diagnostic)
	}
	builder := make(portBuilder)
	// TCP tables are per network namespace; read them once per namespace
	// rather than once per member.
	tables := make(map[string]map[string]procListener)
	for _, member := range members {
		if ctx.Err() != nil {
			break
		}
		inodes, fdDiagnostics, fdDenied := pfs.readSocketInodes(ctx, member.pid)
		diagnostics = append(diagnostics, fdDiagnostics...)
		denied = denied || fdDenied
		if len(inodes) == 0 {
			continue
		}
		rows, cached := tables[member.netns]
		if !cached {
			var read, tableDenied bool
			var tableDiagnostics []string
			if cache != nil {
				rows, read, tableDiagnostics, tableDenied = cache.listenRows(ctx, member.netns, member.pid, pfs)
			} else {
				rows, read, tableDiagnostics, tableDenied = linuxListenRows(member.pid, pfs)
			}
			diagnostics = append(diagnostics, tableDiagnostics...)
			denied = denied || tableDenied
			if read {
				tables[member.netns] = rows
			}
		}
		for inode := range inodes {
			if listener, ok := rows[inode]; ok {
				builder.add(member.netns+":"+inode, listener.address, listener.port, member.pid)
			}
		}
	}
	listeners := builder.listeners()
	valid := make(map[int]struct{}, len(members))
	for pid, member := range members {
		current, verifyErr := pfs.readProcStat(pid)
		if verifyErr != nil || !linuxLiveMember(current, pgid) || current.identity != member.identity {
			if verifyErr != nil && !errors.Is(verifyErr, os.ErrNotExist) {
				diagnostics = append(diagnostics, fmt.Sprintf("pid %d membership recheck: %v", pid, verifyErr))
				denied = denied || isPermissionError(verifyErr)
			}
			continue
		}
		valid[pid] = struct{}{}
	}
	for index := range listeners {
		pids := listeners[index].PIDs[:0]
		for _, pid := range listeners[index].PIDs {
			if _, ok := valid[pid]; ok {
				pids = append(pids, pid)
			}
		}
		listeners[index].PIDs = pids
	}
	listeners = compactPorts(listeners)
	state, diagnostic := finishPortInspection(ctx, listeners, diagnostics, denied)
	return PortsResult{State: state, Listeners: listeners, Diagnostic: diagnostic}
}

func linuxLiveMember(stat procStat, pgid int) bool {
	return stat.pgid == pgid && stat.state != "Z" && stat.state != "X"
}

// linuxSocketInodes returns the socket inodes held by pid's descriptors.
func linuxSocketInodes(ctx context.Context, pid int) (map[string]struct{}, []string, bool) {
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	fds, err := os.ReadDir(fdDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, false
		}
		return nil, []string{fmt.Sprintf("pid %d file descriptors: %v", pid, err)}, isPermissionError(err)
	}
	inodes := make(map[string]struct{})
	var diagnostics []string
	denied := false
	for _, fd := range fds {
		if ctx.Err() != nil {
			break
		}
		target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				diagnostics = append(diagnostics, fmt.Sprintf("pid %d file descriptor: %v", pid, err))
				denied = denied || isPermissionError(err)
			}
			continue
		}
		if inode, ok := strings.CutPrefix(target, "socket:["); ok && strings.HasSuffix(inode, "]") {
			inodes[strings.TrimSuffix(inode, "]")] = struct{}{}
		}
	}
	return inodes, diagnostics, denied
}

// linuxListenRows reads LISTEN rows from pid's network namespace. read reports
// whether at least one table was observed, so a member that exits mid-read does
// not hide the namespace's listeners from other members.
func linuxListenRows(pid int, pfs linuxProcFS) (map[string]procListener, bool, []string, bool) {
	rows := make(map[string]procListener)
	read := false
	var diagnostics []string
	denied := false
	for _, table := range []string{"tcp", "tcp6"} {
		data, err := pfs.readTCPTable(pid, table)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				diagnostics = append(diagnostics, fmt.Sprintf("pid %d %s table: %v", pid, table, err))
				denied = denied || isPermissionError(err)
			}
			continue
		}
		read = true
		parsed, err := parseProcTCPTable(data, table)
		if err != nil {
			diagnostics = append(diagnostics, fmt.Sprintf("pid %d %s table: %v", pid, table, err))
		}
		for inode, listener := range parsed {
			rows[inode] = listener
		}
	}
	return rows, read, diagnostics, denied
}

func scanProcMembers(ctx context.Context, pfs linuxProcFS) (*linuxProcScan, error) {
	pids, err := pfs.listProcPIDs()
	if err != nil {
		return nil, fmt.Errorf("read procfs: %w", err)
	}
	scan := &linuxProcScan{
		byPGID: make(map[int]map[int]procStat),
	}
	for _, pid := range pids {
		if ctx.Err() != nil {
			return scan, nil
		}
		stat, readErr := pfs.readProcStat(pid)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			if isPermissionError(readErr) {
				foreign, gone := pfs.isForeignProcPID(pid)
				if gone || foreign {
					continue
				}
			}
			scan.diagnostics = append(scan.diagnostics, fmt.Sprintf("pid %d process identity: %v", pid, readErr))
			scan.denied = scan.denied || isPermissionError(readErr)
			continue
		}
		if stat.pgid <= 0 || stat.state == "Z" || stat.state == "X" {
			continue
		}
		group := scan.byPGID[stat.pgid]
		if group == nil {
			group = make(map[int]procStat)
			scan.byPGID[stat.pgid] = group
		}
		group[pid] = stat
	}
	return scan, nil
}

func linuxGroupMembersFromScan(ctx context.Context, pfs linuxProcFS, scan *linuxProcScan, pgid int) (map[int]linuxMember, []string, bool) {
	members := make(map[int]linuxMember)
	diagnostics := append([]string(nil), scan.diagnostics...)
	denied := scan.denied
	for pid, stat := range scan.byPGID[pgid] {
		if ctx.Err() != nil {
			return members, diagnostics, denied
		}
		namespace, nsErr := pfs.readNetNS(pid)
		if nsErr != nil {
			if !errors.Is(nsErr, os.ErrNotExist) {
				diagnostics = append(diagnostics, fmt.Sprintf("pid %d network namespace: %v", pid, nsErr))
				denied = denied || isPermissionError(nsErr)
			}
			continue
		}
		members[pid] = linuxMember{pid: pid, identity: stat.identity, netns: namespace}
	}
	return members, diagnostics, denied
}

func linuxGroupMembers(ctx context.Context, pfs linuxProcFS, pgid int) (map[int]linuxMember, []string, bool, error) {
	pids, err := pfs.listProcPIDs()
	if err != nil {
		return nil, nil, isPermissionError(err), fmt.Errorf("read procfs: %w", err)
	}
	members := make(map[int]linuxMember)
	var diagnostics []string
	denied := false
	for _, pid := range pids {
		if ctx.Err() != nil {
			return members, diagnostics, denied, nil
		}
		stat, readErr := pfs.readProcStat(pid)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			if isPermissionError(readErr) {
				foreign, gone := pfs.isForeignProcPID(pid)
				if gone || foreign {
					continue
				}
			}
			diagnostics = append(diagnostics, fmt.Sprintf("pid %d process identity: %v", pid, readErr))
			denied = denied || isPermissionError(readErr)
			continue
		}
		if !linuxLiveMember(stat, pgid) {
			continue
		}
		namespace, nsErr := pfs.readNetNS(pid)
		if nsErr != nil {
			if !errors.Is(nsErr, os.ErrNotExist) {
				diagnostics = append(diagnostics, fmt.Sprintf("pid %d network namespace: %v", pid, nsErr))
				denied = denied || isPermissionError(nsErr)
			}
			continue
		}
		members[pid] = linuxMember{pid: pid, identity: stat.identity, netns: namespace}
	}
	return members, diagnostics, denied, nil
}

type procListener struct {
	address string
	port    uint16
}

func readProcTCPTable(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if len(data) > limit {
		return nil, errors.New("TCP table exceeded the 16 MiB inspection limit")
	}
	return data, err
}

func parseProcTCPTable(data []byte, family string) (map[string]procListener, error) {
	rows := make(map[string]procListener)
	var diagnostic string
	for lineNumber, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] == "sl" {
			continue
		}
		if len(fields) < 10 {
			diagnostic = fmt.Sprintf("malformed row %d", lineNumber+1)
			continue
		}
		if fields[3] != "0A" {
			continue
		}
		address, port, err := parseProcAddress(fields[1], family)
		if err != nil {
			diagnostic = fmt.Sprintf("malformed row %d: %v", lineNumber+1, err)
			continue
		}
		if _, err := strconv.ParseUint(fields[9], 10, 64); err != nil {
			diagnostic = fmt.Sprintf("malformed row %d: invalid socket inode", lineNumber+1)
			continue
		}
		rows[fields[9]] = procListener{address: address, port: port}
	}
	if diagnostic != "" {
		return rows, errors.New(diagnostic)
	}
	return rows, nil
}

func parseProcAddress(value, family string) (string, uint16, error) {
	addressHex, portHex, ok := strings.Cut(value, ":")
	if !ok || len(portHex) != 4 {
		return "", 0, errors.New("invalid local endpoint")
	}
	portValue, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return "", 0, errors.New("invalid local port")
	}
	var address net.IP
	switch family {
	case "tcp":
		if len(addressHex) != 8 {
			return "", 0, errors.New("invalid IPv4 address")
		}
		bytes, err := decodeProcWords(addressHex)
		if err != nil {
			return "", 0, err
		}
		address = net.IP(bytes)
	case "tcp6":
		if len(addressHex) != 32 {
			return "", 0, errors.New("invalid IPv6 address")
		}
		bytes, err := decodeProcWords(addressHex)
		if err != nil {
			return "", 0, err
		}
		address = net.IP(bytes)
	default:
		return "", 0, errors.New("unknown address family")
	}
	return address.String(), uint16(portValue), nil
}

func decodeProcWords(value string) ([]byte, error) {
	decoded := make([]byte, len(value)/2)
	for word := 0; word < len(decoded); word += 4 {
		for index := 0; index < 4; index++ {
			byteValue, err := strconv.ParseUint(value[2*(word+index):2*(word+index+1)], 16, 8)
			if err != nil {
				return nil, errors.New("invalid address hex")
			}
			decoded[word+3-index] = byte(byteValue)
		}
	}
	return decoded, nil
}
