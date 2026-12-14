package opencode

import (
	_ "embed"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

//go:embed images.txt
var images string

// Images lists the verified official OpenCode images, oldest first; Supported holds
// their versions. A release is supported only when its official image passes conformance.
var Images, Supported = verified(images)

var officialImage = regexp.MustCompile(`^ghcr\.io/anomalyco/opencode:([0-9]+\.[0-9]+\.[0-9]+)@sha256:[0-9a-f]{64}$`)

func verified(list string) (images, versions []string) {
	for _, line := range strings.Split(list, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := officialImage.FindStringSubmatch(line)
		if m == nil || slices.Contains(versions, m[1]) {
			panic("opencode: invalid images.txt line " + line)
		}
		images, versions = append(images, line), append(versions, m[1])
	}
	return images, versions
}

var printedVersion = regexp.MustCompile(`^opencode v([0-9]+\.[0-9]+\.[0-9]+)$`)

// imageVersion parses the same probe facts used by image and compaction validation.
func imageVersion(output []byte) string {
	version := ""
	for _, line := range strings.Split(string(output), "\n") {
		if value, ok := strings.CutPrefix(line, "version "); ok {
			version = value
			if m := printedVersion.FindStringSubmatch(value); m != nil {
				version = m[1]
			}
		}
	}
	return version
}

// ImageSupportsSupplement gates the version whose upstream extension has been verified.
func ImageSupportsSupplement(output []byte) bool { return imageVersion(output) == "2.5.1" }

// ImageProbe reports image facts the adapter relies on. Its output is image-controlled data.
// OpenCode merges the probed paths over the projected configuration (managed and parent-directory config).
var ImageProbe = []string{"/bin/sh", "-c", `for p in /etc/opencode /opencode.json /opencode.jsonc /.opencode; do if [ -e "$p" ]; then echo "override $p"; fi; done
env | grep -oE '^(OPENCODE|MULTICA)_[A-Za-z0-9_]+=' | sed 's/^/env /;s/=$//'
echo "version $(opencode --version 2>/dev/null | head -n 1)"
echo "cli $(command -v multica)"
echo "cli-version $(multica version 2>/dev/null | head -n 1)"
echo "git $(command -v git)"
echo "tar $(command -v tar)"
for b in dockerd containerd runc iptables; do echo "engine $b $(command -v $b)"; done
echo "engine-version $(dockerd --version 2>/dev/null | head -n 1)"`}

// CheckEngine requires the nested engine of sysbox attempts in the image (ADR 0019).
func CheckEngine(output []byte) error {
	found, version := map[string]bool{}, ""
	for _, line := range strings.Split(string(output), "\n") {
		kind, value, _ := strings.Cut(line, " ")
		switch kind {
		case "engine":
			name, path, _ := strings.Cut(value, " ")
			found[name] = strings.HasPrefix(path, "/")
		case "engine-version":
			version = value
		}
	}
	var missing []string
	for _, name := range []string{"dockerd", "containerd", "runc", "iptables"} {
		if !found[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 || !strings.HasPrefix(version, "Docker version ") {
		return fmt.Errorf("incompatible agent image: sysbox-runc attempts need dockerd, containerd, runc and iptables (missing: %s)", strings.Join(missing, ", "))
	}
	return nil
}

// CheckImage fails closed with every incompatibility an operator must fix in the image.
// With cli, multica must resolve to the controller artifact built from the pinned revision;
// with git, repository checkout requires the image's git; the CLI path also needs tar.
func CheckImage(output []byte, cli, git bool) error {
	revision := ""
	if cli {
		revision = multica.UpstreamRevision
	}
	return CheckImageRevision(output, revision, git)
}

// CheckImageRevision is CheckImage for a CLI artifact built from revision, the
// commit of the deployment's Multica server; an empty revision means no CLI.
func CheckImageRevision(output []byte, revision string, git bool) error {
	cli := revision != ""
	var problems []string
	version, path, build, gitPath, tarPath := imageVersion(output), "", "", "", ""
	for _, line := range strings.Split(string(output), "\n") {
		kind, value, _ := strings.Cut(line, " ")
		switch kind {
		case "override":
			problems = append(problems, fmt.Sprintf("%.64q overrides the projected OpenCode configuration", value))
		case "env":
			problems = append(problems, fmt.Sprintf("image ENV sets reserved %.64q", value))
		case "cli":
			path = value
		case "cli-version":
			build = value
		case "git":
			gitPath = value
		case "tar":
			tarPath = value
		}
	}
	if cli && path != multica.CLIDir+"/bin/multica" {
		problems = append(problems, fmt.Sprintf("multica resolves to %.64q, not the controller artifact", path))
	}
	if cli && !strings.Contains(build, "(commit: "+revision+",") {
		problems = append(problems, fmt.Sprintf("multica artifact %.96q is not built from Multica %s", build, revision))
	}
	// Upstream tasks receive skills, laid down with the image's tar.
	if cli && !strings.HasPrefix(tarPath, "/") {
		problems = append(problems, "tar is not installed; agent skills require it in the image")
	}
	if git && !strings.HasPrefix(gitPath, "/") {
		problems = append(problems, "git is not installed; repository checkout requires it in the image")
	}
	if !slices.Contains(Supported, version) {
		problems = append(problems, fmt.Sprintf("OpenCode %.32q is not verified (supported: %s)", version, strings.Join(Supported, ", ")))
	}
	if len(problems) > 8 {
		problems = append(problems[:8], "...")
	}
	if len(problems) > 0 {
		return fmt.Errorf("incompatible agent image: %s", strings.Join(problems, "; "))
	}
	return nil
}
