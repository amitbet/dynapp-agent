package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/amitbet/dynapp-agent/shellagent"
	"github.com/amitbet/dynapp-agent/shellagent/hosted"
)

const hostedUsage = `usage: dynapp-shell-agent [--state-dir DIR] hosted import-db [--replace] <storeId> <name|main> <file>

import-db copies an SQLite file into a stopped hosted server's data folder
(VACUUM INTO, then PRAGMA quick_check). <name> must be declared in the
server's server.store "databases"; main is the classic db.sqlite.`

// runHostedCommand runs `dynapp-shell-agent hosted …` and returns the exit
// status.
func runHostedCommand(args []string, stateDir string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "import-db" {
		fmt.Fprintln(stderr, hostedUsage)
		return 2
	}
	flags := flag.NewFlagSet("import-db", flag.ContinueOnError)
	flags.SetOutput(stderr)
	replace := flags.Bool("replace", false, "overwrite a database that already has data")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if flags.NArg() != 3 {
		fmt.Fprintln(stderr, hostedUsage)
		return 2
	}
	if stateDir == "" {
		resolved, err := shellagent.DefaultStateDir()
		if err != nil {
			fmt.Fprintln(stderr, "dynapp-shell-agent:", err)
			return 1
		}
		stateDir = resolved
	}
	result, err := hosted.ImportDatabase(context.Background(), hosted.ImportOptions{
		StateDir: stateDir, StoreID: flags.Arg(0), Database: flags.Arg(1), Source: flags.Arg(2), Replace: *replace,
	})
	if err != nil {
		fmt.Fprintln(stderr, "dynapp-shell-agent:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Imported %s into %s (%d bytes).\n", flags.Arg(2), result.Path, result.Bytes)
	return 0
}
