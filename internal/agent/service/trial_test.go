package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The trial for a real machine, with commands that only pretend: what it does as root is one command, which also takes everything away, and it reads its
// own result.
func TestTheTrialScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script, err := filepath.Abs("../../../docs/trials/node-trial.sh")
	if err != nil {
		t.Fatal(err)
	}
	const good = "echo '--- PASS: TestKernel'"
	for _, c := range []struct {
		name, kernel, hangs, want string
	}{
		{"all is well", good, "1", "RESULT: PASS"},
		{"a kernel test is skipped", good + "; echo '--- SKIP: TestKernelToo'", "1", "RESULT: FAIL"},
		{"a kernel test fails", good + "; exit 1", "1", "RESULT: FAIL"},
		{"systemd ends nothing", good, "0", "RESULT: FAIL"},
	} {
		dir := t.TempDir()
		for name, text := range map[string]string{
			"ps":     "echo systemd",
			"sleep":  "",
			"sysctl": "echo 2",
			"sudo":   `echo "sudo $*" >> ` + dir + `/did; "$@"`,
			"systemd-run": `while [ "$1" != /bin/bash ]; do case "$1" in ExecStopPost=*) after=${1#*=};; esac; shift; done
"$@"; rc=$?; $after; exit $rc`,
			"systemctl": `echo "systemctl $*" >> ` + dir + `/did
case "$*" in
*WatchdogUSec*) echo 30s;;
*ActiveState*) echo active;;
"show nodes-trial-hangs -p NRestarts --value") echo ` + c.hangs + `;;
*NRestarts*) echo 0;;
*MainPID*) echo 0;;
esac`,
			"journalctl": "", "docker": "", "install": `echo "install $*" >> ` + dir + `/did`, "rm": `echo "rm $*" >> ` + dir + `/did`,
			"program": c.kernel,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!"+bash+"\n"+text+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		program := filepath.Join(dir, "program")
		cmd := exec.Command(bash, script, program, program, program)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+dir)
		out, err := cmd.CombinedOutput()
		if last := strings.Split(strings.TrimSpace(string(out)), "\n"); !strings.Contains(string(out), c.want) || (err == nil) != (c.want == "RESULT: PASS") {
			t.Errorf("%s: %v, %q", c.name, err, last)
		}
		raw, _ := os.ReadFile(filepath.Join(dir, "did"))
		did := string(raw)
		if strings.Count(did, "sudo ") != 1 || !strings.HasPrefix(did, "sudo systemd-run ") {
			t.Errorf("%s: more than one command as root:\n%s", c.name, did)
		}
		undo := strings.LastIndex(did, "systemctl start ")
		for _, kind := range strings.Fields("works silent before ended hangs swapped") {
			if undo < 0 || !strings.Contains(did[undo:], "systemctl stop nodes-trial-"+kind+"\n") || !strings.Contains(did[undo:], "rm -f /run/systemd/system/nodes-trial-"+kind+".service\n") {
				t.Errorf("%s: %s stays:\n%s", c.name, kind, did)
			}
		}
		if !strings.Contains(did, "rm -f /usr/local/bin/nodes-trial\n") {
			t.Errorf("%s: the program stays", c.name)
		}
	}
}
