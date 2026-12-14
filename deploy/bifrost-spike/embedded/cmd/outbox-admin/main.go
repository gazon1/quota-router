package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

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
		if *out != "" {
			// Validate and read the record before touching the destination,
			// so an invalid name never destroys an existing file.
			var buf bytes.Buffer
			if err := quota_decision.ExportOutboxRecord(*dir, *name, &buf); err != nil {
				fail(err)
			}
			tmp, err := os.CreateTemp(filepath.Dir(*out), ".outbox-export-*")
			if err != nil {
				fail(err)
			}
			tmpName := tmp.Name()
			cleanup := func() { _ = os.Remove(tmpName) }
			if _, err := tmp.Write(buf.Bytes()); err != nil {
				tmp.Close()
				cleanup()
				fail(err)
			}
			if err := tmp.Chmod(0o600); err != nil {
				tmp.Close()
				cleanup()
				fail(err)
			}
			if err := tmp.Close(); err != nil {
				cleanup()
				fail(err)
			}
			// Publish without replacing an existing destination: a hard
			// link fails with os.ErrExist instead of silently overwriting.
			if err := os.Link(tmpName, *out); err != nil {
				cleanup()
				fail(err)
			}
			cleanup()
		} else {
			if err := quota_decision.ExportOutboxRecord(*dir, *name, os.Stdout); err != nil {
				fail(err)
			}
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
