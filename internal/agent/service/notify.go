package service

import (
	"fmt"
	"net"
	"os"
	"time"
)

// Watchdog is how long systemd waits for the next Notify before it ends the agent and starts it again, while it watches.
const Watchdog = 30 * time.Second

// Notify tells systemd to watch the agent, which works now, or to watch it no more (sd_notify), and says whether it could. The program asks for the watchdog
// itself, and the unit has no WatchdogSec: so a program of before, which does not know of it, is never ended for that in this unit. A start of the service
// forgets what the last one asked.
func Notify(watch bool) bool {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" { // a unit of before listens to nobody
		return false
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"}) // an @ at its beginning is for net, too
	if err != nil {
		return false
	}
	defer c.Close()
	text := "WATCHDOG_USEC=0"
	if watch {
		text = fmt.Sprintf("WATCHDOG_USEC=%d\nWATCHDOG=1", Watchdog.Microseconds())
	}
	_, err = c.Write([]byte(text))
	return err == nil
}
