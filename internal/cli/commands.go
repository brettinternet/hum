package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"

	"hum/internal/app"
	"hum/internal/daemon"
	"hum/internal/project"
	"hum/internal/protocol"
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
			Usage:         "restart processes",
			UsageText:     "hum restart (NAME... | --all | --changed) [--no-wait] [--timeout DURATION] [--json]",
			ArgsUsage:     "[NAME...]",
			ShellComplete: completeProcessNames,
			Description:   "Stop and relaunch processes using their current definitions. Pass names, --all for every active process, or --changed for active processes whose definition or environment changed. Exit codes: 0 success; exit 1 for request or validation error; exit 2 for readiness timeout; exit 3 for exited before readiness.\n\nExamples:\n  hum restart api\n  hum restart --changed\n  hum restart --all",
			Flags: []urfavecli.Flag{
				&urfavecli.BoolFlag{Name: "all", DefaultText: "false", Usage: "restart every active process in the selected scope"},
				&urfavecli.BoolFlag{Name: "changed", DefaultText: "false", Usage: "restart active manifest processes whose definition or environment changed"},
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
	all := cmd.Bool("all")
	processes, warnings, err := projectProcessList(ctx, cmd, version, buildTime, all)
	if err != nil {
		return err
	}
	var missingRoots []string
	if all {
		missingRoots = detectMissingRoots(processes)
	}
	if !cmd.Bool("json") {
		if err := writeStartupWarnings(errWriter, warnings); err != nil {
			return err
		}
	}
	if cmd.Bool("json") {
		return encodeJSON(writer, processListJSON(processes, warnings, missingRoots...))
	}
	root := ""
	if len(processes) == 0 {
		if selection, selectionErr := selectedProjectDirectory(cmd); selectionErr == nil {
			root = selection.root
		}
	}
	return renderListHumanWithMissingRoots(writer, processes, all, cmd.Bool("full"), missingRoots, root)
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

func detectMissingRoots(processes []app.Process) []string {
	seen := make(map[string]struct{})
	var missing []string
	for _, process := range processes {
		if process.Scope == app.ScopeGlobal || process.Root == "" {
			continue
		}
		if _, ok := seen[process.Root]; ok {
			continue
		}
		seen[process.Root] = struct{}{}
		if _, err := os.Stat(process.Root); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, process.Root)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return missing
}

func processListJSON(processes []app.Process, warnings []protocol.StartupWarning, missingRoots ...string) listJSON {
	items := make([]listProcessJSON, 0, len(processes))
	for _, process := range processes {
		items = append(items, processJSON(process))
	}
	return listJSON{Processes: items, MissingRoots: missingRoots, Warnings: warnings}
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
