package git

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Framework is how a project gets built (Phase 4 turns this into a Dockerfile).
type Framework string

const (
	FrameworkGo     Framework = "go"
	FrameworkNode   Framework = "node"
	FrameworkStatic Framework = "static"
)

// Strategy is what Detect found.
type Strategy struct {
	Framework Framework
	// PackageManager is npm, yarn, pnpm or bun for Node projects, empty otherwise.
	PackageManager string
	// HasBuildScript says package.json defines scripts.build.
	HasBuildScript bool
}

func (s Strategy) String() string {
	if s.PackageManager == "" {
		return string(s.Framework)
	}
	return fmt.Sprintf("%s (%s)", s.Framework, s.PackageManager)
}

// ErrNoFramework: nothing at the repository root says how to build it.
var ErrNoFramework = errors.New("no supported project found: expected go.mod, package.json or index.html at the repository root")

const maxPackageJSON = 1 << 20

// Detect looks only at the root of src, in a fixed order: go.mod, then package.json,
// then index.html. The first match wins, so a Go service that keeps a package.json for
// its frontend assets builds as Go. Files are opened through os.Root and must be
// regular files: a package.json that is a symlink is ignored, whatever it points at.
func Detect(src string) (Strategy, error) {
	root, err := os.OpenRoot(src)
	if err != nil {
		return Strategy{}, err
	}
	defer root.Close()

	switch {
	case isRegular(root, "go.mod"):
		return Strategy{Framework: FrameworkGo}, nil
	case isRegular(root, "package.json"):
		return detectNode(root)
	case isRegular(root, "index.html"):
		return Strategy{Framework: FrameworkStatic}, nil
	}
	return Strategy{}, ErrNoFramework
}

func isRegular(root *os.Root, name string) bool {
	fi, err := root.Lstat(name)
	return err == nil && fi.Mode().IsRegular()
}

// lockfiles, most specific first. A lockfile is what the project actually installs
// with; the packageManager field is only a fallback.
var lockfiles = []struct{ file, manager string }{
	{"pnpm-lock.yaml", "pnpm"},
	{"yarn.lock", "yarn"},
	{"bun.lock", "bun"},
	{"bun.lockb", "bun"},
	{"package-lock.json", "npm"},
}

func detectNode(root *os.Root) (Strategy, error) {
	f, err := root.Open("package.json")
	if err != nil {
		return Strategy{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxPackageJSON+1))
	if err != nil {
		return Strategy{}, err
	}
	if len(raw) > maxPackageJSON {
		return Strategy{}, errors.New("package.json is larger than 1 MiB")
	}
	var pkg struct {
		Scripts        map[string]string `json:"scripts"`
		PackageManager string            `json:"packageManager"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return Strategy{}, errors.New("package.json is not valid JSON")
	}

	s := Strategy{Framework: FrameworkNode, PackageManager: "npm", HasBuildScript: pkg.Scripts["build"] != ""}
	for _, l := range lockfiles {
		if isRegular(root, l.file) {
			s.PackageManager = l.manager
			return s, nil
		}
	}
	// "packageManager": "pnpm@9.1.0" is how Corepack pins a manager.
	name, _, _ := strings.Cut(pkg.PackageManager, "@")
	switch name {
	case "npm", "yarn", "pnpm", "bun":
		s.PackageManager = name
	}
	return s, nil
}
