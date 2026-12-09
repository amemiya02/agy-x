package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/amemiya02/agy-x/internal/doctor"
)

func init() {
	commands["doctor"] = runDoctor
}

// runDoctor implements `agy-x doctor [--fix] [--json] [--workspace DIR]`.
// Exit status: 0 when no check failed, 1 when one did, 2 on usage errors.
func runDoctor(args []string, _ io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fix := fs.Bool("fix", false, "apply the safe fixes, then run those checks again")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	wsFlag := fs.String("workspace", "", "workspace to check (default: the root of the current directory's repository)")
	noSpawn := fs.Bool("no-spawn", false, "do not start the daemon when it is not running")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "agy-x doctor: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	ws, err := ctlWorkspace(*wsFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agy-x doctor: workspace: %v\n", err)
		return 2
	}
	if fi, err := os.Stat(ws); err != nil || !fi.IsDir() {
		ws = ""
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	rep := doctor.Run(ctx, doctor.Options{Fix: *fix, Workspace: ws, NoSpawn: *noSpawn})
	if *asJSON {
		if code := printJSON(stdout, rep); code != 0 {
			return code
		}
	} else {
		rep.Write(stdout)
	}
	if rep.Failed() {
		return 1
	}
	return 0
}
