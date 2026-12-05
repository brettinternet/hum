package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"hum/internal/app"
	"hum/internal/daemon"
	"hum/internal/orchestrate"
	"hum/internal/output"
	"hum/internal/project"
	"hum/internal/protocol"
	sharedsignals "hum/internal/signals"
	"hum/internal/skill"

	urfavecli "github.com/urfave/cli/v3"
)

func newCLICommands(version, commit, buildTime string, writer, errWriter io.Writer) []*urfavecli.Command {
	runStopOnNthArg := 1
	signalStopOnNthArg := 1
	mcpCommand := mcpCLICommand(version, buildTime, writer)
	commands := []*urfavecli.Command{
		{
			Name:        "version",
			Usage:       "print version metadata",
			UsageText:   "hum version [--json]",
			ArgsUsage:   "",
			Description: "Show the Hum version and build details. Use --json for machine-readable output.\n\nExamples:\n  hum version\n  hum version --json",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write stable JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return versionCommand(ctx, cmd, version, commit, buildTime, writer)
			},
		},
		{
			Name:        "serve",
			Usage:       "run the daemon attached or detached",
			UsageText:   "hum serve [--daemon]",
			ArgsUsage:   "",
			Description: "Run the process supervisor in the foreground, or use --daemon to leave it running in the background.\n\nExamples:\n  hum serve\n  hum serve --daemon",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "daemon", Aliases: []string{"d"}, DefaultText: "false", Usage: "start detached; default is foreground"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return serveCommand(ctx, cmd, version, buildTime, errWriter)
			},
		},
		{
			Name:        "doctor",
			Usage:       "preflight",
			UsageText:   "hum doctor [--json]",
			ArgsUsage:   "",
			Description: "Check whether this project is ready to run under Hum. Use it to spot configuration or environment problems before starting processes.\n\nExamples:\n  hum doctor\n  hum --project ../service doctor --json",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write stable JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return doctorCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:        "init",
			Usage:       "initialize the project manifest",
			UsageText:   "hum init [--force] [--json]",
			ArgsUsage:   "",
			Description: "Create hum.yaml for this project from a discovered command or a template. If a private .hum.yaml already exists, --force replaces that file instead.\n\nExamples:\n  hum init",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "force", DefaultText: "false", Usage: "atomically replace an existing regular project manifest"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write stable JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return initCommand(ctx, cmd, writer)
			},
		},
		mcpCommand,
		{
			Name:         "skill",
			Usage:        "print the fallback skill",
			UsageText:    "hum skill",
			ArgsUsage:    "",
			Description:  "Print instructions for coding agents that use Hum through the shell. Agents with MCP support can use hum mcp instead.\n\nExamples:\n  hum skill",
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return skillCommand(ctx, cmd, writer)
			},
		},
		{
			Name:          "run",
			Usage:         "run a named process",
			UsageText:     "hum run NAME [-- COMMAND [ARGS...]]",
			ArgsUsage:     "NAME [-- COMMAND [ARGS...]]",
			StopOnNthArg:  &runStopOnNthArg,
			ShellComplete: completeProcessNames,
			Description:   "Run a process declared in the project file, or give an undeclared name a command after --. Use --detach to leave it running after this command returns.\n\nExamples:\n  hum run api\n  hum run scratch -- bun run scratch.ts",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "detach", Aliases: []string{"d"}, DefaultText: "false", Usage: "return without attaching; default is attached"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON for detached runs; default is raw attached output"},
				&urfavecli.BoolFlag{Name: "tty", DefaultText: "false", Usage: "use a pseudo-terminal for an ad-hoc command; Ctrl-] releases input"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return runCommand(ctx, cmd, version, buildTime, writer, errWriter)
			},
		},
		{
			Name:          "start",
			Usage:         "ensure named sessions are running",
			UsageText:     "hum start NAME... [--no-wait] [--timeout DURATION] [--json]",
			ArgsUsage:     "NAME...",
			ShellComplete: completeProcessNames,
			Description:   "Start named processes or keep them running without starting their prerequisites. Use up instead to bring up a whole stack. Exit codes: 0 success; exit 1 for request error or definition drift; exit 2 for readiness timeout; exit 3 for early exit before ready.\n\nExamples:\n  hum start api",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "no-wait", DefaultText: "false", Usage: "return after spawn; default waits for readiness"},
				&urfavecli.StringFlag{Name: "timeout", Aliases: []string{"t"}, Usage: "readiness limit; omit for the manifest timeout"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return startCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:          "up",
			Usage:         "ensure manifest processes are running",
			UsageText:     "hum up [NAME...] [--detach] [--no-wait] [--timeout DURATION] [--full] [--json]",
			ArgsUsage:     "[NAME...]",
			ShellComplete: completeProcessNames,
			Description:   "Start the project's processes in dependency order and follow their output. Give names to start only those processes and their prerequisites. Exit codes: 0 success; exit 1 for request error or definition drift; exit 2 for readiness timeout; exit 3 for early exit or recovery not running; exit 130 when Ctrl+C aborts startup, stopping what it launched.\n\nExamples:\n  hum up\n  hum up api --detach",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "detach", Aliases: []string{"d"}, DefaultText: "false", Usage: "wait for readiness and return instead of following process output"},
				&urfavecli.BoolFlag{Name: "no-wait", DefaultText: "false", Usage: "return after spawn without following output; default waits for readiness"},
				&urfavecli.StringFlag{Name: "timeout", Aliases: []string{"t"}, Usage: "readiness limit; omit for the manifest timeout"},
				&urfavecli.BoolFlag{Name: "full", DefaultText: "false", Usage: "include complete readiness configuration in human output"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write bounded JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return upCommand(ctx, cmd, version, buildTime, writer, errWriter)
			},
		},
		{
			Name:        "down",
			Usage:       "stop current-project processes",
			UsageText:   "hum down [--json]",
			ArgsUsage:   "",
			Description: "Stop all processes in this project, including those started without a project file. Use it when you are done with the whole stack; the daemon stays available.\n\nExamples:\n  hum down\n  hum down --json",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return downCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:        "list",
			Aliases:     []string{"ls"},
			Usage:       "list supervised processes",
			UsageText:   "hum list [--all] [--full] [--port PORT] [--json]",
			ArgsUsage:   "",
			Description: "List supervised processes. Use --all across projects or --port to find a Hum listener.\n\nExamples:\n  hum list\n  hum list --all\n  hum list --port 3000",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "all", Aliases: []string{"a"}, DefaultText: "false", Usage: "include every scope; default is the current project"},
				&urfavecli.BoolFlag{Name: "full", DefaultText: "false", Usage: "include all human-readable details; default is name, state, and PID"},
				&urfavecli.IntFlag{Name: "port", Aliases: []string{"p"}, HideDefault: true, Usage: "optional; find Hum groups listening on TCP PORT (1..65535)"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write all fields as JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return listCommand(ctx, cmd, version, buildTime, writer, errWriter)
			},
		},
		{
			Name:          "events",
			Usage:         "events",
			UsageText:     "hum events [NAME...] [OPTIONS]",
			ArgsUsage:     "[NAME...]",
			ShellComplete: completeProcessNames,
			Description:   "Show recent process events, such as starts, exits, and failures. Filter by name or kind to investigate a particular process.\n\nExamples:\n  hum events\n  hum events api --kind lifecycle --failed\n  hum events --after-cursor 42 --json",
			Flags: []urfavecli.Flag{
				&urfavecli.StringFlag{Name: "since", HideDefault: true, Usage: "newer than DURATION (omit for all)"},
				&urfavecli.StringSliceFlag{Name: "kind", HideDefault: true, Usage: "lifecycle or operation (omit for all)"},
				&urfavecli.BoolFlag{Name: "failed", DefaultText: "false", Usage: "show failures only"},
				&urfavecli.StringFlag{Name: "match", Aliases: []string{"m"}, Usage: "filter NAME or DETAIL (omit for all)"},
				&urfavecli.IntFlag{Name: "tail", Aliases: []string{"n"}, Value: 50, Usage: "number of events (1..2000)"},
				&urfavecli.Uint64Flag{Name: "after-cursor", Aliases: []string{"c"}, HideDefault: true, Usage: "after cursor (omit for newest window)"},
				&urfavecli.IntFlag{Name: "limit-bytes", HideDefault: true, Usage: "encoded page bytes (omit for default)"},
				&urfavecli.BoolFlag{Name: "full", DefaultText: "false", Usage: "show unabridged details"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write schema-versioned NDJSON"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return eventsCommand(ctx, cmd, writer)
			},
		},
		{
			Name:          "status",
			Usage:         "status",
			UsageText:     "hum status [NAME] [--json]",
			ArgsUsage:     "[NAME]",
			ShellComplete: completeProcessNames,
			Description:   "Show this project's process state, including processes not yet started. Give one name for details, including a current TCP-listener snapshot for a running process.\n\nExamples:\n  hum status\n  hum status api\n  hum status api --json",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return statusCommand(ctx, cmd, version, buildTime, writer, errWriter)
			},
		},
		{
			Name:          "attach",
			Usage:         "attach",
			UsageText:     "hum attach NAME [--tail N]",
			ArgsUsage:     "NAME",
			ShellComplete: completeProcessNames,
			Description:   "Connect to a running process to watch its output and, for an interactive process, type into it. Disconnect without stopping the process.\n\nExamples:\n  hum attach console\n  hum attach console --tail 50",
			Flags: []urfavecli.Flag{
				&urfavecli.IntFlag{Name: "tail", Aliases: []string{"n"}, HideDefault: true, Usage: "replay final N entries; omit for configured default, 0 starts live"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return attachCommand(ctx, cmd, version, buildTime, writer, errWriter)
			},
		},
		{
			Name:          "logs",
			Usage:         "read retained process output",
			UsageText:     "hum logs [NAME...] [OPTIONS]",
			ArgsUsage:     "[NAME...]",
			ShellComplete: completeProcessNames,
			Description:   "Read recent output from one or more processes. Use --follow to keep watching without stopping them when you disconnect.\n\nExamples:\n  hum logs api --follow",
			Flags: []urfavecli.Flag{
				&urfavecli.StringFlag{Name: "stream", Aliases: []string{"s"}, Value: "both", Usage: "stdout, stderr, system, or both; both includes all three"},
				&urfavecli.IntFlag{Name: "tail", Aliases: []string{"n"}, HideDefault: true, Usage: "final N entries; omit for default"},
				&urfavecli.Uint64Flag{Name: "after-cursor", Aliases: []string{"c"}, HideDefault: true, Usage: "after cursor N; omit for the newest default window"},
				&urfavecli.StringFlag{Name: "session-id", HideDefault: true, Usage: "cursor session ID; requires --after-cursor; omit to page without identity"},
				&urfavecli.StringFlag{Name: "since", HideDefault: true, Usage: "newer than DURATION; omit for all"},
				&urfavecli.IntFlag{Name: "limit-bytes", Aliases: []string{"b"}, HideDefault: true, Usage: "maximum bytes; omit for default"},
				&urfavecli.StringFlag{Name: "match", Aliases: []string{"m"}, Usage: "filter by REGEX; omit for all"},
				&urfavecli.IntFlag{Name: "context", HideDefault: true, Usage: "N around --match; bounded; omit for 0"},
				&urfavecli.BoolFlag{Name: "follow", Aliases: []string{"f"}, DefaultText: "false", Usage: "follow future output"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return logsCommand(ctx, cmd, version, buildTime, writer, errWriter)
			},
		},
		{
			Name:          "wait",
			Usage:         "wait for output or process exit",
			UsageText:     "hum wait NAME [--match REGEX] [--timeout DURATION] [--json]",
			ArgsUsage:     "NAME",
			ShellComplete: completeProcessNames,
			Description:   "Wait for a process to exit or for its output to match a pattern. Use --timeout to limit how long to wait. Exit codes: 0 for a match or unfiltered exit; exit 1 for a request or usage error; exit 2 for timeout; exit 3 when process exit precedes --match.\n\nExamples:\n  hum wait api --match ready",
			Flags: []urfavecli.Flag{
				&urfavecli.Uint64Flag{Name: "after-cursor", Aliases: []string{"c"}, HideDefault: true, Usage: "after cursor N; omit for current launch"},
				&urfavecli.StringFlag{Name: "session-id", HideDefault: true, Usage: "cursor session ID; requires --after-cursor; omit to wait without identity"},
				&urfavecli.StringFlag{Name: "match", Aliases: []string{"m"}, Usage: "matching REGEX; omit to wait for exit"},
				&urfavecli.StringFlag{Name: "timeout", Aliases: []string{"t"}, DefaultText: "30s", Usage: "maximum wait duration"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return waitCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:          "input",
			Usage:         "write one payload to a running TTY",
			UsageText:     "hum input NAME (--text TEXT | --base64 VALUE) [--json]",
			ArgsUsage:     "NAME",
			ShellComplete: completeProcessNames,
			Description:   "Send one piece of input to a running interactive process. Use it to answer a prompt without attaching to its terminal.\n\nExamples:\n  hum input console --text \"yes\"",
			Flags: []urfavecli.Flag{
				&urfavecli.StringFlag{Name: "text", Usage: "exact bytes; omit when using --base64"},
				&urfavecli.StringFlag{Name: "base64", Usage: "padded base64; omit when using --text"},
				&urfavecli.BoolFlag{Name: "json", DefaultText: "false", Usage: "write JSON"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				if err := validateTTYRequest(true); err != nil {
					return err
				}
				return inputCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:          "restart",
			Usage:         "restart named processes",
			UsageText:     "hum restart NAME... [--no-wait] [--timeout DURATION] [--json]",
			ArgsUsage:     "NAME...",
			ShellComplete: completeProcessNames,
			Description:   "Stop and relaunch named processes using their current definitions. Use this after changing a process command or environment. Exit codes: 0 success; exit 1 for request or validation error; exit 2 for readiness timeout; exit 3 for exited before readiness.\n\nExamples:\n  hum restart api",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "no-wait", DefaultText: "false", Usage: "return after spawn; default waits for readiness"},
				&urfavecli.StringFlag{Name: "timeout", Aliases: []string{"t"}, Usage: "readiness limit; omit for the manifest timeout"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return restartCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:          "signal",
			Usage:         "signal a running process group",
			UsageText:     "hum signal NAME SIGNAL [--json]",
			ArgsUsage:     "NAME SIGNAL",
			StopOnNthArg:  &signalStopOnNthArg,
			ShellComplete: completeProcessNames,
			Description:   "Send a Unix signal to a running process, for example to request a reload without using Hum's stop command. Windows does not support signals.\n\nExamples:\n  hum signal api HUP\n  hum signal api 1 --json",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return signalCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:          "stop",
			Usage:         "stop named processes",
			UsageText:     "hum stop NAME... [--json]",
			ArgsUsage:     "NAME...",
			ShellComplete: completeProcessNames,
			Description:   "Stop named processes while keeping their sessions available. Use start or restart to run them again.\n\nExamples:\n  hum stop api\n  hum stop api web --json",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return stopCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:          "remove",
			Usage:         "remove supervision sessions",
			UsageText:     "hum remove (NAME... | --all) [--json]",
			ArgsUsage:     "[NAME...]",
			ShellComplete: completeProcessNames,
			Description:   "Stop and forget named process sessions, including their saved output. Use --all to clear every session in the selected project or global scope; your project file is unchanged.\n\nExamples:\n  hum remove api\n  hum remove --all\n  hum --global remove --all",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "all", DefaultText: "false", Usage: "remove every runtime session in the selected scope"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return removeCommand(ctx, cmd, version, buildTime, writer)
			},
		},
		{
			Name:        "shutdown",
			Usage:       "shut down the daemon",
			UsageText:   "hum shutdown [--stop-processes] [--json]",
			ArgsUsage:   "",
			Description: "Shut down the Hum daemon when you no longer need it. Use --stop-processes to stop its running processes first.\n\nExamples:\n  hum shutdown\n  hum shutdown --stop-processes",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "stop-processes", DefaultText: "false", Usage: "stop active processes first; default refuses them"},
				&urfavecli.BoolFlag{Name: "json", Aliases: []string{"j"}, DefaultText: "false", Usage: "write JSON; default is human-readable output"},
			},
			OnUsageError: onUsageError,
			Action: func(ctx context.Context, cmd *urfavecli.Command) error {
				return shutdownCommand(ctx, cmd, version, buildTime, writer)
			},
		},
	}
	for _, command := range commands {
		if command == nil {
			continue
		}
		command.ShellComplete = completeProcessNames
		switch command.Name {
		case "version", "serve", "shutdown", "mcp", "skill":
			command.CustomHelpTemplate = scopeNeutralCommandHelpTemplate
		default:
			globalFlag := &urfavecli.BoolFlag{Name: "global", Aliases: []string{"g"}, DefaultText: "false", Usage: "use the machine-wide global process namespace"}
			if command.Name == "doctor" || command.Name == "init" || command.Name == "up" {
				globalFlag.Hidden = true
			}
			command.Flags = append(command.Flags, globalFlag)
		}
	}
	return commands
}

type versionJSON struct {
	Version   string `json:"version"`
	BuildTime string `json:"build_time"`
}

func versionCommand(ctx context.Context, cmd *urfavecli.Command, version, commit, buildTime string, writer io.Writer) error {
	if err := rejectProjectOverride(cmd, "version"); err != nil {
		return err
	}
	if err := requireNoArgs(cmd, "version"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cmd.Bool("json") {
		return encodeJSON(writer, versionJSON{Version: version, BuildTime: buildTime})
	}
	_, err := fmt.Fprintf(writer, "hum %s\n", formatVersion(version, commit, buildTime))
	return err
}

func formatVersion(version, commit, buildTime string) string {
	details := make([]string, 0, 2)
	if commit != "" && commit != "unknown" {
		if len(commit) > 7 {
			commit = commit[:7]
		}
		details = append(details, commit)
	}
	if buildTime != "" {
		details = append(details, "built "+buildTime)
	}
	if len(details) == 0 {
		return version
	}
	return version + " (" + strings.Join(details, ", ") + ")"
}

func serveCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, errWriter io.Writer) error {
	if err := rejectProjectOverride(cmd, "serve"); err != nil {
		return err
	}
	if err := requireNoArgs(cmd, "serve"); err != nil {
		return err
	}
	ctx = nonNilContext(ctx)
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	dcfg, err := daemonConfig(cfg)
	if err != nil {
		return err
	}
	if cmd.Bool("daemon") {
		pid, err := ensureDaemon(ctx, cfg)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(errWriter, "hum serve: listening on %s (PID %d)\n", daemon.NewRuntimePaths(cfg.RuntimeDir).Socket, pid)
		return err
	}
	server, err := daemon.NewServer(dcfg)
	if err != nil {
		return err
	}
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			cancel()
		case <-serveCtx.Done():
		}
	}()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(serveCtx)
	}()
	if err := server.WaitReady(serveCtx); err != nil {
		if isDaemonChild() {
			server.Logf("hum serve: readiness failed: %v\n", err)
		}
		_ = server.Close()
		<-serveDone
		return err
	}
	if isDaemonChild() {
		server.Logf("hum serve: listening on %s (PID %d)\n", server.SocketPath(), server.PID())
		return <-serveDone
	}
	if _, err := fmt.Fprintf(errWriter, "hum serve: listening on %s (PID %d)\n", server.SocketPath(), server.PID()); err != nil {
		_ = server.Close()
		<-serveDone
		return err
	}
	return <-serveDone
}

func parseRunArgs(cmd *urfavecli.Command) (string, []string, error) {
	if rawScopeFlag(cmd, "global", "g") {
		_ = cmd.Set("global", "true")
	}
	if args, ok := rawRunInvocationArgs(cmd); ok {
		return parseRawRunArgs(cmd, args)
	}

	// Direct NewRootCommand users do not provide the raw invocation, and
	// urfave removes -- before exposing Args. Preserve that API fallback; the
	// binary always supplies raw arguments and enforces the boundary below.
	args := cmd.Args().Slice()
	if len(args) == 0 {
		return "", nil, newCLIUsageError(errors.New("run requires a process name"))
	}
	separator := -1
	for index, arg := range args {
		if arg == "--" {
			separator = index
			break
		}
	}
	if separator < 0 && len(args) >= 2 && !strings.HasPrefix(args[1], "-") {
		return args[0], append([]string(nil), args[1:]...), nil
	}
	if separator < 0 {
		if err := applyRunOptions(cmd, args[1:], false); err != nil {
			return "", nil, err
		}
		if cmd.Bool("tty") {
			return "", nil, newCLIUsageError(errors.New("--tty requires an ad-hoc command after --"))
		}
		return args[0], nil, nil
	}
	if separator < 1 {
		return "", nil, newCLIUsageError(errors.New("run requires a process name before --"))
	}
	if err := applyRunOptions(cmd, args[1:separator], true); err != nil {
		return "", nil, err
	}
	argv := append([]string(nil), args[separator+1:]...)
	if len(argv) == 0 || argv[0] == "" {
		return "", nil, newCLIUsageError(errors.New("run requires a non-empty command after --"))
	}
	return args[0], argv, nil
}

func parseRawRunArgs(cmd *urfavecli.Command, args []string) (string, []string, error) {
	separator := -1
	for index, arg := range args {
		if arg == "--" {
			separator = index
			break
		}
	}
	before := args
	if separator >= 0 {
		before = args[:separator]
	}
	valueFlags := invocationFlagValues(cmd.Root(), cmd)
	name := ""
	options := make([]string, 0, len(before))
	for index := 0; index < len(before); index++ {
		token := before[index]
		if name == "" && (!strings.HasPrefix(token, "-") || token == "-") {
			name = token
			continue
		}
		options = append(options, token)
		flagName, _, hasValue := strings.Cut(strings.TrimLeft(token, "-"), "=")
		if strings.HasPrefix(token, "-") && token != "-" && !hasValue && valueFlags[flagName] && index+1 < len(before) {
			index++
			options = append(options, before[index])
		}
	}
	if name == "" {
		if separator >= 0 {
			return "", nil, newCLIUsageError(errors.New("run requires a process name before --"))
		}
		return "", nil, newCLIUsageError(errors.New("run requires a process name"))
	}
	if err := applyRunOptions(cmd, options, separator >= 0); err != nil {
		return "", nil, err
	}
	if separator < 0 {
		if cmd.Bool("tty") {
			return "", nil, newCLIUsageError(errors.New("--tty requires an ad-hoc command after --"))
		}
		return name, nil, nil
	}
	argv := append([]string(nil), args[separator+1:]...)
	if len(argv) == 0 || argv[0] == "" {
		return "", nil, newCLIUsageError(errors.New("run requires a non-empty command after --"))
	}
	return name, argv, nil
}

func rawRunInvocationArgs(cmd *urfavecli.Command) ([]string, bool) {
	root := cmd.Root()
	if root == nil || root.Metadata == nil {
		return nil, false
	}
	state, ok := root.Metadata[jsonErrorStateMetadataKey].(*jsonErrorState)
	if !ok || state == nil {
		return nil, false
	}
	state.mu.Lock()
	args := append([]string(nil), state.invocationArgs...)
	state.mu.Unlock()
	values := invocationFlagValues(root, cmd)
	for index := 1; index < len(args); index++ {
		token := args[index]
		if token == "run" {
			return append([]string(nil), args[index+1:]...), true
		}
		if strings.HasPrefix(token, "-") && token != "-" {
			name, _, hasValue := strings.Cut(strings.TrimLeft(token, "-"), "=")
			if !hasValue && values[name] && index+1 < len(args) {
				index++
			}
		}
	}
	return nil, false
}

// applyRunOptions applies run and global options that appear after NAME,
// where urfave/cli no longer parses them. Without a separator, a stray word is
// most likely a command missing its --.
func applyRunOptions(cmd *urfavecli.Command, options []string, hasSeparator bool) error {
	for i := 0; i < len(options); i++ {
		flag := options[i]
		flagName, value, hasValue := strings.Cut(flag, "=")
		name := ""
		switch flagName {
		case "-d":
			name = "detach"
		case "-j":
			name = "json"
		case "-C":
			name = "project"
		case "-F":
			name = "file"
		case "-g":
			name = "global"
		default:
			if strings.HasPrefix(flagName, "--") {
				name = strings.TrimPrefix(flagName, "--")
			}
		}
		switch name {
		case "detach", "json", "tty", "global":
			if hasValue {
				return newCLIUsageError(fmt.Errorf("--%s does not take a value", name))
			}
			if err := cmd.Set(name, "true"); err != nil {
				return newCLIUsageError(err)
			}
		case "runtime-dir", "stop-grace", "output-bytes", "completed-records", "project", "file":
			if !hasValue {
				i++
				if i >= len(options) {
					return newCLIUsageError(fmt.Errorf("--%s requires a value", name))
				}
				value = options[i]
			}
			if err := cmd.Set(name, value); err != nil {
				return newCLIUsageError(err)
			}
		default:
			if !hasSeparator && !strings.HasPrefix(flag, "-") {
				selector := ""
				if cmd.IsSet("project") {
					selection, selectionErr := selectedProjectDirectory(cmd)
					if selectionErr != nil {
						return selectionErr
					}
					selector = selection.selector
				}
				return newCLIUsageError(newUserFacingError(fmt.Sprintf("run requires -- before the command: %s", projectCommand(selector, "run NAME [options] -- "+flag+" ..."))))
			}
			return newCLIUsageError(fmt.Errorf("unknown run option %q", flag))
		}
	}
	return nil
}

func runCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	signals := make(chan os.Signal, 4)
	earlySignals := registerRunSignalsEarly()
	if earlySignals {
		registerFollowSignals(signals)
	}
	defer signal.Stop(signals)

	name, argv, err := parseRunArgs(cmd)
	if err != nil {
		return err
	}
	if err := validateTTYRequest(cmd.Bool("tty")); err != nil {
		return newCLIUsageError(err)
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	manifest := manifestState{root: selection.root, byName: make(map[string]project.Definition)}
	if selection.scope != "global" && (len(argv) == 0 || !selection.hasManifest) {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	definition, declared := manifest.byName[name]
	if declared {
		if err := validateTTYRequest(definition.TTY); err != nil {
			return fmt.Errorf("process %q: %w", name, err)
		}
	}
	if (cmd.Bool("tty") || cmd.IsSet("tty")) && len(argv) == 0 {
		return newCLIUsageError(errors.New("--tty requires an ad-hoc command after --"))
	}
	if len(argv) != 0 && declared {
		return newCLIUsageError(fmt.Errorf("process %q is declared in %s; use %s (foreground) or %s (background)", name, manifestDisplayName(manifest), projectCommand(selection.selector, "run "+name), projectCommand(selection.selector, "start "+name)))
	}
	if len(argv) == 0 && declared {
		if err := prepareManifestEnvironments(&manifest, []string{name}, os.Environ(), false); err != nil {
			return err
		}
	}
	client, err := runDaemonClient(ctx, cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	client.SetEventOperation("run", daemon.NewOperationID(), "cli")
	current, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
	if getErr == nil && app.IsActiveState(current.State) {
		return fmt.Errorf("%s is already running; join it with %s or stop it with %s", name, projectCommand(selection.selector, "attach "+name), projectCommand(selection.selector, "stop "+name))
	}
	wantTTY := cmd.Bool("tty") || len(argv) == 0 && ((declared && definition.TTY) || (getErr == nil && current.TTY))
	if err := validateTTYRequest(wantTTY); err != nil {
		return fmt.Errorf("process %q: %w", name, err)
	}
	if len(argv) == 0 && !declared && (getErr != nil || len(current.Argv) == 0) {
		message := "run " + name + " requires a command after --"
		if suggestion := project.SuggestName(name, manifestNames(manifest)); suggestion != "" {
			message += "." + didYouMean(suggestion)
		}
		return newCLIUsageError(errors.New(message))
	}
	launch := func(attached bool) (app.Process, error) {
		requestCtx := ctx
		if attached {
			// Signals during the start-to-follow handoff must still reach the
			// launched child. Bound the request without discarding that handoff.
			var cancel context.CancelFunc
			requestCtx, cancel = boundedDaemonCleanup(cfg.StopGrace)
			defer cancel()
		}
		var process app.Process
		var err error
		switch {
		case len(argv) != 0:
			process, err = client.Start(requestCtx, daemon.StartRequest{Name: name, Scope: selection.scope, Source: "ad_hoc", Root: manifest.root, Argv: argv, Cwd: cwd, Env: os.Environ(), TTY: cmd.Bool("tty"), Attached: attached})
		case declared:
			process, err = client.Start(requestCtx, daemon.StartRequest{Name: name, Scope: selection.scope, Source: definition.Source, Root: manifest.root, Argv: definition.Argv, Cwd: definition.Cwd, Env: manifestEnvironment(manifest, definition), Ready: readinessConfig(definition), TTY: definition.TTY, Restart: protocolRestartPolicy(definition), Attached: attached, EnvFingerprint: manifestEnvFingerprint(manifest, name)})
		default:
			process, err = client.Start(requestCtx, daemon.StartRequest{Name: name, Scope: selection.scope, Root: manifest.root, Cwd: current.Cwd, Attached: attached})
		}
		return process, daemonCancellationError("start", err)
	}
	if cmd.Bool("detach") {
		process, startErr := launch(false)
		if startErr != nil {
			if isNameInUse(startErr) || errors.Is(startErr, app.ErrNameInUse) {
				return fmt.Errorf("%s is already running; join it with %s or stop it with %s", name, projectCommand(selection.selector, "attach "+name), projectCommand(selection.selector, "stop "+name))
			}
			return startErr
		}
		result := runResult{Name: process.Name, SessionID: process.SessionID, PID: process.PID, Cursor: protocol.Cursor(process.LaunchCursor)}
		if process.Source != "" && process.Source != "ad_hoc" {
			result.Source, result.Argv, result.Outcome = process.Source, append([]string(nil), process.Argv...), "started"
			if process.Readiness == nil || process.Readiness.State == app.ReadinessRunningUnverified {
				result.Outcome, result.Readiness = "running_unverified", "running_unverified"
			} else {
				result.Readiness = process.Readiness.State
			}
		}
		if cmd.Bool("json") {
			return encodeJSON(writer, result)
		}
		if result.Source != "" {
			_, err := fmt.Fprintf(writer, "started %s (PID %d, cursor %d, source=%s, argv=%s, outcome=%s, readiness=%s)\n", process.Name, process.PID, process.LaunchCursor, result.Source, shellJoin(result.Argv), result.Outcome, result.Readiness)
			return err
		}
		_, err := fmt.Fprintf(writer, "started %s (PID %d, cursor %d)\n", process.Name, process.PID, process.LaunchCursor)
		return err
	}
	if cmd.Bool("json") {
		return newCLIUsageError(errors.New("--json is supported only with --detach"))
	}
	var after *protocol.Cursor
	// After is the last consumed cursor; NextCursor is the next cursor the launch
	// may assign. Start immediately before it to avoid retained replay without
	// asking the daemon for a cursor that is still in the future. Cursors are
	// zero-based and After is exclusive, so a record that retained nothing must
	// stay nil: after=0 would swallow the new incarnation's first entry.
	if getErr == nil && current.NextCursor > 0 {
		value := protocol.Cursor(current.NextCursor - 1)
		after = &value
	}
	follower, err := client.Follow(ctx, daemon.FollowRequest{Name: name, Scope: selection.scope, Cwd: manifest.root, After: after, UntilExit: true, Stream: protocol.StreamBoth, MaxEntries: cfg.ReadEntries, MaxBytes: int(cfg.ReadBytes)})
	if err != nil {
		return daemonCancellationError("follow", err)
	}
	defer follower.Close()
	var localInput *ttyInput
	if wantTTY {
		inputRequest := ttyInputRequest(name, manifest.root, definition, argv)
		inputRequest.Scope = selection.scope
		if len(argv) != 0 {
			inputRequest.Cwd, inputRequest.Root, inputRequest.Argv, inputRequest.Source = cwd, manifest.root, append([]string(nil), argv...), "ad_hoc"
		}
		if declared {
			inputRequest.Cwd, inputRequest.Root = definition.Cwd, manifest.root
		}
		if len(argv) == 0 && !declared && getErr == nil {
			inputRequest.Cwd = current.Cwd
		}
		client.SetEventOperation("input", daemon.NewOperationID(), "cli")
		session, attachErr := client.InputAttach(ctx, inputRequest)
		if attachErr != nil {
			return daemonCancellationError("input attach", attachErr)
		}
		localInput, err = newTTYInput(session, errWriter)
		if err != nil {
			_ = session.Release()
			return err
		}
		if err = writeTTYAttachedNotice(errWriter, localInput.terminal); err != nil {
			localInput.close()
			return err
		}
		localInput.start()
		defer localInput.close()
		writer, errWriter = attachedDisplayWriters(writer, errWriter, localInput.terminal)
	}
	// Register before launch so a signal during the start-to-follow handoff is
	// queued and applied to this incarnation once launch completes. The bridge
	// channel must cover the same window or SIGTERM can be mistaken for an
	// independent context cancellation and detach the client.
	if !earlySignals {
		registerFollowSignals(signals)
	}
	bridgedSignals := make(chan os.Signal, 4)
	registerRunBridgeSignals(bridgedSignals)
	defer signal.Stop(bridgedSignals)
	launched, err := launch(true)
	if err != nil {
		if isNameInUse(err) || errors.Is(err, app.ErrNameInUse) {
			return fmt.Errorf("%s is already running; join it with %s or stop it with %s", name, projectCommand(selection.selector, "attach "+name), projectCommand(selection.selector, "stop "+name))
		}
		return err
	}
	// The top-level command context is also canceled by the process signal
	// bridge, so only an independent cancellation may detach. Observe those
	// signals on a dedicated channel instead of waiting for the follow loop to
	// classify one: the loop can be blocked writing child output to a stalled
	// consumer, and a SIGTERM that lost that race would exit 0 with a detach
	// notice while the child kept running.
	followCtx, cancelFollow := context.WithCancel(context.Background())
	defer cancelFollow()
	localInput.cancelOnDetach(followCtx, cancelFollow)
	go func() {
		select {
		case <-ctx.Done():
			timer := time.NewTimer(25 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-bridgedSignals:
			case <-followCtx.Done():
			case <-timer.C:
				cancelFollow()
			}
		case <-followCtx.Done():
		}
	}()
	stopGrace := cfg.StopGrace
	if launched.StopGrace > 0 || !launched.StopGraceInherited {
		stopGrace = launched.StopGrace
	}
	terminal, detached := errors.New("attached run terminal"), errors.New("attached run detached")
	var exit *output.Exit
	interrupted, noticed := false, false
	// Every path that gives up the stream while the child keeps running says so
	// exactly once, including transport loss: a bare exit 0 is indistinguishable
	// from the child having finished successfully.
	notifyDetached := func() {
		if noticed {
			return
		}
		noticed = true
		_, _ = fmt.Fprintf(errWriter, "detached from %s; it keeps running (%s)\n", name, projectCommand(selection.selector, "attach "+name))
	}
	_, _, loopErr := followLoop(followCtx, follower, signals, func(event output.Event) error {
		if event.Exit != nil {
			exit = event.Exit
			return terminal
		}
		if event.Read == nil {
			return nil
		}
		for _, entry := range event.Read.Entries {
			if err := writeAttachedEntry(writer, errWriter, entry); err != nil {
				notifyDetached()
				return detached
			}
		}
		return nil
	}, func(sig os.Signal) (bool, error) {
		switch sig {
		case syscall.SIGHUP:
			notifyDetached()
			return true, nil
		case os.Interrupt:
			if interruptStopsAttachedRun() {
				return false, stopInterruptedRun(client, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: manifest.root}, stopGrace)
			}
			if !interrupted {
				interrupted = true
				if err := client.ControlSignal(ctx, daemon.SignalRequest{Name: name, Scope: selection.scope, Cwd: manifest.root, Signal: "SIGINT", Control: true}); err != nil && !errors.Is(err, app.ErrNotRunning) {
					return false, daemonCancellationError("signal", err)
				}
				_, err := fmt.Fprintf(errWriter, "interrupt sent to %s; press Ctrl+C again to stop\n", name)
				return false, err
			}
			stopCtx, cancel := boundedDaemonCleanup(stopGrace)
			defer cancel()
			err := client.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
			if err != nil {
				return false, fmt.Errorf("daemon stop request: %w", err)
			}
			return false, nil
		case syscall.SIGTERM:
			stopCtx, cancel := boundedDaemonCleanup(stopGrace)
			defer cancel()
			err := client.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
			if err != nil {
				return false, fmt.Errorf("daemon stop request: %w", err)
			}
			return false, nil
		default:
			return false, nil
		}
	})
	if errors.Is(loopErr, detached) {
		return nil
	}
	if exit == nil && !errors.Is(loopErr, terminal) {
		if loopErr == nil {
			notifyDetached()
			return nil
		}
		return loopErr
	}
	if exit == nil {
		return nil
	}
	status := exit.Code
	if exit.SignalNumber > 0 {
		status = 128 + exit.SignalNumber
		_, _ = fmt.Fprintf(errWriter, "%s exited with code %d\n", name, status)
	}
	// The child publishes its exit before the daemon records a successor, so a
	// single read always loses that race. Poll briefly, and only while a
	// scheduled successor is still possible, so a clean exit is never delayed.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		process, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: manifest.root})
		if getErr != nil || process.Restart != app.RestartOnFailure || status == 0 {
			break
		}
		if process.NextLaunchAt != nil {
			_, _ = fmt.Fprintf(errWriter, "%s exited with code %d; on-failure restart scheduled, follow it with %s\n", name, status, projectCommand(selection.selector, "attach "+name))
			break
		}
		if app.IsActiveState(process.State) || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status == 0 {
		return nil
	}
	return urfavecli.Exit("", status)
}

func listCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, errWriters ...io.Writer) error {
	errWriter := io.Discard
	if len(errWriters) != 0 && errWriters[0] != nil {
		errWriter = errWriters[0]
	}
	if err := requireNoArgs(cmd, "list"); err != nil {
		return err
	}
	if cmd.IsSet("port") {
		return listPortLookupCommand(ctx, cmd, version, buildTime, writer, errWriter)
	}
	processes, warnings, err := projectProcessList(ctx, cmd, version, buildTime, cmd.Bool("all"))
	if err != nil {
		return err
	}
	if !cmd.Bool("json") {
		if err := writeStartupWarnings(errWriter, warnings); err != nil {
			return err
		}
	}
	if cmd.Bool("json") {
		return encodeJSON(writer, processListJSON(processes, warnings))
	}
	root := ""
	if len(processes) == 0 {
		if selection, selectionErr := selectedProjectDirectory(cmd); selectionErr == nil {
			root = selection.root
		}
	}
	return renderListHuman(writer, processes, cmd.Bool("all"), cmd.Bool("full"), root)
}

func listPortLookupCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	port := cmd.Int("port")
	if port < 1 || port > 65535 {
		return newCLIUsageError(errors.New("--port must be between 1 and 65535"))
	}
	if cmd.Bool("global") || cmd.IsSet("global") || rawScopeFlag(cmd, "global", "g") {
		return newCLIUsageError(errors.New("hum list --port does not accept --global; it already searches every scope"))
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	if selection.scope == app.ScopeGlobal {
		return newCLIUsageError(errors.New("hum list --port does not accept --global; it already searches every scope"))
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	result, err := client.PortLookup(ctx, daemon.PortLookupRequest{Port: port})
	if err != nil {
		return err
	}
	warnings := client.StartupWarnings()
	if cmd.Bool("json") {
		processes := make([]listProcessJSON, 0, len(result.Processes))
		for _, process := range result.Processes {
			processes = append(processes, processJSON(process))
		}
		return encodeJSON(writer, listJSON{Processes: processes, Incomplete: result.Incomplete, Warnings: warnings})
	}
	if err := writeStartupWarnings(errWriter, warnings); err != nil {
		return err
	}
	return renderPortLookupHuman(writer, port, result.Processes, result.Incomplete)
}

func projectProcessList(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, all bool) ([]app.Process, []protocol.StartupWarning, error) {
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return nil, nil, err
	}
	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return nil, nil, err
		}
	}
	manifest.selector = selection.selector
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return nil, nil, err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if !daemonUnavailable(err) {
			return nil, nil, err
		}
		processes := make([]app.Process, 0, len(manifest.defs))
		for _, definition := range manifest.defs {
			processes = append(processes, manifestProcess(definition, manifest.root))
		}
		return processes, nil, nil
	}
	defer client.Close()
	processes, err := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: selection.cwd, All: all, IncludeCompleted: true})
	if err != nil {
		return nil, nil, err
	}
	return mergeManifestProcesses(manifest, processes), client.StartupWarnings(), nil
}

func processListJSON(processes []app.Process, warnings []protocol.StartupWarning) listJSON {
	items := make([]listProcessJSON, 0, len(processes))
	for _, process := range processes {
		items = append(items, processJSON(process))
	}
	return listJSON{Processes: items, Warnings: warnings}
}

func statusCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, errWriters ...io.Writer) error {
	errWriter := io.Discard
	if len(errWriters) != 0 && errWriters[0] != nil {
		errWriter = errWriters[0]
	}
	args := cmd.Args().Slice()
	if len(args) > 1 {
		return newCLIUsageError(errors.New("status accepts at most one process name"))
	}
	if len(args) == 0 {
		processes, warnings, err := projectProcessList(ctx, cmd, version, buildTime, false)
		if err != nil {
			return err
		}
		if cmd.Bool("json") {
			return encodeJSON(writer, processListJSON(processes, warnings))
		}
		if err := writeStartupWarnings(errWriter, warnings); err != nil {
			return err
		}
		root := ""
		if len(processes) == 0 {
			if selection, selectionErr := selectedProjectDirectory(cmd); selectionErr == nil {
				root = selection.root
			}
		}
		return renderStatusSummaryHuman(writer, processes, root)
	}
	name := args[0]
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		if daemonUnavailable(err) {
			if definition, ok := manifest.byName[name]; ok {
				process := manifestProcess(definition, manifest.root)
				if cmd.Bool("json") {
					return encodeJSON(writer, statusJSONFor(process))
				}
				return renderStatusHuman(writer, process)
			}
			return newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(manifest.selector)))
		}
		return err
	}
	defer client.Close()
	process, err := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: cwd, Ports: true})
	warnings := client.StartupWarnings()
	if !cmd.Bool("json") {
		if warningErr := writeStartupWarnings(errWriter, warnings); warningErr != nil {
			return warningErr
		}
	}
	if err != nil {
		if !isNotFound(err) {
			return err
		}
		definition, declared := manifest.byName[name]
		if !declared {
			err = suggestDeclaredName(err, manifest, name)
			return wrapUserFacingError(err, crossScopeNotFoundMessage(err, "status "+name))
		}
		// A declared process that has never launched has no daemon record yet;
		// report it stopped, exactly as list does, instead of a raw lookup error.
		process = manifestProcess(definition, manifest.root)
	}
	if cmd.Bool("json") {
		result := statusJSONFor(process)
		result.Warnings = warnings
		return encodeJSON(writer, result)
	}
	return renderStatusHuman(writer, process)
}

// logReadBounds keeps bounded reads newest-first by selecting the configured
// default entry window as a tail when no cursor or explicit tail was supplied.
// Follow requests retain their existing initial-read bounds and delivery.
func logReadBounds(after *protocol.Cursor, tail, defaultEntries int, tailSet, follow bool) (int, int) {
	if follow {
		return tail, defaultEntries
	}
	if after == nil && !tailSet && tail == 0 {
		tail = defaultEntries
	}
	if tail > 0 {
		// A tail is already an entry bound. Leave MaxEntries unset so the ring
		// can honor a requested tail larger than its ordinary default cap.
		return tail, 0
	}
	return tail, defaultEntries
}

func attachCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	args := cmd.Args().Slice()
	if len(args) == 0 {
		return newCLIUsageError(errors.New("attach requires a process name"))
	}
	if len(args) != 1 {
		return newCLIUsageError(errors.New("attach accepts exactly one process name"))
	}
	tail := cmd.Int("tail")
	if tail < 0 {
		return newCLIUsageError(errors.New("tail must not be negative"))
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			return newCLIUnavailableError(newUserFacingError(runUnavailableMessage))
		}
		return err
	}
	defer client.Close()

	signals := notifyFollowSignals()
	defer signal.Stop(signals)

	name := args[0]
	process, err := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: selection.root})
	if err != nil {
		if isNotFound(err) {
			return inputNotFoundError(name, selection.selector)
		}
		return err
	}
	if !app.IsActiveState(process.State) {
		return inputSessionNotRunningError(name, selection.selector)
	}
	if err := validateTTYRequest(process.TTY); err != nil {
		return fmt.Errorf("process %q: %w", name, err)
	}

	root := process.Root
	if root == "" {
		root = selection.root
	}
	inputCwd := process.Cwd
	if inputCwd == "" {
		inputCwd = root
	}
	var localInput *ttyInput
	if process.TTY {
		inputRequest := ttyInputRequest(name, inputCwd, project.Definition{}, nil)
		inputRequest.Scope = selection.scope
		inputRequest.Root = root
		inputRequest.Cwd = inputCwd
		inputRequest.Argv = nil
		inputRequest.Source = ""
		inputRequest.Ready = nil
		client.SetEventOperation("input", daemon.NewOperationID(), "cli")
		session, attachErr := client.InputAttach(ctx, inputRequest)
		if attachErr != nil {
			if !isInputConflict(attachErr) {
				return daemonCancellationError("input attach", attachErr)
			}
			if _, writeErr := fmt.Fprintln(errWriter, "tty input is already owned; following output only"); writeErr != nil {
				return writeErr
			}
		} else {
			localInput, err = newTTYInput(session, errWriter)
			if err != nil {
				_ = session.Release()
				return err
			}
			if writeErr := writeTTYAttachedNotice(errWriter, localInput.terminal); writeErr != nil {
				localInput.close()
				return writeErr
			}
			localInput.start()
			defer localInput.close()
			writer, errWriter = attachedDisplayWriters(writer, errWriter, localInput.terminal)
		}
	}
	followCtx, cancelFollow := context.WithCancel(ctx)
	defer cancelFollow()
	localInput.cancelOnDetach(followCtx, cancelFollow)

	replayTail := tail
	if !cmd.IsSet("tail") {
		replayTail = cfg.ReadEntries
	}
	var snapshot, replayOldest *protocol.Cursor
	if replayTail > 0 {
		metadata, metadataErr := client.Output(ctx, daemon.OutputRequest{
			Name: name, Scope: selection.scope, Cwd: root, Tail: 1, Stream: protocol.StreamBoth,
			MaxEntries: 1, MaxBytes: int(cfg.ReadBytes),
		})
		if metadataErr != nil {
			return metadataErr
		}
		if metadata.Latest != nil {
			cursor := protocol.Cursor(*metadata.Latest)
			snapshot = &cursor
		}
		if metadata.Oldest != nil {
			cursor := protocol.Cursor(*metadata.Oldest)
			replayOldest = &cursor
		}
	} else if process.NextCursor != 0 {
		cursor := protocol.Cursor(process.NextCursor - 1)
		snapshot = &cursor
	}
	// Subscribe at the snapshot boundary before paging retained output. This
	// buffers newer output without subjecting an exact tail to one response's
	// byte cap, and avoids a gap between replay and live delivery.
	follower, err := client.Follow(ctx, daemon.FollowRequest{
		Name: name, Scope: selection.scope, Cwd: root, After: snapshot, Stream: protocol.StreamBoth,
		MaxEntries: cfg.ReadEntries, MaxBytes: int(cfg.ReadBytes),
	})
	if err != nil {
		return daemonCancellationError("follow", err)
	}
	defer follower.Close()
	live, cancelLive := bufferFollower(follower, 16)
	defer cancelLive()

	expectedReplay := 0
	if snapshot != nil && replayOldest != nil {
		expectedReplay = replayTail
		retainedAtSnapshot := uint64(*snapshot) - uint64(*replayOldest) + 1
		if retainedAtSnapshot < uint64(expectedReplay) {
			expectedReplay = int(retainedAtSnapshot)
		}
	}
	var replay []output.Entry
	var pageAfter *protocol.Cursor
	for snapshot != nil && replayTail > 0 {
		page, readErr := client.Output(ctx, daemon.OutputRequest{
			Name: name, Scope: selection.scope, Cwd: root, After: pageAfter, Stream: protocol.StreamBoth,
			MaxEntries: cfg.ReadEntries, MaxBytes: int(cfg.ReadBytes),
		})
		if readErr != nil {
			return readErr
		}
		for _, entry := range page.Entries {
			if protocol.Cursor(entry.Cursor) <= *snapshot {
				replay = append(replay, entry)
				if len(replay) > replayTail {
					replay = replay[len(replay)-replayTail:]
				}
			}
		}
		if page.Next == nil {
			break
		}
		next := protocol.Cursor(*page.Next)
		if next >= *snapshot || !page.More {
			break
		}
		if pageAfter != nil && next <= *pageAfter {
			return errors.New("attach retained-output replay made no progress")
		}
		pageAfter = &next
	}
	if len(replay) != expectedReplay {
		return errors.New("attach retained output changed during replay; reconnect to continue")
	}
	for _, entry := range replay {
		if err := writeAttachedEntry(writer, errWriter, entry); err != nil {
			return err
		}
	}

	return bufferedFollowLoop(followCtx, follower, signals, live, func(event output.Event) error {
		if event.Read == nil {
			return nil
		}
		if event.Read.Truncated {
			return errors.New("attach live output was truncated; reconnect to continue")
		}
		for _, entry := range event.Read.Entries {
			if err := writeAttachedEntry(writer, errWriter, entry); err != nil {
				return err
			}
		}
		return nil
	})
}

// logsSinceMilliseconds validates the CLI duration before any daemon contact.
// The wire protocol carries milliseconds; ceiling the conversion keeps the
// requested inclusive window from becoming narrower due to truncation.
func logsSinceMilliseconds(cmd *urfavecli.Command) (int64, error) {
	if !cmd.IsSet("since") {
		return 0, nil
	}
	value, err := time.ParseDuration(cmd.String("since"))
	if err != nil {
		return 0, newCLIUsageError(fmt.Errorf("since must be a valid duration: %w", err))
	}
	return sinceDurationMilliseconds(value)
}

// sinceDurationMilliseconds rejects flag input before any daemon contact, so
// every diagnostic it returns is classified as usage rather than an
// unexpected local failure.
func sinceDurationMilliseconds(value time.Duration) (int64, error) {
	if value <= 0 {
		return 0, newCLIUsageError(newUserFacingError("since must be positive"))
	}
	milliseconds := int64(value / time.Millisecond)
	if value%time.Millisecond != 0 {
		if milliseconds >= protocol.MaxDurationMilliseconds {
			return 0, newCLIUsageError(newUserFacingError("since duration is too large"))
		}
		milliseconds++
	}
	if milliseconds <= 0 || milliseconds > protocol.MaxDurationMilliseconds {
		return 0, newCLIUsageError(newUserFacingError("since duration is too large"))
	}
	return milliseconds, nil
}

// logsSinceCutoff captures the one immutable cutoff shared by every daemon
// request made for this top-level logs invocation, including aggregate reads
// and followers.
func logsSinceCutoff(cmd *urfavecli.Command) (time.Time, error) {
	milliseconds, err := logsSinceMilliseconds(cmd)
	if err != nil || milliseconds == 0 {
		return time.Time{}, err
	}
	return time.Now().Add(-time.Duration(milliseconds) * time.Millisecond), nil
}

func sinceCutoffUnixNano(cutoff time.Time) int64 {
	if cutoff.IsZero() {
		return 0
	}
	return cutoff.UnixNano()
}

func logsMatchContext(cmd *urfavecli.Command) (int, error) {
	contextEntries := cmd.Int("context")
	if contextEntries < 0 {
		return 0, newCLIUsageError(errors.New("context must not be negative"))
	}
	if !cmd.IsSet("context") {
		return 0, nil
	}
	if cmd.String("match") == "" {
		return 0, newCLIUsageError(errors.New("context requires a non-empty match"))
	}
	if cmd.Bool("follow") {
		return 0, newCLIUsageError(errors.New("context is only supported for bounded reads, not --follow"))
	}
	return contextEntries, nil
}

func logsCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	args := cmd.Args().Slice()
	if cmd.IsSet("session-id") {
		if !cmd.IsSet("after-cursor") {
			return newCLIUsageError(errors.New("logs --session-id requires --after-cursor"))
		}
		if len(args) != 1 {
			return newCLIUsageError(errors.New("logs --session-id requires exactly one process name"))
		}
		if cmd.String("session-id") == "" {
			return newCLIUsageError(errors.New("session-id must not be empty"))
		}
	}
	if len(args) != 1 {
		return aggregateLogsCommand(ctx, cmd, version, buildTime, writer, errWriter, args)
	}
	stream := cmd.String("stream")
	if stream != "stdout" && stream != "stderr" && stream != "system" && stream != "both" {
		return newCLIUsageError(fmt.Errorf("stream must be one of stdout, stderr, system, or both: %q", stream))
	}
	tail := cmd.Int("tail")
	if tail < 0 {
		return newCLIUsageError(errors.New("tail must not be negative"))
	}
	limitBytes := cmd.Int("limit-bytes")
	if limitBytes < 0 {
		return newCLIUsageError(errors.New("limit-bytes must not be negative"))
	}
	contextEntries, err := logsMatchContext(cmd)
	if err != nil {
		return err
	}
	sinceCutoff, err := logsSinceCutoff(cmd)
	if err != nil {
		return err
	}
	name := args[0]
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	var client *daemon.Client
	if cmd.Bool("follow") {
		client, err = runDaemonClient(ctx, cfg)
	} else {
		client, err = daemonClient(ctx, cfg)
	}
	if err != nil {
		if daemonUnavailable(err) {
			if definition, ok := manifest.byName[name]; ok {
				return newCLIUnavailableError(manifestUnavailableMessage(definition, manifest.selector))
			}
			return newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(manifest.selector)))
		}
		return err
	}
	defer client.Close()
	maxBytes := int(cfg.ReadBytes)
	if limitBytes != 0 {
		maxBytes = limitBytes
	}
	var after *protocol.Cursor
	if cmd.IsSet("after-cursor") {
		cursor := protocol.Cursor(cmd.Uint64("after-cursor"))
		after = &cursor
	}
	requestTail, maxEntries := logReadBounds(after, tail, cfg.ReadEntries, cmd.IsSet("tail"), cmd.Bool("follow"))
	request := daemon.OutputRequest{
		Name: name, Scope: selection.scope, Cwd: cwd, After: after, SessionID: cmd.String("session-id"), SinceUnixNano: sinceCutoffUnixNano(sinceCutoff), Tail: requestTail, Stream: protocol.Stream(stream), Match: cmd.String("match"), Context: contextEntries,
		MaxEntries: maxEntries, MaxBytes: maxBytes,
	}
	if cmd.Bool("follow") {
		signals := notifyFollowSignals()
		defer signal.Stop(signals)
		follower, err := client.Follow(ctx, daemon.FollowRequest{
			Name: request.Name, Scope: request.Scope, Cwd: request.Cwd, After: request.After, SessionID: request.SessionID, SinceUnixNano: request.SinceUnixNano, Tail: request.Tail, Stream: request.Stream,
			Match: request.Match, MaxEntries: request.MaxEntries, MaxBytes: request.MaxBytes,
		})
		if err != nil {
			return crossScopeNotFoundError(daemonCancellationError("follow", err), "logs "+name)
		}
		defer follower.Close()
		if process, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: cwd}); getErr == nil && !app.IsActiveState(process.State) {
			message := logsWaitingMessage(name, process, manifest)
			if cmd.Bool("json") {
				err = encodeJSON(writer, eventJSON(name, output.Event{Read: &output.ReadResult{Entries: []output.Entry{{Stream: output.System, Time: time.Now(), Text: message}}}}))
			} else {
				_, err = io.WriteString(writer, message)
			}
			if err != nil {
				return err
			}
		}
		_, _, err = followLoop(ctx, follower, signals, func(event output.Event) error {
			if cmd.Bool("json") {
				return encodeJSON(writer, eventJSON(name, event))
			}
			if event.Read == nil {
				return nil
			}
			return writeLogEntries(writer, event.Read.Entries)
		}, func(sig os.Signal) (bool, error) {
			if sig == os.Interrupt || sig == syscall.SIGTERM || sig == syscall.SIGHUP {
				return true, nil
			}
			return false, nil
		})
		return err
	}
	result, err := client.Output(ctx, request)
	if err != nil {
		return crossScopeNotFoundError(err, "logs "+name)
	}
	return writeBoundedLogs(writer, errWriter, result, cmd.Bool("json"))
}

func writeBoundedLogs(writer, errWriter io.Writer, result output.ReadResult, jsonOutput bool) error {
	if jsonOutput {
		return encodeJSON(writer, protocol.NewOutputResponse(outputJSON(result)))
	}
	if err := writeLogEntries(writer, result.Entries); err != nil {
		return err
	}
	if len(result.Entries) > 0 && !strings.HasSuffix(result.Entries[len(result.Entries)-1].Text, "\n") {
		if _, err := io.WriteString(writer, "\n"); err != nil {
			return err
		}
	}
	return writeCursorTrailer(errWriter, result)
}

type aggregateLogFollowerResult struct {
	index int
	event output.Event
	err   error
}

func aggregateLogsCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer, args []string) error {
	stream := cmd.String("stream")
	if stream != "stdout" && stream != "stderr" && stream != "system" && stream != "both" {
		return newCLIUsageError(fmt.Errorf("stream must be one of stdout, stderr, system, or both: %q", stream))
	}
	tail := cmd.Int("tail")
	if tail < 0 {
		return newCLIUsageError(errors.New("tail must not be negative"))
	}
	limitBytes := cmd.Int("limit-bytes")
	if limitBytes < 0 {
		return newCLIUsageError(errors.New("limit-bytes must not be negative"))
	}
	contextEntries, err := logsMatchContext(cmd)
	if err != nil {
		return err
	}
	sinceCutoff, err := logsSinceCutoff(cmd)
	if err != nil {
		return err
	}

	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(args) > 0 {
		if duplicate := duplicateLogName(args); duplicate != "" {
			return newCLIUsageError(fmt.Errorf("logs contains duplicate process name %q", duplicate))
		}
	}
	if cmd.IsSet("after-cursor") {
		return newCLIUsageError(errors.New("logs --after-cursor is only supported for one explicit process name"))
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd

	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		if len(args) == 0 {
			// The no-name form is intentionally strict: it has the same definition
			// set as up, rather than falling back to an ad-hoc session.
			if selection.hasManifest {
				manifest, err = loadManifestSelection(ctx, selection)
			} else {
				manifest, err = loadManifest(ctx, cwd)
			}
		} else {
			manifest, err = loadManifestOrEmptySelection(ctx, selection)
		}
	}
	if err != nil {
		return projectGuidanceError(err, selection.selector)
	}
	manifest.selector = selection.selector
	names := append([]string(nil), args...)
	if len(args) == 0 {
		names = make([]string, 0, len(manifest.defs))
		for _, definition := range manifest.defs {
			names = append(names, definition.Name)
		}
	}
	if len(names) == 0 {
		return newCLIUsageError(newUserFacingError(fmt.Sprintf("No process declarations resolve for logs. Define processes in %s or run %s.", manifestDisplayName(manifest), projectCommand(selection.selector, "init"))))
	}

	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	maxBytes := int(cfg.ReadBytes)
	if limitBytes != 0 {
		maxBytes = limitBytes
	}
	requestTail, maxEntries := logReadBounds(nil, tail, cfg.ReadEntries, cmd.IsSet("tail"), cmd.Bool("follow"))
	request := daemon.OutputRequest{
		Scope: selection.scope, Cwd: cwd, SinceUnixNano: sinceCutoffUnixNano(sinceCutoff), Tail: requestTail, Stream: protocol.Stream(stream), Match: cmd.String("match"), Context: contextEntries,
		MaxEntries: maxEntries, MaxBytes: maxBytes,
	}
	var client *daemon.Client
	if cmd.Bool("follow") {
		client, err = runDaemonClient(ctx, cfg)
	} else {
		client, err = daemonClient(ctx, cfg)
	}
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		if cmd.Bool("follow") || cmd.Bool("json") || !daemonUnavailable(err) {
			return err
		}
		return renderAggregateLogsUnavailable(writer, errWriter, false, names, manifest)
	}
	defer client.Close()
	if cmd.Bool("follow") {
		return aggregateLogsFollow(ctx, cmd, client, request, names, manifest, writer, errWriter)
	}
	return aggregateLogsRead(ctx, cmd, client, request, names, manifest, writer, errWriter)
}

func aggregateLogNamedError(name string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", name, err)
}

func duplicateLogName(names []string) string {
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, ok := seen[name]; ok {
			return name
		}
		seen[name] = struct{}{}
	}
	return ""
}

func renderAggregateLogsUnavailable(writer, errWriter io.Writer, jsonOutput bool, names []string, manifest manifestState) error {
	renderer := newAggregateLogRenderer(writer, errWriter, jsonOutput)
	var firstErr error
	for _, name := range names {
		nameErr := newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(manifest.selector)))
		if definition, ok := manifest.byName[name]; ok {
			nameErr = newCLIUnavailableError(manifestUnavailableMessage(definition, manifest.selector))
		}
		if firstErr == nil {
			firstErr = aggregateLogNamedError(name, nameErr)
		}
		if err := renderer.writeError(name, aggregateLogWireError(nameErr)); err != nil {
			return err
		}
	}
	return firstErr
}

func aggregateLogsRequest(request daemon.OutputRequest, name string) daemon.OutputRequest {
	request.Name = name
	return request
}

func aggregateLogsFollowRequest(request daemon.OutputRequest, name string) daemon.FollowRequest {
	return daemon.FollowRequest{
		Name: name, Scope: request.Scope, Cwd: request.Cwd, After: request.After, SinceUnixNano: request.SinceUnixNano,
		Tail: request.Tail, Stream: request.Stream, Match: request.Match, MaxEntries: request.MaxEntries, MaxBytes: request.MaxBytes,
	}
}

// aggregateLogRead is one name's successful retained read, held so human output
// can interleave every name's entries before printing the cursor trailers.
type aggregateLogRead struct {
	name   string
	result output.ReadResult
}

// aggregateLogsRead reads each name independently. JSON emits one event per name
// in name order. Human output prints error and not-launched lines first, then
// every name's entries merged by time, then each name's cursor trailer.
func aggregateLogsRead(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, request daemon.OutputRequest, names []string, manifest manifestState, writer, errWriter io.Writer) error {
	jsonOutput := cmd.Bool("json")
	renderer := newAggregateLogRenderer(writer, errWriter, jsonOutput)
	var firstErr error
	var reads []aggregateLogRead
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := client.Output(ctx, aggregateLogsRequest(request, name))
		if err != nil {
			if aggregateLogFatalError(err) {
				return err
			}
			if _, declared := manifest.byName[name]; declared && isNotFound(err) {
				// A declared name with no daemon record yet (never launched, or
				// skipped behind a blocked dependency) is not a real failure: it
				// must not print a not_found error to both stdout and stderr, or
				// fail the aggregate when every other name succeeds.
				if writeErr := renderer.writeNotLaunched(name); writeErr != nil {
					return writeErr
				}
				continue
			}
			if firstErr == nil {
				firstErr = aggregateLogNamedError(name, err)
			}
			if writeErr := renderer.writeError(name, aggregateLogWireError(err)); writeErr != nil {
				return writeErr
			}
			continue
		}
		if !jsonOutput {
			reads = append(reads, aggregateLogRead{name: name, result: result})
			continue
		}
		if err := renderer.writeEvent(name, output.Event{Read: &result}); err != nil {
			return err
		}
	}
	if err := writeInterleavedLogEntries(writer, renderer.colors, reads, request.Context > 0); err != nil {
		return err
	}
	for _, read := range reads {
		if err := renderer.writeCursor(read.name, read.result); err != nil {
			return err
		}
	}
	return firstErr
}

// writeInterleavedLogEntries prints every name's entries in time order, ties
// broken by name, then cursor. With match context, a run of consecutive cursors
// from one name is a context group: it stays contiguous and is placed by its
// first entry's time. A stream filter can hide the entries that join a group,
// so such a group may be placed as several runs.
func writeInterleavedLogEntries(w io.Writer, colors colorPolicy, reads []aggregateLogRead, grouped bool) error {
	type run struct {
		name    string
		entries []output.Entry
	}
	var runs []run
	for _, read := range reads {
		entries := read.result.Entries
		for len(entries) > 0 {
			size := 1
			for grouped && size < len(entries) && entries[size].Cursor == entries[size-1].Cursor+1 {
				size++
			}
			runs = append(runs, run{name: read.name, entries: entries[:size]})
			entries = entries[size:]
		}
	}
	sort.SliceStable(runs, func(i, j int) bool {
		a, b := runs[i].entries[0], runs[j].entries[0]
		if !a.Time.Equal(b.Time) {
			return a.Time.Before(b.Time)
		}
		if runs[i].name != runs[j].name {
			return runs[i].name < runs[j].name
		}
		return a.Cursor < b.Cursor
	})
	for _, run := range runs {
		for _, entry := range run.entries {
			if err := writeAggregateLogEntry(w, colors, run.name, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

type aggregateLogsFollowOptions struct {
	ready           chan<- struct{}
	signals         chan os.Signal
	suppressWaiting bool
	onEvent         func(string, output.Event)
	onSignal        func(os.Signal)
}

func aggregateLogsFollow(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, request daemon.OutputRequest, names []string, manifest manifestState, writer, errWriter io.Writer) error {
	return aggregateLogsFollowWithOptions(ctx, cmd, client, request, names, manifest, writer, errWriter, aggregateLogsFollowOptions{})
}

func aggregateLogsFollowWithOptions(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, request daemon.OutputRequest, names []string, manifest manifestState, writer, errWriter io.Writer, options aggregateLogsFollowOptions) error {
	renderer := newAggregateLogRenderer(writer, errWriter, cmd.Bool("json"))
	signals := options.signals
	if signals == nil {
		signals = notifyFollowSignals()
		defer signal.Stop(signals)
	}

	followCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	followers := make([]*daemon.Follower, len(names))
	var readers sync.WaitGroup
	var closeOnce sync.Once
	closeAll := func() {
		closeOnce.Do(func() {
			cancel()
			for _, follower := range followers {
				if follower != nil {
					_ = follower.Close()
				}
			}
			readers.Wait()
		})
	}
	defer closeAll()

	var firstErr error
	for index, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		follower, err := client.Follow(ctx, aggregateLogsFollowRequest(request, name))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if aggregateLogFatalError(err) {
				return err
			}
			if firstErr == nil {
				firstErr = aggregateLogNamedError(name, err)
			}
			if writeErr := renderer.writeError(name, aggregateLogWireError(err)); writeErr != nil {
				return writeErr
			}
			continue
		}
		followers[index] = follower
	}

	// Match the single-name follow lifecycle message without changing the
	// fixed membership selected before the daemon was contacted.
	for index, follower := range followers {
		if follower == nil || options.suppressWaiting {
			continue
		}
		name := names[index]
		process, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: request.Scope, Cwd: request.Cwd})
		if getErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if aggregateLogFatalError(getErr) {
				return getErr
			}
			if firstErr == nil {
				firstErr = aggregateLogNamedError(name, getErr)
			}
			if writeErr := renderer.writeError(name, aggregateLogWireError(getErr)); writeErr != nil {
				return writeErr
			}
			_ = follower.Close()
			followers[index] = nil
			continue
		}
		if app.IsActiveState(process.State) {
			continue
		}
		message := logsWaitingMessage(name, process, manifest)
		if err := renderer.writeEvent(name, output.Event{Read: &output.ReadResult{Entries: []output.Entry{{Stream: output.System, Time: time.Now(), Text: message}}}}); err != nil {
			return err
		}
	}

	events := make(chan aggregateLogFollowerResult, len(names))
	active := 0
	for index, follower := range followers {
		if follower == nil {
			continue
		}
		active++
		readers.Add(1)
		go func(index int, follower *daemon.Follower) {
			defer readers.Done()
			for {
				event, err := follower.Next(followCtx)
				result := aggregateLogFollowerResult{index: index, event: event, err: err}
				select {
				case events <- result:
				case <-followCtx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		}(index, follower)
	}
	if active == 0 {
		return firstErr
	}
	if options.ready != nil {
		close(options.ready)
		options.ready = nil
	}

	for active > 0 {
		select {
		case <-ctx.Done():
			return nil
		case sig, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			if sig == nil {
				continue
			}
			if options.onSignal != nil {
				options.onSignal(sig)
			}
			return nil
		case result := <-events:
			name := names[result.index]
			if result.err != nil {
				if ctx.Err() != nil || followCtx.Err() != nil {
					return nil
				}
				cleanClose := false
				fatal := aggregateLogFatalError(result.err)
				if errors.Is(result.err, io.EOF) {
					_, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: request.Scope, Cwd: request.Cwd})
					cleanClose = getErr == nil || isNotFound(getErr)
					fatal = !cleanClose && aggregateLogFatalError(getErr)
				}
				if fatal {
					return result.err
				}
				if !cleanClose {
					if firstErr == nil {
						firstErr = aggregateLogNamedError(name, result.err)
					}
					if err := renderer.writeError(name, aggregateLogWireError(result.err)); err != nil {
						return err
					}
				}
				_ = followers[result.index].Close()
				followers[result.index] = nil
				active--
				if active == 0 {
					return firstErr
				}
				continue
			}
			if err := renderer.writeEvent(name, result.event); err != nil {
				return err
			}
			if options.onEvent != nil {
				options.onEvent(name, result.event)
			}
		}
	}
	return firstErr
}

func logsWaitingMessage(name string, process app.Process, manifest manifestState) string {
	message := fmt.Sprintf("%s waiting for next launch\n", name)
	if len(process.Argv) == 0 {
		message = fmt.Sprintf("%s waiting for first launch\n", name)
		if _, declared := manifest.byName[name]; !declared {
			message = fmt.Sprintf("%s waiting for first launch (name does not resolve; %s may create it)\n", name, projectCommand(manifest.selector, "run "+name+" -- COMMAND"))
		}
	}
	return message
}

func aggregateLogFatalError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if daemonUnavailable(err) || errors.Is(err, io.EOF) {
		return true
	}
	var wire *daemon.WireError
	if errors.As(err, &wire) && wire != nil {
		switch wire.Code {
		case protocol.ErrorSupervisorClosed, protocol.ErrorVersionMismatch:
			return true
		default:
			return false
		}
	}
	return true
}

func aggregateLogWireError(err error) *protocol.WireError {
	var wire *daemon.WireError
	if errors.As(err, &wire) && wire != nil {
		copy := *wire
		return &copy
	}
	var unavailable cliUnavailableError
	if errors.As(err, &unavailable) {
		return protocol.NewWireError(jsonErrorDaemonUnavailable, err.Error(), nil)
	}
	message := "aggregate logs failed"
	if err != nil {
		message = err.Error()
	}
	return protocol.NewWireError(protocol.ErrorInternal, message, nil)
}

const defaultWaitTimeout = 30 * time.Second

func waitCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	args := cmd.Args().Slice()
	if len(args) == 0 {
		return newCLIUsageError(errors.New("wait requires a process name"))
	}
	if len(args) != 1 {
		return newCLIUsageError(errors.New("wait accepts exactly one process name"))
	}
	name := args[0]

	var after *protocol.Cursor
	if cmd.IsSet("after-cursor") {
		cursor := protocol.Cursor(cmd.Uint64("after-cursor"))
		after = &cursor
	}
	if cmd.IsSet("session-id") {
		if after == nil {
			return newCLIUsageError(errors.New("wait --session-id requires --after-cursor"))
		}
		if cmd.String("session-id") == "" {
			return newCLIUsageError(errors.New("session-id must not be empty"))
		}
	}

	match := cmd.String("match")
	if cmd.IsSet("match") {
		if match == "" {
			return newCLIUsageError(errors.New("match must not be empty"))
		}
		if _, err := regexp.Compile(match); err != nil {
			return newCLIUsageError(fmt.Errorf("match must be a valid regular expression: %w", err))
		}
	}

	timeout := defaultWaitTimeout
	if cmd.IsSet("timeout") {
		parsed, err := time.ParseDuration(cmd.String("timeout"))
		if err != nil {
			return newCLIUsageError(fmt.Errorf("timeout must be a valid duration: %w", err))
		}
		if parsed <= 0 {
			return newCLIUsageError(errors.New("timeout must be positive"))
		}
		timeout = parsed
	}
	timeoutMS := int64(timeout / time.Millisecond)
	if timeoutMS <= 0 {
		return newCLIUsageError(errors.New("timeout must be at least 1ms"))
	}

	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	if selection.scope != "global" && !selection.hasManifest {
		if _, err := loadManifestOrEmpty(ctx, cwd); err != nil {
			return err
		}
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := runDaemonClient(ctx, cfg)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		return err
	}
	defer client.Close()
	result, err := client.Wait(ctx, daemon.WaitRequest{
		Scope:     selection.scope,
		Name:      name,
		Cwd:       cwd,
		After:     after,
		SessionID: cmd.String("session-id"),
		Match:     match,
		TimeoutMS: timeoutMS,
	})
	if err != nil {
		return crossScopeNotFoundError(err, "wait "+name)
	}
	if cmd.Bool("json") {
		if err := encodeJSON(writer, waitJSONFor(result)); err != nil {
			return err
		}
	} else if err := renderWaitHuman(writer, name, result); err != nil {
		return err
	}

	switch result.Outcome {
	case app.WaitMatched:
		return nil
	case app.WaitExited:
		if cmd.IsSet("match") {
			return urfavecli.Exit("", 3)
		}
		return nil
	case app.WaitTimedOut:
		return urfavecli.Exit("", 2)
	default:
		return fmt.Errorf("wait returned unknown outcome %q", result.Outcome)
	}
}

func parseSignalArgs(cmd *urfavecli.Command) ([]string, error) {
	if cmd == nil || cmd.Args() == nil {
		return nil, newCLIUsageError(errors.New("signal accepts exactly one process name and one signal"))
	}
	var positional []string
	args := cmd.Args().Slice()
	separator := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if !separator && arg == "--" {
			separator = true
			continue
		}
		if !separator {
			name, value, hasValue := strings.Cut(arg, "=")
			switch name {
			case "--json", "-j":
				if name == "-j" && hasValue {
					return nil, newCLIUsageError(errors.New("-j does not take a value"))
				}
				if err := cmd.Set("json", valueOrTrue(value, hasValue)); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			case "--project", "-C", "--file", "-F":
				if !hasValue {
					index++
					if index >= len(args) {
						return nil, newCLIUsageError(fmt.Errorf("%s requires a value", name))
					}
					value = args[index]
				}
				flagName := strings.TrimPrefix(name, "--")
				if name == "-C" {
					flagName = "project"
				}
				if name == "-F" {
					flagName = "file"
				}
				if err := cmd.Set(flagName, value); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			case "--global", "-g":
				if name == "-g" && hasValue {
					return nil, newCLIUsageError(errors.New("-g does not take a value"))
				}
				if err := cmd.Set("global", valueOrTrue(value, hasValue)); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			case "--runtime-dir", "--stop-grace", "--output-bytes", "--completed-records":
				if !hasValue {
					index++
					if index >= len(args) {
						return nil, newCLIUsageError(fmt.Errorf("%s requires a value", name))
					}
					value = args[index]
				}
				if err := cmd.Set(strings.TrimPrefix(name, "--"), value); err != nil {
					return nil, newCLIUsageError(err)
				}
				continue
			}
			if strings.HasPrefix(arg, "--") || arg == "-C" {
				return nil, newCLIUsageError(fmt.Errorf("unknown signal option %q", arg))
			}
		}
		positional = append(positional, arg)
	}
	return positional, nil
}

func valueOrTrue(value string, hasValue bool) string {
	if hasValue {
		return value
	}
	return "true"
}

// signalUnavailableMessage keeps the no-daemon diagnostic consistent with the
// other project-scoped commands rather than surfacing the socket path. The
// manifest is read only on this path, so a malformed manifest cannot block
// signalling a process that is actually running.
func signalUnavailableMessage(ctx context.Context, selection projectSelection, name string) error {
	if !selection.hasManifest {
		if manifest, err := loadManifestOrEmpty(ctx, selection.cwd); err == nil {
			if definition, ok := manifest.byName[name]; ok {
				return newCLIUnavailableError(manifestUnavailableMessage(definition, selection.selector))
			}
		}
	}
	return newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(selection.selector)))
}

func signalCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	args, err := parseSignalArgs(cmd)
	if err != nil {
		return err
	}
	if len(args) != 2 {
		return newCLIUsageError(errors.New("signal accepts exactly one process name and one signal"))
	}
	name, specification := args[0], args[1]
	parsed, err := sharedsignals.Parse(specification)
	if err != nil {
		return protocol.NewWireError(protocol.ErrorInvalidSignal, err.Error(), nil)
	}
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			return signalUnavailableMessage(ctx, selection, name)
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("signal", daemon.NewOperationID(), "cli")
	result, err := client.SignalResult(ctx, daemon.SignalRequest{Name: name, Scope: selection.scope, Cwd: selection.cwd, Signal: parsed.Name})
	if err != nil {
		if isWireCode(err, string(protocol.ErrorNotFound)) {
			return protocol.NewWireError(protocol.ErrorNotFound, crossScopeNotFoundMessage(err, "signal "+name+" "+specification), nil)
		}
		if isWireCode(err, string(protocol.ErrorNotRunning)) {
			return protocol.NewWireError(protocol.ErrorNotRunning, fmt.Sprintf("process %q is not running; start it with hum start %s", name, name), nil)
		}
		return err
	}
	if result.Name == "" {
		result.Name = name
	}
	if result.Signal.Name == "" {
		result.Signal.Name, result.Signal.Number = parsed.Name, parsed.Number
	}
	if result.Status == "" {
		result.Status = "sent"
	}
	if cmd.Bool("json") {
		return encodeJSON(writer, result)
	}
	_, err = fmt.Fprintf(writer, "sent %s (%d) to %s\n", result.Signal.Name, result.Signal.Number, result.Name)
	return err
}

// stopSuggestion asks the daemon for the closest retained name when a stop
// target is not active, so a typo is not mistaken for an idle process. A
// retained target has no suggestion because the lookup succeeds.
func stopSuggestion(ctx context.Context, client *daemon.Client, scope, cwd string, result stopResult) string {
	if result.Status != "not_running" {
		return ""
	}
	_, err := client.Get(ctx, daemon.GetRequest{Name: result.Name, Scope: scope, Cwd: cwd})
	return notFoundSuggestion(err)
}

func stopCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	if len(names) == 0 {
		return newCLIUsageError(errors.New("stop requires at least one process name"))
	}
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			if cmd.Bool("json") {
				for _, name := range names {
					if err := encodeJSON(writer, stopResult{Name: name, Status: "not_running"}); err != nil {
						return err
					}
				}
				return nil
			}
			_, writeErr := fmt.Fprintln(writer, stopUnavailableMessage)
			return writeErr
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("stop", daemon.NewOperationID(), "cli")
	processes, err := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: cwd})
	if err != nil {
		if daemonUnavailable(err) {
			if cmd.Bool("json") {
				for _, name := range names {
					if encodeErr := encodeJSON(writer, stopResult{Name: name, Status: "not_running"}); encodeErr != nil {
						return encodeErr
					}
				}
				return nil
			}
			_, writeErr := fmt.Fprintln(writer, stopUnavailableMessage)
			return writeErr
		}
		return err
	}
	running := make(map[string]bool, len(processes))
	resettable := make(map[string]bool, len(processes))
	for _, process := range processes {
		if app.IsActiveState(process.State) {
			running[process.Name] = true
		}
		resettable[process.Name] = process.NextLaunchAt != nil || process.Restart == app.RestartOnFailure && process.Relaunches > 0
	}
	var firstErr error
	for _, name := range names {
		result := stopResult{Name: name}
		if !running[name] && !resettable[name] {
			result.Status = "not_running"
		} else {
			stopCtx, cancel := boundedDaemonRequest(ctx, stopGraceForName(processes, name, cfg.StopGrace))
			stopErr := client.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: cwd})
			cancel()
			stopErr = daemonCancellationError("stop", stopErr)
			if stopErr == nil {
				result.Status = "stopped"
				running[name] = false
			} else if isNotFound(stopErr) || daemonUnavailable(stopErr) {
				result.Status = "not_running"
				running[name] = false
			} else {
				result.Status = "error"
				result.Message = stopErr.Error()
				if firstErr == nil {
					firstErr = stopErr
				}
			}
		}
		if cmd.Bool("json") {
			if err := encodeJSON(writer, result); err != nil {
				return err
			}
		} else if suggestion := stopSuggestion(ctx, client, selection.scope, cwd, result); suggestion != "" {
			if _, err := fmt.Fprintf(writer, "%s not running.%s\n", name, didYouMean(suggestion)); err != nil {
				return err
			}
		} else if err := renderStopHuman(writer, result); err != nil {
			return err
		}
	}
	return firstErr
}

func removeCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	all := cmd.Bool("all")
	if len(names) == 0 && !all {
		return newCLIUsageError(errors.New("remove requires at least one process name or --all"))
	}
	if len(names) != 0 && all {
		return newCLIUsageError(errors.New("remove accepts process names or --all, not both"))
	}
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			if all {
				return nil
			}
			if cmd.Bool("json") {
				for _, name := range names {
					if err := encodeJSON(writer, stopResult{Name: name, Status: "not_running"}); err != nil {
						return err
					}
				}
				return nil
			}
			_, writeErr := fmt.Fprintln(writer, stopUnavailableMessage)
			return writeErr
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("remove", daemon.NewOperationID(), "cli")
	if all {
		processes, err := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: cwd, IncludeCompleted: true})
		if err != nil {
			return err
		}
		seen := make(map[string]struct{}, len(processes))
		names = make([]string, 0, len(processes))
		for _, process := range processes {
			if _, ok := seen[process.Name]; ok {
				continue
			}
			seen[process.Name] = struct{}{}
			names = append(names, process.Name)
		}
		sort.Strings(names)
	}
	for _, name := range names {
		removeCtx, cancel := boundedDaemonRequest(ctx, cfg.StopGrace)
		err := client.Remove(removeCtx, daemon.RemoveRequest{Name: name, Scope: selection.scope, Cwd: cwd})
		cancel()
		err = daemonCancellationError("remove", err)
		if err != nil {
			return crossScopeNotFoundError(err, "remove "+name)
		}
		result := stopResult{Name: name, Status: "removed"}
		if cmd.Bool("json") {
			if err := encodeJSON(writer, result); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(writer, "removed %s\n", name); err != nil {
			return err
		}
	}
	return nil
}

func processNeedsRestartControl(process app.Process) bool {
	return process.NextLaunchAt != nil || process.Restart == app.RestartOnFailure && process.Relaunches > 0
}

func downCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	if err := requireNoArgs(cmd, "down"); err != nil {
		return err
	}
	ctx = nonNilContext(ctx)
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		if daemonUnavailable(err) {
			return renderDownResults(writer, nil, cmd.Bool("json"), selection.root)
		}
		return err
	}
	defer client.Close()
	downOperationID := daemon.NewOperationID()
	client.SetEventOperation("down", downOperationID, "cli")
	processes, err := client.List(ctx, daemon.ListRequest{Scope: selection.scope, Cwd: cwd})
	if err != nil {
		if daemonUnavailable(err) {
			return renderDownResults(writer, nil, cmd.Bool("json"), selection.root)
		}
		return err
	}
	manifest := manifestState{root: selection.root, byName: make(map[string]project.Definition)}
	if selection.scope != "global" && !selection.hasManifest {
		manifest, err = loadManifestOrEmpty(ctx, cwd)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	processes = mergeManifestProcesses(manifest, processes)
	byName := make(map[string]app.Process, len(processes))
	for _, process := range processes {
		existing, ok := byName[process.Name]
		if !ok || (!app.IsActiveState(existing.State) && app.IsActiveState(process.State)) {
			byName[process.Name] = process
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return renderDownResults(writer, nil, cmd.Bool("json"), selection.root)
	}

	activeNames := make([]string, 0, len(names))
	declaredActiveNames := make([]string, 0, len(names))
	active := make(map[string]bool, len(names))
	for _, name := range names {
		process := byName[name]
		if app.IsActiveState(process.State) || processNeedsRestartControl(process) {
			activeNames = append(activeNames, name)
			active[name] = true
			if _, declared := manifest.byName[name]; declared && process.Source != "ad_hoc" {
				declaredActiveNames = append(declaredActiveNames, name)
			}
		}
	}
	definitions := make([]orchestrate.Definition, 0, len(manifest.defs))
	for _, definition := range manifest.defs {
		definitions = append(definitions, cliOrchestrateDefinition(definition))
	}
	// After termination, every remaining wave shares one cleanup deadline so a
	// dependency chain cannot multiply the post-signal wait.
	cleanupGrace := cfg.StopGrace
	for _, name := range activeNames {
		cleanupGrace = max(cleanupGrace, stopGraceForName(processes, name, cfg.StopGrace))
	}
	cleanup := downCleanupContext{grace: cleanupGrace}
	defer cleanup.close()
	stopErrorsByName := orchestrate.OrchestrateDown(ctx, definitions, activeNames, declaredActiveNames, func(ctx context.Context, name string) error {
		ctx = cleanup.forStop(ctx)
		worker, stopErr := daemonClient(ctx, cfg)
		if worker != nil {
			defer worker.Close()
		}
		if stopErr != nil {
			return stopErr
		}
		if worker == nil {
			return errors.New("daemon connection returned nil client")
		}
		worker.SetEventOperation("down", downOperationID, "cli")
		stopErr = worker.Stop(ctx, daemon.StopRequest{Name: name, Scope: selection.scope, Cwd: cwd})
		return daemonCancellationError("stop", stopErr)
	})
	stopErrors := make([]error, len(names))
	results := make([]stopResult, len(names))
	for index, name := range names {
		results[index] = stopResult{Name: name, Status: "not_running"}
		if !active[name] {
			continue
		}
		stopErr := stopErrorsByName[name]
		switch {
		case stopErr == nil:
			results[index].Status = "stopped"
		case isNotFound(stopErr):
			results[index].Status = "not_running"
		default:
			results[index].Status = "error"
			results[index].Message = stopErr.Error()
			stopErrors[index] = stopErr
		}
	}
	if err := renderDownResults(writer, results, cmd.Bool("json"), selection.root); err != nil {
		return err
	}
	for _, stopErr := range stopErrors {
		if stopErr != nil {
			return stopErr
		}
	}
	return nil
}

// restartOutputResult is the response shared by the human and JSON restart
// renderers. The historical identity fields remain present for callers that
// use restart for launch inspection; the outcome/readiness fields describe the
// replacement incarnation observed by this invocation.
type restartOutputResult struct {
	Name                string                    `json:"name"`
	SessionID           string                    `json:"session_id,omitempty"`
	Outcome             string                    `json:"outcome"`
	Readiness           string                    `json:"readiness"`
	ReadinessMatch      string                    `json:"readiness_match,omitempty"`
	ReadinessMethod     string                    `json:"readiness_method,omitempty"`
	ReadinessTarget     string                    `json:"readiness_target,omitempty"`
	ReadinessArgv       []string                  `json:"readiness_argv,omitempty"`
	ReadinessInterval   time.Duration             `json:"readiness_interval,omitempty"`
	ReadinessDiagnostic string                    `json:"readiness_diagnostic,omitempty"`
	PID                 int                       `json:"pid"`
	LaunchCursor        protocol.Cursor           `json:"launch_cursor"`
	Message             string                    `json:"message,omitempty"`
	Source              string                    `json:"source,omitempty"`
	Argv                []string                  `json:"argv"`
	Restarts            int                       `json:"restarts"`
	Restart             string                    `json:"restart"`
	Relaunches          int                       `json:"relaunches"`
	NextLaunchAt        *time.Time                `json:"next_launch_at,omitempty"`
	ReadyCursor         *protocol.Cursor          `json:"ready_cursor,omitempty"`
	RecentOutput        *orchestrate.RecentOutput `json:"recent_output,omitempty"`
}

func restartOutputFromProcess(process app.Process, definition project.Definition, outcome, message string) restartOutputResult {
	result := restartOutputResult{
		Name:         process.Name,
		SessionID:    process.SessionID,
		Outcome:      outcome,
		Readiness:    restartReadiness(process, definition),
		PID:          process.PID,
		LaunchCursor: protocol.Cursor(process.LaunchCursor),
		Message:      message,
		Source:       process.Source,
		Argv:         append([]string(nil), process.Argv...),
		Restarts:     process.RestartCount,
		Restart:      string(effectiveProcessRestart(process)),
		Relaunches:   process.Relaunches,
		NextLaunchAt: process.NextLaunchAt,
	}
	result.ReadinessMatch, result.ReadinessMethod, result.ReadinessTarget, result.ReadinessArgv, result.ReadinessInterval, result.ReadinessDiagnostic = processReadinessMetadata(process)
	if result.Name == "" {
		result.Name = definition.Name
	}
	if result.Source == "" {
		result.Source = definition.Source
	}
	if len(result.Argv) == 0 && len(definition.Argv) != 0 {
		result.Argv = append([]string(nil), definition.Argv...)
	}
	if result.Argv == nil {
		result.Argv = []string{}
	}
	if process.Readiness != nil && process.Readiness.Cursor != nil {
		cursor := protocol.Cursor(*process.Readiness.Cursor)
		result.ReadyCursor = &cursor
	}
	return result
}

func restartOutputFromManifest(result manifestLaunchResult, process app.Process, message string) restartOutputResult {
	output := restartOutputResult{
		Name:           result.Name,
		SessionID:      process.SessionID,
		Outcome:        result.Outcome,
		Readiness:      result.Readiness,
		Message:        message,
		Source:         result.Source,
		Argv:           append([]string(nil), result.Argv...),
		Restarts:       process.RestartCount,
		Restart:        result.Restart,
		Relaunches:     result.Relaunches,
		NextLaunchAt:   result.NextLaunchAt,
		ReadinessMatch: result.ReadinessMatch, ReadinessMethod: result.ReadinessMethod, ReadinessTarget: result.ReadinessTarget,
		ReadinessArgv: append([]string(nil), result.ReadinessArgv...), ReadinessInterval: result.ReadinessInterval,
		ReadinessDiagnostic: result.ReadinessDiagnostic, RecentOutput: result.RecentOutput,
	}
	if result.PID != nil {
		output.PID = *result.PID
	}
	if result.LaunchCursor != nil {
		output.LaunchCursor = protocol.Cursor(*result.LaunchCursor)
	}
	if output.Argv == nil {
		output.Argv = []string{}
	}
	if result.ReadyCursor != nil {
		cursor := protocol.Cursor(*result.ReadyCursor)
		output.ReadyCursor = &cursor
	}
	return output
}

func restartReadiness(process app.Process, definition project.Definition) string {
	if process.Readiness != nil {
		return process.Readiness.State
	}
	if process.State != app.StateRunning {
		return ""
	}
	if definition.Ready == nil {
		return app.ReadinessRunningUnverified
	}
	return app.ReadinessStarting
}

func restartFailureMessage(outcome string, process app.Process) string {
	switch outcome {
	case "exited_before_ready":
		return "process exited before readiness"
	case "timed_out":
		return "readiness timed out"
	default:
		if process.Exit != nil && process.Exit.Err != nil {
			return process.Exit.Err.Error()
		}
		return ""
	}
}

func renderRestartOutputHuman(writer io.Writer, result restartOutputResult) error {
	if result.Outcome == "error" {
		if result.Message == "" {
			result.Message = "restart failed"
		}
		_, err := fmt.Fprintf(writer, "%s error: %s\n", result.Name, result.Message)
		return err
	}
	legacy := legacyRestartResult{
		Name: result.Name, PID: result.PID, Restarts: result.Restarts, LaunchCursor: result.LaunchCursor,
	}
	legacyOutput := restartResult{
		Name: legacy.Name, Source: result.Source, Argv: append([]string(nil), result.Argv...), PID: legacy.PID,
		Restarts: legacy.Restarts, LaunchCursor: legacy.LaunchCursor, Restart: result.Restart,
		Relaunches: result.Relaunches, NextLaunchAt: result.NextLaunchAt, Readiness: result.Readiness,
		ReadinessMatch: result.ReadinessMatch, ReadinessMethod: result.ReadinessMethod, ReadinessTarget: result.ReadinessTarget,
		ReadinessArgv: append([]string(nil), result.ReadinessArgv...), ReadinessInterval: result.ReadinessInterval,
		ReadinessDiagnostic: result.ReadinessDiagnostic, ReadyCursor: result.ReadyCursor,
	}
	var base bytes.Buffer
	if err := renderRestartHuman(&base, legacyOutput); err != nil {
		return err
	}
	line := strings.TrimSuffix(base.String(), "\n")
	line = strings.Replace(line, " restarted ", " "+result.Outcome+" ", 1)
	if result.Source != "" && !strings.Contains(line, " source=") {
		line += fmt.Sprintf(" source=%s argv=%s", result.Source, shellJoin(result.Argv))
	}
	if result.Readiness != "" && !strings.Contains(line, " readiness=") {
		line += " readiness=" + result.Readiness
	}
	if result.ReadyCursor != nil && !strings.Contains(line, " ready_cursor=") {
		line += fmt.Sprintf(" ready_cursor=%d", *result.ReadyCursor)
	}
	if result.ReadinessMethod != "" && !strings.Contains(line, " readiness_method=") {
		line += " readiness_method=" + result.ReadinessMethod
	}
	if len(result.ReadinessArgv) != 0 && !strings.Contains(line, " readiness_argv=") {
		line += " readiness_argv=" + shellJoin(result.ReadinessArgv)
	}
	if result.ReadinessInterval != 0 && !strings.Contains(line, " readiness_interval=") {
		line += " readiness_interval=" + result.ReadinessInterval.String()
	}
	if result.ReadinessDiagnostic != "" && !strings.Contains(line, " readiness_diagnostic=") {
		line += " readiness_diagnostic=" + manifestProgressText(result.ReadinessDiagnostic)
	}
	if result.Message != "" {
		line += " message=" + result.Message
	}
	_, err := fmt.Fprintln(writer, line+recentOutputHuman(result.RecentOutput))
	return err
}

func aggregateRestartExit(results []restartOutputResult) error {
	for _, result := range results {
		if result.Outcome == "error" {
			return urfavecli.Exit("", 1)
		}
	}
	for _, result := range results {
		if result.Outcome == "exited_before_ready" {
			return urfavecli.Exit("", 3)
		}
	}
	for _, result := range results {
		if result.Outcome == "timed_out" {
			return urfavecli.Exit("", 2)
		}
	}
	return nil
}

func restartCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	if len(names) == 0 {
		return newCLIUsageError(errors.New("restart requires at least one process name"))
	}
	ctx = nonNilContext(ctx)
	timeoutOverride, err := manifestTimeoutOverride(cmd)
	if err != nil {
		return newCLIUsageError(err)
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	manifest := manifestState{byName: make(map[string]project.Definition)}
	if selection.scope != "global" {
		manifest, err = loadManifestOrEmptySelection(ctx, selection)
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	if err := prepareManifestEnvironments(&manifest, names, os.Environ(), false); err != nil {
		return err
	}
	for _, name := range names {
		if definition, ok := manifest.byName[name]; ok {
			if err := validateTTYRequest(definition.TTY); err != nil {
				return fmt.Errorf("process %q: %w", name, err)
			}
		}
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		if daemonUnavailable(err) {
			if manifest.missing {
				return projectGuidanceError(&project.ManifestMissingError{Start: manifest.missingStart, Root: manifest.root}, manifest.selector)
			}
			for _, name := range names {
				if definition, ok := manifest.byName[name]; ok {
					return newCLIUnavailableError(manifestUnavailableMessage(definition, manifest.selector))
				}
			}
			return newCLIUnavailableError(newUserFacingError(logsUnavailableMessageFor(manifest.selector)))
		}
		return err
	}
	defer client.Close()
	client.SetEventOperation("restart", daemon.NewOperationID(), "cli")
	if manifest.missing {
		for _, name := range names {
			retained, retainedErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: selection.scope, Cwd: cwd})
			if retainedErr != nil || len(retained.Argv) == 0 {
				return projectGuidanceError(&project.ManifestMissingError{Start: manifest.missingStart, Root: manifest.root}, manifest.selector)
			}
		}
	}

	results := make([]restartOutputResult, 0, len(names))
	for _, name := range names {
		request := daemon.RestartRequest{Name: name, Scope: selection.scope, Cwd: cwd}
		definition, manifestLaunch := manifest.byName[name]
		if !manifestLaunch {
			definition = undefinedManifestDefinition(name)
		}
		if manifestLaunch {
			request.Update = true
			request.Root = manifest.root
			request.Cwd = definition.Cwd
			request.Argv = append([]string(nil), definition.Argv...)
			request.Env = manifestEnvironment(manifest, definition)
			request.EnvFingerprint = manifestEnvFingerprint(manifest, name)
			request.Source = definition.Source
			request.Ready = readinessConfig(definition)
			request.TTY = definition.TTY
			request.Restart = protocolRestartPolicy(definition)
			request.StopGrace = definition.StopGrace
		}

		launchedAt := time.Now()
		process, restartErr := client.Restart(ctx, request)
		if restartErr != nil {
			result := restartOutputResult{Name: name, Outcome: "error", Message: restartErr.Error(), Source: definition.Source, Argv: append([]string{}, definition.Argv...)}
			results = append(results, result)
			if cmd.Bool("json") {
				if encodeErr := encodeJSON(writer, result); encodeErr != nil {
					return encodeErr
				}
			} else {
				if suggestion := notFoundSuggestion(suggestDeclaredName(restartErr, manifest, name)); suggestion != "" {
					result.Message += "." + didYouMean(suggestion)
				}
				if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
					return writeErr
				}
			}
			break
		}
		if process.Name == "" {
			process.Name = name
		}
		if definition.Ready == nil && process.Readiness != nil && (orchestrate.ReadinessPending(process.Readiness.State) || process.Readiness.State == app.ReadinessReady) {
			definition.Ready = &project.ReadyDefinition{Match: process.Readiness.Match}
		}
		if definition.Ready != nil && process.Readiness == nil && (process.State == app.StateRunning || definition.Ready.Exit != nil) {
			method := "match"
			readyArgv := append([]string(nil), definition.Ready.Exec...)
			target := definition.Ready.HTTP
			if len(readyArgv) != 0 {
				method = "exec"
			}
			if definition.Ready.TCP != "" {
				method, target = "tcp", definition.Ready.TCP
			}
			if definition.Ready.HTTP != "" {
				method, target = "http", definition.Ready.HTTP
			}
			if definition.Ready.Exit != nil {
				method, target = "exit", ""
			}
			process.Readiness = &app.Readiness{Method: method, Target: target, Argv: readyArgv, Interval: definition.Ready.Interval, Match: definition.Ready.Match, State: app.ReadinessStarting}
		}

		var result restartOutputResult
		if cmd.Bool("no-wait") || definition.Ready == nil {
			outcome := "restarted"
			if definition.Ready == nil {
				outcome = app.ReadinessRunningUnverified
			}
			result = restartOutputFromProcess(process, definition, outcome, "")
		} else {
			timeout, timeoutErr := manifestTimeoutForResult(cmd, definition, timeoutOverride)
			if timeoutErr != nil {
				result = restartOutputFromProcess(process, definition, "error", timeoutErr.Error())
				results = append(results, result)
				if cmd.Bool("json") {
					if encodeErr := encodeJSON(writer, result); encodeErr != nil {
						return encodeErr
					}
				} else if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
					return writeErr
				}
				break
			}
			timeout = manifestRemainingTimeout(timeout, func() time.Time {
				if process.Start.IsZero() {
					return launchedAt
				}
				return process.Start
			}())
			waited, waitErr := cliReadinessResult(client, ctx, cwd, definition, process, "restarted", timeout, cliRecentOutputReader(client, selection.scope, cwd))
			if waitErr != nil {
				result = restartOutputFromProcess(process, definition, "error", waitErr.Error())
				results = append(results, result)
				if cmd.Bool("json") {
					if encodeErr := encodeJSON(writer, result); encodeErr != nil {
						return encodeErr
					}
				} else if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
					return writeErr
				}
				break
			}
			result = restartOutputFromManifest(waited, process, restartFailureMessage(waited.Outcome, process))
		}
		results = append(results, result)
		if cmd.Bool("json") {
			if encodeErr := encodeJSON(writer, result); encodeErr != nil {
				return encodeErr
			}
		} else if writeErr := renderRestartOutputHuman(writer, result); writeErr != nil {
			return writeErr
		}
	}
	return aggregateRestartExit(results)
}

func shutdownCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	if err := rejectProjectOverride(cmd, "shutdown"); err != nil {
		return err
	}
	if err := requireNoArgs(cmd, "shutdown"); err != nil {
		return err
	}
	ctx = nonNilContext(ctx)
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	client, err := daemonClient(ctx, cfg)
	if err != nil {
		var versionMismatch *daemon.VersionMismatchError
		if client == nil || !errors.As(err, &versionMismatch) {
			if daemonUnavailable(err) {
				if cmd.Bool("json") {
					return encodeJSON(writer, shutdownResult{Status: "not_running"})
				}
				_, writeErr := fmt.Fprintln(writer, shutdownUnavailableMessage)
				return writeErr
			}
			return err
		}
	}
	defer client.Close()
	force := cmd.Bool("stop-processes")
	shutdownCtx, cancel := boundedDaemonRequest(ctx, cfg.StopGrace)
	shutdownErr := client.Shutdown(shutdownCtx, daemon.ShutdownRequest{Force: force})
	cancel()
	shutdownErr = daemonCancellationError("shutdown", shutdownErr)
	if shutdownErr != nil {
		if daemonUnavailable(shutdownErr) {
			if cmd.Bool("json") {
				return encodeJSON(writer, shutdownResult{Status: "not_running"})
			}
			_, writeErr := fmt.Fprintln(writer, shutdownUnavailableMessage)
			return writeErr
		}
		if isActiveProcesses(shutdownErr) {
			if cmd.Bool("json") {
				return shutdownErr
			}
			return newUserFacingError(activeProcessesShutdownMessage(activeProcessNames(shutdownErr)))
		}
		return shutdownErr
	}
	if cmd.Bool("json") {
		return encodeJSON(writer, shutdownResult{Status: "stopped"})
	}
	_, err = fmt.Fprintln(writer, "hum daemon shut down")
	return err
}

func startCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer) error {
	names := cmd.Args().Slice()
	if len(names) == 0 {
		return newCLIUsageError(errors.New("start requires at least one process name"))
	}
	return manifestLaunchCommand(ctx, cmd, version, buildTime, writer, names)
}

// unknownNamesError appends a suggestion when exactly one requested name is
// undeclared, so the hint is never ambiguous about which name it corrects.
func unknownNamesError(err error, manifest manifestState, requested []string) error {
	var unknown []string
	for _, name := range requested {
		if _, declared := manifest.byName[name]; !declared {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) != 1 {
		return err
	}
	suggestion := project.SuggestName(unknown[0], manifestNames(manifest))
	if suggestion == "" {
		return err
	}
	return fmt.Errorf("%w.%s", err, didYouMean(suggestion))
}

func upCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer, errWriter io.Writer) error {
	followSince := time.Now()
	requestedNames := cmd.Args().Slice()
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	if selection.scope == "global" {
		return newCLIUsageError(errors.New("hum --global up is not supported; use hum --global run NAME -- COMMAND"))
	}
	cwd := selection.cwd
	// An empty hum.yaml stays inert (HUM-033). A missing hum.yaml is deferred
	// so an existing daemon can still surface retained runtime records.
	var manifest manifestState
	var noCandidateErr error
	if selection.hasManifest {
		manifest, err = loadManifestSelection(ctx, selection)
	} else {
		manifest, err = loadManifest(ctx, cwd)
	}
	if err != nil {
		if !errors.Is(err, project.ErrManifestMissing) {
			return err
		}
		noCandidateErr = err
		if selection.hasManifest {
			manifest, err = loadManifestSelection(ctx, selection)
		} else {
			manifest, err = loadManifestOrEmpty(ctx, cwd)
		}
		if err != nil {
			return err
		}
	}
	if !cmd.Bool("json") && strings.Contains(manifest.display, "/") && errWriter != nil {
		if _, err := fmt.Fprintf(errWriter, "Using manifest %s.\n", manifest.display); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(manifest.defs))
	if len(requestedNames) == 0 {
		for _, definition := range manifest.defs {
			names = append(names, definition.Name)
		}
	} else {
		sharedDefinitions := make([]orchestrate.Definition, 0, len(manifest.defs))
		for _, definition := range manifest.defs {
			sharedDefinitions = append(sharedDefinitions, cliOrchestrateDefinition(definition))
		}
		selectedDefinitions, selectErr := orchestrate.SelectWithPrerequisites(sharedDefinitions, requestedNames)
		if selectErr != nil {
			return newCLIUsageError(unknownNamesError(selectErr, manifest, requestedNames))
		}
		for _, definition := range selectedDefinitions {
			names = append(names, definition.Name)
		}
	}
	manifest.selector = selection.selector
	if cmd.Bool("no-wait") && manifestNamesHaveAfter(manifest, names) {
		return newCLIUsageError(fmt.Errorf("hum up --no-wait is not allowed when the selected subgraph in %s declares after dependencies", manifestDisplayName(manifest)))
	}
	return manifestLaunchCommandWithStateMode(ctx, cmd, version, buildTime, writer, manifest, names, true, true, errWriter, noCandidateErr, followSince)
}

func upFollowsOutput(cmd *urfavecli.Command, writer io.Writer) bool {
	return cmd != nil && !cmd.Bool("detach") && !cmd.Bool("no-wait") && !cmd.Bool("json") && terminalWriter(writer)
}

// ErrInterrupted is the cancellation cause of a command context canceled by
// Ctrl+C.
var ErrInterrupted = errors.New("interrupted")

var notifyUpFollowSignals = func(signals chan<- os.Signal) {
	signal.Notify(signals, os.Interrupt)
}

type upLogExit struct {
	once sync.Once
	done chan struct{}
}

type upLogFollowSession struct {
	ctx      context.Context
	cancel   context.CancelFunc
	detached <-chan struct{}
	done     <-chan error
	signals  chan os.Signal
	exits    map[string]*upLogExit
}

func startUpLogFollow(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, cwd string, names []string, manifest manifestState, writer, errWriter io.Writer, since time.Time, maxEntries, maxBytes int) (*upLogFollowSession, error) {
	followCtx, cancel := context.WithCancel(nonNilContext(ctx))
	ready := make(chan struct{})
	done := make(chan error, 1)
	signals := make(chan os.Signal, 4)
	detached := make(chan struct{})
	request := daemon.OutputRequest{
		Cwd: cwd, SinceUnixNano: since.UnixNano(), Stream: protocol.Both,
		MaxEntries: maxEntries, MaxBytes: maxBytes,
	}
	exits := make(map[string]*upLogExit, len(names))
	for _, name := range names {
		exits[name] = &upLogExit{done: make(chan struct{})}
	}
	session := &upLogFollowSession{
		ctx: followCtx, cancel: cancel, detached: detached, done: done, signals: signals,
		exits: exits,
	}
	go func() {
		done <- aggregateLogsFollowWithOptions(followCtx, cmd, client, request, names, manifest, writer, errWriter, aggregateLogsFollowOptions{
			ready: ready, signals: signals, suppressWaiting: true,
			onEvent: session.recordEvent,
			onSignal: func(os.Signal) {
				close(detached)
				cancel()
			},
		})
	}()
	select {
	case <-ready:
		notifyUpFollowSignals(signals)
		return session, nil
	case err := <-done:
		cancel()
		if err == nil {
			err = errors.New("startup log follower stopped before it was ready")
		}
		return nil, err
	case <-followCtx.Done():
		cancel()
		return nil, followCtx.Err()
	}
}

func (s *upLogFollowSession) stop() error {
	if s == nil {
		return nil
	}
	signal.Stop(s.signals)
	s.cancel()
	return <-s.done
}

func (s *upLogFollowSession) wait() error {
	if s == nil {
		return nil
	}
	defer signal.Stop(s.signals)
	return <-s.done
}

// interrupted also honors an ErrInterrupted root cancellation: on Windows the
// root context and the follower both observe Ctrl+C, and the follower may see
// the canceled context first.
func (s *upLogFollowSession) interrupted() bool {
	if s == nil {
		return false
	}
	select {
	case <-s.detached:
		return true
	default:
		return errors.Is(context.Cause(s.ctx), ErrInterrupted)
	}
}

func (s *upLogFollowSession) recordEvent(name string, event output.Event) {
	if event.Exit == nil {
		return
	}
	if exit := s.exits[name]; exit != nil {
		exit.once.Do(func() { close(exit.done) })
	}
}

// waitForEarlyExits lets each follower render child output through the exit
// boundary before failed startup closes the streams. The wait is bounded;
// retained logs remain available if a follower or output writer stalls.
func (s *upLogFollowSession) waitForEarlyExits(results []manifestLaunchResult) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, result := range results {
		if result.Outcome != "exited_before_ready" {
			continue
		}
		exit := s.exits[result.Name]
		if exit == nil {
			continue
		}
		select {
		case <-exit.done:
		case <-ctx.Done():
			return
		}
	}
}

func manifestLaunchCommand(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, names []string) error {
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	if selection.scope == "global" {
		return manifestLaunchCommandWithState(ctx, cmd, version, buildTime, writer, manifestState{byName: make(map[string]project.Definition), selector: selection.selector}, names, false)
	}
	var manifest manifestState
	if selection.hasManifest {
		manifest, err = loadManifestSelection(ctx, selection)
	} else {
		manifest, err = loadManifest(ctx, cwd)
	}
	if err != nil {
		if !errors.Is(err, project.ErrManifestMissing) {
			return err
		}
		cfg, configErr := cliConfig(cmd, version, buildTime)
		if configErr != nil {
			return configErr
		}
		client, dialErr := daemonClient(ctx, cfg)
		if client != nil {
			_ = client.Close()
		}
		if dialErr != nil {
			return projectGuidanceError(err, selection.selector)
		}
		if selection.hasManifest {
			manifest, err = loadManifestSelection(ctx, selection)
		} else {
			manifest, err = loadManifestOrEmpty(ctx, cwd)
		}
		if err != nil {
			return err
		}
	}
	manifest.selector = selection.selector
	return manifestLaunchCommandWithState(ctx, cmd, version, buildTime, writer, manifest, names, false)
}

func manifestLaunchCommandWithState(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, manifest manifestState, names []string, preserveRecovery bool) error {
	return manifestLaunchCommandWithStateMode(ctx, cmd, version, buildTime, writer, manifest, names, preserveRecovery, false, nil, nil, time.Time{})
}

func manifestLaunchCommandWithStateMode(ctx context.Context, cmd *urfavecli.Command, version, buildTime string, writer io.Writer, manifest manifestState, names []string, preserveRecovery, ordered bool, progressWriter io.Writer, noCandidateErr error, followSince time.Time) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	followOutput := ordered && len(names) != 0 && upFollowsOutput(cmd, writer)
	if followOutput {
		writer = &synchronizedWriter{writer: writer}
		if followSince.IsZero() {
			followSince = time.Now()
		}
	}
	selection, err := selectedProjectDirectory(cmd)
	if err != nil {
		return err
	}
	cwd := selection.cwd
	if manifest.selector == "" {
		manifest.selector = selection.selector
	}
	if ordered && cmd.Bool("no-wait") && manifestNamesHaveAfter(manifest, names) {
		return newCLIUsageError(fmt.Errorf("hum up --no-wait is not allowed when the selected subgraph in %s declares after dependencies", manifestDisplayName(manifest)))
	}
	timeoutOverride, err := manifestTimeoutOverride(cmd)
	if err != nil {
		return newCLIUsageError(err)
	}
	if err := prepareManifestEnvironments(&manifest, names, os.Environ(), false); err != nil {
		return err
	}
	for _, name := range names {
		if definition, ok := manifest.byName[name]; ok {
			if err := validateTTYRequest(definition.TTY); err != nil {
				return fmt.Errorf("process %q: %w", name, err)
			}
		}
	}
	cfg, err := cliConfig(cmd, version, buildTime)
	if err != nil {
		return err
	}
	var client *daemon.Client
	if ordered && len(manifest.defs) == 0 {
		// An empty manifest must remain inert when no daemon exists, but an
		// existing daemon may still retain removed manifest sessions to report.
		client, err = daemonClient(ctx, cfg)
		if err != nil {
			if daemonUnavailable(err) {
				if noCandidateErr != nil {
					return projectGuidanceError(noCandidateErr, manifest.selector)
				}
				if cmd.Bool("json") {
					return nil
				}
				_, printErr := fmt.Fprintf(writer, "No processes are declared in %s.\n", manifestDisplayName(manifest))
				return printErr
			}
			return err
		}
	} else {
		client, err = runDaemonClient(ctx, cfg)
		if err != nil {
			return err
		}
	}
	defer client.Close()
	client.SetEventOperation(cmd.Name, daemon.NewOperationID(), "cli")
	if !ordered {
		scope := app.ScopeProject
		if manifest.selector == "--global" {
			scope = app.ScopeGlobal
		}
		for _, name := range names {
			if _, declared := manifest.byName[name]; declared {
				continue
			}
			retained, retainedErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: scope, Cwd: manifest.root})
			if manifest.missing && (retainedErr != nil || len(retained.Argv) == 0) {
				missing := noCandidateErr
				if missing == nil {
					missing = &project.ManifestMissingError{Start: manifest.missingStart, Root: manifest.root}
				}
				return projectGuidanceError(missing, manifest.selector)
			}
			if isNotFound(retainedErr) {
				return unresolvedNameError(suggestDeclaredName(retainedErr, manifest, name), name)
			}
		}
	}
	var followSession *upLogFollowSession
	if followOutput {
		followSession, err = startUpLogFollow(ctx, cmd, client, cwd, names, manifest, writer, progressWriter, followSince, cfg.ReadEntries, int(cfg.ReadBytes))
		if err != nil {
			return err
		}
		ctx = followSession.ctx
		defer func() {
			if followSession != nil {
				_ = followSession.stop()
			}
		}()
	}
	var results []manifestLaunchResult
	var progress *manifestProgressRenderer
	if ordered && !cmd.Bool("json") && !cmd.Bool("no-wait") && progressWriter != nil {
		progress = newManifestProgressRendererWithPolicy(progressWriter, len(names), colorPolicyForWriter(progressWriter), manifest.selector)
	}
	launched := &upLaunchRecorder{}
	if ordered {
		results, err = manifestUpSchedule(ctx, cmd, client, cwd, manifest, names, timeoutOverride, preserveRecovery, followSession != nil, progress, launched)
		if err == nil && cmd.Args().Len() == 0 {
			var removed []manifestLaunchResult
			removed, err = removedManifestResults(ctx, client, manifest)
			results = append(results, removed...)
			sort.SliceStable(results, func(i, j int) bool { return results[i].Name < results[j].Name })
		}
	} else {
		results, err = manifestStartConcurrent(ctx, cmd, client, cwd, manifest, names, timeoutOverride)
	}
	if followSession.interrupted() {
		session := followSession
		followSession = nil
		if waitErr := session.wait(); waitErr != nil {
			return waitErr
		}
		if err := stopInterruptedUpLaunches(client, manifest, launched, progressWriter, cfg.StopGrace); err != nil {
			return err
		}
		return urfavecli.Exit("", 130)
	}
	if err != nil {
		return err
	}
	for index := range results {
		results[index] = manifestResultWithSelector(results[index], manifest.selector)
	}
	if ordered {
		warnings := client.StartupWarnings()
		if len(warnings) != 0 {
			if cmd.Bool("json") {
				if err := encodeJSON(writer, protocol.StreamEvent{Op: protocol.OpEvent, Type: protocol.EventWarning, Warnings: warnings}); err != nil {
					return err
				}
			} else if progressWriter != nil {
				if err := writeStartupWarnings(progressWriter, warnings); err != nil {
					return err
				}
			}
		}
	}
	if ordered && len(results) == 0 && len(manifest.defs) == 0 {
		if noCandidateErr != nil {
			return projectGuidanceError(noCandidateErr, manifest.selector)
		}
		if cmd.Bool("json") {
			return nil
		}
		_, err = fmt.Fprintf(writer, "No processes are declared in %s.\n", manifestDisplayName(manifest))
		return err
	}
	if cmd.Bool("json") {
		for _, result := range results {
			if err := encodeJSON(writer, manifestResultJSON(result)); err != nil {
				return err
			}
		}
	} else if ordered {
		colors := colorPolicyForWriter(writer)
		if err := withSynchronizedWriter(writer, func(output io.Writer) error {
			return renderManifestLaunchTableWithPolicy(output, results, cmd.Bool("full"), colors)
		}); err != nil {
			return err
		}
	} else {
		for _, result := range results {
			if err := renderManifestLaunchHumanWithPolicy(writer, result, colorPolicy{}); err != nil {
				return err
			}
		}
	}
	launchErr := aggregateManifestExit(results)
	if followSession == nil {
		return launchErr
	}
	if launchErr != nil {
		session := followSession
		followSession = nil
		session.waitForEarlyExits(results)
		if err := session.stop(); err != nil {
			return err
		}
		return launchErr
	}
	statusWriter := progressWriter
	if statusWriter == nil {
		statusWriter = writer
	}
	if _, err := fmt.Fprintln(statusWriter, "hum up: startup complete; following logs (Ctrl+C detaches; hum down stops processes)"); err != nil {
		return err
	}
	session := followSession
	followSession = nil
	if err := session.wait(); err != nil {
		return err
	}
	if session.interrupted() {
		if _, err := fmt.Fprintln(statusWriter, "hum up: detached; processes still running (hum down stops them)"); err != nil {
			return err
		}
	}
	return nil
}

// upLaunchRecorder remembers declarations for which this up invocation issued
// a start request. Recording before the request preserves cleanup intent when
// Ctrl+C cancels the response after the daemon has already launched a process.
type upLaunchRecorder struct {
	mu    sync.Mutex
	names map[string]struct{}
}

func (r *upLaunchRecorder) recordAttempt(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names == nil {
		r.names = make(map[string]struct{})
	}
	r.names[name] = struct{}{}
}

func (r *upLaunchRecorder) launched() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.names))
	for name := range r.names {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// downCleanupContext gives every post-signal stop wave the same deadline.
type downCleanupContext struct {
	grace  time.Duration
	once   sync.Once
	ctx    context.Context
	cancel context.CancelFunc
}

func (c *downCleanupContext) forStop(ctx context.Context) context.Context {
	if ctx.Err() == nil {
		return ctx
	}
	c.once.Do(func() { c.ctx, c.cancel = boundedDaemonCleanup(c.grace) })
	return c.ctx
}

func (c *downCleanupContext) close() {
	if c.cancel != nil {
		c.cancel()
	}
}

// daemonCleanupSlack covers transport and daemon bookkeeping after stop grace.
const daemonCleanupSlack = 2 * time.Second

func boundedDaemonCleanup(grace time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), grace+daemonCleanupSlack)
}

func daemonCancellationError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("daemon %s request: %w", operation, err)
	}
	return err
}

// boundedDaemonRequest observes ctx while the command runs. A request sent
// after cancellation is cleanup and gets an independent grace-plus-slack
// deadline instead; live requests are not time-bounded because the daemon
// applies each process's admitted grace, which the CLI may not know.
func boundedDaemonRequest(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	if ctx.Err() != nil {
		return boundedDaemonCleanup(grace)
	}
	return context.WithCancel(ctx)
}

func stopGraceForName(processes []app.Process, name string, fallback time.Duration) time.Duration {
	for _, process := range processes {
		if process.Name == name {
			return process.StopGrace
		}
	}
	return fallback
}

func manifestStopGraceForCleanup(manifest manifestState, name string, fallback time.Duration) time.Duration {
	if definition, ok := manifest.byName[name]; ok && definition.StopGrace != nil {
		return *definition.StopGrace
	}
	return fallback
}

// stopInterruptedUpLaunches treats Ctrl+C during startup as abort. The
// canceled request may invalidate its connection, so cleanup uses a fresh one.
func stopInterruptedUpLaunches(client *daemon.Client, manifest manifestState, launched *upLaunchRecorder, progressWriter io.Writer, defaultGrace time.Duration) error {
	scope := app.ScopeProject
	if manifest.selector == "--global" {
		scope = app.ScopeGlobal
	}
	attempted := launched.launched()
	var stopped, failed []string
	dialCtx, cancelDial := boundedDaemonCleanup(defaultGrace)
	cleanupClient, dialErr := daemon.Dial(dialCtx, client.SocketPath())
	cancelDial()
	if dialErr != nil {
		failed = append(failed, attempted...)
	} else {
		defer cleanupClient.Close()
		for _, name := range attempted {
			stopCtx, cancel := boundedDaemonCleanup(manifestStopGraceForCleanup(manifest, name, defaultGrace))
			err := cleanupClient.Stop(stopCtx, daemon.StopRequest{Name: name, Scope: scope, Cwd: manifest.root})
			cancel()
			switch {
			case err == nil:
				stopped = append(stopped, name)
			case isNotFound(err), errors.Is(err, app.ErrNotRunning):
			default:
				failed = append(failed, name)
			}
		}
	}
	if progressWriter == nil {
		return nil
	}
	message := "hum up: startup interrupted; nothing was launched"
	if len(attempted) != 0 && len(stopped) == 0 && len(failed) == 0 {
		message = "hum up: startup interrupted; launched processes already stopped"
	}
	if len(stopped) != 0 {
		message = "hum up: startup interrupted; stopped " + strings.Join(stopped, ", ")
	}
	if len(failed) != 0 {
		if len(stopped) == 0 {
			message = "hum up: startup interrupted"
		}
		message += "; could not stop " + strings.Join(failed, ", ") + " (hum down stops them)"
	}
	_, err := fmt.Fprintln(progressWriter, message)
	return err
}

func manifestNamesHaveAfter(manifest manifestState, names []string) bool {
	for _, name := range names {
		if definition, ok := manifest.byName[name]; ok && len(definition.After) != 0 {
			return true
		}
	}
	return false
}

type manifestLaunchState struct {
	definition project.Definition
	process    app.Process
	result     manifestLaunchResult
	observedAt time.Time
}

func manifestScope(manifest manifestState) string {
	if manifest.selector == "--global" {
		return app.ScopeGlobal
	}
	return app.ScopeProject
}

func ensureNamedManifestStart(ctx context.Context, client *daemon.Client, cwd string, manifest manifestState, name string, preserveRecovery bool, onStart func(string)) (project.Definition, manifestLaunchResult, app.Process) {
	scope := manifestScope(manifest)
	definition, ok := manifest.byName[name]
	if !ok {
		definition = undefinedManifestDefinition(name)
		current, getErr := client.Get(ctx, daemon.GetRequest{Name: name, Scope: scope, Cwd: manifest.root})
		if getErr != nil || len(current.Argv) == 0 {
			return definition, manifestLaunchError(definition, fmt.Errorf("no process definition or retained launch specification for %q", name)), app.Process{}
		}
		definition.Source, definition.Argv, definition.Cwd = current.Source, append([]string(nil), current.Argv...), current.Cwd
		if app.IsActiveState(current.State) {
			return definition, manifestLaunchResultFor(definition, current, "already_running"), current
		}
		if onStart != nil {
			onStart(name)
		}
		process, startErr := client.Start(ctx, daemon.StartRequest{Name: name, Scope: scope, Root: manifest.root, Cwd: current.Cwd, TTY: current.TTY, Restart: string(app.RestartNever)})
		if startErr != nil {
			return definition, manifestLaunchError(definition, startErr), app.Process{}
		}
		return definition, manifestLaunchResultFor(definition, process, "started"), process
	}
	result, process, _, ensureErr := ensureManifestStart(ctx, client, cwd, manifest.root, definition, manifestEnvironment(manifest, definition), manifestEnvFingerprint(manifest, name), preserveRecovery, onStart)
	if ensureErr != nil {
		return definition, manifestLaunchError(definition, ensureErr), app.Process{}
	}
	return definition, result, process
}

func manifestStartConcurrent(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, cwd string, manifest manifestState, names []string, timeoutOverride time.Duration) ([]manifestLaunchResult, error) {
	recentOutput := cliRecentOutputReader(client, manifestScope(manifest), manifest.root)
	states := make([]manifestLaunchState, len(names))
	var launches sync.WaitGroup
	for index, name := range names {
		launches.Add(1)
		go func(index int, name string) {
			defer launches.Done()
			observedAt := time.Now()
			definition, result, process := ensureNamedManifestStart(ctx, client, cwd, manifest, name, false, nil)
			if result.Outcome == "started" && !process.Start.IsZero() {
				observedAt = process.Start
			} else if result.Outcome == "already_running" {
				observedAt = time.Now()
			}
			states[index] = manifestLaunchState{definition: definition, process: process, result: result, observedAt: observedAt}
		}(index, name)
	}
	launches.Wait()

	var waits sync.WaitGroup
	for index := range states {
		state := states[index]
		if cmd.Bool("no-wait") || (state.result.Outcome != "started" && state.result.Outcome != "already_running") {
			continue
		}
		if state.process.State != app.StateRunning {
			if state.definition.Ready == nil {
				continue
			}
			waits.Add(1)
			go func(index int, state manifestLaunchState) {
				defer waits.Done()
				timeout, timeoutErr := manifestTimeoutForResult(cmd, state.definition, timeoutOverride)
				if timeoutErr != nil {
					states[index].result = manifestLaunchError(state.definition, timeoutErr)
					return
				}
				timeout = manifestRemainingTimeout(timeout, state.observedAt)
				result, waitErr := cliReadinessResult(client, ctx, cwd, state.definition, state.process, state.result.Outcome, timeout, recentOutput)
				if waitErr != nil {
					result = manifestLaunchError(state.definition, waitErr)
				}
				states[index].result = result
			}(index, state)
			continue
		}
		if state.process.Readiness == nil || !orchestrate.ReadinessPending(state.process.Readiness.State) {
			continue
		}
		waits.Add(1)
		go func(index int, state manifestLaunchState) {
			defer waits.Done()
			timeout, timeoutErr := manifestTimeoutForResult(cmd, state.definition, timeoutOverride)
			if timeoutErr != nil {
				states[index].result = manifestLaunchError(state.definition, timeoutErr)
				return
			}
			timeout = manifestRemainingTimeout(timeout, state.observedAt)
			result, waitErr := cliReadinessResult(client, ctx, cwd, state.definition, state.process, state.result.Outcome, timeout, recentOutput)
			if waitErr != nil {
				result = manifestLaunchError(state.definition, waitErr)
			}
			states[index].result = result
		}(index, state)
	}
	waits.Wait()
	results := make([]manifestLaunchResult, len(states))
	for index, state := range states {
		results[index] = state.result
	}
	return results, nil
}

func manifestTimeoutForResult(cmd *urfavecli.Command, definition project.Definition, override time.Duration) (time.Duration, error) {
	if override != 0 {
		return override, nil
	}
	return parseManifestTimeout(cmd, definition)
}

func manifestRemainingTimeout(timeout time.Duration, observedAt time.Time) time.Duration {
	remaining := timeout - time.Since(observedAt)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

type manifestUpScheduleOps struct {
	start        func(context.Context, project.Definition) (manifestLaunchResult, app.Process, time.Time)
	readiness    func(context.Context, project.Definition, app.Process, string, time.Duration) (manifestLaunchResult, error)
	skipped      func(context.Context, project.Definition, []string) manifestLaunchResult
	get          func(context.Context, string, string) (orchestrate.Process, error)
	isNotFound   func(error) bool
	recentOutput orchestrate.RecentOutputReader
}

func manifestUpSchedule(ctx context.Context, cmd *urfavecli.Command, client *daemon.Client, cwd string, manifest manifestState, names []string, timeoutOverride time.Duration, preserveRecovery, attached bool, progress *manifestProgressRenderer, launched *upLaunchRecorder) ([]manifestLaunchResult, error) {
	ops := manifestUpScheduleOps{
		start: func(ctx context.Context, definition project.Definition) (manifestLaunchResult, app.Process, time.Time) {
			observedAt := time.Now()
			_, result, process := ensureNamedManifestStart(ctx, client, cwd, manifest, definition.Name, preserveRecovery, launched.recordAttempt)
			if result.Outcome == "started" && !process.Start.IsZero() {
				observedAt = process.Start
			} else if result.Outcome == "already_running" {
				observedAt = time.Now()
			}
			return result, process, observedAt
		},
		readiness: func(ctx context.Context, definition project.Definition, process app.Process, outcome string, timeout time.Duration) (manifestLaunchResult, error) {
			return cliReadinessResult(client, ctx, cwd, definition, process, outcome, timeout, nil)
		},
		skipped: func(ctx context.Context, definition project.Definition, blocked []string) manifestLaunchResult {
			return manifestLaunchSkipped(ctx, client, manifest.root, definition, blocked)
		},
		get: func(ctx context.Context, name, root string) (orchestrate.Process, error) {
			process, err := client.Get(ctx, daemon.GetRequest{Name: name, Cwd: root, EnvFingerprint: manifestEnvFingerprint(manifest, name)})
			return cliOrchestrateProcess(process), err
		},
		isNotFound: isNotFound,
	}
	// Attached up already streams each declaration's output.
	if !attached {
		ops.recentOutput = cliRecentOutputReader(client, manifestScope(manifest), manifest.root)
	}
	return manifestUpScheduleWithOps(ctx, cmd, manifest, names, timeoutOverride, progress, ops)
}

func manifestUpScheduleWithOps(ctx context.Context, cmd *urfavecli.Command, manifest manifestState, names []string, timeoutOverride time.Duration, progress *manifestProgressRenderer, ops manifestUpScheduleOps) ([]manifestLaunchResult, error) {
	definitions := make([]orchestrate.Definition, 0, len(names))
	for _, name := range names {
		if definition, ok := manifest.byName[name]; ok {
			definitions = append(definitions, cliOrchestrateDefinition(definition))
		}
	}
	sharedResults, err := orchestrate.OrchestrateUp(ctx, orchestrate.UpOptions{
		Root: manifest.root, Definitions: definitions, Names: names, NoWait: cmd.Bool("no-wait"),
		TimeoutFor: func(definition orchestrate.Definition) (time.Duration, error) {
			projectDefinition := manifest.byName[definition.Name]
			return manifestTimeoutForResult(cmd, projectDefinition, timeoutOverride)
		},
	}, orchestrate.UpOperations{
		Start: func(ctx context.Context, definition orchestrate.Definition) (orchestrate.StartResult, error) {
			projectDefinition := manifest.byName[definition.Name]
			result, process, observedAt := ops.start(ctx, projectDefinition)
			shared := cliSharedLaunchResult(projectDefinition, result, &process)
			return orchestrate.StartResult{Result: shared, Process: cliOrchestrateProcess(process), ObservedAt: observedAt}, nil
		},
		Readiness: func(ctx context.Context, definition orchestrate.Definition, process orchestrate.Process, outcome string, timeout time.Duration) (orchestrate.Result, error) {
			projectDefinition := manifest.byName[definition.Name]
			appProcess := cliAppProcess(process)
			result, waitErr := ops.readiness(ctx, projectDefinition, appProcess, outcome, timeout)
			return cliSharedLaunchResult(projectDefinition, result, &appProcess), waitErr
		},
		Skipped: func(ctx context.Context, definition orchestrate.Definition, blocked []string) orchestrate.Result {
			projectDefinition := manifest.byName[definition.Name]
			return cliSharedLaunchResult(projectDefinition, ops.skipped(ctx, projectDefinition, blocked), nil)
		},
		Get:          ops.get,
		IsNotFound:   ops.isNotFound,
		RecentOutput: ops.recentOutput,
		OnProgress: func(event orchestrate.ProgressEvent) {
			if progress == nil {
				return
			}
			projectDefinition := manifest.byName[event.Definition.Name]
			result := cliManifestLaunchResult(projectDefinition, event.Result)
			if event.Terminal {
				progress.writeTerminal(result)
			} else {
				progress.writeInitial(projectDefinition, result)
			}
		},
	})
	if progress != nil {
		if closeErr := progress.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return nil, err
	}
	results := make([]manifestLaunchResult, 0, len(sharedResults))
	for _, shared := range sharedResults {
		definition := manifest.byName[shared.Name]
		if definition.Name == "" {
			definition = undefinedManifestDefinition(shared.Name)
		}
		results = append(results, cliManifestLaunchResult(definition, shared))
	}
	return results, nil
}

func manifestProgressWaitsForReadiness(definition project.Definition, result manifestLaunchResult) bool {
	return orchestrate.ProgressWaitsForReadiness(cliOrchestrateDefinition(definition), cliSharedLaunchResult(definition, result, nil))
}

func stopInterruptedRun(client *daemon.Client, request daemon.StopRequest, grace time.Duration) error {
	stopCtx, cancel := boundedDaemonCleanup(grace)
	defer cancel()
	if err := client.Stop(stopCtx, request); err != nil && !errors.Is(err, app.ErrNotRunning) {
		return fmt.Errorf("daemon stop request: %w", err)
	}
	return nil
}

func notifyFollowSignals() chan os.Signal {
	signals := make(chan os.Signal, 4)
	registerFollowSignals(signals)
	return signals
}

type followerResult struct {
	event output.Event
	err   error
}

// bufferFollower buffers live events while the caller pages retained output.
// A full buffer is backpressure, not an error: the daemon blocks its write
// until the caller drains, and genuine loss still arrives as an eviction or a
// truncated read on the stream itself.
func bufferFollower(follower *daemon.Follower, capacity int) (<-chan followerResult, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan followerResult, capacity)
	go func() {
		for {
			event, err := follower.Next(ctx)
			if ctx.Err() != nil {
				return
			}
			select {
			case results <- followerResult{event: event, err: err}:
				if err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return results, cancel
}

func bufferedFollowLoop(parent context.Context, follower *daemon.Follower, signals <-chan os.Signal, results <-chan followerResult, onEvent func(output.Event) error) error {
	parent = nonNilContext(parent)
	for {
		select {
		case result := <-results:
			if parent.Err() != nil {
				return nil
			}
			if result.err != nil {
				if errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, io.EOF) {
					return nil
				}
				return result.err
			}
			if err := onEvent(result.event); err != nil {
				return err
			}
		case sig, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			if sig == os.Interrupt || sig == syscall.SIGTERM || sig == syscall.SIGHUP {
				_ = follower.Close()
				return nil
			}
		case <-parent.Done():
			_ = follower.Close()
			return nil
		}
	}
}

func followLoop(parent context.Context, follower *daemon.Follower, signals <-chan os.Signal, onEvent func(output.Event) error, onSignal func(os.Signal) (bool, error)) (exitCode int, exited bool, err error) {
	parent = nonNilContext(parent)
	nextCtx, cancelNext := context.WithCancel(context.Background())
	defer cancelNext()

	next := make(chan followerResult, 1)
	requestNext := func() {
		go func() {
			event, nextErr := follower.Next(nextCtx)
			result := followerResult{event: event, err: nextErr}
			select {
			case next <- result:
			case <-nextCtx.Done():
			}
		}()
	}
	requestNext()

	closeFollower := func() {
		cancelNext()
		_ = follower.Close()
	}
	for {
		select {
		case result := <-next:
			if parent.Err() != nil {
				closeFollower()
				return 0, false, nil
			}
			if result.err != nil {
				closeFollower()
				if errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, io.EOF) {
					return 0, false, nil
				}
				return 0, false, result.err
			}
			if err := onEvent(result.event); err != nil {
				closeFollower()
				return 0, false, err
			}
			requestNext()
		case sig, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			if sig == nil {
				continue
			}
			if parent.Err() != nil {
				closeFollower()
				return 0, false, nil
			}
			done, signalErr := onSignal(sig)
			if signalErr != nil {
				closeFollower()
				return 0, false, signalErr
			}
			if done {
				closeFollower()
				return 0, false, nil
			}
		case <-parent.Done():
			closeFollower()
			return 0, false, nil
		}
	}
}

func skillCommand(_ context.Context, cmd *urfavecli.Command, writer io.Writer) error {
	if err := rejectProjectOverride(cmd, "skill"); err != nil {
		return err
	}
	if err := requireNoArgs(cmd, "skill"); err != nil {
		return err
	}
	_, err := io.WriteString(writer, skill.Content())
	return err
}

func requireNoArgs(cmd *urfavecli.Command, name string) error {
	if cmd.NArg() != 0 {
		return newCLIUsageError(fmt.Errorf("%s accepts no positional arguments", name))
	}
	return nil
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
