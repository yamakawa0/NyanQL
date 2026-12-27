//go:build t14offline

package probe

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// These controls are compiled only into the Mac unit-test driver.
func MockSession(args []string, large bool) Session {
	seq, e := cases()
	if e != nil {
		panic(e)
	}
	if large {
		seq[0].Request["padding"] = strings.Repeat("x", 2<<20)
	}
	return exercise(exec.Command(args[0], args[1:]...), 850*time.Millisecond, seq)
}
func UnitControls(dir string) error {
	if e := verifyFixtures(dir, true); e != nil {
		return e
	}
	for _, name := range []string{"config.json", "api.json", "one.js", "bind.sql"} {
		if e := os.WriteFile(filepath.Join(dir, name), []byte("changed"), 0600); e != nil {
			return e
		}
		if verifyFixtures(dir, false) == nil {
			return errors.New("changed fixture accepted")
		}
		if e := verifyFixtures(dir, true); e != nil {
			return e
		}
	}
	self, e := os.Executable()
	if e != nil {
		return e
	}
	if static("windows", self, build{}) == nil || static("linux", self, build{}) == nil {
		return errors.New("foreign CPU/format accepted")
	}
	r := Report{Failure: "first"}
	cleanup(&r, dir, func(string) error { return errors.New("injected removal failure") })
	if r.Removed || r.Cleanup != "work removal failed" || r.Failure != "first" {
		return errors.New("removal classification")
	}
	r = Report{Failure: "first", Sessions: []Session{{PID: 7, Cleanup: "unreaped"}}}
	cleanup(&r, dir, func(string) error { panic("removing work while child ownership unresolved") })
	if r.Removed || r.Cleanup != "unreaped; work retained" || r.Failure != "first" {
		return errors.New("reap classification")
	}
	return nil
}
