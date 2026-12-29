// Command testimpact builds and queries process-level cohort coverage inverted
// indexes for PR test impact analysis.
//
// Subcommands:
//
//	testimpact index  [flags] [packages...]  collect cohort coverage into a gzipped JSON index
//	testimpact merge  [flags] shard1 ...     merge disjoint shard indexes
//	testimpact plan   [flags] [packages...]  generate a tools/testfast plan.json from base..head
//	testimpact shadow [flags]                evaluate missed failures against testfast -events
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "index":
		err = runIndexCmd(ctx, os.Args[2:])
	case "merge":
		err = runMergeCmd(os.Args[2:])
	case "plan":
		err = runPlanCmd(ctx, os.Args[2:])
	case "shadow":
		err = runShadowCmd(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "testimpact: unknown subcommand %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "testimpact:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: testimpact <index|merge|plan|shadow> [flags] [args...]")
}
