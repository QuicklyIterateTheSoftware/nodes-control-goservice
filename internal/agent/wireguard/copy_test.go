package wireguard

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const sizes = "queueconstants_default.go"

// The other lines that differ: packets that come in have buffers of their own.
var changes = map[string][]string{
	"pools.go": {
		"\tdevice.pool.messageBuffers = NewWaitPool(PreallocatedBuffersPerPool, func() any {\n\t\treturn new([MaxMessageSize]byte)\n\t})\n",
		"\tdevice.pool.messageBuffers, device.pool.receiveBuffers = sharedBuffers()\n",
	},
	"device.go": {
		"\t\tmessageBuffers            *WaitPool\n",
		"\t\tmessageBuffers            *WaitPool\n\t\treceiveBuffers            *WaitPool\n",
	},
	"receive.go": {"etMessageBuffer(", "etReceiveBuffer(", "utMessageBuffer(", "utReceiveBuffer("},
	"send.go": {
		"time.Since(keypair.created) >= RejectAfterTime {\n\t\tpeer.SendHandshakeInitiation(false)\n",
		"time.Since(keypair.created) >= RejectAfterTime {\n\t\tif peer.device.crowded() {\n\t\t\tpeer.FlushStagedPackets()\n\t\t}\n\t\tpeer.SendHandshakeInitiation(false)\n",
	},
	"channels.go": {"case elemsContainer := <-q.c:\n\t\t\telemsContainer.Lock()\n\t\t\tfor _, elem := range elemsContainer.elems {\n\t\t\t\tdevice.PutMessageBuffer(elem.buffer)\n\t\t\t\tdevice.PutInboundElement", "case elemsContainer := <-q.c:\n\t\t\telemsContainer.Lock()\n\t\t\tfor _, elem := range elemsContainer.elems {\n\t\t\t\tdevice.PutReceiveBuffer(elem.buffer)\n\t\t\t\tdevice.PutInboundElement"},
}

// The copy in device/ is upstream's package, except for the file with the sizes and the changes above: a
// reviewer has to read those only.
func TestTheCopyIsUpstreams(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "golang.zx2c4.com/wireguard").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	upstream := filepath.Join(strings.TrimSpace(string(out)), "device")
	names := map[string]bool{}
	for _, dir := range []string{upstream, "device"} {
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f.Name(), ".go") && !strings.HasSuffix(f.Name(), "_test.go") {
				names[f.Name()] = true
			}
		}
	}
	if len(names) < 20 {
		t.Fatalf("only %d files compared", len(names))
	}
	for name := range names {
		ours, errOurs := os.ReadFile(filepath.Join("device", name))
		theirs, errTheirs := os.ReadFile(filepath.Join(upstream, name))
		if errOurs != nil || errTheirs != nil {
			t.Errorf("%s: %v, %v", name, errOurs, errTheirs)
			continue
		}
		for i := 0; i < len(changes[name]); i += 2 {
			if !bytes.Contains(theirs, []byte(changes[name][i])) {
				t.Errorf("%s has changed upstream", name)
			}
			theirs = bytes.ReplaceAll(theirs, []byte(changes[name][i]), []byte(changes[name][i+1]))
		}
		if same := bytes.Equal(ours, theirs); same == (name == sizes) {
			t.Errorf("%s: same as expected: %v", name, same)
		}
	}
}
