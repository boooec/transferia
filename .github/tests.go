// Run from the root of the GitHub export.
package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"go/token"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

//go:embed test-exclusions.json
var exclusions []byte

type suite struct {
	Name    string              `json:"name"`
	Targets map[string][]string `json:"targets"`
	YT      bool                `json:"yt"`
}

func main() {
	log.SetFlags(0)
	if len(os.Args) != 2 {
		log.Fatal("usage: go run .github/tests.go matrix|run")
	}
	switch os.Args[1] {
	case "matrix":
		matrix()
	case "run":
		runTests()
	default:
		log.Fatalf("unknown command: %s", os.Args[1])
	}
}

func group(pkg string) (string, bool) {
	parts := strings.Split(pkg, "/")
	switch {
	case strings.HasPrefix(pkg, "pkg/providers/"):
		return strings.Join(parts[:3], "/"), parts[2] == "yt"
	case strings.HasPrefix(pkg, "tests/e2e/"):
		yt := slices.Contains(strings.Split(parts[2], "2"), "yt") || slices.Contains(parts[3:], "yt")
		return strings.Join(parts[:3], "/"), yt
	case strings.HasPrefix(pkg+"/", "tests/canon/yt/"):
		return "pkg/providers/yt", true
	}
	component := strings.Join(parts[:min(2, len(parts))], "/")
	switch component {
	case "pkg/container", "pkg/worker", "pkg/transformer":
		return component, false
	}
	return parts[0], false
}

func testPackages() map[string][]string {
	// Keep broken packages in the matrix so they fail their own job.
	const format = "{{if or .TestGoFiles .XTestGoFiles .Error}}{{.Dir}}{{end}}"
	cmd := exec.Command("go", "list", "-e", "-f", format, "./...")
	cmd.Stderr = os.Stderr
	dirs, err := cmd.Output()
	if err != nil {
		log.Fatal(err)
	}
	root, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	packages := make(map[string][]string)
	for dir := range strings.Lines(string(dirs)) {
		path, err := filepath.Rel(root, strings.TrimSpace(dir))
		if err != nil || !filepath.IsLocal(path) {
			log.Fatalf("invalid package directory %q", dir)
		}
		packages[filepath.ToSlash(path)] = []string{}
	}
	return packages
}

// Each reason lists exact package paths, optionally followed by TestName or TestName/Subtest.
func applyExclusions(packages map[string][]string) {
	var excluded map[string][]string
	if err := json.Unmarshal(exclusions, &excluded); err != nil {
		log.Fatal(err)
	}
	for _, reason := range slices.Sorted(maps.Keys(excluded)) {
		entries := excluded[reason]
		if strings.TrimSpace(reason) == "" || len(entries) == 0 {
			log.Fatal("test exclusions require entries and a reason")
		}
		for _, entry := range entries {
			pkg, test, filtered := strings.Cut(entry, " ")
			if _, ok := packages[pkg]; !ok {
				log.Fatalf("unknown or excluded package %q", pkg)
			}
			log.Printf("Excluding %s: %s", entry, reason)
			if !filtered {
				delete(packages, pkg)
				continue
			}
			for part := range strings.SplitSeq(test, "/") {
				if !token.IsIdentifier(part) {
					log.Fatalf("invalid test exclusion %q", entry)
				}
			}
			packages[pkg] = append(packages[pkg], test)
		}
	}
}

func matrix() {
	packages := testPackages()
	applyExclusions(packages)
	groups := make(map[string]*suite)
	var include []*suite
	for _, pkg := range slices.Sorted(maps.Keys(packages)) {
		name, yt := group(pkg)
		if groups[name] == nil {
			groups[name] = &suite{Name: name, Targets: make(map[string][]string)}
			include = append(include, groups[name])
		}
		groups[name].YT = groups[name].YT || yt
		groups[name].Targets["./"+pkg] = packages[pkg]
	}
	if len(include) == 0 {
		log.Fatal("no test packages found")
	}
	log.Printf("Running %d packages in %d jobs", len(packages), len(include))
	fmt.Print("matrix=")
	if err := json.NewEncoder(os.Stdout).Encode(map[string][]*suite{"include": include}); err != nil {
		log.Fatal(err)
	}
}

func runTests() {
	var targets map[string][]string
	if err := json.Unmarshal([]byte(os.Getenv("TARGETS")), &targets); err != nil {
		log.Fatal(err)
	}
	if len(targets) == 0 {
		log.Fatal("empty test job")
	}
	// Separate processes release test containers and ports between packages.
	failed := false
	for i, pkg := range slices.Sorted(maps.Keys(targets)) {
		report := fmt.Sprintf("reports/%s-%d.xml", os.Getenv("JOB_INDEX"), i)
		args := []string{
			"--packages", pkg, "--junitfile", report, "--rerun-fails",
			"--format", "github-actions", "--", "-timeout=15m",
		}
		if tests := targets[pkg]; len(tests) > 0 {
			for j, test := range tests {
				tests[j] = "^" + strings.ReplaceAll(test, "/", "$/^") + "$"
			}
			args = append(args, "-skip="+strings.Join(tests, "|"))
		}
		cmd := exec.Command("gotestsum", args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		err := cmd.Run()
		if err == nil {
			_, err = os.Stat(report)
		}
		if err != nil {
			log.Printf("%s: %v", pkg, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}
