// Command recorder stands in for the Entire CLI in the test with a real Devin on
// Windows. It saves what each Devin hook receives, then runs the real CLI unchanged.
//
// It is built as <folder>\bin\entire.exe. The real one is <folder>\real\entire.exe,
// and records go to <folder>\records.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

func main() {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	root := filepath.Dir(filepath.Dir(self))
	name := "entire"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	cmd := exec.Command(filepath.Join(root, "real", name), os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	hook := len(os.Args) > 3 && os.Args[1] == "hooks" && os.Args[2] == "devin"
	started := time.Now()
	var input []byte
	if hook {
		input, _ = io.ReadAll(os.Stdin)
		cmd.Stdin = bytes.NewReader(input)
	}
	runErr := cmd.Run()
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(runErr, &exit):
		code = exit.ExitCode()
	case runErr != nil:
		fmt.Fprintln(os.Stderr, runErr)
		code = 1
	}
	if hook {
		record(filepath.Join(root, "records"), started, input, code)
	}
	os.Exit(code)
}

// record saves one hook. Only these variables are saved: others can hold secrets.
func record(dir string, started time.Time, input []byte, code int) {
	env := map[string]string{}
	for _, k := range []string{"DEVIN_PROJECT_DIR", "CLAUDE_PROJECT_DIR", "CLAUDE_PLUGIN_ROOT", "MSYSTEM", "SHELL", "COMSPEC"} {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	cwd, _ := os.Getwd()
	data, err := json.MarshalIndent(map[string]any{
		"hook": os.Args[3], "cwd": cwd, "env": env, "exit": code,
		"milliseconds": time.Since(started).Milliseconds(), "input": string(input),
	}, "", " ")
	if err != nil || os.MkdirAll(dir, 0o700) != nil {
		return
	}
	file := fmt.Sprintf("%d-%d-%s.json", started.UnixNano(), os.Getpid(), filepath.Base(os.Args[3]))
	_ = os.WriteFile(filepath.Join(dir, file), data, 0o600)
}
