package probe

import (
	"bufio"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const Version = "sqlserver-test-efb9386"
const product = "efb9386a678aeb4180381e5455aa9d9f6e10e0a8"
const plan = "bc1b91148a2ed96204f8d160b6267e1b3c407b19"

type fixed struct {
	Size                    int64
	Binary, Manifest, Build string
}

var pins = map[string]fixed{
	"windows": {122866672, "32348b7035829d7a9d9e4c7f112be17547411f5bdbbd2ce50bb1b8495e29ca77", "f309b51903fa98458e9db01e439843b069f299101027a777efbd4a733d61233e", "4cccc5c13e21c56120e93591bdaa95742b08d9a8ffc1392018d8948922936c20"},
	"linux":   {95353000, "c3bde0697aa8b1ea3bb1e0490b1d5f5ef0521649a7bb3f646ff8bb5a2d237516", "04866716ebbe0b1c905d082854674d557394ef3398b02079471bb503343c6e4f", "c318089877e12ae256de5b861142b40caaeac161e9bb5ca7646d6f828816ddf3"},
	"darwin":  {82333730, "d06e0872a9407f3ad01ba40bf6b03cfd265e22b78c3af57f79917d1439f8aa02", "", ""},
}

func hash(path string) (string, error) {
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() {
		return "", errors.New("file type")
	}
	f, e := os.Open(path)
	if e != nil {
		return "", errors.New("file read")
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return "", errors.New("file read")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func checkHash(path, want string) error {
	h, e := hash(path)
	if e != nil || h != want {
		return errors.New("SHA-256 mismatch")
	}
	return nil
}
func binaryIdentity(target, path string) error {
	p, ok := pins[target]
	st, e := os.Lstat(path)
	if !ok || e != nil || !st.Mode().IsRegular() || st.Size() != p.Size {
		return errors.New("binary size/type")
	}
	return checkHash(path, p.Binary)
}

type manifest struct {
	Product, Plan, Version, Target string
	BinarySHA                      string `json:"binary_sha256"`
	Files                          map[string]string
	Directories                    []string
}
type imports struct {
	DLL, Needed []string
	Interpreter string
	Versions    string `json:"version_info"`
}
type build struct {
	Product, Plan, Version string
	RunID                  string `json:"run_id"`
	Attempt                string `json:"run_attempt"`
	Imports                imports
}

func metadata(dir, file, h string, v any) error {
	path := filepath.Join(dir, file)
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() {
		return errors.New(file + " type")
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return errors.New(file + " read")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != h {
		return errors.New(file + " identity")
	}
	if json.Unmarshal(data, v) != nil {
		return errors.New(file + " format")
	}
	return nil
}
func tree(target, binary string, m manifest) error {
	root := filepath.Dir(binary)
	parent := filepath.Dir(root)
	if filepath.Base(root) != "release_package" || m.Files["release_package/"+filepath.Base(binary)] != pins[target].Binary {
		return errors.New("binary path")
	}
	var dirs []string
	count := 0
	e := filepath.WalkDir(root, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return errors.New("tree read")
		}
		info, e := d.Info()
		if e != nil {
			return errors.New("tree stat")
		}
		name, e := filepath.Rel(parent, p)
		if e != nil {
			return errors.New("tree path")
		}
		name = filepath.ToSlash(name)
		if target == "linux" {
			want := os.FileMode(0600)
			if d.IsDir() || p == binary {
				want = 0700
			}
			if info.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != want {
				return errors.New("tree mode")
			}
		}
		if d.IsDir() {
			dirs = append(dirs, name+"/")
			return nil
		}
		count++
		return checkHash(p, m.Files[name])
	})
	if e != nil {
		return e
	}
	slices.Sort(dirs)
	slices.Sort(m.Directories)
	if count != 36 || len(dirs) != 11 || !slices.Equal(dirs, m.Directories) {
		return errors.New("tree inventory")
	}
	return nil
}
func sameNames(a, b []string) bool {
	a = slices.Clone(a)
	b = slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
func static(target, path string, b build) error {
	switch target {
	case "windows":
		f, e := pe.Open(path)
		if e != nil {
			return errors.New("PE")
		}
		defer f.Close()
		h, ok := f.OptionalHeader.(*pe.OptionalHeader64)
		if !ok || h.Magic != 0x20b || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
			return errors.New("PE architecture")
		}
		symbols, e := f.ImportedSymbols()
		if e != nil {
			return errors.New("PE imports")
		}
		set := map[string]bool{}
		for _, v := range symbols {
			_, dll, ok := strings.Cut(v, ":")
			if !ok {
				return errors.New("PE dll")
			}
			set[dll] = true
		}
		var names []string
		for v := range set {
			names = append(names, v)
		}
		if len(names) != 15 || !sameNames(names, b.Imports.DLL) {
			return errors.New("PE dll list")
		}
	case "linux":
		f, e := elf.Open(path)
		if e != nil {
			return errors.New("ELF")
		}
		defer f.Close()
		libs, e := f.ImportedLibraries()
		if e != nil || f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != elf.EM_X86_64 || len(libs) != 5 || !sameNames(libs, b.Imports.Needed) {
			return errors.New("ELF architecture/NEEDED")
		}
		interp := ""
		for _, p := range f.Progs {
			if p.Type == elf.PT_INTERP {
				v, e := io.ReadAll(p.Open())
				if e != nil {
					return errors.New("ELF interpreter")
				}
				interp = string(v)
			}
		}
		if interp != "/lib64/ld-linux-x86-64.so.2\x00" || interp != b.Imports.Interpreter+"\x00" {
			return errors.New("ELF interpreter")
		}
	case "darwin":
		f, e := macho.Open(path)
		if e != nil {
			return errors.New("Mach-O")
		}
		defer f.Close()
		if f.Cpu != macho.CpuArm64 {
			return errors.New("Mach-O CPU")
		}
	default:
		return errors.New("target")
	}
	return nil
}

// Check the local loader's paths and each (needed library, version) for the candidate's own section.
func CheckLoader(text, path string, libs []string, versionInfo string) error {
	want := map[string]bool{}
	lib := ""
	for _, line := range strings.Split(versionInfo, "\n") {
		fields := strings.Fields(line)
		for i, v := range fields {
			if i+1 >= len(fields) {
				continue
			}
			switch v {
			case "File:":
				lib = fields[i+1]
			case "Name:":
				want[lib+" "+fields[i+1]] = true
			}
		}
	}
	if len(want) != 39 {
		return errors.New("build version requirements")
	}
	found := map[string]bool{}
	resolved := map[string]string{}
	section := ""
	versions := false
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		if strings.Contains(s, "not found") {
			return errors.New("unresolved library/version")
		}
		if s == "Version information:" {
			versions = true
			continue
		}
		if versions && strings.HasSuffix(s, ":") {
			section = strings.TrimSuffix(s, ":")
			continue
		}
		fields := strings.Fields(s)
		if !versions {
			if len(fields) >= 3 && fields[1] == "=>" && filepath.IsAbs(fields[2]) {
				resolved[fields[0]] = fields[2]
			}
			if len(fields) >= 1 && filepath.IsAbs(fields[0]) {
				resolved[filepath.Base(fields[0])] = fields[0]
			}
		} else if section == path && len(fields) == 4 && fields[2] == "=>" && filepath.IsAbs(fields[3]) && strings.HasPrefix(fields[1], "(") && strings.HasSuffix(fields[1], ")") {
			if resolved[fields[0]] != fields[3] {
				return errors.New("loader provider path")
			}
			found[fields[0]+" "+strings.TrimSuffix(strings.TrimPrefix(fields[1], "("), ")")] = true
		}
	}
	for _, lib := range libs {
		if resolved[lib] == "" {
			return errors.New("missing NEEDED resolution")
		}
	}
	if len(found) != len(want) {
		return errors.New("loader version count")
	}
	for k := range want {
		if !found[k] {
			return errors.New("loader version pair")
		}
	}
	return nil
}
func loader(parent context.Context, binary string, b build) error {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/ldd", "-v", binary)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.WaitDelay = time.Second
	if e := binaryIdentity("linux", binary); e != nil {
		return e
	}
	data, e := cmd.CombinedOutput()
	if e != nil {
		return errors.New("loader exit")
	}
	return CheckLoader(string(data), binary, b.Imports.Needed, b.Imports.Versions)
}
func Inspect(target, binary, dir string, expanded bool) (build, error) {
	var b build
	if e := binaryIdentity(target, binary); e != nil {
		return b, e
	}
	if target != "darwin" {
		p := pins[target]
		var m manifest
		if e := metadata(dir, "manifest.json", p.Manifest, &m); e != nil {
			return b, e
		}
		if e := metadata(dir, "build.json", p.Build, &b); e != nil {
			return b, e
		}
		if m.Target != target || m.BinarySHA != p.Binary || m.Product != product || m.Plan != plan || m.Version != Version || b.Product != product || b.Plan != plan || b.Version != Version || b.RunID != "52155787343" || b.Attempt != "1" {
			return b, errors.New("record identity")
		}
		if expanded {
			if e := tree(target, binary, m); e != nil {
				return b, e
			}
		}
	}
	return b, static(target, binary, b)
}
func verifyFixtures(dir string, create bool) error {
	data, e := assets.ReadFile("fixture.sha256")
	if e != nil {
		return errors.New("fixture inventory")
	}
	count := 0
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		h, name, ok := strings.Cut(sc.Text(), "  ")
		if !ok || filepath.Base(name) != name {
			return errors.New("fixture inventory")
		}
		count++
		path := filepath.Join(dir, name)
		if create {
			v, e := assets.ReadFile("fixture/" + name)
			if e != nil {
				return errors.New("embedded fixture")
			}
			if e = os.WriteFile(path, v, 0600); e != nil {
				return errors.New("fixture write")
			}
		}
		if e := checkHash(path, h); e != nil {
			return errors.New("fixture identity")
		}
	}
	if count != 7 {
		return errors.New("fixture count")
	}
	return sc.Err()
}

var wslKernel = regexp.MustCompile("(?i)microsoft.*wsl2")
