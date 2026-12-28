package kerneltcp

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const inNamespace = "NODES_TEST_NAMESPACE"

// With a real kernel and as root, as in the container, in a network namespace of its own:
// CGO_ENABLED=0 go test -c ./internal/relay/kerneltcp && sudo ./kerneltcp.test -test.run Kernel -test.v
func TestTheRealKernel(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("this needs root")
	}
	if os.Getenv(inNamespace) == "" {
		cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestTheRealKernel$", "-test.v")
		cmd.Env = append(os.Environ(), inNamespace+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET, Pdeathsig: syscall.SIGKILL}
		out, err := cmd.CombinedOutput()
		if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
			t.Skipf("this kernel gives no network namespace to a test: %v", err)
		}
		if err != nil {
			t.Error(string(out))
		}
		return
	}
	loopback(t)
	dev, ln, err := Open(1280)
	if err != nil {
		t.Fatal(err) // without BBR or the TUN driver, for example: the relay goes on with gVisor then
	}
	defer dev.Close()
	defer ln.Close()
	if i, err := net.InterfaceByName(device); err != nil || i.MTU != 1280 || i.Flags&net.FlagUp == 0 {
		t.Errorf("%+v, %v", i, err)
	}
	// Nothing is left of the rights, on no thread.
	tasks, _ := filepath.Glob("/proc/self/task/*/status")
	for _, path := range tasks {
		raw, _ := os.ReadFile(path)
		for line := range strings.Lines(string(raw)) {
			if name, value, _ := strings.Cut(line, ":"); (name == "CapEff" || name == "CapPrm") && strings.Trim(value, "0 \t\n") != "" {
				t.Errorf("%s: %s", path, line)
			}
		}
	}
	// Without them a new socket is still bound to an interface: that keeps the relay from calling by its default route.
	s, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(s)
	if err := unix.BindToDevice(s, device); err != nil {
		t.Errorf("bind to an interface: %v", err)
	}
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	in, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if from, err := netip.ParseAddrPort(in.LocalAddr().String()); err != nil || from.Addr() != Local {
		t.Errorf("at %v, %v", from, err)
	}
	raw, err := in.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Control(func(fd uintptr) {
		if name, err := unix.GetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION); err != nil || name != Congestion {
			t.Errorf("congestion control %q, %v", name, err)
		}
		if n, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF); err != nil || n != 2*SendBuffer {
			t.Errorf("send buffer %d, %v", n, err)
		}
	})
	kc := &Conn{Conn: in, f: &flow{}}
	kc.Abort()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("after Conn.Abort(): %v, want ECONNRESET", err)
	}
}

// loopback starts lo, as every container has it and a new namespace has not: calls to an own address go through it.
func loopback(t *testing.T) {
	t.Helper()
	s, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(s)
	r, err := unix.NewIfreq("lo")
	if err != nil {
		t.Fatal(err)
	}
	r.SetUint16(unix.IFF_UP)
	if err := unix.IoctlIfreq(s, unix.SIOCSIFFLAGS, r); err != nil {
		t.Fatalf("start lo: %v", err)
	}
}
