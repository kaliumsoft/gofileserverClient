package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"golang.org/x/term"
)

// takeConfigFlag removes "--config DIR" or "--config=DIR" from args and returns the directory.
func takeConfigFlag(args []string) ([]string, string) {
	var rest []string
	dir := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--config" && i+1 < len(args):
			dir = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--config="):
			dir = strings.TrimPrefix(args[i], "--config=")
		default:
			rest = append(rest, args[i])
		}
	}
	return rest, dir
}

func runCLI(args []string) error {
	cliMode = true
	ctx := context.Background()
	if len(args) == 0 {
		printCLIHelp()
		return nil
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		printCLIHelp()
		return nil
	}
	jsonOutput := false
	if args[len(args)-1] == "--json" {
		jsonOutput = true
		args = args[:len(args)-1]
	}
	if len(args) == 0 {
		return fmt.Errorf("command required")
	}
	var result any
	var err error
	var unlisted error // folders whose conflicts cannot be read
	switch args[0] {
	case "accounts":
		result, err = accounts(ctx)
	case "mappings":
		result, err = mappings(ctx)
	case "conflicts":
		result, unlisted, err = cliConflicts(ctx)
	case "sync":
		result, err = cliSync(ctx, args)
	case "pause", "resume":
		return cliPause(ctx, args)
	case "remove-account":
		return cliRemoveAccount(ctx, args)
	case "add-account", "edit-account":
		return cliSaveAccount(ctx, args)
	case "add-mapping":
		return cliAddMapping(ctx, args)
	default:
		printCLIHelp()
		return fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		return err
	}
	return printCLIResult(result, jsonOutput, unlisted)
}

// cliConflicts also returns, as unlisted, the folders whose conflicts cannot be read.
func cliConflicts(ctx context.Context) (rows []Conflict, unlisted, err error) {
	var ms []Mapping
	if ms, err = mappings(ctx); err == nil {
		rows, err = conflicts(ctx)
	}
	for _, m := range ms {
		reason := m.Error
		// conflicts() gives a folder whose list cannot be read the path ".".
		if i := slices.IndexFunc(rows, func(c Conflict) bool { return c.MappingID == m.ID && c.Path == "." }); i >= 0 {
			reason = strings.TrimPrefix(rows[i].Reason, notSyncedPrefix)
			rows = slices.Delete(rows, i, i+1)
		}
		if reason != "" {
			unlisted = errors.Join(unlisted, fmt.Errorf("conflicts of %s (%s) are not listed: %s", m.RemoteLabel, m.ID, reason))
		}
	}
	return rows, unlisted, err
}

func cliSync(ctx context.Context, args []string) ([]SyncResult, error) {
	options := syncOptions{output: os.Stderr}
	for i := 1; i < len(args); i++ {
		flag := args[i]
		switch flag {
		case "--mapping":
			i++
			if i >= len(args) || args[i] == "" || options.mappingID != "" {
				return nil, fmt.Errorf("provide one --mapping MAPPING_ID")
			}
			options.mappingID = args[i]
		case "--verbose", "-v":
			options.verbose = true
		case "--progress":
			options.progress = true
		default:
			return nil, fmt.Errorf("unknown sync option %q", flag)
		}
	}
	return syncAllWithOptions(ctx, options)
}

func cliPause(ctx context.Context, args []string) error {
	paused := args[0] == "pause"
	verb := map[bool]string{true: "Paused", false: "Resumed"}[paused]
	if len(args) == 2 && args[1] == "--all" {
		ms, err := readMappings(ctx, "")
		if err != nil {
			return err
		}
		for _, m := range ms {
			if err := setPaused(ctx, m.ID, paused); err != nil {
				return err
			}
			fmt.Printf("%s %s\n", verb, m.ID)
		}
		return nil
	}
	if len(args) != 2 || args[1] == "" {
		return fmt.Errorf("usage: gofileserver-sync %s MAPPING_ID|--all", args[0])
	}
	if err := setPaused(ctx, args[1], paused); err != nil {
		return err
	}
	fmt.Printf("%s %s\n", verb, args[1])
	return nil
}

func cliRemoveAccount(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: gofileserver-sync remove-account ACCOUNT_ID")
	}
	return removeAccount(ctx, args[1])
}

// cliSaveAccount runs add-account and edit-account.
func cliSaveAccount(ctx context.Context, args []string) error {
	var id string
	var alias *string
	if len(args) >= 3 && args[len(args)-2] == "--alias" {
		alias = &args[len(args)-1]
		args = args[:len(args)-2]
	}
	if args[0] == "edit-account" {
		if len(args) != 4 || args[1] == "" {
			return fmt.Errorf("usage: gofileserver-sync edit-account ACCOUNT_ID SERVER USERNAME")
		}
		id = args[1]
		args = args[1:]
	} else if len(args) != 3 {
		return fmt.Errorf("usage: gofileserver-sync add-account SERVER USERNAME")
	}
	var password []byte
	var err error
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "App password: ")
		password, err = term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
	} else {
		password, err = io.ReadAll(os.Stdin)
	}
	if err == nil {
		password = []byte(strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r"))
		defer clear(password)
		err = saveAccount(ctx, id, args[1], args[2], string(password), alias)
	}
	return err
}

func cliAddMapping(ctx context.Context, args []string) error {
	if len(args) != 4 {
		return fmt.Errorf("usage: gofileserver-sync add-mapping ACCOUNT_ID REMOTE_PATH LOCAL_PATH")
	}
	return addMapping(ctx, args[1], args[2], args[3])
}

func printCLIResult(result any, jsonOutput bool, unlisted error) error {
	failed := syncFailures(result)
	if jsonOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			return err
		}
		return errors.Join(failedErr(failed), unlisted)
	}
	switch rows := result.(type) {
	case []Account:
		if len(rows) == 0 {
			fmt.Println("No accounts yet. Add one with: gofileserver-sync add-account SERVER USERNAME < password.txt")
		}
		for _, row := range rows {
			label := row.Username + " @ " + row.Server
			if row.Alias != "" {
				label = row.Alias + " · " + label
			}
			fmt.Printf("%s  %s\n", row.ID, label)
		}
	case []Mapping:
		if len(rows) == 0 {
			fmt.Println("No sync folders yet. Add one with: gofileserver-sync add-mapping ACCOUNT_ID REMOTE_PATH LOCAL_PATH")
		}
		for _, row := range rows {
			state := "active"
			if row.Paused {
				state = "paused"
			}
			fmt.Printf("%s  %s\n    %s\n    %s\n", row.ID, state, row.RemoteLabel, row.Local)
			if row.Error != "" {
				fmt.Printf("    %s\n", row.Error)
			}
		}
	case []Conflict:
		if len(rows) == 0 {
			fmt.Println("No conflicts.")
		}
		for _, row := range rows {
			fmt.Printf("%s: %s\n", row.Path, row.Reason)
		}
	case []SyncResult:
		if len(rows) == 0 {
			fmt.Println("No sync folders configured. Add one with: gofileserver-sync add-mapping ACCOUNT_ID REMOTE_PATH LOCAL_PATH")
		}
		for _, row := range rows {
			fmt.Printf("%s: %s\n", row.MappingID, row.Message)
		}
	default:
		return fmt.Errorf("unsupported command result")
	}
	return errors.Join(failedErr(failed), unlisted)
}

// syncFailures counts sync folders that failed or left files out, so the CLI can exit non-zero.
func syncFailures(result any) int {
	rows, ok := result.([]SyncResult)
	if !ok {
		return 0
	}
	n := 0
	for _, r := range rows {
		if strings.HasPrefix(r.Message, syncFailedPrefix) || strings.HasSuffix(r.Message, notSyncedSuffix) {
			n++
		}
	}
	return n
}

func failedErr(n int) error {
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%d sync folder(s) failed or incomplete", n)
}

func printCLIHelp() {
	fmt.Print(`GoFileServer Sync

Usage:
  gofileserver-sync <command> [arguments] [--json] [--config DIR]

  --config DIR  use DIR for settings and credentials (default: ~/.config/gofileserver-sync,
                on macOS ~/Library/Application Support/gofileserver-sync,
                on Windows %AppData%\gofileserver-sync)

Commands:
  accounts                                  List saved accounts
  add-account SERVER USERNAME [--alias NAME] Save account; prompts for password without echo
  edit-account ACCOUNT_ID SERVER USERNAME [--alias NAME] Validate and update account (changed identity pauses folders)
  remove-account ACCOUNT_ID                 Forget account and mappings, keep files
  mappings                                  List configured sync folders
  pause MAPPING_ID|--all                    Stop automatic and manual sync of a folder (or all)
  resume MAPPING_ID|--all                   Allow sync of a paused folder again (or all)
  add-mapping ACCOUNT_ID REMOTE_PATH LOCAL_PATH
                                            Configure a sync folder
  sync                                      Sync all active folders now
    --mapping MAPPING_ID                     Sync only this folder
    --verbose, -v                            List each file action
    --progress                               Show transfer byte progress
  conflicts                                 List files needing review
  help                                      Show this help

Examples:
  gofileserver-sync add-account https://files.example.org alice
  gofileserver-sync add-mapping ACCOUNT_ID Documents/Projects ~/Projects
  gofileserver-sync sync --verbose --progress
  gofileserver-sync mappings --json
`)
}
