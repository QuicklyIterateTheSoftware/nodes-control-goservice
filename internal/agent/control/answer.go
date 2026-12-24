package control

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"

	"github.com/golang-jwt/jwt/v5"
)

// Through the public ingress an answer counts only with the control service's signature, over what it says and for the
// very request that it answers: the ingress ends the TLS, and could say anything itself. In the private network the
// certificate says who answers, and there the service names its key.
const (
	signatureHeader = "Answer-Signature"
	keyHeader       = "Nodes-Service-Key"
)

var errNotSigned = errors.New("the answer is not signed by the control service")

// ErrNoKey is of a client that is to use the public address without the service's key.
var ErrNoKey = errors.New("the key of the control service is not known here, so only its private address can be used")

type answerClaims struct {
	jwt.RegisteredClaims
	Request string `json:"req"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Sent    string `json:"sent"` // the hash of the request's body, "" when the service did not look at it
	Status  int    `json:"status"`
	Body    string `json:"body"`
	Tag     string `json:"tag"`
}

// verify checks that key signed this answer to sent, whose name is the hash of what no other request has: its token, or the body of
// a join. So an answer of
// before cannot be shown again, however old, and no clock has to be right for it.
// The service names the call that it saw, too: with the token taken to another call, or another body, the ingress would
// get a refusal that is genuine.
func (c *Client) verify(key ed25519.PublicKey, res *http.Response, body []byte, sent call) error {
	var claims answerClaims
	_, err := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}), jwt.WithStrictDecoding(), jwt.WithoutClaimsValidation()).
		ParseWithClaims(res.Header.Get(signatureHeader), &claims, func(*jwt.Token) (any, error) { return key, nil })
	if err != nil || claims.Issuer != c.Audience || claims.Request != sent.name || claims.Method != sent.method || claims.Path != sent.path ||
		claims.Sent != "" && claims.Sent != sum64(sent.body) ||
		claims.Status != res.StatusCode || claims.Body != sum64(body) || claims.Tag != res.Header.Get("ETag") {
		return errNotSigned
	}
	return nil
}

// call is a request as the client made it. name is what no other request has.
type call struct {
	name, method, path string
	body               []byte
}

func sum64(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ParseKey reads a key of the control service.
func ParseKey(text string) (ed25519.PublicKey, error) {
	key, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("this is no key of a control service")
	}
	return key, nil
}

// learn takes the key that the private address names.
func (c *Client) learn(h http.Header) {
	key, err := ParseKey(h.Get(keyHeader))
	if err != nil {
		return // a service of before
	}
	c.mu.Lock()
	same := c.serviceKey.Equal(key)
	c.serviceKey = key
	c.mu.Unlock()
	if !same && c.Learned != nil {
		c.Learned(key)
	}
}

// ServiceKey is the control service's key, nil as long as it is not known.
func (c *Client) ServiceKey() ed25519.PublicKey {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serviceKey
}

// Trust sets the key to begin with.
func (c *Client) Trust(key ed25519.PublicKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.serviceKey = key
}
