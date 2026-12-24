package server

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
)

//go:embed join.sh
var joinScript string

// Programs has the agent for each platform.
type Programs interface {
	Get(platform string) (programs.Program, bool)
}

// registerPrograms puts what a new machine downloads on mux: it is no JSON.
func registerPrograms(mux Mux, d Deps) {
	files := http.NewServeMux()
	files.HandleFunc("GET /join/sh", d.getJoinScript)
	files.HandleFunc("GET /join/nodes-agent/{platform}", d.getAgentProgram)
	mux.Handle("/join/", files)
}

func (d Deps) program(platform string) (programs.Program, bool) {
	if d.Programs == nil {
		return programs.Program{}, false
	}
	return d.Programs.Get(platform)
}

var noProgram = apigen.Problem{Code: "unavailable", Message: "no release of the agent has been read yet"}

func problem(w http.ResponseWriter, status int, p apigen.Problem) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

// joinLine is what a person pastes on the machine that is to join. The token stands between single quotes, and has no
// character that ends them (nodes.Invite). Only this service says what the line is, so it can name other places later:
// the script takes them from the environment (join.sh).
func (d Deps) joinLine(token string) string {
	return lineFor(d.Nodes.Domain, d.Nodes.AgentAudience(), token, publicLine)
}

// publicLine makes joinLine write the line for a machine that has no way to the private network. It stays off until the
// public address of this service and the public files of qits-artifacts are live.
const publicLine = false

func lineFor(domain, audience, token string, public bool) string {
	script := "https://nodes." + domain + "/join/sh"
	env := "QITS_NODES_TOKEN='" + token + "'"
	if public {
		files := "https://public.qits." + domain + "/artifacts/public/cli"
		script = files + "/nodes-join/latest"
		env += " QITS_NODES_URL='https://nodes.public." + domain + ":8443' QITS_NODES_AUDIENCE='" + audience + "' QITS_NODES_FILES='" + files + "'"
	}
	return "curl --proto '=https' -fsSL " + script + " | sudo env " + env + " sh"
}

// getJoinScript is what a new machine runs.
func (d Deps) getJoinScript(w http.ResponseWriter, _ *http.Request) {
	amd64, ok1 := d.program("linux-amd64")
	arm64, ok2 := d.program("linux-arm64")
	if !ok1 || !ok2 || amd64.Version != arm64.Version { // or one is of the release before, for a moment
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, noProgram)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = strings.NewReplacer(
		"{{URL}}", "https://nodes."+d.Nodes.Domain, "{{AUDIENCE}}", d.Nodes.AgentAudience(), "{{DOMAIN}}", d.Nodes.Domain,
		"{{VERSION}}", amd64.Version, "{{SHA256_AMD64}}", amd64.SHA256, "{{SHA256_ARM64}}", arm64.SHA256,
	).WriteString(w, joinScript)
}

func (d Deps) getAgentProgram(w http.ResponseWriter, r *http.Request) {
	platform := r.PathValue("platform")
	p, ok := d.program(platform)
	switch {
	case !slices.Contains(programs.Platforms, platform):
		http.NotFound(w, r)
		return
	case !ok:
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, noProgram)
		return
	case !d.Limits.download():
		w.Header().Set("Retry-After", "5")
		problem(w, http.StatusTooManyRequests, apigen.Problem{Code: "rate-limited", Message: "too many downloads, try again"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="nodes-agent"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(p.Content)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", `"`+p.SHA256+`"`)
	// A client that stops reading is let go. The server has no such limit, so what comes next on the connection gets
	// none either.
	conn := http.NewResponseController(w)
	if err := conn.SetWriteDeadline(time.Now().Add(downloadTime)); err != nil {
		d.Log.WarnContext(r.Context(), "a download has no time limit", "error", err)
	}
	if _, err := w.Write(p.Content); err == nil && conn.Flush() == nil {
		_ = conn.SetWriteDeadline(time.Time{})
	}
}

// downloadTime is enough for the 8 MB of a program over a line of 250 kbit/s.
var downloadTime = 5 * time.Minute
