package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

// MaxProgram is how large a program of the agent can be.
const MaxProgram = 64 << 20

// stalled is how long a download may bring nothing, and downloading how long all of it may take.
const (
	stalled     = time.Minute
	downloading = 20 * time.Minute
)

// UpdateQuestion is what the updater of a node asks (contract, section 12). An agent that was off for months asks it as it always did: it is never
// changed, only added to.
type UpdateQuestion struct {
	// Platform is linux-amd64 or linux-arm64.
	Platform string `json:"platform"`
	// Installed is the build of the installed program, or its SHA-256 when it names none.
	Installed string `json:"installed"`
	// Proven says that the updater runs this very program itself, so it has proven itself here, and that no update is going on: whatever is offered now is
	// begun now. Without it the question only finds out whether the control service answers, and nothing is offered. The service lets the next node go on
	// only once a program is proven.
	Proven bool `json:"proven"`
	// Failed is the offer that could not be carried out, for as long as there is no other one; nil for none.
	Failed *UpdateFailure `json:"failed"`
	// Waiting is what the updater waits for before installing an offered build, and since when; nil when it does not wait.
	Waiting *UpdateWaiting `json:"waiting,omitempty"`
}

// UpdateWaiting says what the updater waits for before installing an offered build, and since when.
type UpdateWaiting struct {
	// Reason is one line of at most 200 printable characters.
	Reason string `json:"reason"`
	// Since is when this wait began.
	Since time.Time `json:"since"`
}

// UpdateFailure names an offer, and says why it is not installed.
type UpdateFailure struct {
	OfferedAt time.Time `json:"offeredAt"`
	// Reason is one line of at most 200 printable characters.
	Reason string `json:"reason"`
}

// UpdateOffer is a program that this node has to install now.
type UpdateOffer struct {
	Version string `json:"version"`
	Build   string `json:"build"`
	SHA256  string `json:"sha256"`
	// OfferedAt names the offer: one that has failed is not tried again.
	OfferedAt time.Time `json:"offeredAt"`
}

// UpdateAnswer is what the service says to that.
type UpdateAnswer struct {
	// Offer is nil when there is nothing to do now.
	Offer *UpdateOffer
	// State is the service's word: current, wait or install. A state that this agent does not know is as wait.
	State string
	// Reason says for whom it waits, for people.
	Reason string
}

var (
	versionForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	hashForm    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Update asks what to do about the installed program. An answer that is not whole is an error.
func (c *Client) Update(ctx context.Context, q UpdateQuestion) (UpdateAnswer, error) {
	body := func(time.Time) ([]byte, error) { return json.Marshal(q) }
	_, raw, err := c.signed(ctx, http.MethodPost, "/nodes/api/agent/update", body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusOK)
	if err != nil {
		return UpdateAnswer{}, err
	}
	var a struct {
		State     string     `json:"state"`
		Version   *string    `json:"version"`
		Build     *string    `json:"build"`
		SHA256    *string    `json:"sha256"`
		OfferedAt *time.Time `json:"offeredAt"`
		Reason    *string    `json:"reason"`
	}
	if json.Unmarshal(raw, &a) != nil || a.State == "" {
		return UpdateAnswer{}, ErrNoAnswer
	}
	out := UpdateAnswer{State: a.State}
	if a.Reason != nil {
		out.Reason = *a.Reason
	}
	if a.State != "install" {
		return out, nil
	}
	if a.Version == nil || a.Build == nil || a.SHA256 == nil || a.OfferedAt == nil || a.OfferedAt.IsZero() ||
		!versionForm.MatchString(*a.Version) || !hashForm.MatchString(*a.Build) || !hashForm.MatchString(*a.SHA256) {
		return UpdateAnswer{}, ErrNoAnswer
	}
	out.Offer = &UpdateOffer{Version: *a.Version, Build: *a.Build, SHA256: *a.SHA256, OfferedAt: *a.OfferedAt}
	return out, nil
}

// ErrNoAnswer is of a good status with something else in it.
var ErrNoAnswer = errors.New("the control service gave no answer that can be read")

// ErrWrite is of a program that could not be written down here.
var ErrWrite = errors.New("the program cannot be written")

// Program downloads the agent for a platform, which is written as it comes.
func (c *Client) Program(ctx context.Context, platform string, to io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, downloading)
	defer cancel()
	silent := time.AfterFunc(stalled, cancel)
	defer silent.Stop()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/join/nodes-agent/"+platform, nil)
	if err != nil {
		return err
	}
	res, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return &Refusal{Status: res.StatusCode}
	}
	n := int64(0)
	for part := make([]byte, 32<<10); ; {
		k, err := res.Body.Read(part)
		if n += int64(k); n > MaxProgram {
			return fmt.Errorf("the program has more than %d bytes", MaxProgram)
		}
		if k > 0 {
			silent.Reset(stalled)
			if _, err := to.Write(part[:k]); err != nil {
				return errors.Join(ErrWrite, err)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
