package server

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

//go:embed join.sh
var joinScript string

// Programs has the agent for each platform, and lists/streams releases from the store.
type Programs interface {
	Get(platform string) (programs.Program, bool)
	List(ctx context.Context, name string) ([]programs.Release, error)
	Open(ctx context.Context, name, version string) (body io.ReadCloser, length int64, err error)
}

// registerPrograms puts what a new machine downloads on mux: it is no JSON.
func registerPrograms(mux Mux, d Deps) {
	files := http.NewServeMux()
	files.HandleFunc("GET /join/sh", d.getJoinScript)
	files.HandleFunc("GET /join/sh/{sha256}", d.getJoinScriptByHash)
	files.HandleFunc("GET /join/nodes-agent/{platform}", d.getAgentProgram)
	files.HandleFunc("GET /join/nodes-agent/{version}/{platform}", d.getAgentProgramByVersion)
	files.HandleFunc("GET /join/public-ingress/{version}/{file}", d.getPublicIngressProgram)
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

// isSHA256 is whether s is 64 lowercase hex characters.
func isSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// renderJoinScript renders join.sh for the currently loaded agent release and returns its text, lowercase hex SHA-256,
// and agent version. ok is false while no matching release for all platforms has been read yet.
func (d Deps) renderJoinScript() (script, sum, version string, ok bool) {
	amd64, ok1 := d.program("linux-amd64")
	arm64, ok2 := d.program("linux-arm64")
	if !ok1 || !ok2 || amd64.Version != arm64.Version { // or one is of the release before, for a moment
		return "", "", "", false
	}
	rendered := strings.NewReplacer(
		"{{URL}}", "https://nodes."+d.Nodes.Domain, "{{AUDIENCE}}", d.Nodes.AgentAudience(), "{{DOMAIN}}", d.Nodes.Domain,
		"{{VERSION}}", amd64.Version, "{{SHA256_AMD64}}", amd64.SHA256, "{{SHA256_ARM64}}", arm64.SHA256,
	).Replace(joinScript)
	raw := sha256.Sum256([]byte(rendered))
	return rendered, hex.EncodeToString(raw[:]), amd64.Version, true
}

// joinLine is what a person pastes on the machine that is to join. The token stands between single quotes, and has no
// character that ends them (nodes.Invite). Only this service says what the line is. The line is wrapped in a subshell
// so its temp file is always removed without altering the caller's EXIT trap, and checks the script's SHA-256 before
// running sudo. For a machine outside it names the public addresses, and sends the token's download key, without which
// the public ingress does not give out the script.
func (d Deps) joinLine(token, scriptSHA256 string, outside bool) string {
	script := "https://nodes." + d.Nodes.Domain + "/join/sh/" + scriptSHA256
	env := "QITS_NODES_TOKEN='" + token + "'"
	if outside { // the script that the public host answers knows no address
		script = d.Outside.scriptURL() + "/" + scriptSHA256
		if key, ok := downloadkey.FromToken(token, nodes.TokenPrefix); ok {
			script = "-H 'Qits-Key: " + key + "' " + script
		}
		env += " QITS_NODES_URL='" + d.Outside.Join + "' QITS_NODES_AUDIENCE='" + d.Nodes.AgentAudience() + "' QITS_NODES_FILES='" + d.Outside.Files + "'"
	}
	return `(t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL ` + script +
		` -o "$t" && printf '%s  %s\n' '` + scriptSHA256 + `' "$t" | sha256sum -c - && sudo env ` + env + ` sh "$t")`
}

// getJoinScript is what a new machine runs.
func (d Deps) getJoinScript(w http.ResponseWriter, _ *http.Request) {
	script, _, _, ok := d.renderJoinScript()
	if !ok {
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, noProgram)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, script)
}

// getJoinScriptByHash serves an immutable join script stored for an invitation.
func (d Deps) getJoinScriptByHash(w http.ResponseWriter, r *http.Request) {
	sum := r.PathValue("sha256")
	if !isSHA256(sum) {
		http.NotFound(w, r)
		return
	}
	script, ok, err := d.Nodes.JoinScript(r.Context(), sum)
	if err != nil {
		d.Log.ErrorContext(r.Context(), "the join script cannot be read", "sha256", sum, "error", err)
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, unavailable)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, script)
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
	d.writeProgram(w, r, p)
}

func (d Deps) getAgentProgramByVersion(w http.ResponseWriter, r *http.Request) {
	version, platform := r.PathValue("version"), r.PathValue("platform")
	if !programs.ValidVersion(version) || !slices.Contains(programs.Platforms, platform) {
		http.NotFound(w, r)
		return
	}
	if !d.Limits.download() {
		w.Header().Set("Retry-After", "5")
		problem(w, http.StatusTooManyRequests, apigen.Problem{Code: "rate-limited", Message: "too many downloads, try again"})
		return
	}
	if p, ok := d.program(platform); ok && p.Version == version {
		d.writeProgram(w, r, p)
		return
	}
	referenced, err := d.Nodes.HasJoinScriptAgentVersion(r.Context(), version)
	if err != nil {
		d.Log.ErrorContext(r.Context(), "the join scripts cannot be checked", "version", version, "error", err)
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, unavailable)
		return
	}
	if !referenced {
		http.NotFound(w, r)
		return
	}
	if d.Programs == nil {
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, noProgram)
		return
	}
	body, length, err := d.Programs.Open(r.Context(), "nodes-agent-"+platform, version)
	if errors.Is(err, programs.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.Log.WarnContext(r.Context(), "the pinned agent release cannot be read from the store", "version", version, "platform", platform, "error", err)
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, noProgram)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="nodes-agent"`)
	if length >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	w.Header().Set("Cache-Control", "no-store")
	conn := http.NewResponseController(w)
	if err := conn.SetWriteDeadline(time.Now().Add(downloadTime)); err != nil {
		d.Log.WarnContext(r.Context(), "a download has no time limit", "error", err)
	}
	if _, err := io.Copy(w, body); err == nil && conn.Flush() == nil {
		_ = conn.SetWriteDeadline(time.Time{})
	}
}

func (d Deps) writeProgram(w http.ResponseWriter, r *http.Request, p programs.Program) {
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
