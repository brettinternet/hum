package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"hum/internal/app"
	"hum/internal/config"
	"hum/internal/daemon"
	mcpserver "hum/internal/mcp"
	"hum/internal/output"
	"hum/internal/process"
	"hum/internal/project"
	"hum/internal/protocol"

	urfavecli "github.com/urfave/cli/v3"
)

func mcpCLICommand(version, buildTime string, writer io.Writer) *urfavecli.Command {
	return &urfavecli.Command{
		Name:        "mcp",
		Usage:       "serve project process lifecycle tools over stdio MCP",
		ArgsUsage:   "",
		Description: "Serve Hum's 13 process tools to a coding agent over MCP: start, up, down, list, status, logs, events, wait, input, restart, stop, remove, and signal. Use this when registering Hum with an MCP-capable agent.\n\nExamples:\n  hum mcp",
		Action: func(ctx context.Context, cmd *urfavecli.Command) error {
			if err := rejectProjectOverride(cmd, "mcp"); err != nil {
				return err
			}
			if err := requireNoArgs(cmd, "mcp"); err != nil {
				return err
			}
			cfg, err := cliConfig(cmd, version, buildTime)
			if err != nil {
				return err
			}
			server := mcpserver.NewServer(mcpserver.Options{
				Resolver:      mcpResolver{},
				ClientFactory: mcpClientFactory(cfg),
				EventReader:   mcpEventReader(cfg.RuntimeDir),
				Environment:   manifestProcessEnv,
				Version:       version,
			})
			return server.Serve(nonNilContext(ctx), os.Stdin, writer)
		},
	}
}

type mcpResolver struct{}

func (mcpResolver) Resolve(ctx context.Context, root string) (mcpserver.Resolution, error) {
	return mcpResolver{}.ResolveManifest(ctx, root, "")
}

func (mcpResolver) ResolveManifest(ctx context.Context, root, filename string) (mcpserver.Resolution, error) {
	var (
		rootPath string
		defs     []project.Definition
		err      error
	)
	if filename == "" {
		manifest, loadErr := loadManifest(ctx, root)
		if loadErr != nil {
			if errors.Is(loadErr, project.ErrManifestMissing) {
				rootPath, rootErr := app.DiscoverProjectRoot(root)
				if rootErr != nil {
					return mcpserver.Resolution{}, rootErr
				}
				return mcpserver.Resolution{Root: rootPath, ManifestMissing: true}, loadErr
			}
			return mcpserver.Resolution{}, loadErr
		}
		rootPath, defs = manifest.root, manifest.defs
	} else {
		selection, selectionErr := project.ResolveManifestPath(root, root, filename)
		if selectionErr != nil {
			return mcpserver.Resolution{}, selectionErr
		}
		defs, err = project.ResolveExplicitDefinitions(ctx, selection)
		if err != nil {
			return mcpserver.Resolution{}, err
		}
		rootPath = selection.Root
	}
	definitions := make([]mcpserver.Definition, 0, len(defs))
	for _, definition := range defs {
		definitions = append(definitions, mcpserver.Definition{
			Name: definition.Name, Environment: definition.Environment, Source: definition.Source,
			Argv: append([]string(nil), definition.Argv...), Cwd: definition.Cwd,
			Ready: readinessConfig(definition), After: append([]string{}, definition.After...), TTY: definition.TTY, Restart: restartPolicy(definition),
			StopGrace: definition.StopGrace,
		})
	}
	return mcpserver.Resolution{Root: rootPath, Definitions: definitions}, nil
}

func mcpEventReader(runtimeDir string) mcpserver.EventReader {
	return func(_ context.Context, request protocol.EventsRequest) (protocol.EventsResponse, error) {
		var match *regexp.Regexp
		if request.Match != "" {
			compiled, err := regexp.Compile(request.Match)
			if err != nil {
				return protocol.EventsResponse{}, err
			}
			match = compiled
		}
		var since time.Time
		if request.SinceUnixNano != 0 {
			since = time.Unix(0, request.SinceUnixNano)
		}
		history := daemon.NewEventHistory(runtimeDir, request.Scope, request.Root)
		page, err := history.Read(request.Names, since, request.Kinds, request.Failed, match, request.Tail, request.AfterCursor, request.MaxBytes)
		if err != nil {
			if errors.Is(err, daemon.ErrHistoryCursorFuture) {
				return protocol.EventsResponse{}, protocol.NewWireError(protocol.ErrorInvalidRequest, err.Error(), nil)
			}
			return protocol.EventsResponse{}, err
		}
		return protocol.NewEventsResponse(page.Events, page.NextCursor, page.Truncated, page.HasMore), nil
	}
}

func mcpClientFactory(cfg config.Config) mcpserver.ClientFactory {
	return func(ctx context.Context, ensure bool) (mcpserver.Client, error) {
		var client *daemon.Client
		var err error
		if ensure {
			client, err = runDaemonClient(ctx, cfg)
		} else {
			client, err = daemonClient(ctx, cfg)
		}
		if err != nil {
			if daemonUnavailable(err) {
				return nil, fmt.Errorf("%w: %v", mcpserver.ErrDaemonUnavailable, err)
			}
			return nil, err
		}
		return &mcpDaemonClient{client: client}, nil
	}
}

type mcpDaemonClient struct{ client *daemon.Client }

func (c *mcpDaemonClient) setEventOperation(ctx context.Context) {
	metadata := mcpserver.EventOperationFromContext(ctx)
	if metadata.Name != "" {
		c.client.SetEventOperation(metadata.Name, metadata.ID, metadata.Origin)
	}
}

func (c *mcpDaemonClient) StartupWarnings() []protocol.StartupWarning {
	if c == nil || c.client == nil {
		return nil
	}
	return c.client.StartupWarnings()
}

func (c *mcpDaemonClient) Close() error { return c.client.Close() }
func (c *mcpDaemonClient) Start(ctx context.Context, request protocol.StartRequest) (protocol.Process, error) {
	c.setEventOperation(ctx)
	request.Origin = "mcp"
	process, err := c.client.Start(ctx, request)
	return mcpProcess(process), err
}
func (c *mcpDaemonClient) List(ctx context.Context, request protocol.ListRequest) ([]protocol.Process, error) {
	processes, err := c.client.List(ctx, request)
	if err != nil {
		return nil, err
	}
	result := make([]protocol.Process, 0, len(processes))
	for _, process := range processes {
		result = append(result, mcpProcess(process))
	}
	return result, nil
}
func (c *mcpDaemonClient) PortLookup(ctx context.Context, request protocol.PortLookupRequest) ([]protocol.Process, []protocol.PortLookupIncomplete, error) {
	result, err := c.client.PortLookup(ctx, request)
	if err != nil {
		return nil, nil, err
	}
	processes := make([]protocol.Process, 0, len(result.Processes))
	for _, process := range result.Processes {
		processes = append(processes, mcpProcess(process))
	}
	return processes, result.Incomplete, nil
}
func (c *mcpDaemonClient) Get(ctx context.Context, request protocol.GetRequest) (protocol.Process, error) {
	process, err := c.client.Get(ctx, request)
	return mcpProcess(process), err
}
func (c *mcpDaemonClient) Output(ctx context.Context, request protocol.OutputRequest) (protocol.OutputResult, error) {
	result, err := c.client.Output(ctx, request)
	return mcpOutput(result), err
}
func (c *mcpDaemonClient) Events(ctx context.Context, request protocol.EventsRequest) (protocol.EventsResponse, error) {
	return c.client.Events(ctx, request)
}
func (c *mcpDaemonClient) Wait(ctx context.Context, request protocol.WaitRequest) (protocol.WaitResponse, error) {
	result, err := c.client.Wait(ctx, request)
	if err != nil {
		return protocol.WaitResponse{}, err
	}
	response := protocol.NewWaitResponse(protocol.WaitOutcome(result.Outcome), protocol.Cursor(result.Cursor), mcpExit(result.Exit))
	response.SessionID = result.SessionID
	response.ProcessObserved = result.ProcessObserved
	return response, nil
}
func (c *mcpDaemonClient) Input(ctx context.Context, request mcpserver.InputRequest) (mcpserver.InputResult, error) {
	c.setEventOperation(ctx)
	result, err := c.client.Input(ctx, daemon.InputRequest{Name: request.Name, Scope: request.Scope, Cwd: request.Cwd, Root: request.Root, Data: append([]byte(nil), request.Data...)})
	if err != nil {
		var notRunning *daemon.SessionNotRunningError
		if errors.As(err, &notRunning) {
			return mcpserver.InputResult{}, &mcpserver.SessionNotRunningError{Name: request.Name}
		}
		return mcpserver.InputResult{}, err
	}
	return mcpserver.InputResult{Name: request.Name, Bytes: result.Bytes, LaunchCursor: result.LaunchCursor}, nil
}
func (c *mcpDaemonClient) SignalResult(ctx context.Context, request protocol.SignalRequest) (protocol.SignalResult, error) {
	c.setEventOperation(ctx)
	request.Origin = "mcp"
	return c.client.SignalResult(ctx, daemon.SignalRequest{Name: request.Name, Scope: request.Scope, Cwd: request.Cwd, Signal: request.Signal, Origin: request.Origin})
}
func (c *mcpDaemonClient) Stop(ctx context.Context, request protocol.StopRequest) error {
	c.setEventOperation(ctx)
	request.Origin = "mcp"
	return c.client.Stop(ctx, request)
}
func (c *mcpDaemonClient) Remove(ctx context.Context, request protocol.RemoveRequest) error {
	c.setEventOperation(ctx)
	request.Origin = "mcp"
	return c.client.Remove(ctx, request)
}
func (c *mcpDaemonClient) Restart(ctx context.Context, request protocol.RestartRequest) (protocol.Process, error) {
	c.setEventOperation(ctx)
	request.Origin = "mcp"
	process, err := c.client.Restart(ctx, request)
	return mcpProcess(process), err
}

func mcpProcess(process app.Process) protocol.Process {
	result := protocol.Process{
		Name: process.Name, SessionID: process.SessionID, Source: process.Source, Scope: process.Scope, Root: process.Root, TTY: process.TTY, PID: process.PID, PGID: process.PGID,
		Cwd: process.Cwd, Argv: append([]string(nil), process.Argv...), Start: process.Start,
		LaunchCursor: protocol.Cursor(process.LaunchCursor), State: string(process.State), Exit: mcpExit(process.Exit),
		ExitCode: process.ExitCode, ExitedAt: process.ExitedAt, RestartCount: process.RestartCount,
		Followers: process.Followers, Restart: string(process.Restart), StopGrace: process.StopGrace, StopGraceInherited: process.StopGraceInherited, Relaunches: process.Relaunches,
		NextLaunchAt: process.NextLaunchAt,
	}
	if process.NextCursor != 0 {
		cursor := protocol.Cursor(process.NextCursor)
		result.NextCursor = &cursor
	}
	if process.Readiness != nil {
		readiness := &protocol.Readiness{Method: process.Readiness.Method, Target: process.Readiness.Target, Argv: append([]string(nil), process.Readiness.Argv...), Interval: process.Readiness.Interval, State: process.Readiness.State, Time: process.Readiness.Time, Match: process.Readiness.Match, Diagnostic: process.Readiness.Diagnostic}
		if process.Readiness.Cursor != nil {
			cursor := protocol.Cursor(*process.Readiness.Cursor)
			readiness.Cursor = &cursor
		}
		result.Readiness = readiness
	}
	if process.Ports != nil {
		inspection := &protocol.PortInspection{State: process.Ports.State, Diagnostic: process.Ports.Diagnostic, Listeners: make([]protocol.PortEndpoint, 0, len(process.Ports.Listeners))}
		for _, endpoint := range process.Ports.Listeners {
			inspection.Listeners = append(inspection.Listeners, protocol.PortEndpoint{Transport: endpoint.Transport, Address: endpoint.Address, Port: endpoint.Port, PIDs: append([]int(nil), endpoint.PIDs...)})
		}
		result.Ports = inspection
	}
	if process.Probe != nil {
		result.Probe = &protocol.ReadinessProbe{OK: process.Probe.OK, Diagnostic: process.Probe.Diagnostic, CheckedAt: process.Probe.CheckedAt}
	}
	return result
}

func mcpExit(result *process.Result) *protocol.Exit {
	if result == nil {
		return nil
	}
	message := ""
	if result.Err != nil {
		message = result.Err.Error()
	}
	exit := &protocol.Exit{Code: result.ExitCode, Time: result.ExitedAt, Error: message}
	if result.Signal != nil {
		exit.Signal = &protocol.SignalInfo{Name: result.Signal.Name, Number: result.Signal.Number}
	}
	return exit
}

func mcpOutput(result output.ReadResult) protocol.OutputResult {
	entries := make([]protocol.OutputEntry, 0, len(result.Entries))
	for _, entry := range result.Entries {
		entries = append(entries, protocol.OutputEntry{Cursor: protocol.Cursor(entry.Cursor), Stream: mcpStream(entry.Stream), Time: entry.Time, Text: entry.Text})
	}
	return protocol.OutputResult{SessionID: result.SessionID, Entries: entries, Next: mcpCursor(result.Next), Oldest: mcpCursor(result.Oldest), Latest: mcpCursor(result.Latest), EvictedThrough: mcpCursor(result.EvictedThrough), Truncated: result.Truncated, More: result.More}
}
func mcpStream(stream output.Stream) protocol.Stream {
	switch stream {
	case output.Stdout:
		return protocol.StreamStdout
	case output.Stderr:
		return protocol.StreamStderr
	case output.System:
		return protocol.StreamSystem
	default:
		return ""
	}
}

func mcpCursor(cursor *output.Cursor) *protocol.Cursor {
	if cursor == nil {
		return nil
	}
	value := protocol.Cursor(*cursor)
	return &value
}

// Compile-time checks keep the adapter aligned with the protocol-only seam.
var _ mcpserver.Resolver = mcpResolver{}
var _ mcpserver.Client = (*mcpDaemonClient)(nil)
