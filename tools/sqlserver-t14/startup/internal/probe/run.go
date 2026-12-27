package probe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type Report struct {
	Target, Product, Version, BinarySHA256, Dependencies string
	Sessions                                             []Session
	Failure, Cleanup                                     string
	Removed, Pass                                        bool
}

func host(target, binary string) error {
	switch target {
	case "windows":
		if runtime.GOARCH != "amd64" || !strings.EqualFold(os.Getenv("PROCESSOR_ARCHITECTURE"), "AMD64") {
			return errors.New("Windows CPU")
		}
	case "linux":
		arch, ae := exec.Command("/usr/bin/uname", "-m").Output()
		kernel, e := os.ReadFile("/proc/sys/kernel/osrelease")
		home, he := os.UserHomeDir()
		if ae != nil || strings.TrimSpace(string(arch)) != "x86_64" || e != nil || he != nil || runtime.GOARCH != "amd64" || os.Geteuid() == 0 || os.Getenv("WSL_DISTRO_NAME") != "Ubuntu" || !wslKernel.Match(kernel) {
			return errors.New("WSL2 host")
		}
		real, e := filepath.EvalSymlinks(binary)
		rh, he := filepath.EvalSymlinks(home)
		if e != nil || he != nil || real != binary || strings.HasPrefix(rh, "/mnt/") || !strings.HasPrefix(real, rh+string(os.PathSeparator)) {
			return errors.New("Linux home extraction")
		}
	case "darwin":
		if runtime.GOARCH != "arm64" {
			return errors.New("Mac CPU")
		}
	default:
		return errors.New("unsupported host")
	}
	return nil
}
func childEnv(dir string) []string {
	env := []string{"GIN_MODE=release", "HOME=" + dir, "TMPDIR=" + dir, "T14_TEST_CANARY=" + Canary}
	if runtime.GOOS == "windows" {
		system := os.Getenv("SystemRoot")
		env = append(env, "SystemRoot="+system, "WINDIR="+system, "PATH="+filepath.Join(system, "System32"), "USERPROFILE="+dir, "TEMP="+dir, "TMP="+dir)
	}
	return env
}
func run(ctx context.Context, binary, dir string, r *Report) error {
	t := runtime.GOOS
	if e := host(t, binary); e != nil {
		return e
	}
	b, e := Inspect(t, binary, dir, true)
	if e != nil {
		return e
	}
	r.Dependencies = "static verified"
	if t == "linux" {
		if e = loader(ctx, binary, b); e != nil {
			return e
		}
		r.Dependencies = "5 NEEDED and 39 library/version pairs resolved"
	}
	base := ""
	switch t {
	case "linux":
		base, e = os.UserHomeDir()
	case "windows":
		base = os.Getenv("LOCALAPPDATA")
		if !filepath.IsAbs(base) {
			return errors.New("LOCALAPPDATA")
		}
	}
	if e != nil {
		return errors.New("work parent")
	}
	work, e := os.MkdirTemp(base, "nyanql-t14-startup-")
	if e != nil {
		return errors.New("create work")
	}
	defer func() { cleanup(r, work, os.RemoveAll) }()
	if e = verifyFixtures(work, true); e != nil {
		return e
	}
	// A fresh zero-length file is a valid empty SQLite database for these read-only queries.
	db, e := os.OpenFile(filepath.Join(work, "fixture.db"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return errors.New("create SQLite")
	}
	if db.Close() != nil {
		return errors.New("close SQLite")
	}
	seq, e := cases()
	if e != nil {
		return e
	}
	for cycle := 0; cycle < 2; cycle++ {
		if e = verifyFixtures(work, false); e != nil {
			return e
		}
		if e = binaryIdentity(t, binary); e != nil {
			return e
		}
		cmd := exec.CommandContext(ctx, binary, "--config", filepath.Join(work, "config.json"), "--api", filepath.Join(work, "api.json"), "--mcp-server", "t14")
		cmd.Dir = work
		cmd.Env = childEnv(work)
		s := exercise(cmd, 12*time.Second, seq)
		if ctx.Err() != nil {
			s.Failure = "interrupted"
			s.Forced = s.PID != 0
		}
		r.Sessions = append(r.Sessions, s)
		if s.Failure != "" {
			return errors.New(s.Failure)
		}
		if !s.Reaped || s.Forced || s.Cleanup != "" || !s.EOF || s.Exit == nil || *s.Exit != 0 {
			return errors.New("session cleanup")
		}
	}
	if r.Sessions[0].PID == r.Sessions[1].PID {
		return errors.New("distinct PID not observed")
	}
	return nil
}
func cleanup(r *Report, work string, remove func(string) error) {
	for _, s := range r.Sessions {
		if s.PID != 0 && !s.Reaped {
			r.Cleanup = "unreaped; work retained"
			return
		}
	}
	if remove(work) != nil {
		r.Cleanup = "work removal failed"
		return
	}
	r.Removed = true
}
func Run(ctx context.Context, binary, dir string) Report {
	r := Report{Target: runtime.GOOS + "/" + runtime.GOARCH, Product: product, Version: Version, BinarySHA256: pins[runtime.GOOS].Binary}
	if !filepath.IsAbs(binary) {
		r.Failure = "absolute binary path required"
		return r
	}
	if e := run(ctx, binary, dir, &r); e != nil {
		r.Failure = e.Error()
	}
	r.Pass = r.Failure == "" && r.Cleanup == "" && r.Removed
	if r.Pass && runtime.GOOS == "windows" {
		r.Dependencies = "15 PE imports verified; both processes loaded and served MCP"
	}
	return r
}
