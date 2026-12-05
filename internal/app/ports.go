package app

import (
	"context"
	"sort"
	"sync"
	"time"

	"hum/internal/process"
)

const (
	portsInspectionTimeout = 2 * time.Second
	portsLookupTimeout     = 5 * time.Second
	portsLookupConcurrency = 4
)

// PortLookupIncomplete identifies one running process group whose listener
// inspection could not establish whether it holds the requested port.
type PortLookupIncomplete struct {
	Name       string
	Scope      string
	Root       string
	State      string
	Diagnostic string
}

// PortLookupResult contains only matching holders and the inspections that
// prevent a clean negative answer.
type PortLookupResult struct {
	Processes  []Process
	Incomplete []PortLookupIncomplete
}

// GetPortsScoped returns a normal status snapshot with a bounded listener
// observation and, for http/tcp readiness, one on-demand readiness probe for
// its current active launch. Both run concurrently outside Supervisor.mu under
// the shared inspection deadline so they cannot delay lifecycle work.
func (s *Supervisor) GetPortsScoped(ctx context.Context, scope, cwd, name string) (Process, error) {
	rec, err := s.lookupScoped(scope, cwd, name, "")
	if err != nil {
		return Process{}, err
	}
	s.mu.RLock()
	if s.records[rec.key] != rec {
		s.mu.RUnlock()
		return Process{}, &NotFoundError{Root: rec.root, Name: rec.name}
	}
	snapshot := rec.snapshotLocked()
	child := rec.child
	incarnation := rec.incarnation
	launchIdentity := rec.startIdentity
	var probeMethod, probeTarget string
	if rec.readyConfig != nil && (rec.readyConfig.Method == "http" || rec.readyConfig.Method == "tcp") {
		probeMethod = rec.readyConfig.Method
		probeTarget = rec.readyConfig.Target
	}
	s.mu.RUnlock()
	if !IsActiveState(snapshot.State) {
		return snapshot, nil
	}
	inspector, hasInspector := child.(process.PortInspector)
	if !hasInspector && probeMethod == "" {
		snapshot.Ports = &process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "process group listener inspection is unavailable"}
		return snapshot, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	inspectionCtx, cancel := context.WithTimeout(ctx, portsInspectionTimeout)
	defer cancel()

	var (
		ports process.PortsResult
		probe *ReadinessProbe
		wg    sync.WaitGroup
	)
	if !hasInspector {
		ports = process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "process group listener inspection is unavailable"}
	} else {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ports = inspector.InspectPorts(inspectionCtx)
			if err := inspectionCtx.Err(); err != nil {
				ports.State = process.PortsUnavailable
				if len(ports.Listeners) > 0 {
					ports.State = process.PortsPartial
				}
				ports.Diagnostic = err.Error()
			}
		}()
	}
	if probeMethod != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			probe = s.probeNetworkReadinessOnce(inspectionCtx, probeMethod, probeTarget)
		}()
	}
	wg.Wait()

	s.mu.RLock()
	stillCurrent := s.records[rec.key] == rec && rec.incarnation == incarnation && rec.startIdentity == launchIdentity && IsActiveState(rec.state)
	if stillCurrent {
		stillCurrent = rec.snapshotLocked().StartIdentity == snapshot.StartIdentity
	}
	s.mu.RUnlock()
	if !stillCurrent {
		if hasInspector {
			ports = process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "launch changed during listener inspection"}
		}
		probe = nil
	}
	snapshot.Ports = &ports
	snapshot.Probe = probe
	return snapshot, nil
}

type portLookupCandidate struct {
	record        *record
	snapshot      Process
	child         Child
	incarnation   uint64
	startIdentity string
}

type portLookupInspection struct {
	index int
	ports process.PortsResult
}

// LookupPort searches every active process group in every scope for a TCP
// listener on port. Inspection is bounded and performed outside the registry
// lock; a record racing to another launch is reported as incomplete.
func (s *Supervisor) LookupPort(ctx context.Context, port uint16) PortLookupResult {
	return s.lookupPortWithBounds(ctx, port, portsLookupTimeout, portsLookupConcurrency)
}

func (s *Supervisor) lookupPortWithBounds(ctx context.Context, port uint16, timeout time.Duration, concurrency int) PortLookupResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = portsLookupTimeout
	}
	if concurrency <= 0 {
		concurrency = portsLookupConcurrency
	}
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	lookupCtx = process.WithPortLookupCache(lookupCtx)

	candidates := make([]portLookupCandidate, 0)
	s.mu.RLock()
	for _, rec := range s.records {
		snapshot := rec.snapshotLocked()
		if !IsActiveState(snapshot.State) {
			continue
		}
		candidates = append(candidates, portLookupCandidate{
			record: rec, snapshot: snapshot, child: rec.child,
			incarnation: rec.incarnation, startIdentity: rec.startIdentity,
		})
	}
	s.mu.RUnlock()
	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i].snapshot, candidates[j].snapshot
		if left.Scope != right.Scope {
			return left.Scope < right.Scope
		}
		if left.Root != right.Root {
			return left.Root < right.Root
		}
		if left.Name != right.Name {
			return left.Name < right.Name
		}
		return left.Start.Before(right.Start)
	})

	result := PortLookupResult{Processes: make([]Process, 0), Incomplete: make([]PortLookupIncomplete, 0)}
	if len(candidates) == 0 {
		return result
	}

	jobs := make(chan int, len(candidates))
	inspections := make(chan portLookupInspection, len(candidates))
	for index := range candidates {
		jobs <- index
	}
	close(jobs)
	workers := concurrency
	if workers > len(candidates) {
		workers = len(candidates)
	}
	// Workers may outlive the lookup only while an inspector is still running.
	// Platform inspectors honor ctx (canceled when this function returns) and
	// apply their own timeout, and the buffered channel never blocks a send, so
	// every worker exits shortly after the deadline.
	for worker := 0; worker < workers; worker++ {
		go func() {
			for index := range jobs {
				if lookupCtx.Err() != nil {
					return
				}
				inspections <- portLookupInspection{index: index, ports: s.inspectLookupCandidate(lookupCtx, candidates[index])}
			}
		}()
	}

	// Inspections cut off by the lookup deadline already report their context
	// error; candidates not received before it are reported incomplete below.
	completed := make([]*process.PortsResult, len(candidates))
collect:
	for received := 0; received < len(candidates); received++ {
		select {
		case inspection := <-inspections:
			ports := inspection.ports
			completed[inspection.index] = &ports
		case <-lookupCtx.Done():
			break collect
		}
	}

	for index, candidate := range candidates {
		inspected := completed[index]
		if inspected == nil {
			diagnostic := context.DeadlineExceeded.Error()
			if err := lookupCtx.Err(); err != nil {
				diagnostic = err.Error()
			}
			result.Incomplete = append(result.Incomplete, PortLookupIncomplete{
				Name: candidate.snapshot.Name, Scope: candidate.snapshot.Scope, Root: candidate.snapshot.Root,
				State: process.PortsUnavailable, Diagnostic: diagnostic,
			})
			continue
		}
		ports := *inspected
		listeners := make([]process.Port, 0, len(ports.Listeners))
		for _, listener := range ports.Listeners {
			if listener.Transport == "tcp" && listener.Port == port {
				listeners = append(listeners, listener)
			}
		}
		hasMatch := len(listeners) != 0
		if hasMatch {
			snapshot := candidate.snapshot
			snapshot.Ports = &process.PortsResult{State: ports.State, Listeners: listeners, Diagnostic: ports.Diagnostic}
			result.Processes = append(result.Processes, snapshot)
		}
		// Only a complete inspection, or a partial one that found the port,
		// can rule this group in or out.
		if ports.State != process.PortsAvailable && !(ports.State == process.PortsPartial && hasMatch) {
			result.Incomplete = append(result.Incomplete, PortLookupIncomplete{
				Name: candidate.snapshot.Name, Scope: candidate.snapshot.Scope, Root: candidate.snapshot.Root,
				State: ports.State, Diagnostic: ports.Diagnostic,
			})
		}
	}
	return result
}

func (s *Supervisor) inspectLookupCandidate(ctx context.Context, candidate portLookupCandidate) process.PortsResult {
	inspector, ok := candidate.child.(process.PortInspector)
	if !ok {
		return process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "process group listener inspection is unavailable"}
	}
	inspectionCtx, cancel := context.WithTimeout(ctx, portsInspectionTimeout)
	ports := inspector.InspectPorts(inspectionCtx)
	if err := inspectionCtx.Err(); err != nil {
		ports.State = process.PortsUnavailable
		if len(ports.Listeners) > 0 {
			ports.State = process.PortsPartial
		}
		ports.Diagnostic = err.Error()
	}
	cancel()

	s.mu.RLock()
	rec := candidate.record
	stillCurrent := s.records[rec.key] == rec && rec.incarnation == candidate.incarnation && rec.startIdentity == candidate.startIdentity && IsActiveState(rec.state)
	if stillCurrent {
		stillCurrent = rec.snapshotLocked().StartIdentity == candidate.snapshot.StartIdentity
	}
	s.mu.RUnlock()
	if !stillCurrent {
		return process.PortsResult{State: process.PortsUnavailable, Listeners: []process.Port{}, Diagnostic: "launch changed during listener inspection"}
	}
	return ports
}
