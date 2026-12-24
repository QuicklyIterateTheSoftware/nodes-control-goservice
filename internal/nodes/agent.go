package nodes

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"regexp"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// maxAgentToken is the longest life of an agent's token.
	maxAgentToken = 2 * time.Minute
	// clockSkew is how wrong a node's clock may be.
	clockSkew = time.Minute
	// maxTokenText bounds what is parsed; such a token has about 500 characters.
	maxTokenText = 1024
)

// The refusals of an agent's token. The first is the same for every cause that somebody without the
// node's key can bring about.
var (
	ErrAgentRefused  = refusal("agent-refused", "no joined node has signed this: the node was removed or replaced, or the token is wrong")
	ErrClockSkew     = refusal("clock-skew", "the token is expired or not valid yet: sign with the time of serverTime")
	ErrRateLimited   = refusal("rate-limited", "too many calls: try again later")
	ErrTokenReplayed = refusal("token-replayed", "the token was used already: sign a new one for each call")
)

var tokenID = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// Agent is the node that an agent has proved to be, with the keys it joined with.
type Agent struct {
	id          string
	keys        Keys
	lastContact *time.Time
	body        string // the SHA-256 that the token names; "" of an agent of before, in the private network
}

// Covers reports whether the token was made for a body with this SHA-256, in base64url.
func (a Agent) Covers(sum string) bool { return a.body == "" || a.body == sum }

// ID is the node's id.
func (a Agent) ID() string { return a.id }

// AgentAudience is whom the agents' tokens are for. It is a name and no address: the service may move.
func (n *Nodes) AgentAudience() string { return "nodes-control." + n.Domain }

// Call is the call that a token came with.
type Call struct {
	Method, Path string
	// Public is of one that came through the public ingress, which could keep a token and use it for a call of its own.
	// So there a token has to say what it is for. In the private network the agents of before do not.
	Public bool
}

// agentClaims are those of an agent's token. The last three bind it to one call.
type agentClaims struct {
	jwt.RegisteredClaims
	Method string `json:"htm"`
	Path   string `json:"htu"`
	Body   string `json:"body"` // the SHA-256, base64url
}

// covers reports whether the token is for call.
func (c agentClaims) covers(call Call) bool {
	if c.Method == "" && c.Path == "" && c.Body == "" {
		return !call.Public
	}
	return c.Method == call.Method && c.Path == call.Path && c.Body != ""
}

// Authenticate checks an agent's token: signed with the key of the node's last join, for this service,
// short-lived, and not used before. The node is read each time, so a removed one is refused at once.
// Once the signature is right, mayCall says whether the node may make one more call. It is asked before
// anything is stored, and also for a token that is refused for its time or as used: only the node's own agent
// can make those. The caller compares the call's body with Agent.Covers.
func (n *Nodes) Authenticate(ctx context.Context, token string, call Call, mayCall func(node string) bool) (Agent, error) {
	if len(token) > maxTokenText {
		return Agent{}, ErrAgentRefused
	}
	q := store.New(n.Pool)
	var node store.Node
	var broken error // the database, not the token
	var claims agentClaims
	_, err := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithStrictDecoding(),
		jwt.WithTimeFunc(n.Now),
		jwt.WithLeeway(clockSkew),
		jwt.WithAudience(n.AgentAudience()),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
	).ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) {
		id, err := uuid.Parse(claims.Subject)
		if err != nil || id.String() != claims.Subject {
			return nil, ErrAgentRefused
		}
		node, err = q.GetNode(ctx, claims.Subject)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			broken = err
		}
		if err != nil || node.SigningKey == nil {
			return nil, ErrAgentRefused
		}
		key, err := base64.StdEncoding.DecodeString(*node.SigningKey)
		return ed25519.PublicKey(key), err
	})
	switch {
	case broken != nil:
		return Agent{}, broken
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		return Agent{}, ErrAgentRefused
	case errors.Is(err, jwt.ErrTokenExpired), errors.Is(err, jwt.ErrTokenUsedBeforeIssued), errors.Is(err, jwt.ErrTokenNotValidYet):
		if !mayCall(node.ID) {
			return Agent{}, ErrRateLimited
		}
		return Agent{}, ErrClockSkew
	case err != nil, claims.IssuedAt == nil, !tokenID.MatchString(claims.ID), !claims.covers(call):
		return Agent{}, ErrAgentRefused
	}
	if life := claims.ExpiresAt.Sub(claims.IssuedAt.Time); life <= 0 || life > maxAgentToken {
		return Agent{}, ErrAgentRefused
	}
	if !mayCall(node.ID) {
		return Agent{}, ErrRateLimited
	}
	return Agent{node.ID, keysOf(node), node.LastContactAt, claims.Body}, n.useAgentToken(ctx, q, node.ID, claims.RegisteredClaims)
}

// useAgentToken remembers a token for as long as it would be good, in the database: a second task and a
// restart know it too.
func (n *Nodes) useAgentToken(ctx context.Context, q *store.Queries, node string, claims jwt.RegisteredClaims) error {
	if err := q.DeleteExpiredAgentTokens(ctx, n.now()); err != nil {
		return err
	}
	used, err := q.UseAgentToken(ctx, store.UseAgentTokenParams{NodeID: node, TokenID: claims.ID, ExpiresAt: claims.ExpiresAt.Add(clockSkew + time.Second)})
	if err != nil {
		return err
	}
	if used == 0 {
		return ErrTokenReplayed
	}
	return nil
}
