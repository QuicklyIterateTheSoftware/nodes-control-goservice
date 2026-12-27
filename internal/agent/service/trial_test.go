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
	const (
		good   = "echo '--- PASS: TestKernel'"
		off    = `echo stopped > "$DIR/agent"; echo active > "$DIR/agent"`
		killed = `echo stopped > "$DIR/agent"; kill -9 $PPID; sleep 0`
	)
	for _, c := range []struct {
		name, kernel, hangs, back, sudo string
		before, after                   string // nodes-agent
		want                            string
	}{
		{name: "all is well", want: "RESULT: PASS"},
		{name: "a kernel test is skipped", kernel: good + "; echo '--- SKIP: TestKernelToo'", want: "RESULT: FAIL"},
		{name: "a kernel test fails", kernel: good + "; exit 1", want: "RESULT: FAIL"},
		{name: "systemd ends nothing", hangs: "0", want: "RESULT: FAIL"},
		{name: "the way back", back: off, want: "RESULT: PASS"},
		{name: "the way back leaves the agent off", back: "exit 1", want: "RESULT: FAIL"},
		{name: "the way back cannot write, and leaves the agent off on purpose", back: `echo stopped > "$DIR/agent"; exit 1`, after: "stopped", want: "RESULT: FAIL"},
		{name: "it is killed while the agent is stopped", back: killed, want: "PASS: nodes-agent was not touched"},
		{name: "the agent was off before", back: killed, before: "stopped", after: "stopped", want: "PASS: nodes-agent was not touched"},
		{name: "sudo is refused", sudo: "exit 1", want: "nothing was done"},
	} {
		or := func(s *string, other string) {
			if *s == "" {
				*s = other
			}
		}
		or(&c.kernel, good)
		or(&c.hangs, "1")
		or(&c.before, "active")
		or(&c.after, "active")
		or(&c.sudo, `"$@"`)
		dir := t.TempDir()
		for name, text := range map[string]string{
			"ps":          "echo systemd",
			"sleep":       "",
			"sysctl":      "echo 2",
			"ip":          "echo inet 100.97.0.1/24",
			"docker":      "",
			"journalctl":  "",
			"install":     `echo "install $*" >> "$DIR/did"`,
			"rm":          `echo "rm $*" >> "$DIR/did"; case "$*" in "-rf $DIR"/*|"-f $DIR"/*) exec /bin/rm "$@";; esac`,
			"sudo":        `echo "sudo $*" >> "$DIR/did"; ` + c.sudo,
			"systemd-run": `while [ "$1" != /bin/bash ]; do case "$1" in ExecStopPost=*) after=${1#*=};; esac; shift; done; "$@"; rc=$?; $after; exit $rc`,
			"systemctl": `echo "systemctl $*" >> "$DIR/did"
case "$*" in
*"is-active"*) grep -q active "$DIR/agent";;
"start nodes-agent") echo active > "$DIR/agent";;
"show nodes-agent -p ActiveState --value") cat "$DIR/agent";;
*WatchdogUSec*) echo 30s;;
*ActiveState*) echo active;;
"show nodes-trial-hangs -p NRestarts --value") echo ` + c.hangs + `;;
*NRestarts*) echo 0;;
*MainPID*) echo 0;;
esac`,
			"nodes-agent": c.back,
			"program":     c.kernel,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!"+bash+"\n"+text+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "agent"), []byte(c.before+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(dir, "tmp")
		_ = os.Mkdir(tmp, 0o700)
		program := filepath.Join(dir, "program")
		args := []string{script}
		if c.back != "" {
			args = append(args, "--way-back")
		}
		cmd := exec.Command(bash, append(args, program, program, program)...)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+tmp, "DIR="+dir)
		raw, err := cmd.CombinedOutput()
		if out := string(raw); !strings.Contains(out, c.want) || (err == nil) != (c.want == "RESULT: PASS") {
			t.Errorf("%s: %v, %s", c.name, err, out)
		}
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("%s: %s stays", c.name, left[0].Name())
		}
		if now, _ := os.ReadFile(filepath.Join(dir, "agent")); strings.TrimSpace(string(now)) != c.after {
			t.Errorf("%s: nodes-agent is %s afterwards", c.name, now)
		}
		raw, _ = os.ReadFile(filepath.Join(dir, "did"))
		did := string(raw)
		if strings.Count(did, "sudo ") != 1 || !strings.HasPrefix(did, "sudo systemd-run ") {
			t.Errorf("%s: more than one command as root:\n%s", c.name, did)
		}
		if c.want == "nothing was done" {
			if strings.Contains(did, "systemctl") {
				t.Errorf("%s: %s", c.name, did)
			}
			continue
		}
		undo := strings.LastIndex(did, "systemctl start nodes-trial-")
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
