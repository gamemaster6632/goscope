package main

import "os"

// Placeholder, so that the package builds without internal/adapter. Integration replaces this file
// with one that wires Deps to the adapters and holds the directory lock around Run.
func main() {
	deps := Deps{Refs: nil, Log: nil, Files: nil, LoadSession: nil, CheckMirrors: nil}
	os.Exit(Run(os.Args[1:], os.Stdout, os.Stderr, deps))
}
