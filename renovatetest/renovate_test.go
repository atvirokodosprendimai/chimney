//go:build renovate

// Package renovatetest runs the real Renovate against this repository's
// settings, because every fault they had was one Renovate reported nowhere: an
// update that is never offered looks the same as having nothing to update.
//
//	go test -tags renovate -count=1 ./renovatetest/
//
// Needs docker and the network. The status page test also needs GITHUB_TOKEN.
package renovatetest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	image = "renovate/renovate:45.56.0@sha256:0190da03e9fd33a6140ff2f0dd4ce404a41bd06092b071b03996ce634b6e130b"
	repo  = "atvirokodosprendimai/chimney"
)

type update struct {
	UpdateType string `json:"updateType"`
	NewValue   string `json:"newValue"`
	NewDigest  string `json:"newDigest"`
}

type dep struct {
	DepName    string   `json:"depName"`
	DepType    string   `json:"depType"`
	SkipReason string   `json:"skipReason"`
	Updates    []update `json:"updates"`
}

type packageFile struct {
	Deps []dep `json:"deps"`
}

type logLine struct {
	Level  int             `json:"level"`
	Msg    string          `json:"msg"`
	Config json.RawMessage `json:"config"`
}

// renovate runs Renovate on dir and returns its log. It never changes anything:
// every caller asks for a dry run.
func renovate(t *testing.T, dir string, env map[string]string, args ...string) []logLine {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	run := []string{"run", "--rm", "--user", strconv.Itoa(os.Getuid()) + ":0", "-v", dir + ":/work:ro", "-w", "/work", "-e", "LOG_LEVEL=debug", "-e", "LOG_FORMAT=json"}
	cmdEnv := os.Environ()
	for k, v := range env {
		// By name only: a value on the command line would show in the process list.
		run = append(run, "-e", k)
		cmdEnv = append(cmdEnv, k+"="+v)
	}
	cmd := exec.CommandContext(ctx, "docker", append(append(run, image, "renovate"), args...)...)
	cmd.Env = cmdEnv
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()

	var lines []logLine
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var l logLine
		if json.Unmarshal(sc.Bytes(), &l) == nil {
			lines = append(lines, l)
		}
	}
	if scErr := sc.Err(); scErr != nil {
		t.Fatalf("reading Renovate's log: %v", scErr)
	}
	if err != nil {
		for _, l := range lines {
			if l.Level >= 40 {
				t.Logf("renovate: %s", l.Msg)
			}
		}
		t.Fatalf("renovate: %v\n%s", err, stderr.String())
	}
	return lines
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", path))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, dir, path, content string) {
	t.Helper()
	p := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// replace fails when nothing matched: a copy that is not out of date proves nothing.
func replace(t *testing.T, content, pattern, with string) string {
	t.Helper()
	re := regexp.MustCompile(pattern)
	if !re.MatchString(content) {
		t.Fatalf("nothing matches %q", pattern)
	}
	return re.ReplaceAllString(content, with)
}

// withoutVulnerabilityList leaves only our own rules to offer an update. An old Go
// is also on the public list of known vulnerabilities, which hides a broken rule.
func withoutVulnerabilityList(t *testing.T, settings string) string {
	t.Helper()
	var s map[string]any
	if err := json.Unmarshal([]byte(settings), &s); err != nil {
		t.Fatal(err)
	}
	s["osvVulnerabilityAlerts"] = false
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// offers returns what Renovate would propose for a copy of this repository in
// which Go and every image are out of date, keyed by dependency.
func offers(t *testing.T) map[string][]update {
	t.Helper()
	const (
		digest = `(image: |FROM )((?:caddy|alpine|busybox):\S+)@sha256:[0-9a-f]{64}`
		old    = "${1}${2}@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	)
	dir := t.TempDir()
	write(t, dir, "renovate.json", withoutVulnerabilityList(t, read(t, "renovate.json")))
	write(t, dir, "go.mod", replace(t, read(t, "go.mod"), `(?m)^(toolchain go\d+\.\d+)\.\d+$`, "${1}.0"))
	write(t, dir, "deploy/compose.yml", replace(t, read(t, "deploy/compose.yml"), digest, old))
	write(t, dir, "deploy/Dockerfile.multiarch", replace(t, read(t, "deploy/Dockerfile.multiarch"), digest, old))

	for _, l := range renovate(t, dir, nil, "--platform=local", "--dry-run=lookup") {
		if l.Msg != "packageFiles with updates" {
			continue
		}
		var managers map[string][]packageFile
		if err := json.Unmarshal(l.Config, &managers); err != nil {
			t.Fatal(err)
		}
		found := map[string][]update{}
		for _, files := range managers {
			for _, f := range files {
				for _, d := range f.Deps {
					name := d.DepName
					if d.DepType == "toolchain" {
						name = "toolchain"
					}
					t.Logf("%s (%s): skip=%q offers=%+v", d.DepName, d.DepType, d.SkipReason, d.Updates)
					found[name] = append(found[name], d.Updates...)
				}
			}
		}
		return found
	}
	t.Fatal("Renovate never reported what it looked up")
	return nil
}

func supportedAlpine(t *testing.T) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://hub.docker.com/v2/repositories/library/alpine/tags/latest", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var tag struct {
		Digest string `json:"digest"`
	}
	if err := json.NewDecoder(res.Body).Decode(&tag); err != nil || tag.Digest == "" {
		t.Fatalf("no digest for alpine:latest (HTTP %d): %v", res.StatusCode, err)
	}
	return tag.Digest
}

func TestOutdatedPartsAreUpdated(t *testing.T) {
	t.Parallel()
	got := offers(t)

	for name, want := range map[string]string{
		"toolchain": "patch",
		"caddy":     "digest",
		"alpine":    "digest",
		"busybox":   "digest",
	} {
		t.Run(name, func(t *testing.T) {
			var types []string
			for _, u := range got[name] {
				types = append(types, u.UpdateType)
			}
			if !slices.Equal(types, []string{want}) {
				t.Errorf("out of date, and Renovate offers %v; want exactly [%s]", types, want)
			}
		})
	}

	t.Run("alpine follows the supported release", func(t *testing.T) {
		want := supportedAlpine(t)
		for _, u := range got["alpine"] {
			if u.NewDigest == want {
				return
			}
		}
		t.Errorf("no update leads to the supported Alpine %s: the pinned tag is a release that ends", want)
	})
}

// With nothing to update, Renovate closes its own status page issue. Closing it
// by hand does not last: Renovate opens it again on its next run.
func TestStatusPageClosesWhenNothingWaits(t *testing.T) {
	t.Parallel()
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		t.Fatal("GITHUB_TOKEN is not set: this test reads the real repository")
	}
	dir := t.TempDir()
	write(t, dir, "renovate.json", read(t, "renovate.json"))

	// Only npm, which this repository does not use: nothing can be waiting.
	// The settings under test come from this checkout, not from the main branch.
	lines := renovate(t, dir, map[string]string{
		"RENOVATE_TOKEN":       token,
		"RENOVATE_CONFIG_FILE": "/work/renovate.json",
	}, "--platform=github", "--dry-run=full", "--require-config=ignored", "--onboarding=false", "--enabled-managers=npm", repo)

	var about []string
	for _, l := range lines {
		if strings.Contains(l.Msg, "Would close Dependency Dashboard") {
			return
		}
		if strings.Contains(l.Msg, "Dashboard") || l.Level >= 40 {
			about = append(about, l.Msg)
		}
	}
	t.Errorf("Renovate would keep the page open; it said:\n%s", strings.Join(about, "\n"))
}
