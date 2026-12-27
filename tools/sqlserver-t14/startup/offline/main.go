//go:build t14offline

// Offline-only driver. It is never included in the handoff binaries.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"t14.local/startup/internal/probe"
)

func main() {
	args := os.Args[1:]
	var err error
	switch args[0] {
	case "session", "blocked":
		r := probe.MockSession(args[1:], args[0] == "blocked")
		json.NewEncoder(os.Stdout).Encode(r)
		return
	case "unit":
		err = probe.UnitControls(args[1])
	case "inspect", "loader":
		b, e := probe.Inspect(args[1], args[2], args[3], false)
		err = e
		if err == nil && args[0] == "loader" {
			data, e := os.ReadFile(args[4])
			if e != nil {
				panic(e)
			}
			err = probe.CheckLoader(string(data), args[2], b.Imports.Needed, b.Imports.Versions)
		}
	default:
		panic("offline command")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
