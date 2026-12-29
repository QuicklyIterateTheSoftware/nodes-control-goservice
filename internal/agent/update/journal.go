package update

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"time"
	"unicode"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// The steps of an update that a crash can fall into. Before the exchange nothing has changed, and nothing is noted.
const (
	exchanging = "exchange" // the files are being replaced
	proving    = "proof"    // the new program runs, and is watched
	restoring  = "back"     // the old files come back
	judging    = "judge"    // the old program runs again, and is watched: does it do better?
)

// journal is what the updater is at. It is written before each step, so that the next start of the updater knows what to do.
type journal struct {
	Version int    `json:"version"`
	Step    string `json:"step,omitempty"`
	// Offer is the last one that was taken, also when nothing is going on: Cuts and Tries belong to it.
	Offer *control.UpdateOffer `json:"offer,omitempty"`
	// Units are the SHA-256 of the units of the offer, by name.
	Units map[string]string `json:"units,omitempty"`
	// Old is the SHA-256 of the program before it, the keeper: which copy of it is a whole one (service.inProof).
	Old    string `json:"old,omitempty"`
	Before before `json:"before"`
	// Cuts is how often it was cut off, and Tries how often it failed and nobody knows whether the new program was the reason.
	Cuts  int `json:"cuts,omitempty"`
	Tries int `json:"tries,omitempty"`
	// WaitSince is when the current offer began waiting for running release steps to end; nil when it has not waited.
	WaitSince *time.Time `json:"waitSince,omitempty"`
	// Reason is why the old files come back, "" when nothing was found to be wrong with the new ones.
	Reason string `json:"reason,omitempty"`
	// Failed is told to the control service until there is another offer.
	Failed *control.UpdateFailure `json:"failed,omitempty"`
}

// before is what worked before an update, and only that is asked for after it.
type before struct {
	Network bool `json:"network"` // the network process had contact
	Nodes   bool `json:"nodes"`   // another node was reached
	Runs    bool `json:"runs"`    // the Docker process ran
	Docker  bool `json:"docker"`  // it had contact
}

const journalVersion = service.JournalVersion

// load reads the journal. One that cannot be read is damaged, and says nothing.
func (u *updater) load() (damaged bool) {
	u.j = journal{Version: journalVersion}
	raw, err := statefile.Read(u.Service.Journal(), 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	j := journal{}
	if err != nil || json.Unmarshal(raw, &j) != nil || j.Version != journalVersion || j.Step != "" && j.Offer == nil {
		return true
	}
	u.j = j
	return false
}

func (u *updater) save() error {
	raw, err := json.Marshal(u.j)
	if err != nil {
		return err
	}
	return u.Disk.Replace(u.Service.Journal(), 0o600, bytesOf(raw))
}

// note saves it where a failure changes nothing: what is on the disk still leads to a program that works.
func (u *updater) note() {
	if err := u.save(); err != nil {
		u.Log.Warn("the journal of the updates cannot be written", "error", err)
	}
}

// oneLine is a reason as the control service takes it.
func oneLine(text string) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == unicode.ReplacementChar }), " ")
	if r := []rune(text); len(r) > 200 {
		text = string(r[:197]) + "..."
	}
	return text
}
