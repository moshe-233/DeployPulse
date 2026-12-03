package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/moshe-233/DeployPulse/internal/client"
	"github.com/moshe-233/DeployPulse/internal/wire"
)

type clientFactory func(client.Options) (client.Client, error)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, func(options client.Options) (client.Client, error) {
		return client.NewHTTP(options)
	}))
}

func run(args []string, stdout, stderr io.Writer, factory clientFactory) int {
	options, commandArgs, jsonOutput, err := parseGlobalFlags(args)
	if err != nil {
		writeCLIError(stderr, err)
		return 2
	}
	if factory == nil {
		factory = func(options client.Options) (client.Client, error) { return client.NewHTTP(options) }
	}
	api, err := factory(options)
	if err != nil {
		writeCLIError(stderr, err)
		return 2
	}
	if len(commandArgs) == 0 {
		writeCLIError(stderr, errors.New("command is required"))
		return 2
	}

	command := commandArgs[0]
	switch command {
	case "deploy":
		return runDeploy(api, commandArgs[1:], jsonOutput, stdout, stderr)
	case "status":
		return runStatus(api, commandArgs[1:], jsonOutput, stdout, stderr)
	case "history":
		return runHistory(api, commandArgs[1:], jsonOutput, stdout, stderr)
	case "rollback":
		return runRollback(api, commandArgs[1:], jsonOutput, stdout, stderr)
	case "unlock":
		return runUnlock(api, commandArgs[1:], jsonOutput, stdout, stderr)
	case "report":
		return runReport(api, commandArgs[1:], jsonOutput, stdout, stderr)
	default:
		writeCLIError(stderr, fmt.Errorf("unknown command %q", command))
		return 2
	}
}

func parseGlobalFlags(args []string) (client.Options, []string, bool, error) {
	var options client.Options
	var jsonOutput bool
	global := flag.NewFlagSet("deploypulse", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	global.StringVar(&options.Endpoint, "endpoint", "http://127.0.0.1:9080", "")
	tokenEnv := global.String("token-env", "", "")
	global.DurationVar(&options.Timeout, "timeout", 10*time.Second, "")
	global.BoolVar(&jsonOutput, "json", false, "")
	if err := global.Parse(args); err != nil {
		return client.Options{}, nil, false, err
	}
	if options.Timeout <= 0 {
		return client.Options{}, nil, false, errors.New("timeout must be positive")
	}
	if *tokenEnv != "" {
		options.Token = os.Getenv(*tokenEnv)
		if options.Token == "" {
			return client.Options{}, nil, false, fmt.Errorf("token environment variable %q is empty", *tokenEnv)
		}
	}
	return options, global.Args(), jsonOutput, nil
}

func runDeploy(api client.Client, args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("deploy", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	version := flags.String("version", "", "")
	faultMode := flags.String("fault-mode", "", "")
	ordered, err := reorderFlags(args, map[string]bool{"version": true, "fault-mode": true})
	if err != nil {
		return commandError(stderr, err)
	}
	if err := flags.Parse(ordered); err != nil {
		return commandError(stderr, err)
	}
	if flags.NArg() != 1 || *version == "" {
		return commandError(stderr, errors.New("usage: deploypulse deploy <service> --version <version> [--fault-mode <enum>]"))
	}
	request := wire.DeployRequest{Version: wire.Version(*version)}
	if *faultMode != "" {
		value := wire.FaultMode(*faultMode)
		request.FaultMode = &value
	}
	response, err := api.Deploy(context.Background(), wire.ServiceName(flags.Arg(0)), request)
	if err != nil {
		return clientError(stderr, err)
	}
	return printValue(stdout, jsonOutput, response, admissionTable(response))
}

func runStatus(api client.Client, args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		return commandError(stderr, errors.New("usage: deploypulse status <service>"))
	}
	response, err := api.Status(context.Background(), wire.ServiceName(args[0]))
	if err != nil {
		return clientError(stderr, err)
	}
	return printValue(stdout, jsonOutput, response, statusTable(response))
}

func runHistory(api client.Client, args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("history", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	limit := flags.Int("limit", 0, "")
	before := flags.String("before", "", "")
	ordered, err := reorderFlags(args, map[string]bool{"limit": true, "before": true})
	if err != nil {
		return commandError(stderr, err)
	}
	if err := flags.Parse(ordered); err != nil {
		return commandError(stderr, err)
	}
	if flags.NArg() != 1 || *limit < 0 || *limit > 100 {
		return commandError(stderr, errors.New("usage: deploypulse history <service> [--limit 1..100] [--before <deploy_id>]"))
	}
	var cursor *wire.DeploymentID
	if *before != "" {
		value := wire.DeploymentID(*before)
		cursor = &value
	}
	response, err := api.History(context.Background(), wire.ServiceName(flags.Arg(0)), *limit, cursor)
	if err != nil {
		return clientError(stderr, err)
	}
	return printValue(stdout, jsonOutput, response, historyTable(response))
}

func runRollback(api client.Client, args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		return commandError(stderr, errors.New("usage: deploypulse rollback <service>"))
	}
	response, err := api.Rollback(context.Background(), wire.ServiceName(args[0]))
	if err != nil {
		return clientError(stderr, err)
	}
	return printValue(stdout, jsonOutput, response, admissionTable(response))
}

func runUnlock(api client.Client, args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		return commandError(stderr, errors.New("usage: deploypulse unlock <service>"))
	}
	response, err := api.Unlock(context.Background(), wire.ServiceName(args[0]))
	if err != nil {
		return clientError(stderr, err)
	}
	return printValue(stdout, jsonOutput, response, serviceTable(response))
}

func runReport(api client.Client, args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("report", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	format := flags.String("format", "", "")
	ordered, err := reorderFlags(args, map[string]bool{"format": true})
	if err != nil {
		return commandError(stderr, err)
	}
	if err := flags.Parse(ordered); err != nil {
		return commandError(stderr, err)
	}
	if flags.NArg() != 1 {
		return commandError(stderr, errors.New("usage: deploypulse report <deploy_id> [--format json|markdown]"))
	}
	if jsonOutput && *format == "markdown" {
		return commandError(stderr, errors.New("conflict between --json and --format markdown"))
	}
	markdown := *format == "markdown" || (*format == "" && !jsonOutput)
	if *format != "" && *format != "json" && *format != "markdown" {
		return commandError(stderr, errors.New("format must be json or markdown"))
	}
	body, err := api.Report(context.Background(), wire.DeploymentID(flags.Arg(0)), markdown)
	if err != nil {
		return clientError(stderr, err)
	}
	defer body.Close()
	if _, err := io.Copy(stdout, body); err != nil {
		writeCLIError(stderr, err)
		return 1
	}
	return 0
}

func printValue(stdout io.Writer, jsonOutput bool, value any, table string) int {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(value); err != nil {
			return 1
		}
		return 0
	}
	_, err := io.WriteString(stdout, table)
	if err != nil {
		return 1
	}
	return 0
}

func clientError(stderr io.Writer, err error) int {
	var serverError *client.ServerError
	if errors.As(err, &serverError) {
		writeCLIError(stderr, err)
		switch serverError.Code {
		case "service_busy", "slot_occupied", "circuit_open":
			return 3
		case "invalid_input", "unauthorized", "forbidden", "not_found", "no_rollback_target":
			return 2
		default:
			return 1
		}
	}
	writeCLIError(stderr, err)
	return 1
}

func commandError(stderr io.Writer, err error) int {
	writeCLIError(stderr, err)
	return 2
}

func writeCLIError(stderr io.Writer, err error) {
	_, _ = fmt.Fprintln(stderr, err)
}

func admissionTable(value wire.AdmissionResponse) string {
	outcome := value.Outcome
	if outcome == "" {
		outcome = "accepted"
	}
	d := value.Deployment
	return fmt.Sprintf("ID\tSERVICE\tVERSION\tSTATUS\tOUTCOME\tTRIGGER\tSLOT\n%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.Service, d.Version, d.Status, outcome, d.TriggerType, d.TargetSlot)
}

func deploymentTable(value wire.Deployment) string {
	return fmt.Sprintf("ID\tSERVICE\tVERSION\tSTATUS\tTRIGGER\tSLOT\n%s\t%s\t%s\t%s\t%s\t%s\n", value.ID, value.Service, value.Version, value.Status, value.TriggerType, value.TargetSlot)
}

func statusTable(value wire.StatusResponse) string {
	current := "none"
	if value.Current != nil {
		current = string(value.Current.ID)
	}
	return fmt.Sprintf("SERVICE\tCIRCUIT\tFAILURES\tACTIVE_SLOT\tCURRENT\n%s\t%s\t%d\t%s\t%s\n", value.Service.Name, value.Service.CircuitState, value.Service.ConsecutiveFailures, nullableSlot(value.Service.ActiveSlot), current)
}

func historyTable(value wire.HistoryResponse) string {
	var builder strings.Builder
	builder.WriteString("ID\tVERSION\tSTATUS\tTRIGGER\tCREATED_AT\n")
	for _, item := range value.Items {
		builder.WriteString(fmt.Sprintf("%s\t%s\t%s\t%s\t%s\n", item.ID, item.Version, item.Status, item.TriggerType, item.CreatedAt))
	}
	return builder.String()
}

func serviceTable(value wire.Service) string {
	return fmt.Sprintf("SERVICE\tCIRCUIT\tFAILURES\tACTIVE_SLOT\n%s\t%s\t%d\t%s\n", value.Name, value.CircuitState, value.ConsecutiveFailures, nullableSlot(value.ActiveSlot))
}

func nullableSlot(value *wire.Slot) string {
	if value == nil {
		return "-"
	}
	return string(*value)
}

func reorderFlags(args []string, valueFlags map[string]bool) ([]string, error) {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		value := args[index]
		if !strings.HasPrefix(value, "--") {
			positionals = append(positionals, value)
			continue
		}
		nameValue := strings.TrimPrefix(value, "--")
		name, inlineValue, hasInlineValue := strings.Cut(nameValue, "=")
		if !valueFlags[name] {
			return nil, fmt.Errorf("unknown option --%s", name)
		}
		flags = append(flags, "--"+name)
		if hasInlineValue {
			flags[len(flags)-1] += "=" + inlineValue
			continue
		}
		if index+1 >= len(args) || strings.HasPrefix(args[index+1], "--") {
			return nil, fmt.Errorf("option --%s requires a value", name)
		}
		index++
		flags = append(flags, args[index])
	}
	return append(flags, positionals...), nil
}
