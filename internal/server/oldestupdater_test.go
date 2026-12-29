package server_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// The oldest agent that updates itself is of the first release of nodes-17. The computer of a person can have been off since then, and has no runner: so this
// service has to answer it, whatever else it learns. These are its question, its reading of the answer and its download, as they were
// (internal/agent/control). Do not change them: the test holds the service to them. They go when no node has that release any more (`qits nodes list`).
//
// What its keeper needs of a new program is in cmd/nodes-agent/oldestupdater_test.go.
type oldClient struct {
	base, audience, id string
	key                ed25519.PrivateKey
	now                func() time.Time
	skew               time.Duration
}

type oldQuestion struct {
	Platform  string      `json:"platform"`
	Installed string      `json:"installed"`
	Proven    bool        `json:"proven"`
	Failed    *oldFailure `json:"failed"`
}

type oldFailure struct {
	OfferedAt time.Time `json:"offeredAt"`
	Reason    string    `json:"reason"`
}

type oldOffer struct {
	Version   string    `json:"version"`
	Build     string    `json:"build"`
	SHA256    string    `json:"sha256"`
	OfferedAt time.Time `json:"offeredAt"`
}

type oldRefusal struct {
	status     int
	code       string
	serverTime time.Time
}

func (r *oldRefusal) Error() string { return fmt.Sprintf("%d %s", r.status, r.code) }

var (
	oldVersionForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	oldHashForm    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	oldBuildMark   = regexp.MustCompile(`nodes-agent-build:([0-9a-f]{64})`)
	errOldNoAnswer = errors.New("the control service gave no answer that can be read")
)

func (c *oldClient) once(ctx context.Context, q oldQuestion) ([]byte, error) {
	content, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	id := make([]byte, 24)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	now := c.now().Add(c.skew)
	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"sub": strings.ToLower(c.id), "aud": c.audience, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		"jti": base64.RawURLEncoding.EncodeToString(id),
	}).SignedString(c.key)
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", c.base+"/nodes/api/agent/update", bytes.NewReader(content))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Nodes-Agent-Token", token)
	r.Header.Set("Accept", "application/json")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		var p struct {
			Code       string    `json:"code"`
			ServerTime time.Time `json:"serverTime"`
		}
		_ = json.Unmarshal(raw, &p)
		return nil, &oldRefusal{res.StatusCode, p.Code, p.ServerTime}
	}
	return raw, nil
}

func (c *oldClient) update(ctx context.Context, q oldQuestion) (state, reason string, _ *oldOffer, _ error) {
	raw, err := c.once(ctx, q)
	var refusal *oldRefusal
	if errors.As(err, &refusal) && refusal.status == 401 && refusal.code == "clock-skew" && !refusal.serverTime.IsZero() {
		c.skew = refusal.serverTime.Sub(c.now())
		raw, err = c.once(ctx, q)
	}
	if err != nil {
		return "", "", nil, err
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
		return "", "", nil, errOldNoAnswer
	}
	if a.Reason != nil {
		reason = *a.Reason
	}
	if a.State != "install" {
		return a.State, reason, nil, nil
	}
	if a.Version == nil || a.Build == nil || a.SHA256 == nil || a.OfferedAt == nil || a.OfferedAt.IsZero() ||
		!oldVersionForm.MatchString(*a.Version) || !oldHashForm.MatchString(*a.Build) || !oldHashForm.MatchString(*a.SHA256) {
		return "", "", nil, errOldNoAnswer
	}
	return a.State, reason, &oldOffer{Version: *a.Version, Build: *a.Build, SHA256: *a.SHA256, OfferedAt: *a.OfferedAt}, nil
}

// program is the download with the first checks: it is what was offered.
func (c *oldClient) program(ctx context.Context, platform string, offer *oldOffer) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/join/nodes-agent/"+platform, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return &oldRefusal{status: res.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<20+1))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	if len(raw) > 64<<20 || hex.EncodeToString(sum[:]) != offer.SHA256 {
		return errors.New("the downloaded program is not the offered one")
	}
	if m := oldBuildMark.FindSubmatch(raw); m == nil || string(m[1]) != offer.Build {
		return errors.New("the new program names another build")
	}
	return nil
}

func TestTheDoorAnswersTheOldestAgentWithAnUpdater(t *testing.T) {
	m := fleet(t)
	m.Nodes.OwnUpdates = true
	both := published{{next, next}, {before, before}}
	m.deploy(before, both)
	c := &oldClient{base: m.URL, audience: "nodes-control." + testkit.Domain, id: testkit.ID(2), key: testkit.AgentKey("laptop"), now: m.Clock.Now}
	q := oldQuestion{Platform: "linux-amd64", Installed: testkit.Build(before), Proven: true}
	ask := func(want string) (string, *oldOffer) {
		t.Helper()
		state, reason, offer, err := c.update(t.Context(), q)
		if err != nil || state != want || (offer != nil) != (want == "install") || (reason != "") != (want == "wait") {
			t.Fatalf("%s %q %+v, %v, want %s", state, reason, offer, err, want)
		}
		return reason, offer
	}
	ask("current")

	// It was off for months, and its clock is wrong.
	m.Clock.Add(200 * 24 * time.Hour)
	c.now = func() time.Time { return m.Clock.Now().Add(-26 * time.Hour) }
	m.deploy(next, both)
	c.base = m.URL
	_, offer := ask("install")
	if offer.Version != next || offer.Build != testkit.Build(next) {
		t.Errorf("%+v", offer)
	}
	for _, platform := range []string{"linux-amd64", "linux-arm64"} {
		q.Platform = platform
		_, offer = ask("install")
		if err := c.program(t.Context(), platform, offer); err != nil {
			t.Errorf("%s: %v", platform, err)
		}
	}

	// Its new program asks once, and it is not good all the same.
	q.Installed, q.Proven = testkit.Build(next), false
	ask("wait")
	q.Installed, q.Proven = testkit.Build(before), true
	q.Failed = &oldFailure{OfferedAt: offer.OfferedAt, Reason: "it had no contact with the control service within 3 minutes; the old one was put back, and works"}
	if _, again := ask("install"); !again.OfferedAt.Equal(offer.OfferedAt) {
		t.Error("the offer that failed has another name")
	}
	if r := m.rollout(); r.StoppedBy == nil || r.StoppedBy.Reason != q.Failed.Reason {
		t.Errorf("%s", r.states())
	}
	m.Must(t, admin, "POST", "/nodes/api/agent-rollout/retry", nil, nil)
	if _, again := ask("install"); !again.OfferedAt.After(offer.OfferedAt) {
		t.Error("the new offer has the name of the one that failed")
	}
	q.Installed, q.Failed = testkit.Build(next), nil
	m.reports("laptop", next)
	ask("current")

	// A refusal has a status, and nothing changes there.
	q.Installed = "no build"
	var refusal *oldRefusal
	if _, _, _, err := c.update(t.Context(), q); !errors.As(err, &refusal) || refusal.status != 400 {
		t.Error(err)
	}
	q.Installed, c.id = testkit.Build(next), testkit.ID(3)
	if _, _, _, err := c.update(t.Context(), q); !errors.As(err, &refusal) || refusal.status != 401 {
		t.Error(err)
	}
}
