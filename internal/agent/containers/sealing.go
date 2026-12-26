package containers

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// ErrOtherKey is of secrets that were sealed for another key than this machine has: only a new request brings them back.
var ErrOtherKey = errors.New("the secrets were sealed for a key that this machine does not have any more: request the container again")

// Secrets are what a request has and nobody may read again. It shows itself nowhere.
type Secrets struct {
	// Values are environment variables.
	Values map[string]string `json:"secrets"`
	// Login is nil when the image needs none.
	Login *Login `json:"registryLogin"`
}

// Login is for the registry of the image.
type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

const hidden = "(secret)"

// Format is of fmt.Formatter: no verb shows a value.
func (Secrets) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(hidden)) }

// Format is of fmt.Formatter.
func (Login) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(hidden)) }

// LogValue is of slog.LogValuer: the JSON of a log would have the fields.
func (Secrets) LogValue() slog.Value { return slog.StringValue(hidden) }

// LogValue is of slog.LogValuer.
func (Login) LogValue() slog.Value { return slog.StringValue(hidden) }

// sealing is the key pair that secrets for this node are sealed with.
type sealing struct {
	public, private [32]byte
}

// name is the public half, base64.
func (k *sealing) name() string { return base64.StdEncoding.EncodeToString(k.public[:]) }

// loadSealing reads the key in dir, and makes it when there is none. One that cannot be read now is an error: a new one
// would lose the secrets of every container. One that is no key has lost them already.
func loadSealing(dir string, log *slog.Logger) (*sealing, error) {
	path := filepath.Join(dir, "sealing.key")
	raw, err := statefile.Read(path, 1<<10)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, bad := ecdh.X25519().NewPrivateKey(raw)
	if bad != nil {
		if err == nil {
			log.Error("the key for secrets is damaged and gets replaced: containers with secrets have to be requested again")
		}
		if key, err = ecdh.X25519().GenerateKey(rand.Reader); err != nil {
			return nil, err
		}
		if err := statefile.Write(path, key.Bytes()); err != nil {
			return nil, err
		}
	}
	return &sealing{public: [32]byte(key.PublicKey().Bytes()), private: [32]byte(key.Bytes())}, nil
}

// open gives the secrets of a container, empty ones when it has none. No error has any part of them.
func (k *sealing) open(c *control.WantedContainer) (Secrets, error) {
	if c.Sealed == nil || c.SealedFor == nil {
		return Secrets{}, nil
	}
	if *c.SealedFor != k.name() {
		return Secrets{}, ErrOtherKey
	}
	raw, err := base64.StdEncoding.DecodeString(*c.Sealed)
	if err != nil {
		return Secrets{}, errors.New("the secrets are no base64")
	}
	content, ok := box.OpenAnonymous(nil, raw, &k.public, &k.private)
	if !ok {
		return Secrets{}, errors.New("the secrets cannot be opened: they are damaged")
	}
	var s Secrets
	if json.Unmarshal(content, &s) != nil {
		return Secrets{}, errors.New("the secrets cannot be read")
	}
	for _, name := range c.SecretNames {
		if _, ok := s.Values[name]; !ok {
			return Secrets{}, fmt.Errorf("the secret %s is missing", name)
		}
	}
	if len(s.Values) != len(c.SecretNames) { // one without a name in the label would not be blanked later
		return Secrets{}, errors.New("there are more secrets than names")
	}
	return s, nil
}
