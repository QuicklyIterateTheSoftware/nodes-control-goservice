package server

import (
	_ "embed"
	"encoding/json"
	"errors"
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

// getJoinScript is what a new machine runs: it names the checksums of the programs it downloads.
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
		"{{URL}}", d.url(), "{{AUDIENCE}}", d.Nodes.AgentAudience(), "{{DOMAIN}}", d.Nodes.Domain,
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
	}
	done, ok := d.mayDownload(r)
	if !ok {
		w.Header().Set("Retry-After", "5")
		problem(w, http.StatusTooManyRequests, apigen.Problem{Code: "rate-limited", Message: "too many downloads, try again"})
		return
	}
	defer done()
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
	if d.send(w, p.Content) == nil && conn.Flush() == nil {
		_ = conn.SetWriteDeadline(time.Time{})
	}
}

// Of a download through the public ingress, where few places are for all: after slowStart, the client must have taken
// slowest bytes a second on the whole.
var (
	slowStart = 10 * time.Second
	slowest   = 64 << 10 // 8 MB in about two minutes
)

var errSlow = errors.New("the download is too slow")

// send writes content, and gives up when a client at the public address is far too slow. The connection then ends before
// the length that was promised, so no client takes the part for the whole.
func (d Deps) send(w http.ResponseWriter, content []byte) error {
	if d.public == "" {
		_, err := w.Write(content)
		return err
	}
	start, sent := time.Now(), 0
	for part := range slices.Chunk(content, 32<<10) {
		if _, err := w.Write(part); err != nil {
			return err
		}
		sent += len(part)
		if took := time.Since(start); took > slowStart && float64(sent) < took.Seconds()*float64(slowest) {
			return errSlow
		}
	}
	return nil
}

// downloadTime is enough for the 8 MB of a program over a line of 250 kbit/s.
var downloadTime = 5 * time.Minute
