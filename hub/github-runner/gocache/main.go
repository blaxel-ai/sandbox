package main

import (
	"fmt"
	"os"
)

func main() {
	switch {
	case len(os.Args) == 1:
		os.Exit(serve(os.Stdin, os.Stdout, os.Getenv))
	case len(os.Args) == 2 && os.Args[1] == "push":
		os.Exit(runPush(os.Stdin, os.Getenv("BLAXEL_GOCACHE_DIR")))
	}
	fmt.Fprintln(os.Stderr, "usage: blaxel-gocache [push]")
	os.Exit(2)
}
