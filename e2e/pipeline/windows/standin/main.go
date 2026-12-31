// Command standin is a simulated Devin CLI with just the commands that test-devin.ps1
// uses, so that the script can be tested without a login. It proves nothing about Devin.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/external-agents/e2e/pipeline/simdevin"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	data := os.Getenv("APPDATA")
	plugin := filepath.Join(data, "devin", "standin-plugin")
	switch args[0] {
	case "version":
		fmt.Println("devin 0.0.0 (SIMULATED)")
		return nil
	case "auth":
		fmt.Println("Logged in (SIMULATED).")
		return nil
	case "models":
		fmt.Println("swe-2-flash-medium (SIMULATED)")
		return nil
	case "daemon":
		return nil
	case "plugins":
		if args[1] == "uninstall" {
			return os.Remove(plugin)
		}
		if err := os.MkdirAll(filepath.Dir(plugin), 0o700); err != nil {
			return err
		}
		return os.WriteFile(plugin, []byte(args[len(args)-1]), 0o600)
	}
	i := slices.IndexFunc(args, func(a string) bool { return a == "-p" || a == "--" })
	if i < 0 || i+1 >= len(args) {
		return fmt.Errorf("the stand-in doesn't know %q", args)
	}
	return session(args[i+1], data, plugin)
}

func session(prompt, data, plugin string) error {
	repo, err := os.Getwd()
	if err != nil {
		return err
	}
	s := &simdevin.Session{
		ID: fmt.Sprintf("amber-kite%d", time.Now().UnixNano()), Repo: repo,
		DataHome: data, Env: os.Environ(), Model: "swe-2-flash-medium",
	}
	if dir, err := os.ReadFile(plugin); err == nil {
		s.PluginHooks = filepath.Join(string(dir), "devin", "hooks", "hooks.json")
	}
	old, err := os.ReadFile("cart.py")
	if err != nil {
		return err
	}
	steps := []func() error{
		func() error { return s.Start("startup") },
		func() error { return s.Prompt(prompt) },
		func() error { return s.Write("cart.py", string(old)+"# "+s.ID+"\n") },
		func() error { return s.Exec("git status") },
	}
	if strings.Contains(prompt, "commit the change") {
		steps = append(steps, func() error {
			cmd := exec.Command("git", "commit", "-q", "-a", "-m", "By the stand-in")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			return cmd.Run()
		})
	}
	steps = append(steps, func() error { return s.Reply("SIMULATED reply") }, s.Stop, s.End)
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	for _, h := range s.HookLog {
		if h.Err != nil || h.Output != "" {
			fmt.Printf("%s hook of %s: %v %s\n", h.Event, h.Source, h.Err, h.Output)
		}
	}
	return nil
}
