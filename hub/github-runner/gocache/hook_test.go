package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func jobStartedFunction(t *testing.T, name string) string {
	t.Helper()
	hook, err := os.ReadFile(filepath.Join("..", "job-started.sh"))
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(hook, []byte(name+"() {\n"))
	if start < 0 {
		t.Fatalf("job-started.sh defines no %s", name)
	}
	end := bytes.Index(hook[start:], []byte("\n}\n"))
	if end < 0 {
		t.Fatalf("%s in job-started.sh has no end", name)
	}
	return string(hook[start : start+end+3])
}

func TestTheJobStartedHookClearsBothGoCachesWhenTheRunnerVolumeIsFull(t *testing.T) {
	const limitKB = 30 * 1024 * 1024
	cases := []struct {
		name    string
		usedKB  int
		caches  []string
		cleared bool
	}{
		{"over the limit", limitKB + 1, []string{"go-build", "go-prog"}, true},
		{"over the limit with only the shared cache's store", limitKB + 1, []string{"go-prog"}, true},
		{"at the limit", limitKB, []string{"go-build", "go-prog"}, false},
	}
	trim := jobStartedFunction(t, "trim_go_caches")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := t.TempDir()
			for _, cache := range append([]string{"xdg"}, tc.caches...) {
				dir := filepath.Join(runner, "cache", cache)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			bin := t.TempDir()
			df := "#!/bin/sh\necho 'Filesystem 1024-blocks Used Available Capacity Mounted on'\necho 'runner 104857600 " + strconv.Itoa(tc.usedKB) + " 0 50% /runner'\n"
			if err := os.WriteFile(filepath.Join(bin, "df"), []byte(df), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", trim+"trim_go_caches\n")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "runner="+runner)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			for _, cache := range tc.caches {
				_, err := os.Stat(filepath.Join(runner, "cache", cache))
				if cleared := os.IsNotExist(err); cleared != tc.cleared {
					t.Errorf("%s cleared: %v, want %v", cache, cleared, tc.cleared)
				}
			}
			if _, err := os.Stat(filepath.Join(runner, "cache", "xdg", "entry")); err != nil {
				t.Errorf("the other caches stay: %v", err)
			}
		})
	}
}
