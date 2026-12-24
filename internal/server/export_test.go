package server

import "time"

// DownloadIn sets how long a download may take, until the test ends.
func DownloadIn(t interface{ Cleanup(func()) }, d time.Duration) {
	old := downloadTime
	downloadTime = d
	t.Cleanup(func() { downloadTime = old })
}
