package server_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The script of a release (docker/join-script.sh) gets the program of its own release from the public files, and takes
// no other: the address is in the environment, the version and the checksums are in the script.
func TestTheReleasedScript(t *testing.T) {
	const version = "2026.1224.170000"
	const files = "https://public.qits.example.test/artifacts/public/cli"
	const token = "qits_node_abc.def"
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	program := map[string]string{}
	for _, arch := range []string{"amd64", "arm64"} {
		program[arch] = "#!/bin/sh\necho \"started " + arch + ": $*\"\n"
		write(arch, program[arch])
	}
	out, err := exec.Command("sh", "../../docker/join-script.sh", version, filepath.Join(dir, "amd64"), filepath.Join(dir, "arm64")).Output()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	script := string(out)
	for _, want := range []string{version, fmt.Sprintf("%x", sha256.Sum256([]byte(program["amd64"]))), fmt.Sprintf("%x", sha256.Sum256([]byte(program["arm64"])))} {
		if !strings.Contains(script, want) {
			t.Errorf("the script does not name %s", want)
		}
	}
	if strings.Contains(script, "{{") {
		t.Error("a placeholder is left")
	}

	// Stand-ins: curl writes the served file and notes the address.
	write("id", "#!/bin/sh\necho 0\n")
	write("curl", `#!/bin/sh
to=
while [ $# -gt 0 ]; do
  case "$1" in
    -o) to="$2"; shift ;;
    https://*) echo "$1" >> "$ASKED" ;;
  esac
  shift
done
cat "$SERVED" > "${to:-/dev/stdout}"
`)
	run := func(t *testing.T, machine, served string, env ...string) (said, asked string, err error) {
		t.Helper()
		write("uname", "#!/bin/sh\n[ \"$1\" = -m ] && echo "+machine+" || echo Linux\n")
		log := write("asked", "")
		bin := filepath.Join(t.TempDir(), "bin")
		cmd := exec.Command("sh")
		cmd.Stdin = strings.NewReader(strings.ReplaceAll(script, "/usr/local/bin", bin))
		cmd.Env = append([]string{"PATH=" + dir + ":" + os.Getenv("PATH"), "ASKED=" + log, "SERVED=" + served}, env...)
		out, err := cmd.CombinedOutput()
		if left, _ := os.ReadDir(bin); len(left) != 0 {
			t.Errorf("%d files are left", len(left))
		}
		raw, _ := os.ReadFile(log)
		return string(out), string(raw), err
	}
	address := []string{"QITS_NODES_TOKEN=" + token, "QITS_NODES_URL=https://nodes.example.test", "QITS_NODES_FILES=" + files}

	for machine, arch := range map[string]string{"x86_64": "amd64", "aarch64": "arm64"} {
		t.Run(arch, func(t *testing.T) {
			said, asked, err := run(t, machine, filepath.Join(dir, arch), address...)
			if err != nil || !strings.Contains(said, "started "+arch+": join --url https://nodes.example.test") {
				t.Errorf("%v %s", err, said)
			}
			if asked != files+"/nodes-agent-linux-"+arch+"/"+version+"\n" {
				t.Errorf("it asked for %s", asked)
			}
			if strings.Contains(said, token) {
				t.Error("the token is printed or in a command line")
			}
		})
	}
	t.Run("another program", func(t *testing.T) {
		said, _, err := run(t, "x86_64", write("other", "#!/bin/sh\necho started\n"), address...)
		if err == nil || strings.Contains(said, "started") || !strings.Contains(said, "Nothing was changed") {
			t.Errorf("%v %s", err, said)
		}
	})
	t.Run("no address", func(t *testing.T) {
		said, asked, err := run(t, "x86_64", filepath.Join(dir, "amd64"), address[0])
		if err == nil || strings.Contains(said, "started") || asked != "" {
			t.Errorf("%v %s %s", err, said, asked)
		}
	})
}

// The newest script is public only after its programs: qits-release publishes in the order of release.yml.
func TestTheScriptIsReleasedAfterItsPrograms(t *testing.T) {
	release, err := os.ReadFile("../../.config/qits/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range regexp.MustCompile(`(?m)^  - \{ type: daemon, name: ([^,]+), path: ([^, ]+)`).FindAllStringSubmatch(string(release), -1) {
		got = append(got, m[1]+" "+m[2])
	}
	want := "nodes-agent-linux-amd64 out/amd64,nodes-agent-linux-arm64 out/arm64,nodes-join out/join"
	if strings.Join(got, ",") != want {
		t.Errorf("the daemons are %q", got)
	}
}

// Each SBOM that release.yml declares is written by a step of this repository, but for that of the image, which the platform
// makes. A release without one fails only after it was tagged.
func TestTheStepsWriteTheSBOMs(t *testing.T) {
	read := func(name string) string {
		raw, err := os.ReadFile("../../" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	steps := read(".config/qits/release-steps.yml")
	modules := 0
	for _, m := range regexp.MustCompile(`(?m)^  - \{ type: (\w+), name: ([^,]+),(?: path: ([^,]+),)? sbom: ([^ ]+) \}`).FindAllStringSubmatch(read(".config/qits/release.yml"), -1) {
		kind, name, path, sbom := m[1], m[2], m[3], m[4]
		if kind != "docker" && !regexp.MustCompile(`(?m)(> |-output "\$tree/)`+regexp.QuoteMeta(sbom)+`("|$)`).MatchString(steps) {
			t.Errorf("no step writes %s of %s", sbom, name)
		}
		if kind == "go" {
			modules++
			if !strings.HasPrefix(read(path+"/go.mod"), "module qits.wohlben.eu/"+name+"\n") {
				t.Errorf("%s/go.mod is not of %s", path, name)
			}
		}
	}
	if modules != 1 {
		t.Errorf("%d Go modules are released", modules)
	}
}
