package server

import "time"

// DownloadIn sets how long a download may take, until the test ends.
func DownloadIn(t interface{ Cleanup(func()) }, d time.Duration) {
	old := downloadTime
	downloadTime = d
	t.Cleanup(func() { downloadTime = old })
}

// JoinLine is the line for token.
func JoinLine(d Deps, token string, outside bool) string { return d.joinLine(token, outside) }
