package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	switch {
	case len(os.Args) == 1:
		os.Exit(serve(os.Stdin, os.Stdout, os.Getenv))
	case len(os.Args) == 2 && os.Args[1] == "push":
		os.Exit(runPush(os.Getenv, os.Stdin, pushDir(os.Getenv, isDir)))
	}
	fmt.Fprintln(os.Stderr, "usage: blaxel-gocache [push]")
	os.Exit(2)
}

func pushDir(getenv func(string) string, isDir func(string) bool) string {
	if dir := getenv("BLAXEL_GOCACHE_DIR"); dir != "" {
		return dir
	}
	base := "/tmp/runner"
	if isDir("/runner") {
		base = "/runner"
	}
	return filepath.Join(base, "cache", "go-prog")
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
