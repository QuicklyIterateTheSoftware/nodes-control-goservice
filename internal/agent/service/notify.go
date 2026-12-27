package service

import (
	"net"
	"os"
)

// Notify tells systemd the state of the service (sd_notify). Without a systemd that wants to know, it does nothing.
func Notify(state string) {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" || os.Getenv("WATCHDOG_USEC") == "" { // a unit of before listens to nobody
		return
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"}) // an @ at its beginning is for net, too
	if err != nil {
		return
	}
	defer c.Close()
	_, _ = c.Write([]byte(state))
}
