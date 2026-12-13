package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/gazon1/quota-router/deploy/bifrost-spike/embedded/quota_decision"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: outbox-admin <list|export|archive> --dir DIR")
		os.Exit(2)
	}
	command := os.Args[1]
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	dir := flags.String("dir", "", "usage outbox directory")
	name := flags.String("name", "", "record name")
	out := flags.String("out", "", "export output path (empty writes to stdout)")
	_ = flags.Parse(os.Args[2:])
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "--dir is required")
		os.Exit(2)
	}
	switch command {
	case "list":
		records, err := quota_decision.InspectOutbox(*dir)
		if err != nil {
			fail(err)
		}
		_ = json.NewEncoder(os.Stdout).Encode(records)
	case "export":
		if *name == "" {
			fmt.Fprintln(os.Stderr, "--name is required")
			os.Exit(2)
		}
		writer := os.Stdout
		var file *os.File
		var err error
		if *out != "" {
			file, err = os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				fail(err)
			}
			defer file.Close()
			writer = file
		}
		if err := quota_decision.ExportOutboxRecord(*dir, *name, writer); err != nil {
			fail(err)
		}
	case "archive":
		if *name == "" {
			fmt.Fprintln(os.Stderr, "--name is required")
			os.Exit(2)
		}
		target, err := quota_decision.ArchiveOutboxRecord(*dir, *name)
		if err != nil {
			fail(err)
		}
		fmt.Println(target)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", command)
		os.Exit(2)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
