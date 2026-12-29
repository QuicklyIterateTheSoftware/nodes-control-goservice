package terminals

import (
	"net/http"
	"net/url"
	"strings"
)

// OriginAllowed enforces CSWSH protection for terminal WebSocket upgrades.
// Allows empty Origin, same host as X-Forwarded-Host / Host, loopback, and when domain is set:
// https://qits.<domain>, https://<label>.qits.<domain> (excluding public.qits.<domain>), and https://nodes.<domain>.
func OriginAllowed(r *http.Request, domain string) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	reqHost := r.Header.Get("X-Forwarded-Host")
	if reqHost == "" {
		reqHost = r.Host
	}
	reqHost = strings.ToLower(strings.Split(reqHost, ":")[0])
	if host == reqHost {
		return true
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") || u.Port() != "" || u.User != nil || (u.Path != "" && u.Path != "/") {
		return false
	}
	if host == "qits."+d || host == "nodes."+d {
		return true
	}
	if label, ok := strings.CutSuffix(host, ".qits."+d); ok && label != "" && !strings.Contains(label, ".") && label != "public" {
		return true
	}
	return false
}
