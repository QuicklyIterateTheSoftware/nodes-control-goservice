package runner

import (
	"io/fs"
	"os"
	"syscall"
)

const kvm = "/dev/kvm"

func device(path string) (group int, ok bool) {
	info, err := os.Stat(path)
	if err != nil || info.Mode()&fs.ModeCharDevice == 0 {
		return 0, false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(owner.Gid), true
}
