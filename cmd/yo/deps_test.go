package main

import (
	"cmp"
	"errors"
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modPrefix = "github.com/Hojun-Cho/yo/"

func hasCgoFiles(pkg *build.Package) bool {
	return len(pkg.CgoFiles)+len(pkg.CFiles)+len(pkg.CXXFiles)+len(pkg.MFiles) > 0
}

func isExternalImport(imp string) bool {
	first, _, _ := strings.Cut(imp, "/")
	return strings.Contains(first, ".")
}

func isForbiddenCryptoImport(imp string) bool {
	return (imp == "crypto" || strings.HasPrefix(imp, "crypto/")) && imp != "crypto/rand"
}

func isForbiddenTransitiveImport(imp string) bool {
	for _, bad := range []string{"net/http", "crypto/tls", "crypto/x509", "testing", modPrefix + "internal/peer/rpctest"} {
		if imp == bad || strings.HasPrefix(imp, bad+"/") {
			return true
		}
	}
	return false
}

func isForbiddenImport(imp string) bool {
	return isForbiddenCryptoImport(imp) || isForbiddenTransitiveImport(imp)
}

var allowedInternalImports = map[string][]string{
	"cmd/yo":                {"internal/cpu", "internal/fs", "internal/fwd", "internal/host", "internal/peer", "internal/power", "internal/proto", "internal/sys", "internal/wirepath"},
	"cmd/plumb":             {"internal/plumb", "internal/sys", "internal/wirepath"},
	"cmd/to":                {"internal/sys", "internal/to"},
	"internal/wirepath":     nil,
	"internal/sys":          nil,
	"internal/plumb":        {"internal/wirepath"},
	"internal/to":           {"internal/sys"},
	"internal/proto":        {"internal/wirepath"},
	"internal/power":        {"internal/sys"},
	"internal/aan":          {"internal/sys"},
	"internal/peer":         {"internal/sys", "internal/wirepath"},
	"internal/peer/rpctest": {"internal/peer"},
	"internal/fwd":          {"internal/peer", "internal/proto", "internal/sys", "internal/wirepath"},
	"internal/fs":           {"internal/peer", "internal/proto", "internal/sys", "internal/wirepath"},
	"internal/cpu":          {"internal/aan", "internal/fs", "internal/peer", "internal/proto", "internal/sys", "internal/wirepath"},
	"internal/host":         {"internal/fs", "internal/peer", "internal/proto", "internal/sys", "internal/wirepath"},
}

var allowedExternalImports = map[string]bool{
	"golang.org/x/sys/unix":         true,
	"golang.org/x/sys/windows":      true,
	"github.com/tailscale/go-winio": true,
}

func TestPackageDeps(t *testing.T) {
	t.Parallel()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(filepath.Dir(wd))

	var dirs []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || !d.IsDir() {
			return werr
		}
		if p != root && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		dirs = append(dirs, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	type target struct {
		goos, goarch string
		cgo          bool
	}
	var targets []target
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, goarch := range []string{"amd64", "arm64"} {
			targets = append(targets, target{goos: goos, goarch: goarch, cgo: true})
			if goos != "darwin" {
				targets = append(targets, target{goos: goos, goarch: goarch, cgo: false})
			}
		}
	}

	for _, tc := range targets {
		name := tc.goos + "/" + tc.goarch
		if !tc.cgo {
			name += "/nocgo"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := build.Default
			ctx.GOOS = tc.goos
			ctx.GOARCH = tc.goarch
			ctx.CgoEnabled = tc.cgo

			pkgs := make(map[string]*build.Package, len(dirs))
			for _, dir := range dirs {
				rel, err := filepath.Rel(root, dir)
				if err != nil {
					t.Fatal(err)
				}
				relPkg := filepath.ToSlash(rel)
				pkg, err := ctx.ImportDir(dir, 0)
				if err != nil {
					if _, noGo := errors.AsType[*build.NoGoError](err); noGo {
						continue
					}
					t.Fatalf("%s: ImportDir(%s): %v", name, relPkg, err)
				}
				pkgs[modPrefix+relPkg] = pkg
				checkPkgBoundaries(t, tc.goos, relPkg, pkg)
			}

			// Walk transitive stdlib/internal imports from cmd/yo so forbidden
			// packages (net/http, crypto/tls, crypto/x509, testing) cannot enter indirectly.
			mainPkg := modPrefix + "cmd/yo"
			type bfsItem struct{ imp, fromDir string }
			seen := map[string]bool{mainPkg: true}
			queue := []bfsItem{{imp: mainPkg, fromDir: root}}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				p, ok := pkgs[cur.imp]
				if !ok {
					if isExternalImport(cur.imp) {
						continue
					}
					var err error
					if p, err = ctx.Import(cur.imp, cur.fromDir, 0); err != nil {
						t.Fatalf("%s: Import(%s): %v", name, cur.imp, err)
					}
					pkgs[cur.imp] = p
				}
				fromDir := cmp.Or(p.Dir, root)
				for _, imp := range p.Imports {
					if imp == "C" {
						continue
					}
					if isForbiddenTransitiveImport(imp) {
						t.Errorf("%s: %s depends on forbidden package %s (via %s)", name, mainPkg, imp, cur.imp)
					}
					if !seen[imp] {
						seen[imp] = true
						queue = append(queue, bfsItem{imp: imp, fromDir: fromDir})
					}
				}
			}
		})
	}
}

func checkPkgBoundaries(t *testing.T, goos, relPkg string, pkg *build.Package) {
	t.Helper()
	allowed, known := allowedInternalImports[relPkg]
	if !known {
		t.Errorf("%s: unexpected package %s", goos, relPkg)
	}
	if pkg.Name == "main" && !isAllowedMainPkg(relPkg) {
		t.Errorf("%s: unexpected main package %s", goos, relPkg)
	}
	if hasCgoFiles(pkg) && (goos != "darwin" || !isAllowedCgoPkg(relPkg)) {
		t.Errorf("%s: unexpected cgo files in %s", goos, relPkg)
	}
	if len(pkg.CgoPkgConfig) > 0 {
		t.Errorf("%s: forbidden CgoPkgConfig in %s: %v", goos, relPkg, pkg.CgoPkgConfig)
	}
	if len(pkg.SFiles)+len(pkg.SwigFiles)+len(pkg.SwigCXXFiles) > 0 {
		t.Errorf("%s: unexpected assembly/swig files in %s", goos, relPkg)
	}
	for _, flag := range pkg.CgoLDFLAGS {
		okPkg := goos == "darwin" && relPkg == "internal/power"
		okFlag := flag == "-framework" || flag == "IOKit"
		if !okPkg || !okFlag {
			t.Errorf("%s: unexpected CgoLDFLAGS in %s: %q", goos, relPkg, flag)
		}
	}
	for _, imp := range pkg.Imports {
		if relPkg != "internal/peer/rpctest" && isForbiddenForPkg(relPkg, imp) {
			t.Errorf("%s: forbidden import in %s: %s", goos, relPkg, imp)
		}
		if relImp, ok := strings.CutPrefix(imp, modPrefix); ok {
			if known && !slices.Contains(allowed, relImp) {
				t.Errorf("%s: forbidden internal import in %s: %s", goos, relPkg, imp)
			}
			continue
		}
		if isExternalImport(imp) && !allowedExternalImports[imp] {
			t.Errorf("%s: unapproved external import in %s: %s", goos, relPkg, imp)
		}
	}
	for _, imp := range slices.Concat(pkg.TestImports, pkg.XTestImports) {
		if isForbiddenCryptoImport(imp) || (!isHTTPAllowedPkg(relPkg) && (imp == "net/http" || strings.HasPrefix(imp, "net/http/"))) {
			t.Errorf("%s: forbidden test import in %s: %s", goos, relPkg, imp)
		}
		if strings.HasPrefix(imp, modPrefix) {
			continue
		}
		if isExternalImport(imp) && !allowedExternalImports[imp] {
			t.Errorf("%s: unapproved external test import in %s: %s", goos, relPkg, imp)
		}
	}
}

func isAllowedMainPkg(relPkg string) bool {
	switch relPkg {
	case "cmd/yo", "cmd/plumb", "cmd/to":
		return true
	}
	return false
}

func isHTTPAllowedPkg(relPkg string) bool {
	return relPkg == "cmd/to" || relPkg == "internal/to"
}

func isForbiddenForPkg(relPkg, imp string) bool {
	if isHTTPAllowedPkg(relPkg) && (imp == "net/http" || strings.HasPrefix(imp, "net/http/")) {
		return false
	}
	return isForbiddenImport(imp)
}

func isAllowedCgoPkg(relPkg string) bool {
	switch relPkg {
	case "internal/power", "internal/fs", "internal/cpu":
		return true
	}
	return false
}
