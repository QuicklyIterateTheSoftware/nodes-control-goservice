package server

import "time"

// DownloadIn sets how long a download may take, until the test ends.
func DownloadIn(t interface{ Cleanup(func()) }, d time.Duration) {
	old := downloadTime
	downloadTime = d
	t.Cleanup(func() { downloadTime = old })
}

// JoinLine is the line for token and scriptSHA256.
func JoinLine(d Deps, token, scriptSHA256 string, outside bool) string {
	return d.joinLine(token, scriptSHA256, outside)
}

// WithJoinScript replaces joinScript until the test ends.
func WithJoinScript(t interface{ Cleanup(func()) }, script string) {
	old := joinScript
	joinScript = script
	t.Cleanup(func() { joinScript = old })
}
